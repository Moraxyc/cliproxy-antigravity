package acp

import (
	"context"
	"errors"
	"fmt"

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
	result, conv, err, retryable := runFatOnce(ctx, cfg, opts, plan, wrappedDelta, wrappedThought, onPromptStart, plan.reuse, plan.resumeID)
	// A reused session that is gone (agy restarted, session evicted) or a saved one that cannot be
	// resumed is replayed in full, as is a fresh session whose resident died; all only before any
	// chunk reached the client.
	continued := plan.reuse != nil || plan.resumeID != ""
	if err != nil && canRetryTurn() && ctx.Err() == nil &&
		(retryable || errors.Is(err, ErrResumeFailed) || (continued && sessionGone(err))) {
		result, conv, err, _ = runFatOnce(ctx, cfg, opts, plan, wrappedDelta, wrappedThought, onPromptStart, nil, "")
	}
	return result, conv, err
}

func runFatOnce(ctx context.Context, cfg config.Config, opts agytypes.Options, plan *Plan, onDelta, onThought func(string) error, onPromptStart func(), reuse *Conv, resumeID string) (agytypes.Result, *Conv, error, bool) {
	var c *acpClient
	var sessionID string
	var blocks []media.PromptBlock
	if reuse != nil {
		blocks = plan.follow
		c, sessionID = reuse.client, reuse.sessionID
		c.busy.Add(1)
		defer c.busy.Add(-1)
		if !c.alive() {
			return agytypes.Result{}, nil, errors.New("resident agy of the reused session exited"), true
		}
	} else {
		var err error
		if c, err = Acquire(cfg); err != nil {
			return agytypes.Result{}, nil, err, false
		}
		c.busy.Add(1)
		defer c.busy.Add(-1)
		var info acpSessionInfo
		if resumeID != "" {
			blocks = plan.follow
			if info, err = c.resumeSession(ctx, ResolveSessionWorkdir(cfg.Workdir), resumeID); err != nil {
				return agytypes.Result{}, nil, fmt.Errorf("%w: %v", ErrResumeFailed, c.wrapErr(err)), !c.alive()
			}
		} else {
			var systemPrompt string
			if blocks, systemPrompt, err = plan.ensureFullFor(!cfg.DisableSystemPromptAppend && c.supportsSystemPromptAppend); err != nil {
				return agytypes.Result{}, nil, err, false
			}
			if info, err = c.newSession(ctx, ResolveSessionWorkdir(cfg.Workdir), systemPrompt); err != nil {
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

	sink := c.register(sessionID)
	if onPromptStart != nil {
		onPromptStart()
	}
	result, err, retryable := runTurn(ctx, c, sessionID, sink, blocks, onDelta, onThought, true)
	if err != nil {
		c.closeSession(sessionID)
		return result, nil, err, retryable
	}
	c.unregister(sessionID)
	return result, &Conv{client: c, sessionID: sessionID}, nil, false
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

	result, conv, err := Run(parentCtx, cfg, opts, plan, nil, nil, nil, nil)
	if err != nil {
		return agytypes.Result{}, err
	}
	if acpErr := ClassifyWarningReply(result.Response); acpErr != nil {
		if conv != nil {
			pluginabi.SafeGo("closeConv", func() { conv.client.closeSession(conv.sessionID) })
		}
		return agytypes.Result{}, acpErr
	}
	declared := openai.DeclaredToolNames(req.Payload)
	toolCalls, isToolCall := openai.ExtractToolCallsForFormat(result.Response, len(declared) > 0, declared, openai.DeclaredToolSchemas(req.Payload), config.EffectiveToolCallFormat(cfg))
	toolCalls = openai.NormalizeToolCalls(toolCalls, declared)
	plan.retainConv(conv, result.Response, "", toolCalls, isToolCall)
	return result, nil
}

func executeFatStreamContext(parentCtx context.Context, req pluginabi.ExecutorRequest, cfg config.Config, opts agytypes.Options) {
	plan, err := PlanRequest(req, opts, cfg)
	if err != nil {
		openai.StreamClose(req.StreamID, err)
		return
	}
	defer plan.Release()

	runACPStream(
		parentCtx, req, cfg, opts, config.EffectiveToolCallFormat(cfg), true,
		func(ctx context.Context, onDelta, onThought func(string) error, onPromptStart func(), canRetry func() bool) (agytypes.Result, *Conv, error) {
			return Run(ctx, cfg, opts, plan, onDelta, onThought, onPromptStart, canRetry)
		},
		plan.retainConv,
	)
}
