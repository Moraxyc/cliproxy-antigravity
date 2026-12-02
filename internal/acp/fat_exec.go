package acp

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agy"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/media"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/openai"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

// Run executes one acp-fat prompt on the resident agy for cfg's account. onDelta and onThought,
// when set, receive assistant text and thinking deltas as they stream; returning an error from
// either cancels the ACP turn.
func Run(parentCtx context.Context, cfg config.Config, opts agy.Options, plan *Plan, onDelta, onThought func(string) error, onPromptStart func(), canRetry func() bool) (agy.Result, *Conv, error) {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	ctx, cancel := context.WithTimeout(parentCtx, agy.CommandTimeout(cfg))
	defer cancel()

	emitted := false
	wrappedDelta := func(text string) error {
		emitted = true
		if onDelta == nil {
			return nil
		}
		return onDelta(text)
	}
	var wrappedThought func(string) error
	if onThought != nil {
		wrappedThought = func(text string) error {
			emitted = true
			return onThought(text)
		}
	}
	result, conv, err, retryable := runFatOnce(ctx, cfg, opts, plan, wrappedDelta, wrappedThought, onPromptStart, plan.reuse, plan.resumeID)
	// A reused session that is gone (agy restarted, session evicted) or a saved one that cannot be
	// resumed is replayed in full, as is a fresh session whose resident died; all only before any
	// chunk reached the client.
	continued := plan.reuse != nil || plan.resumeID != ""
	if err != nil && !emitted && (canRetry == nil || canRetry()) && ctx.Err() == nil &&
		(retryable || errors.Is(err, ErrResumeFailed) || (continued && sessionGone(err))) {
		result, conv, err, _ = runFatOnce(ctx, cfg, opts, plan, wrappedDelta, wrappedThought, onPromptStart, nil, "")
	}
	return result, conv, err
}

func runFatOnce(ctx context.Context, cfg config.Config, opts agy.Options, plan *Plan, onDelta, onThought func(string) error, onPromptStart func(), reuse *Conv, resumeID string) (agy.Result, *Conv, error, bool) {
	var c *acpClient
	var sessionID string
	var blocks []media.PromptBlock
	if reuse != nil {
		blocks = plan.follow
		c, sessionID = reuse.client, reuse.sessionID
		c.busy.Add(1)
		defer c.busy.Add(-1)
		if !c.alive() {
			return agy.Result{}, nil, errors.New("resident agy of the reused session exited"), true
		}
	} else {
		var err error
		if c, err = Acquire(cfg); err != nil {
			return agy.Result{}, nil, err, false
		}
		c.busy.Add(1)
		defer c.busy.Add(-1)
		var info acpSessionInfo
		if resumeID != "" {
			blocks = plan.follow
			if info, err = c.resumeSession(ctx, ResolveSessionWorkdir(cfg.Workdir), resumeID); err != nil {
				return agy.Result{}, nil, fmt.Errorf("%w: %v", ErrResumeFailed, c.wrapErr(err)), !c.alive()
			}
		} else {
			var systemPrompt string
			if blocks, systemPrompt, err = plan.ensureFullFor(!cfg.DisableSystemPromptAppend && c.supportsSystemPromptAppend); err != nil {
				return agy.Result{}, nil, err, false
			}
			if info, err = c.newSession(ctx, ResolveSessionWorkdir(cfg.Workdir), systemPrompt); err != nil {
				return agy.Result{}, nil, c.wrapErr(err), !c.alive()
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
			return agy.Result{}, nil, err, retryable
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

func executeFatNonStream(req pluginabi.ExecutorRequest, cfg config.Config, opts agy.Options) (agy.Result, error) {
	return executeFatNonStreamContext(context.Background(), req, cfg, opts)
}

func executeFatNonStreamContext(parentCtx context.Context, req pluginabi.ExecutorRequest, cfg config.Config, opts agy.Options) (agy.Result, error) {
	plan, err := PlanRequest(req, opts, cfg)
	if err != nil {
		return agy.Result{}, err
	}
	defer plan.Release()

	result, conv, err := Run(parentCtx, cfg, opts, plan, nil, nil, nil, nil)
	if err != nil {
		return agy.Result{}, err
	}
	if acpErr := ClassifyWarningReply(result.Response); acpErr != nil {
		if conv != nil {
			pluginabi.SafeGo("closeConv", func() { conv.client.closeSession(conv.sessionID) })
		}
		return agy.Result{}, acpErr
	}
	declared := openai.DeclaredToolNames(req.Payload)
	toolCalls, isToolCall := openai.ExtractToolCallsForFormat(result.Response, len(declared) > 0, declared, openai.DeclaredToolSchemas(req.Payload), config.EffectiveToolCallFormat(cfg))
	toolCalls = openai.NormalizeToolCalls(toolCalls, declared)
	plan.retainConv(conv, result.Response, "", toolCalls, isToolCall)
	return result, nil
}

func executeFatStream(req pluginabi.ExecutorRequest, cfg config.Config, opts agy.Options) {
	streamID := req.StreamID
	plan, err := PlanRequest(req, opts, cfg)
	if err != nil {
		openai.StreamClose(streamID, err)
		return
	}
	defer plan.Release()

	toolFormat := config.EffectiveToolCallFormat(cfg)
	out := openai.NewChatStream(req, "")
	defer out.StopKeepalive()
	keepaliveInterval := config.StreamKeepaliveInterval(cfg)
	guard := &StreamGuard{}
	filter := openai.NewToolStreamFilterForFormat(opts.HasTools, toolFormat)
	onDelta := func(delta string) error {
		if ready := guard.Feed(delta); ready != "" {
			if pending := filter.Feed(ready); pending != "" {
				return out.Emit(map[string]any{"content": pending}, nil, nil)
			}
		}
		return nil
	}
	onThought := func(thought string) error {
		return out.Emit(map[string]any{"reasoning_content": thought}, nil, nil)
	}

	watchCtx, stopWatch := pluginabi.WatchHostContext(context.Background(), req.HostCallbackID)
	defer stopWatch()
	acpCtx, acpCancel := context.WithCancel(watchCtx)
	defer acpCancel()
	result, conv, err := Run(
		acpCtx,
		cfg,
		opts,
		plan,
		onDelta,
		onThought,
		func() { out.StartKeepalive(keepaliveInterval, func(error) { acpCancel() }) },
		func() bool { return !out.HasSent() },
	)
	out.StopKeepalive()
	if kErr := out.KeepaliveFailure(); kErr != nil {
		if conv != nil {
			pluginabi.SafeGo("closeConv", func() { conv.client.closeSession(conv.sessionID) })
		}
		out.CloseError(kErr)
		return
	}
	if err == ErrClientGone {
		return
	}
	if err != nil {
		out.CloseError(agy.HandleExecutionError(cfg, opts.NativeModel, err))
		return
	}

	fullResponse := result.Response
	if fullResponse == "" {
		if filter.Len() > 0 {
			fullResponse = filter.Text()
		} else {
			fullResponse = guard.buf.String()
		}
	}
	if acpErr := ClassifyWarningReply(fullResponse); acpErr != nil {
		if conv != nil {
			pluginabi.SafeGo("closeConv", func() { conv.client.closeSession(conv.sessionID) })
		}
		out.CloseError(agy.HandleExecutionError(cfg, opts.NativeModel, acpErr))
		return
	}
	declared := openai.DeclaredToolNames(req.Payload)
	toolCalls, isToolCall := openai.ExtractToolCallsForFormat(fullResponse, opts.HasTools, declared, openai.DeclaredToolSchemas(req.Payload), toolFormat)
	toolCalls = openai.NormalizeToolCalls(toolCalls, declared)
	isToolCall = isToolCall && opts.HasTools
	if !isToolCall && strings.TrimSpace(fullResponse) == "" {
		if conv != nil {
			pluginabi.SafeGo("closeConv", func() { conv.client.closeSession(conv.sessionID) })
		}
		out.CloseError(openai.EmptyResponseError())
		return
	}
	if rem := guard.Flush(); rem != "" {
		if pending := filter.Feed(rem); pending != "" && !isToolCall {
			if err := out.Emit(map[string]any{"content": pending}, nil, nil); err != nil {
				out.CloseError(err)
				return
			}
		}
	}
	var retainedContent string
	if isToolCall {
		retainedContent = filter.EmittedText()
	}
	plan.retainConv(conv, fullResponse, retainedContent, toolCalls, isToolCall)
	if isToolCall {
		if err := out.Emit(map[string]any{"tool_calls": toolCalls}, nil, nil); err != nil {
			out.CloseError(err)
			return
		}
		finish := "tool_calls"
		if err := out.Emit(map[string]any{}, &finish, nil); err != nil {
			out.CloseError(err)
			return
		}
		if openai.StreamWantsUsage(req) {
			if err := out.Emit(map[string]any{}, nil, openai.OpenAIUsage(result.Usage)); err != nil {
				out.CloseError(err)
				return
			}
		}
		out.Finish()
		return
	}

	if tail := filter.Tail(); tail != "" {
		if err := out.Emit(map[string]any{"content": tail}, nil, nil); err != nil {
			out.CloseError(err)
			return
		}
	}
	finish := "stop"
	if err := out.Emit(map[string]any{}, &finish, nil); err != nil {
		out.CloseError(err)
		return
	}
	if openai.StreamWantsUsage(req) {
		if err := out.Emit(map[string]any{}, nil, openai.OpenAIUsage(result.Usage)); err != nil {
			out.CloseError(err)
			return
		}
	}
	out.Finish()
}
