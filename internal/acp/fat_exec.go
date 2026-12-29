package acp

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agy"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/media"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/openai"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

// Run executes one acp-fat prompt on the resident agy for cfg's account. onDelta and onThought,
// when set, receive assistant text and thinking deltas as they stream; returning an error from
// either cancels the ACP turn.
func Run(parentCtx context.Context, cfg config.Config, opts agytypes.Options, plan *Plan, onDelta, onThought func(string) error, onPromptStart func(), canRetry func() bool) (agytypes.Result, *Conv, error) {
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
	plan.executed = plan.plannedSessionPath()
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
	result, conv, err, retryable := runFatOnce(ctx, cfg, opts, plan, wrappedDelta, wrappedThought, onPromptStart, nil, plan.reuse, plan.resumeID, true, holdForRepair)
	if err == errACPCancelConfirmed {
		return result, nil, cancelConfirmedError(ctx)
	}
	// A reused session that is gone (agy restarted, session evicted) or a saved one that cannot be
	// resumed is replayed in full, as is a fresh session whose resident died; all only before any
	// chunk reached the client.
	continued := plan.reuse != nil || plan.resumeID != ""
	var violation *agy.StructuredTOSError
	canReplay := err != nil && !errors.As(err, &violation) && canRetryTurn() && ctx.Err() == nil
	if plan.recovery != nil && canReplay && !boundedReplayMessages(plan.fullMode != 0, plan.messages) {
		canReplay = false
	}
	if canReplay && (retryable || errors.Is(err, ErrResumeFailed) || (continued && sessionGone(err)) || (!opts.WebSearch && plan.recovery.retryIdle(ctx, result, err))) {
		plan.replay = replayDiagnostic{Reason: errorReplayReason(err)}
		ctx = plan.recovery.begin(ctx)
		plan.executed = "replay"
		plan.cacheMetric = "retry_full_replay"
		follow = nil
		previousUsage := result.Usage
		result, conv, err, _ = runFatOnce(ctx, cfg, opts, plan, wrappedDelta, wrappedThought, onPromptStart, nil, nil, "", false, holdForRepair)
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
		_, staged, _ := plan.activeStats()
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
			next, session, err, _ := runFatOnce(ctx, cfg, restoreOpts, plan, nil, nil, onPromptStart, blocks, conv, "", false, nil)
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
	result.PromptBytes, result.StagedBytes, result.SessionPath = plan.activeStats()
	return result, conv, nil
}

func runFatOnce(ctx context.Context, cfg config.Config, opts agytypes.Options, plan *Plan, onDelta, onThought func(string) error, onPromptStart func(), blocksOverride []media.PromptBlock, reuse *Conv, resumeID string, retainOnCancel bool, holdForRepair func(*acpClient)) (agytypes.Result, *Conv, error, bool) {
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
		var info acpSessionInfo
		if resumeID != "" {
			blocks = plan.follow
			if info, err = c.resumeSession(ctx, ResolveSessionWorkdir(cfg.Workdir), resumeID, plan.binding); err != nil {
				return agytypes.Result{}, nil, fmt.Errorf("%w: %v", ErrResumeFailed, c.wrapErr(err)), !c.alive()
			}
		} else {
			var systemPrompt string
			if blocks, systemPrompt, err = plan.ensureFullFor(!cfg.DisableSystemPromptAppend && c.supportsSystemPromptAppend); err != nil {
				return agytypes.Result{}, nil, err, false
			}
			if info, err = c.newSession(ctx, ResolveSessionWorkdir(cfg.Workdir), systemPrompt, plan.binding); err != nil {
				return agytypes.Result{}, nil, c.wrapErr(err), !c.alive()
			}
		}
		sessionID = info.SessionID
		models := info.modelSet()
		if resumeID != "" && len(models.Bases)+len(models.Variants) == 0 {
			c.mu.Lock()
			models = c.models
			c.mu.Unlock()
		}
		// Without a model list the effort variant cannot be resolved; a resumed session already runs the
		// model its fingerprint scope names, so it keeps it.
		canChoose := resumeID == "" || len(models.Bases)+len(models.Variants) > 0
		if err, retryable := setSessionModel(ctx, c, sessionID, opts, models, canChoose); err != nil {
			return agytypes.Result{}, nil, err, retryable
		}
	}

	if plan.lookupKey != "" && (reuse != nil || resumeID != "") {
		SaveActiveSession(plan.lookupKey, sessionID)
	}
	if recErr := plan.recovery.check(); recErr != nil {
		ClearActiveSession(sessionID)
		c.closeSession(sessionID)
		return agytypes.Result{}, nil, recErr, false
	}
	sink := c.registerWithCallback(sessionID, plan.callbackID)
	if plan.recovery != nil && !opts.WebSearch && plan.stagedLayout != nil {
		stagedPath := plan.fullStaged
		if len(plan.stagedPaths) > 0 {
			stagedPath = plan.stagedPaths[len(plan.stagedPaths)-1]
		}
		if stagedPath != "" {
			sink.stagedReads = &acpStagedReads{path: stagedPath, pending: make(map[string]acpReadEvent), layout: plan.stagedLayout}
		}
	}
	turnCfg := cfg
	turnCfg.ACPFirstResponseTimeout = plan.firstDeadline(cfg, blocks)
	if onPromptStart != nil && turnCfg.ACPFirstResponseTimeout <= 0 {
		onPromptStart()
	}
	result, err, retryable := runTurn(ctx, c, sessionID, sink, blocks, onDelta, onThought, true, turnCfg, opts.OnStreamGrace, plan.binding)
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
		if retainOnCancel && plan.fullStaged == "" && len(plan.stagedPaths) == 0 {
			c.unregister(sessionID)
			plan.retainConv(&Conv{client: c, sessionID: sessionID}, "", "", nil, false)
			return result, nil, err, false
		}
		err = ErrClientGone
	}
	if err != nil {
		ClearActiveSession(sessionID)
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

func executeFatNonStream(req pluginabi.ExecutorRequest, cfg config.Config, opts agytypes.Options) (agytypes.Result, error) {
	return executeFatNonStreamContext(context.Background(), req, cfg, opts)
}

func executeFatNonStreamContext(parentCtx context.Context, req pluginabi.ExecutorRequest, cfg config.Config, opts agytypes.Options) (agytypes.Result, error) {
	plan, err := PlanRequest(req, opts, cfg)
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
	result, conv, err := Run(parentCtx, cfg, opts, plan, nil, nil, nil, nil)
	if err != nil {
		if parked != nil {
			c := parked
			parked = nil
			plan.parkFailed(c, "")
		}
		ClearAffinityOnFatalError(cfg, err)
		return agytypes.Result{}, err
	}
	if acpErr := ClassifyWarningReplyForTurn(cfg, conv, result.Response); acpErr != nil {
		acpErr = agy.ApplyAccountError(cfg.AccountHome, acpErr)
		ClearAffinityOnFatalError(cfg, acpErr)
		if conv != nil {
			pluginabi.SafeGo("closeConv", func() { conv.client.closeSession(conv.sessionID) })
		}
		return agytypes.Result{}, acpErr
	}
	toolCalls, isToolCall, toolErr := openai.ResultCalls(result, openai.EffectiveTools(req.Payload))
	if toolErr != nil {
		plan.parkFailed(conv, "")
		return agytypes.Result{}, toolErr
	}
	plan.retainConv(conv, result.Response, "", toolCalls, isToolCall)
	return result, nil
}

// FatStream holds a pre-planned acp-fat streaming turn so response headers
// can report prompt/staging sizes and session path before the stream begins.
type FatStream struct {
	req  pluginabi.ExecutorRequest
	cfg  config.Config
	opts agytypes.Options
	plan *Plan
}

// PrepareFatStream builds the acp-fat execution plan before starting the stream.
func PrepareFatStream(req pluginabi.ExecutorRequest, cfg config.Config, opts agytypes.Options) (*FatStream, error) {
	plan, err := PlanRequest(req, opts, cfg)
	if err != nil {
		return nil, err
	}
	return &FatStream{req: req, cfg: cfg, opts: opts, plan: plan}, nil
}

// Headers returns observability headers for the planned acp-fat stream.
func (s *FatStream) Headers() http.Header {
	if s == nil || s.plan == nil {
		return nil
	}
	promptBytes, stagedBytes, sessionPath := s.plan.activeStats()
	h := http.Header{}
	if promptBytes > 0 {
		h.Set(agytypes.PromptBytesHeader, fmt.Sprintf("%d", promptBytes))
	}
	if stagedBytes > 0 {
		h.Set(agytypes.PromptStagedHeader, fmt.Sprintf("%d", stagedBytes))
	}
	if sessionPath != "" {
		h.Set(agytypes.ACPSessionHeader, sessionPath)
	}
	return h
}

// Release releases any staged prompt files and media references held by the stream plan.
func (s *FatStream) Release() {
	if s != nil && s.plan != nil {
		s.plan.Release()
	}
}

// Execute runs the pre-planned acp-fat stream to completion.
func (s *FatStream) Execute(parentCtx context.Context) {
	defer s.Release()
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	runACPStream(
		parentCtx, s.req, s.cfg, s.opts, true,
		func() int {
			_, stagedBytes, _ := s.plan.activeStats()
			return stagedBytes
		},
		func(ctx context.Context, onDelta, onThought func(string) error, onPromptStart func(), hooks acpStreamHooks) (agytypes.Result, *Conv, error) {
			s.plan.prepareRepair = hooks.prepareRepair
			s.plan.parkConv = hooks.parkConv
			s.plan.recovery = hooks.recovery
			s.plan.setMixedCalls = hooks.setMixedCalls
			s.plan.isStream = true
			streamOpts := s.opts
			streamOpts.OnStreamGrace = hooks.onGrace
			return Run(ctx, s.cfg, streamOpts, s.plan, onDelta, onThought, onPromptStart, hooks.canRetry)
		},
		s.plan.retainConv,
		s.plan.parkFailed,
		s.Release,
	)
}

func executeFatStreamContext(parentCtx context.Context, req pluginabi.ExecutorRequest, cfg config.Config, opts agytypes.Options) {
	prepared, err := PrepareFatStream(req, cfg, opts)
	if err != nil {
		openai.StreamClose(req.StreamID, err)
		return
	}
	prepared.Execute(parentCtx)
}
