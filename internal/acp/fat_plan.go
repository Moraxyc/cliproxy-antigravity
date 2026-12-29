package acp

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/media"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/openai"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

// Extended ACP ("acp-fat") orchestration:
// - in-memory reuse + persistent disk session index (acp-sessions.json / session/resume)
// - soft account affinity (acp-affinity.json)
// - systemPrompt.append split + sensitive_* sanitization
// - oversized prompt staging under <workdir>/cpa-stage/<account>/
// - agent_thought_chunk -> reasoning_content passthrough
// - eager client MCP tools
// - Magic Context §N§ stripping in conversation fingerprints.

// Plan carries the prompts for an acp-fat request: when a stored session matches the history,
// only follow is built up front so historical attachment URLs are only fetched on a miss/replay.
type Plan struct {
	binding           *toolBinding
	prepareRepair     func() bool
	parkConv          func(*Conv) bool
	recovery          *acpRecovery
	setMixedCalls     func([]openai.ToolCall)
	isStream          bool
	stagedLayout      *acpStagedLayout
	stagedRead        bool
	full              []media.PromptBlock
	systemPrompt      string
	fullMode          int // 0=unset, 1=inline, 2=split
	fullMedia         []string
	fullStaged        string
	fullPromptBytes   int
	fullStagedBytes   int
	follow            []media.PromptBlock
	followPromptBytes int
	followStagedBytes int
	reuse             *Conv
	// resumeID names a saved agy session to continue with session/resume when no live one matched.
	resumeID      string
	stagedPaths   []string
	executed      string
	scope         string
	tools         []json.RawMessage
	messages      []openai.Message
	chatReq       openai.CompletionRequest
	opts          agytypes.Options
	cfg           config.Config
	debug         string
	cacheMetric   string
	lookupKey     string
	fingerprint   transcriptFingerprint
	replay        replayDiagnostic
	followupSaved int
	callbackID    string
	mediaRefs     []string
}

// BuildBlocks renders the full replay prompt for acp-fat. stagedPath is set when the prompt went to a file.
func BuildBlocks(chatReq openai.CompletionRequest, opts agytypes.Options, cfg config.Config) (blocks []media.PromptBlock, mediaPaths []string, stagedPath string, err error) {
	blocks, _, mediaPaths, stagedPath, err = BuildBlocksFor(chatReq, opts, cfg, false)
	return blocks, mediaPaths, stagedPath, err
}

func BuildBlocksFor(chatReq openai.CompletionRequest, opts agytypes.Options, cfg config.Config, splitSystem bool) (blocks []media.PromptBlock, systemPrompt string, mediaPaths []string, stagedPath string, err error) {
	blocks, systemPrompt, mediaPaths, stagedPath, _, _, _, err = buildBlocksFor(chatReq, opts, cfg, splitSystem, "")
	return blocks, systemPrompt, mediaPaths, stagedPath, err
}

func buildBlocksFor(chatReq openai.CompletionRequest, opts agytypes.Options, cfg config.Config, splitSystem bool, callbackID string) (blocks []media.PromptBlock, systemPrompt string, mediaPaths []string, stagedPath string, promptBytes int, stagedBytes int, stagedLayout *acpStagedLayout, err error) {
	var attachments []media.PromptBlock
	var layout *openai.ReplayLayout
	if cfg.ACPHybridStaging && cfg.MaxPromptAction == config.PromptActionStage && cfg.MaxPromptBytes > 0 && opts.ConversationID == "" && openai.LastAssistantIndex(chatReq.Messages) >= 0 {
		layout = new(openai.ReplayLayout)
	}
	var prompt string
	if splitSystem {
		systemPrompt, prompt, err = openai.RenderChatPromptSplitWithLayout(chatReq, cfg.Workdir, &attachments, openai.CurrentTurnStart(chatReq.Messages), layout)
		if err == nil && systemPrompt != "" {
			systemPrompt = cfg.SanitizeSystemPrompt(systemPrompt)
		}
	} else {
		prompt, err = openai.RenderChatPromptWithLayout(chatReq, opts.ConversationID, cfg.Workdir, false, &attachments, nil, openai.CurrentTurnStart(chatReq.Messages), layout)
	}
	if err != nil {
		return nil, "", nil, "", 0, 0, nil, err
	}
	tc, _ := openai.ParseToolChoice(chatReq.ToolChoice, chatReq.Tools)
	hasTools := len(chatReq.Tools) > 0 && tc.Mode != "none"
	promptBytes = len(prompt)
	totalBytes := len(systemPrompt) + len(prompt)
	if cfg.MaxPromptBytes > 0 && cfg.MaxPromptAction == config.PromptActionError && totalBytes > cfg.MaxPromptBytes {
		media.ReleaseRefs(media.PathsFromBlocks(attachments))
		pluginabi.HostLog(callbackID, "warn", fmt.Sprintf("rejecting oversized acp prompt (%d bytes > max_prompt_bytes=%d, messages=%d, tools=%d, model=%s)", totalBytes, cfg.MaxPromptBytes, len(chatReq.Messages), len(chatReq.Tools), opts.NativeModel), map[string]any{"mode": config.ModeACPFat, "prompt_bytes": totalBytes, "system_prompt_bytes": len(systemPrompt), "user_prompt_bytes": len(prompt), "max_prompt_bytes": cfg.MaxPromptBytes, "model": opts.NativeModel})
		return nil, "", nil, "", 0, 0, nil, openai.PromptTooLargeError(totalBytes, cfg.MaxPromptBytes, len(chatReq.Messages), len(chatReq.Tools))
	}
	if splitSystem && cfg.MaxPromptBytes > 0 && len(systemPrompt) > cfg.MaxPromptBytes {
		pluginabi.HostLog(callbackID, "warn", fmt.Sprintf("acp-fat systemPrompt.append is %d bytes (> max_prompt_bytes=%d, messages=%d, tools=%d, model=%s); user prompt stays inline unless it also exceeds max_prompt_bytes", len(systemPrompt), cfg.MaxPromptBytes, len(chatReq.Messages), len(chatReq.Tools), opts.NativeModel), map[string]any{"mode": config.ModeACPFat, "system_prompt_bytes": len(systemPrompt), "max_prompt_bytes": cfg.MaxPromptBytes, "model": opts.NativeModel})
	}
	if cfg.MaxPromptBytes > 0 && cfg.MaxPromptAction == config.PromptActionTrim && len(prompt) > cfg.MaxPromptBytes && len(attachments) == 0 {
		// Attachments are rendered once (a URL may be single-use), so those prompts stage instead.
		trimmedSys, trimmedUsr, dropped, trimErr := trimMiddleForACP(chatReq, opts, cfg, cfg.MaxPromptBytes, splitSystem)
		if trimErr != nil {
			return nil, "", nil, "", 0, 0, nil, trimErr
		}
		if dropped > 0 {
			pluginabi.HostLog(callbackID, "info", fmt.Sprintf("trimmed oversized acp prompt (%d -> %d bytes, max_prompt_bytes=%d, dropped %d of %d messages, tools=%d, model=%s)", len(prompt), len(trimmedUsr), cfg.MaxPromptBytes, dropped, len(chatReq.Messages), len(chatReq.Tools), opts.NativeModel), map[string]any{"mode": config.ModeACPFat, "prompt_bytes": len(trimmedUsr), "max_prompt_bytes": cfg.MaxPromptBytes, "dropped_messages": dropped, "model": opts.NativeModel})
			if splitSystem {
				systemPrompt = trimmedSys
			}
			prompt = trimmedUsr
			promptBytes = len(prompt)
			layout = nil
		}
	}
	mediaPaths = media.PathsFromBlocks(attachments)
	if layout != nil && len(attachments) == 0 && cfg.MaxPromptBytes > 0 && len(prompt) > cfg.MaxPromptBytes {
		if cfg.ACPReferenceRepeatedResults {
			prompt, _ = referenceReplayDuplicates(prompt, layout)
		}
		if len(prompt) > cfg.MaxPromptBytes {
			if inline, path, tailBytes, ok := hybridHandoff(cfg, prompt, layout.Boundaries,
				func(t string) (string, error) { return WriteStagedPrompt(cfg, t) },
				func(path string) { RemoveStagedPrompt(cfg, path) }); ok {
				stagedPath = path
				stagedBytes = tailBytes
				text := inline
				blocks = []media.PromptBlock{{"type": "text", "text": text}}
				return append(blocks, attachments...), systemPrompt, mediaPaths, stagedPath, promptBytes, stagedBytes, nil, nil
			}
		}
	}
	text := prompt
	if cfg.MaxPromptBytes > 0 && len(prompt) > cfg.MaxPromptBytes {
		staged := openai.SanitizeStagedPrompt(prompt)
		if !splitSystem {
			staged = openai.SanitizeStagedPrompt(openai.WithStagedReadPolicy(prompt))
		}
		stagedPath, err = stagePrompt(callbackID, cfg, opts, staged, len(chatReq.Messages), len(chatReq.Tools))
		if err != nil {
			media.ReleaseRefs(media.PathsFromBlocks(attachments))
			return nil, "", nil, "", 0, 0, nil, err
		}
		stagedBytes = len(staged)
		stagedLayout = newACPStagedLayout(staged)
		if splitSystem {
			text = openai.FileHandoffPromptSystemSplitWithSearch(stagedPath, staged, hasTools, chatReq.WebSearch, mediaPaths...)
		} else {
			text = openai.FileHandoffPromptWithSearch(stagedPath, staged, hasTools, chatReq.WebSearch, mediaPaths...)
		}
	}
	blocks = []media.PromptBlock{{"type": "text", "text": text}}
	return append(blocks, attachments...), systemPrompt, mediaPaths, stagedPath, promptBytes, stagedBytes, stagedLayout, nil
}

// StagePrompt writes an oversized prompt for agy to read, or returns 413 so the client compacts
// when max_prompt_action is error or the file cannot be written.
func StagePrompt(cfg config.Config, opts agytypes.Options, prompt string, msgCount, toolCount int) (string, error) {
	return stagePrompt("", cfg, opts, prompt, msgCount, toolCount)
}

func stagePrompt(callbackID string, cfg config.Config, opts agytypes.Options, prompt string, msgCount, toolCount int) (string, error) {
	if cfg.MaxPromptAction != config.PromptActionError {
		path, err := WriteStagedPrompt(cfg, prompt)
		if err == nil {
			pluginabi.HostLog(callbackID, "info", fmt.Sprintf("staged oversized acp prompt (%d bytes > max_prompt_bytes=%d, messages=%d, tools=%d, model=%s)", len(prompt), cfg.MaxPromptBytes, msgCount, toolCount, opts.NativeModel), map[string]any{"mode": config.ModeACPFat, "prompt_bytes": len(prompt), "max_prompt_bytes": cfg.MaxPromptBytes, "model": opts.NativeModel})
			return path, nil
		}
		pluginabi.HostLog(callbackID, "warn", fmt.Sprintf("cannot stage oversized acp prompt: %v", err), map[string]any{"mode": config.ModeACPFat, "error": err.Error()})
	}
	pluginabi.HostLog(callbackID, "warn", fmt.Sprintf("rejecting oversized acp prompt (%d bytes > max_prompt_bytes=%d, messages=%d, tools=%d, model=%s)", len(prompt), cfg.MaxPromptBytes, msgCount, toolCount, opts.NativeModel), map[string]any{"mode": config.ModeACPFat, "prompt_bytes": len(prompt), "max_prompt_bytes": cfg.MaxPromptBytes, "model": opts.NativeModel})
	return "", openai.PromptTooLargeError(len(prompt), cfg.MaxPromptBytes, msgCount, toolCount)
}

func (p *Plan) clearFullArtifacts() {
	if len(p.fullMedia) > 0 {
		media.ReleaseRefs(p.fullMedia)
		p.fullMedia = nil
	}
	if p.fullStaged != "" {
		RemoveStagedPrompt(p.cfg, p.fullStaged)
		p.fullStaged = ""
	}
}

func (p *Plan) ensureFullFor(splitSystem bool) ([]media.PromptBlock, string, error) {
	want := 1
	if splitSystem {
		want = 2
	}
	if p.fullMode == want {
		return p.full, p.systemPrompt, nil
	}
	p.clearFullArtifacts()
	full, systemPrompt, paths, staged, promptBytes, stagedBytes, stagedLayout, err := buildBlocksFor(p.chatReq, p.opts, p.cfg, splitSystem, p.callbackID)
	if err != nil {
		p.fullMode = 0
		p.full = nil
		p.systemPrompt = ""
		p.fullPromptBytes = 0
		p.fullStagedBytes = 0
		return nil, "", err
	}
	p.full = full
	p.systemPrompt = systemPrompt
	p.fullMode = want
	p.fullMedia = paths
	p.fullStaged = staged
	p.stagedLayout = stagedLayout
	p.fullPromptBytes = promptBytes
	p.fullStagedBytes = stagedBytes
	return p.full, p.systemPrompt, nil
}

// Release frees the request's media references and staged prompt files once the turn is over.
func (p *Plan) Release() {
	p.clearFullArtifacts()
	if len(p.mediaRefs) > 0 {
		media.ReleaseRefs(p.mediaRefs)
		p.mediaRefs = nil
	}
	for _, path := range p.stagedPaths {
		RemoveStagedPrompt(p.cfg, path)
	}
	p.stagedPaths = nil
}

func PlanRequest(req pluginabi.ExecutorRequest, opts agytypes.Options, cfg config.Config) (*Plan, error) {
	chatReq, err := openai.DecodeExecutorRequestWithOptions(req, cfg.StripClientMetadata)
	if err != nil {
		return nil, err
	}
	if opts.WebSearch {
		chatReq.WebSearch = true
	}
	opts.WebSearch = chatReq.WebSearch
	tc, err := openai.ParseToolChoice(chatReq.ToolChoice, chatReq.Tools)
	if err != nil {
		return nil, err
	}
	binding, err := prepareBinding(cfg, req.Payload, &chatReq)
	if err != nil {
		return nil, err
	}
	plan := &Plan{binding: binding,
		scope:      fatConvScope(cfg, opts) + binding.scope(),
		tools:      openai.EffectiveTools(req.Payload),
		messages:   chatReq.Messages,
		chatReq:    chatReq,
		opts:       opts,
		cfg:        cfg,
		debug:      cfg.ConvDebugFile,
		callbackID: req.HostCallbackID,
	}
	last := openai.LastAssistantIndex(chatReq.Messages)
	preferSplit := func() bool {
		if cfg.DisableSystemPromptAppend {
			return false
		}
		if c := livePooled(cfg); c != nil {
			return c.supportsSystemPromptAppend
		}
		if supported, ok := binarySupportsSystemPromptAppend(cfg); ok {
			return supported
		}
		return true
	}
	if last < 0 || last == len(chatReq.Messages)-1 {
		plan.cacheMetric = "fresh"
		if tc.Mode == "none" {
			plan.tools = nil
		}
		convDebug(plan.debug, map[string]any{"event": "lookup", "profile": config.ModeACPFat, "skip": "no assistant turn", "n": len(chatReq.Messages), "src": req.SourceFormat})
		if _, _, err := plan.ensureFullFor(preferSplit()); err != nil {
			return nil, err
		}
		return plan, nil
	}
	// A turn that ended with an empty reply is kept in-memory under the whole submitted
	// transcript, so only an exact retry of that turn resumes it.
	rkey := RetryKey(plan.scope, plan.tools, chatReq.Messages, true)
	if conv := TakeConv(rkey); conv != nil {
		note := emptyRetryNote
		plan.cacheMetric = "retry_reuse"
		if conv.note != "" {
			note = conv.note
			plan.cacheMetric = "failure_reuse"
		}
		convDebug(plan.debug, map[string]any{"event": "lookup-retry", "profile": config.ModeACPFat, "key": rkey[:12], "hit": true, "n": len(chatReq.Messages), "src": req.SourceFormat})
		if err := plan.planFollowUp(conv, "", last, tc, note); err != nil {
			RestoreConv(rkey, conv)
			return nil, err
		}
		return plan, nil
	}
	key := ConvKey(plan.scope, plan.tools, chatReq.Messages[:last+1])
	conv := TakeConv(key)
	// Always take the saved entry: once this request continues the session, the old key no longer
	// describes it.
	resumeID := TakeSavedSession(key)
	if conv != nil {
		resumeID = ""
	}
	hitSize := 0
	if conv != nil {
		hitSize = len(conv.sessionID)
	}
	if conv != nil || resumeID != "" {
		if conv != nil && conv.note != "" {
			plan.cacheMetric = "failure_reuse"
		} else {
			plan.cacheMetric = "lookup_reuse"
		}
	} else {
		plan.cacheMetric = "full_replay"
	}
	if plan.debug != "" {
		convDebug(plan.debug, map[string]any{
			"event": "lookup", "profile": config.ModeACPFat, "key": key[:12], "hit": conv != nil, "resume": resumeID != "",
			"n": len(chatReq.Messages), "tools": len(chatReq.Tools), "scope": plan.scope, "src": req.SourceFormat,
			"msgs": describeMessages(chatReq.Messages[:last+1], true), "cacheSize": hitSize,
		})
	}
	if conv != nil || resumeID != "" {
		plan.lookupKey = key
		note := ""
		if conv != nil {
			note = conv.note
		}
		if err := plan.planFollowUp(conv, resumeID, last, tc, note); err != nil {
			if conv != nil {
				RestoreConv(key, conv)
			} else {
				SaveSession(key, resumeID)
			}
			return nil, err
		}
		return plan, nil
	}
	if last > 0 && !strings.EqualFold(strings.TrimSpace(chatReq.Messages[last-1].Role), "assistant") && openai.LastAssistantIndex(chatReq.Messages[:last]) >= 0 && !openai.HasToolCalls(chatReq.Messages[last].ToolCalls) {
		nkey := RetryKey(plan.scope, plan.tools, chatReq.Messages[:last], true)
		if conv := TakeConv(nkey); conv != nil {
			plan.cacheMetric = "failure_notice_reuse"
			convDebug(plan.debug, map[string]any{"event": "lookup-notice", "profile": config.ModeACPFat, "key": nkey[:12], "hit": true, "n": len(chatReq.Messages), "src": req.SourceFormat})
			if err := plan.planFollowUp(conv, "", last-1, tc, failedNoticeNote); err != nil {
				RestoreConv(nkey, conv)
				return nil, err
			}
			return plan, nil
		}
	}
	plan.fingerprint = fingerprintTranscript(plan.scope, cfg.AccountHome, cfg.Workdir, opts, plan.tools, chatReq.Messages[:last+1], true)
	plan.replay = classifyReplayMiss(plan.fingerprint)
	if tc.Mode == "none" {
		plan.tools = nil
	}
	if _, _, err := plan.ensureFullFor(preferSplit()); err != nil {
		return nil, err
	}
	return plan, nil
}

func (p *Plan) planFollowUp(conv *Conv, resumeID string, last int, tc openai.ToolChoiceDirective, note string) error {
	var attachments []media.PromptBlock
	following := p.messages[last+1:]
	if p.cfg.ACPReferenceRepeatedResults && len(p.tools) > 0 && note == "" && p.cfg.MaxPromptAction == config.PromptActionStage {
		following, p.followupSaved = referenceBatchDuplicates(following)
	}
	hasTools := len(p.tools) > 0
	allowToolsFollow := hasTools && tc.Mode != "none"
	tc.Native = p.binding != nil
	text, err := openai.BuildFollowUpPromptWithSearch(following, hasTools, p.chatReq.WebSearch, p.cfg.Workdir, &attachments, tc)
	if err == nil && note != "" {
		text = note + text
	}
	promptBytes := len(text)
	stagedBytes := 0
	if err == nil && p.cfg.MaxPromptBytes > 0 && len(text) > p.cfg.MaxPromptBytes {
		if len(media.PathsFromBlocks(attachments)) > 0 {
			text = openai.WithStagedReadPolicy(text)
		}
		staged := openai.SanitizeStagedPrompt(text)
		var path string
		if path, err = stagePrompt(p.callbackID, p.cfg, p.opts, staged, len(following), len(p.tools)); err == nil {
			p.stagedPaths = append(p.stagedPaths, path)
			p.stagedLayout = newACPStagedLayout(staged)
			stagedBytes = len(staged)
			text = FollowUpHandoffPromptForProtocol(path, staged, allowToolsFollow, p.binding != nil, p.chatReq.WebSearch, media.PathsFromBlocks(attachments)...)
		} else {
			media.ReleaseRefs(media.PathsFromBlocks(attachments))
		}
	}
	if err != nil {
		return err
	}
	p.reuse = conv
	p.resumeID = resumeID
	p.followPromptBytes = promptBytes
	p.followStagedBytes = stagedBytes
	p.follow = append([]media.PromptBlock{{"type": "text", "text": text}}, attachments...)
	p.mediaRefs = append(p.mediaRefs, media.PathsFromBlocks(attachments)...)
	return nil
}

func (p *Plan) plannedSessionPath() string {
	switch {
	case p.reuse != nil:
		return "reuse"
	case p.resumeID != "":
		return "resume"
	default:
		return "replay"
	}
}

func (p *Plan) activeStats() (promptBytes, stagedBytes int, sessionPath string) {
	sessionPath = p.executed
	if sessionPath == "" {
		sessionPath = p.plannedSessionPath()
	}
	if sessionPath == "reuse" || sessionPath == "resume" {
		return p.followPromptBytes, p.followStagedBytes, sessionPath
	}
	return p.fullPromptBytes, p.fullStagedBytes, sessionPath
}

// retainConv keeps a finished turn's session for the request that will carry this reply as history.
func (p *Plan) retainConv(conv *Conv, reply, emittedContent string, toolCalls []openai.ToolCall, isToolCall bool) {
	if conv == nil {
		return
	}
	if len(p.tools) == 0 {
		conv.idleTTL = p.cfg.ACPOneShotSessionTTL
	} else {
		conv.idleTTL = p.cfg.ACPSessionIdleTTL
	}
	if !isToolCall && strings.TrimSpace(reply) == "" {
		fullPromptStaged := (p.executed == "replay" || (p.executed == "" && p.reuse == nil && p.resumeID == "")) && p.fullStaged != ""
		if canKeepEmptyRetry(p.messages, fullPromptStaged) {
			key := RetryKey(p.scope, p.tools, p.messages, true)
			convDebug(p.debug, map[string]any{"event": "keep-after-empty", "profile": config.ModeACPFat, "key": key[:12], "n": len(p.messages)})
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
	key := ConvKey(p.scope, p.tools, history)
	fp := fingerprintTranscript(p.scope, p.cfg.AccountHome, p.cfg.Workdir, p.opts, p.tools, history, true)
	setConvFingerprint(conv, fp)
	forgetClosedConv(fp)
	if p.debug != "" {
		convDebug(p.debug, map[string]any{
			"event": "store", "profile": config.ModeACPFat, "key": key[:12],
			"n": len(history), "tools": len(p.tools), "scope": p.scope, "msgs": describeMessages(history, true),
		})
	}
	PutConv(key, conv)
	SaveSession(key, conv.sessionID)
	if home := config.SessionHome(p.cfg.AccountHome); home != "" {
		SaveAffinity(TranscriptKey(p.tools, history), home)
	}
}

func (p *Plan) parkFailed(conv *Conv, emitted string) {
	if conv == nil {
		return
	}
	fullPromptStaged := (p.executed == "replay" || (p.executed == "" && p.reuse == nil && p.resumeID == "")) && p.fullStaged != ""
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
		key = RetryKey(p.scope, p.tools, p.messages, true)
	} else {
		conv.note = failedContinueNote
		assistant := openai.Message{Role: "assistant"}
		assistant.Content, _ = json.Marshal(emitted)
		history := append(append([]openai.Message(nil), p.messages...), assistant)
		key = ConvKey(p.scope, p.tools, history)
	}
	convDebug(p.debug, map[string]any{"event": "park-failed", "profile": config.ModeACPFat, "key": key[:12], "emitted": len(emitted), "n": len(p.messages)})
	PutConv(key, conv)
}
