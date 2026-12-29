package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agy"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/media"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/openai"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

// Upstream-aligned ACP ("acp-thin" / "acp") orchestration:
// - in-memory session reuse only (no disk session index or soft affinity)
// - no systemPrompt.append, no sensitive_* sanitization, no cpa-stage
// - oversized prompts stage to the private temp dir (matching print mode and upstream acp)
// - eager client MCP tools
// - streaming agent_thought_chunk forwarded as reasoning_content (non-streaming ignores thoughts)
// - retains inline ⚠ warning guard so quota/auth errors are classified properly.

type thinPlan struct {
	binding           *toolBinding
	prepareRepair     func() bool
	parkConv          func(*Conv) bool
	recovery          *acpRecovery
	setMixedCalls     func([]openai.ToolCall)
	isStream          bool
	stagedLayout      *acpStagedLayout
	stagedRead        bool
	full              []media.PromptBlock
	hasFull           bool
	follow            []media.PromptBlock
	reuse             *Conv
	scope             string
	tools             []json.RawMessage
	messages          []openai.Message
	chatReq           openai.CompletionRequest
	opts              agytypes.Options
	cfg               config.Config
	debug             string
	cacheMetric       string
	fingerprint       transcriptFingerprint
	replay            replayDiagnostic
	followupSaved     int
	callbackID        string
	mediaRefs         []string
	staged            []string
	fullStagedBytes   int
	followStagedBytes int
	activeStagedBytes int
	executedFull      bool
}

// applyPromptLimit rejects or stages text over max_prompt_bytes: agy acp drops the tail of long inline input.
func (p *thinPlan) applyPromptLimit(text string, messages int, followUp bool, mediaPaths []string) (string, int, error) {
	limit := p.cfg.MaxPromptBytes
	if limit <= 0 || len(text) <= limit {
		return text, 0, nil
	}
	kind, toolCount := "prompt", len(p.tools)
	if followUp {
		kind = "follow-up prompt"
	}
	if p.cfg.MaxPromptAction == config.PromptActionError {
		pluginabi.HostLog(p.callbackID, "warn", fmt.Sprintf("rejecting oversized acp-thin %s (%d bytes > max_prompt_bytes=%d, messages=%d, tools=%d, model=%s)", kind, len(text), limit, messages, toolCount, p.opts.NativeModel), map[string]any{"mode": config.ModeACPThin, "prompt_bytes": len(text), "max_prompt_bytes": limit, "model": p.opts.NativeModel})
		return "", 0, openai.PromptTooLargeError(len(text), limit, messages, toolCount)
	}
	hasTools := toolCount > 0
	if !followUp || len(mediaPaths) > 0 {
		text = openai.WithStagedReadPolicy(text)
	}
	staged := openai.SanitizeStagedPrompt(text)
	path, err := openai.WritePromptFile(staged)
	if err != nil {
		return "", 0, pluginabi.NewError("prompt_staging_failed", "failed to stage the oversized prompt: "+err.Error(), http.StatusInternalServerError)
	}
	p.staged = append(p.staged, path)
	p.stagedLayout = newACPStagedLayout(staged)
	pluginabi.HostLog(p.callbackID, "info", fmt.Sprintf("staged oversized acp-thin %s (%d bytes > max_prompt_bytes=%d, messages=%d, tools=%d, model=%s)", kind, len(staged), limit, messages, toolCount, p.opts.NativeModel), map[string]any{"mode": config.ModeACPThin, "prompt_bytes": len(staged), "max_prompt_bytes": limit, "model": p.opts.NativeModel})
	if followUp {
		return FollowUpHandoffPromptForProtocol(path, staged, hasTools, p.binding != nil, p.chatReq.WebSearch, mediaPaths...), len(staged), nil
	}
	return openai.FileHandoffPromptWithSearch(path, staged, hasTools, p.chatReq.WebSearch, mediaPaths...), len(staged), nil
}

func buildThinBlocks(p *thinPlan) ([]media.PromptBlock, []string, int, error) {
	var attachments []media.PromptBlock
	var layout *openai.ReplayLayout
	if p.cfg.ACPHybridStaging && p.cfg.MaxPromptAction == config.PromptActionStage && p.cfg.MaxPromptBytes > 0 && p.opts.ConversationID == "" && openai.LastAssistantIndex(p.chatReq.Messages) >= 0 {
		layout = new(openai.ReplayLayout)
	}
	prompt, err := openai.RenderChatPromptWithLayout(p.chatReq, p.opts.ConversationID, p.cfg.Workdir, false, &attachments, nil, openai.CurrentTurnStart(p.chatReq.Messages), layout)
	if err != nil {
		return nil, nil, 0, err
	}
	if limit := p.cfg.MaxPromptBytes; p.cfg.MaxPromptAction == config.PromptActionTrim && limit > 0 && len(prompt) > limit && len(attachments) == 0 {
		// Attachments are rendered once (a URL may be single-use), so those prompts stage instead.
		_, trimmed, dropped, trimErr := trimMiddleForACP(p.chatReq, p.opts, p.cfg, limit, false)
		if trimErr != nil {
			return nil, nil, 0, trimErr
		}
		if dropped > 0 {
			pluginabi.HostLog(p.callbackID, "info", fmt.Sprintf("trimmed oversized acp-thin prompt (%d -> %d bytes, max_prompt_bytes=%d, dropped %d of %d messages, tools=%d, model=%s)", len(prompt), len(trimmed), limit, dropped, len(p.chatReq.Messages), len(p.tools), p.opts.NativeModel), map[string]any{"mode": config.ModeACPThin, "prompt_bytes": len(trimmed), "max_prompt_bytes": limit, "dropped_messages": dropped, "model": p.opts.NativeModel})
			prompt = trimmed
			layout = nil
		}
	}
	if layout != nil && len(attachments) == 0 && len(prompt) > p.cfg.MaxPromptBytes {
		if p.cfg.ACPReferenceRepeatedResults {
			prompt, _ = referenceReplayDuplicates(prompt, layout)
		}
		if len(prompt) > p.cfg.MaxPromptBytes {
			if inline, path, stagedBytes, ok := hybridHandoff(p.cfg, prompt, layout.Boundaries, openai.WritePromptFile, openai.RemoveStagedPrompt); ok {
				p.staged = append(p.staged, path)
				blocks := []media.PromptBlock{{"type": "text", "text": inline}}
				return blocks, nil, stagedBytes, nil
			}
		}
	}
	prompt, stagedBytes, err := p.applyPromptLimit(prompt, len(p.chatReq.Messages), false, media.PathsFromBlocks(attachments))
	if err != nil {
		media.ReleaseRefs(media.PathsFromBlocks(attachments))
		return nil, nil, 0, err
	}
	blocks := []media.PromptBlock{{"type": "text", "text": prompt}}
	return append(blocks, attachments...), media.PathsFromBlocks(attachments), stagedBytes, nil
}

func (p *thinPlan) ensureFull() ([]media.PromptBlock, error) {
	if p.hasFull {
		p.activeStagedBytes = p.fullStagedBytes
		return p.full, nil
	}
	full, paths, stagedBytes, err := buildThinBlocks(p)
	if err != nil {
		return nil, err
	}
	p.full = full
	p.hasFull = true
	p.fullStagedBytes = stagedBytes
	p.activeStagedBytes = stagedBytes
	p.mediaRefs = append(p.mediaRefs, paths...)
	return p.full, nil
}

func (p *thinPlan) Release() {
	if len(p.mediaRefs) > 0 {
		media.ReleaseRefs(p.mediaRefs)
		p.mediaRefs = nil
	}
	for _, path := range p.staged {
		openai.RemoveStagedPrompt(path)
	}
	p.staged = nil
}

func planThinRequest(req pluginabi.ExecutorRequest, opts agytypes.Options, cfg config.Config) (*thinPlan, error) {
	chatReq, err := openai.DecodeExecutorRequestWithOptions(req, cfg.StripClientMetadata)
	if err != nil {
		return nil, err
	}
	if opts.WebSearch {
		chatReq.WebSearch = true
	}
	opts.WebSearch = chatReq.WebSearch
	binding, err := prepareBinding(cfg, req.Payload, &chatReq)
	if err != nil {
		return nil, err
	}
	plan := &thinPlan{binding: binding,
		scope:      thinConvScope(cfg, opts) + binding.scope(),
		tools:      openai.EffectiveTools(req.Payload),
		messages:   chatReq.Messages,
		chatReq:    chatReq,
		opts:       opts,
		cfg:        cfg,
		debug:      cfg.ConvDebugFile,
		callbackID: req.HostCallbackID,
	}
	last := openai.LastAssistantIndex(chatReq.Messages)
	if last < 0 || last == len(chatReq.Messages)-1 {
		plan.cacheMetric = "fresh"
		convDebug(plan.debug, map[string]any{"event": "lookup", "profile": config.ModeACPThin, "skip": "no assistant turn", "n": len(chatReq.Messages), "src": req.SourceFormat})
		if _, err := plan.ensureFull(); err != nil {
			return nil, err
		}
		return plan, nil
	}
	// A turn that ended with an empty reply is kept under the whole submitted transcript, so only an
	// exact retry of that turn resumes it. Its session already holds the new messages, but they are
	// sent again in case agy never read them (for example a staged file that has since been removed).
	rkey := RetryKey(plan.scope, plan.tools, chatReq.Messages, false)
	if conv := TakeConv(rkey); conv != nil {
		note := emptyRetryNote
		plan.cacheMetric = "retry_reuse"
		if conv.note != "" {
			note = conv.note
			plan.cacheMetric = "failure_reuse"
		}
		convDebug(plan.debug, map[string]any{"event": "lookup-retry", "profile": config.ModeACPThin, "key": rkey[:12], "hit": true, "n": len(chatReq.Messages), "src": req.SourceFormat})
		if err := plan.planFollowUp(conv, last, note); err != nil {
			RestoreConv(rkey, conv)
			return nil, err
		}
		return plan, nil
	}
	key := ThinConvKey(plan.scope, plan.tools, chatReq.Messages[:last+1])
	conv := TakeConv(key)
	if conv != nil {
		if conv.note != "" {
			plan.cacheMetric = "failure_reuse"
		} else {
			plan.cacheMetric = "lookup_reuse"
		}
	} else {
		plan.cacheMetric = "full_replay"
	}
	if plan.debug != "" {
		convDebug(plan.debug, map[string]any{
			"event": "lookup", "profile": config.ModeACPThin, "key": key[:12], "hit": conv != nil,
			"n": len(chatReq.Messages), "tools": len(chatReq.Tools), "scope": plan.scope,
			"src": req.SourceFormat, "msgs": describeMessages(chatReq.Messages[:last+1], false),
		})
	}
	if conv != nil {
		if err := plan.planFollowUp(conv, last, conv.note); err != nil {
			RestoreConv(key, conv)
			return nil, err
		}
		return plan, nil
	}
	if last > 0 && !strings.EqualFold(strings.TrimSpace(chatReq.Messages[last-1].Role), "assistant") && openai.LastAssistantIndex(chatReq.Messages[:last]) >= 0 && !openai.HasToolCalls(chatReq.Messages[last].ToolCalls) {
		nkey := RetryKey(plan.scope, plan.tools, chatReq.Messages[:last], false)
		if conv := TakeConv(nkey); conv != nil {
			plan.cacheMetric = "failure_notice_reuse"
			convDebug(plan.debug, map[string]any{"event": "lookup-notice", "profile": config.ModeACPThin, "key": nkey[:12], "hit": true, "n": len(chatReq.Messages), "src": req.SourceFormat})
			if err := plan.planFollowUp(conv, last-1, failedNoticeNote); err != nil {
				RestoreConv(nkey, conv)
				return nil, err
			}
			return plan, nil
		}
	}
	plan.fingerprint = fingerprintTranscript(plan.scope, cfg.AccountHome, cfg.Workdir, opts, plan.tools, chatReq.Messages[:last+1], false)
	plan.replay = classifyReplayMiss(plan.fingerprint)
	if _, err := plan.ensureFull(); err != nil {
		return nil, err
	}
	plan.activeStagedBytes = plan.fullStagedBytes
	return plan, nil
}

func (p *thinPlan) planFollowUp(conv *Conv, last int, note string) error {
	var attachments []media.PromptBlock
	following := p.messages[last+1:]
	if p.cfg.ACPReferenceRepeatedResults && len(p.tools) > 0 && note == "" && p.cfg.MaxPromptAction == config.PromptActionStage {
		following, p.followupSaved = referenceBatchDuplicates(following)
	}
	tc, err := openai.ParseToolChoice(p.chatReq.ToolChoice, p.tools)
	if err != nil {
		return err
	}
	tc.Native = p.binding != nil
	text, err := openai.BuildFollowUpPromptWithSearch(following, len(p.tools) > 0, p.chatReq.WebSearch, p.cfg.Workdir, &attachments, tc)
	stagedBytes := 0
	if err == nil {
		text, stagedBytes, err = p.applyPromptLimit(note+text, len(following), true, media.PathsFromBlocks(attachments))
	}
	if err != nil {
		media.ReleaseRefs(media.PathsFromBlocks(attachments))
		return err
	}
	p.reuse = conv
	p.followStagedBytes = stagedBytes
	p.activeStagedBytes = stagedBytes
	p.follow = append([]media.PromptBlock{{"type": "text", "text": text}}, attachments...)
	p.mediaRefs = append(p.mediaRefs, media.PathsFromBlocks(attachments)...)
	return nil
}

func (p *thinPlan) retainConv(conv *Conv, reply, emittedContent string, toolCalls []openai.ToolCall, isToolCall bool) {
	if conv == nil {
		return
	}
	if len(p.tools) == 0 {
		conv.idleTTL = p.cfg.ACPOneShotSessionTTL
	} else {
		conv.idleTTL = p.cfg.ACPSessionIdleTTL
	}
	if !isToolCall && strings.TrimSpace(reply) == "" {
		fullPromptStaged := (p.reuse == nil || p.executedFull) && p.fullStagedBytes > 0
		if canKeepEmptyRetry(p.messages, fullPromptStaged) {
			key := RetryKey(p.scope, p.tools, p.messages, false)
			convDebug(p.debug, map[string]any{"event": "keep-after-empty", "profile": config.ModeACPThin, "key": key[:12], "n": len(p.messages)})
			PutConv(key, conv)
			return
		}
		pluginabi.SafeGo("closeConv", func() { conv.client.closeSession(conv.sessionID) })
		return
	}
	conv.note, conv.parked = "", false
	assistant := openai.Message{Role: "assistant"}
	if isToolCall {
		if emittedContent != "" {
			assistant.Content, _ = json.Marshal(emittedContent)
		} else {
			assistant.Content = json.RawMessage("null")
		}
		assistant.ToolCalls, _ = json.Marshal(toolCalls)
	} else {
		assistant.Content, _ = json.Marshal(reply)
	}
	history := append(append([]openai.Message(nil), p.messages...), assistant)
	key := ThinConvKey(p.scope, p.tools, history)
	fp := fingerprintTranscript(p.scope, p.cfg.AccountHome, p.cfg.Workdir, p.opts, p.tools, history, false)
	setConvFingerprint(conv, fp)
	forgetClosedConv(fp)
	if p.debug != "" {
		convDebug(p.debug, map[string]any{
			"event": "store", "profile": config.ModeACPThin, "key": key[:12],
			"n": len(history), "tools": len(p.tools), "scope": p.scope, "msgs": describeMessages(history, false),
		})
	}
	PutConv(key, conv)
}

func (p *thinPlan) parkFailed(conv *Conv, emitted string) {
	if conv == nil {
		return
	}
	fullPromptStaged := (p.reuse == nil || p.executedFull) && p.fullStagedBytes > 0
	if conv.parked || !convAlive(conv, PoolGeneration()) || !canKeepEmptyRetry(p.messages, fullPromptStaged) {
		closeConvSession(conv)
		return
	}
	conv.parked = true
	conv.lastUsage = nil
	if len(p.tools) == 0 {
		conv.idleTTL = p.cfg.ACPOneShotSessionTTL
	} else {
		conv.idleTTL = p.cfg.ACPSessionIdleTTL
	}
	var key string
	if strings.TrimSpace(emitted) == "" {
		conv.note = failedRetryNote
		key = RetryKey(p.scope, p.tools, p.messages, false)
	} else {
		conv.note = failedContinueNote
		assistant := openai.Message{Role: "assistant"}
		assistant.Content, _ = json.Marshal(emitted)
		history := append(append([]openai.Message(nil), p.messages...), assistant)
		key = ThinConvKey(p.scope, p.tools, history)
	}
	convDebug(p.debug, map[string]any{"event": "park-failed", "profile": config.ModeACPThin, "key": key[:12], "emitted": len(emitted), "n": len(p.messages)})
	PutConv(key, conv)
}

func runThin(parentCtx context.Context, cfg config.Config, opts agytypes.Options, plan *thinPlan, onDelta, onThought func(string) error, onPromptStart func(), canRetry func() bool) (agytypes.Result, *Conv, error) {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	ctx, cancel := context.WithTimeout(parentCtx, agy.CommandTimeout(cfg))
	defer cancel()

	var held *acpClient
	var holdForRepair func(*acpClient)
	if opts.HasTools && cfg.ToolCallRepairAttempts > 0 || cfg.EmptyResponseRepairAttempts > 0 {
		holdForRepair = func(c *acpClient) {
			c.busy.Add(1)
			held = c
		}
		defer func() {
			if held != nil {
				releaseFunc(held)()
			}
		}()
	}
	hasStreamCallbacks := onDelta != nil || onThought != nil
	emitted := false
	wrappedDelta := func(text string) error {
		if onDelta == nil {
			return nil
		}
		emitted = true
		return onDelta(text)
	}
	var wrappedThought func(string) error
	if onThought != nil {
		wrappedThought = func(text string) error {
			emitted = true
			return onThought(text)
		}
	}
	canRetryTurn := func() bool {
		if canRetry != nil {
			return canRetry()
		}
		return !hasStreamCallbacks || !emitted
	}
	if plan.reuse != nil {
		plan.activeStagedBytes = plan.followStagedBytes
	} else {
		plan.activeStagedBytes = plan.fullStagedBytes
	}
	var follow *followupMetric
	if plan.reuse != nil && cfg.ACPCacheMetricsFile != "" && !plan.reuse.lastUsed.IsZero() {
		follow = &followupMetric{
			idle:     time.Since(plan.reuse.lastUsed),
			previous: plan.reuse.lastUsage,
			saved:    plan.followupSaved,
		}
		for _, block := range plan.follow {
			if text, ok := block["text"].(string); ok {
				follow.bytes += len(text)
			}
		}
	}
	result, conv, err, retryable := runThinOnce(ctx, cfg, opts, plan, wrappedDelta, wrappedThought, onPromptStart, nil, plan.reuse, true, holdForRepair)
	if err == errACPCancelConfirmed {
		return result, nil, cancelConfirmedError(ctx)
	}
	var violation *agy.StructuredTOSError
	canReplay := err != nil && !errors.As(err, &violation) && canRetryTurn() && ctx.Err() == nil
	if plan.recovery != nil && canReplay && !boundedReplayMessages(plan.hasFull, plan.messages) {
		canReplay = false
	}
	if canReplay && (retryable || (plan.reuse != nil && sessionGone(err)) || (!opts.WebSearch && plan.recovery.retryIdle(ctx, result, err))) {
		plan.replay = replayDiagnostic{Reason: errorReplayReason(err)}
		ctx = plan.recovery.begin(ctx)
		plan.cacheMetric = "retry_full_replay"
		follow = nil
		previousUsage := result.Usage
		result, conv, err, _ = runThinOnce(ctx, cfg, opts, plan, wrappedDelta, wrappedThought, onPromptStart, nil, nil, false, holdForRepair)
		if plan.recovery != nil {
			previousUsage.AddTurn(result.Usage)
			result.Usage = previousUsage
		}
	}
	if err == nil && result.Status == "SUCCESS" {
		outcome := plan.cacheMetric
		if outcome == "" {
			outcome = "fresh"
		}
		diag := plan.replay
		if (outcome == "full_replay" || outcome == "retry_full_replay") && diag.Reason == "" {
			diag.Reason = "lookup_miss"
		}
		appendACPCacheMetric(cfg.ACPCacheMetricsFile, outcome, result.CacheMetrics, follow, diag)
	}
	if err == nil && conv != nil {
		restoreOpts := opts
		restoreOpts.OnStreamGrace = nil
		staged := plan.activeStagedBytes
		rc := &xmlRecoveryContext{
			callbackID:    plan.callbackID,
			tools:         plan.tools,
			messages:      plan.messages,
			webSearch:     plan.chatReq.WebSearch,
			hasTools:      opts.HasTools && len(plan.tools) > 0,
			isStream:      plan.isStream,
			recovery:      plan.recovery,
			prepareRepair: plan.prepareRepair,
			parkConv:      plan.parkConv,
			setMixedCalls: plan.setMixedCalls,
		}
		result, conv, err = repairTurnWithRecovery(ctx, cfg, rc, staged == 0 && !plan.chatReq.WebSearch, result, conv, func(ctx context.Context, blocks []media.PromptBlock, conv *Conv) (agytypes.Result, *Conv, error) {
			next, session, err, _ := runThinOnce(ctx, cfg, restoreOpts, plan, nil, nil, onPromptStart, blocks, conv, false, nil)
			return next, session, err
		})
	}
	if err == nil && plan.recovery != nil && plan.recovery.ctx != nil && plan.recovery.ctx.Err() != nil {
		closeConvSession(conv)
		return result, nil, plan.recovery.check()
	}
	if u := result.Usage; cfg.ACPCacheMetricsFile != "" && u.Latest != nil {
		log.Printf("cliproxy-antigravity: ACP cumulative usage prompt_tokens=%d cached_tokens=%d output_tokens=%d thinking_tokens=%d latest_prompt_tokens=%d", u.InputTokens, u.CacheReadTokens, u.OutputTokens, u.ThinkingTokens, u.Latest.InputTokens)
	}
	if err != nil {
		return agytypes.Result{}, nil, agy.HandleTOSFailover(cfg.AccountHome, err)
	}
	result.StagedBytes = plan.activeStagedBytes
	return result, conv, nil
}

func runThinOnce(ctx context.Context, cfg config.Config, opts agytypes.Options, plan *thinPlan, onDelta, onThought func(string) error, onPromptStart func(), blocksOverride []media.PromptBlock, reuse *Conv, retainOnCancel bool, holdForRepair func(*acpClient)) (agytypes.Result, *Conv, error, bool) {
	var c *acpClient
	var sessionID string
	var blocks []media.PromptBlock
	if reuse != nil {
		blocks = plan.follow
		if len(blocksOverride) > 0 {
			blocks = blocksOverride
		}
		c, sessionID = reuse.client, reuse.sessionID
		release, ok := reserveClient(c)
		if !ok {
			return agytypes.Result{}, nil, errors.New("resident agy of the reused session exited"), true
		}
		defer release()
	} else {
		var (
			release func()
			err     error
		)
		if c, release, err = AcquireLease(cfg); err != nil {
			return agytypes.Result{}, nil, err, false
		}
		defer release()
		if blocks, err = plan.ensureFull(); err != nil {
			return agytypes.Result{}, nil, err, false
		}
		plan.executedFull = true
		plan.activeStagedBytes = plan.fullStagedBytes
		info, err := c.newSession(ctx, ResolveSessionWorkdir(cfg.Workdir), "", plan.binding)
		if err != nil {
			return agytypes.Result{}, nil, c.wrapErr(err), !c.alive()
		}
		sessionID = info.SessionID
		if err, retryable := setSessionModel(ctx, c, sessionID, opts, info.modelSet(), true); err != nil {
			return agytypes.Result{}, nil, err, retryable
		}
	}

	if recErr := plan.recovery.check(); recErr != nil {
		c.closeSession(sessionID)
		return agytypes.Result{}, nil, recErr, false
	}
	sink := c.register(sessionID)
	if plan.recovery != nil && !opts.WebSearch && len(plan.staged) > 0 && plan.stagedLayout != nil {
		sink.stagedReads = &acpStagedReads{path: plan.staged[len(plan.staged)-1], pending: make(map[string]acpReadEvent), layout: plan.stagedLayout}
	}
	turnCfg := cfg
	turnCfg.ACPFirstResponseTimeout = plan.firstDeadline(cfg, blocks)
	if onPromptStart != nil && turnCfg.ACPFirstResponseTimeout <= 0 {
		onPromptStart()
	}
	result, err, retryable := runTurn(ctx, c, sessionID, sink, blocks, onDelta, onThought, onThought != nil, turnCfg, opts.OnStreamGrace, plan.binding)
	if result.Completion.StagedRead {
		plan.stagedRead = true
	}
	if plan.recovery != nil {
		if err != nil && err != errACPCancelConfirmed && err != ErrClientGone {
			plan.recovery.begin(ctx)
		} else if err == nil && plan.recovery.ctx != nil && plan.recovery.ctx.Err() != nil {
			err = plan.recovery.check()
		}
	}
	if err == errACPCancelConfirmed {
		if retainOnCancel && len(plan.staged) == 0 {
			c.unregister(sessionID)
			plan.retainConv(&Conv{client: c, sessionID: sessionID}, "", "", nil, false)
			return result, nil, err, false
		}
		err = ErrClientGone
	}
	if err != nil {
		c.closeSession(sessionID)
		return result, nil, err, retryable
	}
	c.unregister(sessionID)
	if holdForRepair != nil {
		holdForRepair(c)
	}
	nextConv := &Conv{client: c, sessionID: sessionID, lastUsage: result.CacheMetrics, parked: reuse != nil && reuse.parked}
	if reuse != nil {
		nextConv.fingerprint = convFingerprintCopy(reuse)
	}
	return result, nextConv, nil, false
}

func executeThinNonStream(req pluginabi.ExecutorRequest, cfg config.Config, opts agytypes.Options) (agytypes.Result, error) {
	return executeThinNonStreamContext(context.Background(), req, cfg, opts)
}

func executeThinNonStreamContext(parentCtx context.Context, req pluginabi.ExecutorRequest, cfg config.Config, opts agytypes.Options) (agytypes.Result, error) {
	plan, err := planThinRequest(req, opts, cfg)
	if err != nil {
		return agytypes.Result{}, err
	}
	defer plan.Release()

	var parked *Conv
	plan.parkConv = func(c *Conv) bool {
		if parked != nil || c == nil {
			return false
		}
		parked = c
		return true
	}
	defer func() {
		if parked != nil {
			closeConvSession(parked)
		}
	}()
	result, conv, err := runThin(parentCtx, cfg, opts, plan, nil, nil, nil, nil)
	if err != nil {
		if parked != nil {
			c := parked
			parked = nil
			plan.parkFailed(c, "")
		}
		return agytypes.Result{}, err
	}
	if acpErr := ClassifyWarningReplyForTurn(cfg, conv, result.Response); acpErr != nil {
		if conv != nil {
			pluginabi.SafeGo("closeConv", func() { conv.client.closeSession(conv.sessionID) })
		}
		return agytypes.Result{}, agy.ApplyAccountError(cfg.AccountHome, acpErr)
	}
	toolCalls, isToolCall, toolErr := openai.ResultCalls(result, openai.EffectiveTools(req.Payload))
	if toolErr != nil {
		plan.parkFailed(conv, "")
		return agytypes.Result{}, toolErr
	}
	plan.retainConv(conv, result.Response, "", toolCalls, isToolCall)
	return result, nil
}

func executeThinStreamContext(parentCtx context.Context, req pluginabi.ExecutorRequest, cfg config.Config, opts agytypes.Options) {
	plan, err := planThinRequest(req, opts, cfg)
	if err != nil {
		openai.StreamClose(req.StreamID, err)
		return
	}
	defer plan.Release()

	runACPStream(
		parentCtx, req, cfg, opts, true, func() int { return plan.activeStagedBytes },
		func(ctx context.Context, onDelta, onThought func(string) error, onPromptStart func(), hooks acpStreamHooks) (agytypes.Result, *Conv, error) {
			plan.prepareRepair = hooks.prepareRepair
			plan.parkConv = hooks.parkConv
			plan.recovery = hooks.recovery
			plan.setMixedCalls = hooks.setMixedCalls
			plan.isStream = true
			streamOpts := opts
			streamOpts.OnStreamGrace = hooks.onGrace
			return runThin(ctx, cfg, streamOpts, plan, onDelta, onThought, onPromptStart, hooks.canRetry)
		},
		plan.retainConv,
		plan.parkFailed,
		plan.Release,
	)
}
