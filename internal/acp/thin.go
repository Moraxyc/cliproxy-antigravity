package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agy"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/media"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/openai"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

// Upstream-aligned ACP ("acp-thin" / "acp") orchestration:
// - in-memory session reuse only (no disk session index or soft affinity)
// - inline prompt only (no systemPrompt.append, no sensitive_* sanitization, no cpa-stage)
// - JSON tool-call protocol locked (no tag protocol)
// - no agent_thought_chunk forwarding
// - retains inline ⚠ warning guard so quota/auth errors are classified properly.

type thinPlan struct {
	full       []media.PromptBlock
	hasFull    bool
	follow     []media.PromptBlock
	reuse      *Conv
	scope      string
	tools      []json.RawMessage
	messages   []openai.Message
	chatReq    openai.CompletionRequest
	opts       agy.Options
	cfg        config.Config
	debug      string
	callbackID string
	mediaRefs  []string
}

func buildThinBlocks(chatReq openai.CompletionRequest, opts agy.Options, cfg config.Config) ([]media.PromptBlock, []string, error) {
	return buildThinBlocksWithCallback("", chatReq, opts, cfg)
}

func buildThinBlocksWithCallback(callbackID string, chatReq openai.CompletionRequest, opts agy.Options, cfg config.Config) ([]media.PromptBlock, []string, error) {
	var attachments []media.PromptBlock
	prompt, err := openai.BuildChatPromptWithAttachments(chatReq, opts.ConversationID, cfg.Workdir, false, &attachments, config.ToolCallFormatJSON)
	if err != nil {
		return nil, nil, err
	}
	if cfg.MaxPromptBytes > 0 && len(prompt) > cfg.MaxPromptBytes {
		if cfg.MaxPromptAction == config.PromptActionError {
			media.ReleaseRefs(media.PathsFromBlocks(attachments))
			pluginabi.HostLog(callbackID, "warn", fmt.Sprintf("rejecting oversized acp-thin prompt (%d bytes > max_prompt_bytes=%d, messages=%d, tools=%d, model=%s)", len(prompt), cfg.MaxPromptBytes, len(chatReq.Messages), len(chatReq.Tools), opts.NativeModel), map[string]any{"mode": config.ModeACPThin, "prompt_bytes": len(prompt), "max_prompt_bytes": cfg.MaxPromptBytes, "model": opts.NativeModel})
			return nil, nil, openai.PromptTooLargeError(len(prompt), cfg.MaxPromptBytes, len(chatReq.Messages), len(chatReq.Tools))
		}
		pluginabi.HostLog(callbackID, "warn", fmt.Sprintf("warning: acp-thin prompt is %d bytes (> max_prompt_bytes=%d) and does not stage to disk; use mode: acp-fat or max_prompt_action: error", len(prompt), cfg.MaxPromptBytes), map[string]any{"mode": config.ModeACPThin, "prompt_bytes": len(prompt), "max_prompt_bytes": cfg.MaxPromptBytes})
	}
	blocks := []media.PromptBlock{{"type": "text", "text": prompt}}
	return append(blocks, attachments...), media.PathsFromBlocks(attachments), nil
}

func (p *thinPlan) ensureFull() ([]media.PromptBlock, error) {
	if p.hasFull {
		return p.full, nil
	}
	full, paths, err := buildThinBlocksWithCallback(p.callbackID, p.chatReq, p.opts, p.cfg)
	if err != nil {
		return nil, err
	}
	p.full = full
	p.hasFull = true
	p.mediaRefs = append(p.mediaRefs, paths...)
	return p.full, nil
}

func (p *thinPlan) Release() {
	if len(p.mediaRefs) > 0 {
		media.ReleaseRefs(p.mediaRefs)
		p.mediaRefs = nil
	}
}

func planThinRequest(req pluginabi.ExecutorRequest, opts agy.Options, cfg config.Config) (*thinPlan, error) {
	chatReq, err := openai.DecodeRequest(req.Payload)
	if err != nil {
		return nil, err
	}
	plan := &thinPlan{
		scope:      thinConvScope(cfg, opts),
		tools:      chatReq.Tools,
		messages:   chatReq.Messages,
		chatReq:    chatReq,
		opts:       opts,
		cfg:        cfg,
		debug:      cfg.ConvDebugFile,
		callbackID: req.HostCallbackID,
	}
	last := openai.LastAssistantIndex(chatReq.Messages)
	if last < 0 || last == len(chatReq.Messages)-1 {
		convDebug(plan.debug, map[string]any{"event": "lookup", "profile": config.ModeACPThin, "skip": "no assistant turn", "n": len(chatReq.Messages), "src": req.SourceFormat})
		if _, err := plan.ensureFull(); err != nil {
			return nil, err
		}
		return plan, nil
	}
	key := ThinConvKey(plan.scope, plan.tools, chatReq.Messages[:last+1])
	conv := TakeConv(key)
	convDebug(plan.debug, map[string]any{
		"event": "lookup", "profile": config.ModeACPThin, "key": key[:12], "hit": conv != nil,
		"n": len(chatReq.Messages), "tools": len(chatReq.Tools), "scope": plan.scope,
		"src": req.SourceFormat, "msgs": describeMessages(chatReq.Messages[:last+1], false),
	})
	if conv != nil {
		var attachments []media.PromptBlock
		following := chatReq.Messages[last+1:]
		text, err := openai.BuildFollowUpPrompt(following, len(chatReq.Tools) > 0, cfg.Workdir, &attachments, config.ToolCallFormatJSON)
		if err == nil && cfg.MaxPromptBytes > 0 && len(text) > cfg.MaxPromptBytes {
			if cfg.MaxPromptAction == config.PromptActionError {
				media.ReleaseRefs(media.PathsFromBlocks(attachments))
				pluginabi.HostLog(req.HostCallbackID, "warn", fmt.Sprintf("rejecting oversized acp-thin follow-up prompt (%d bytes > max_prompt_bytes=%d, messages=%d, tools=%d, model=%s)", len(text), cfg.MaxPromptBytes, len(following), len(chatReq.Tools), opts.NativeModel), map[string]any{"mode": config.ModeACPThin, "prompt_bytes": len(text), "max_prompt_bytes": cfg.MaxPromptBytes, "model": opts.NativeModel})
				err = openai.PromptTooLargeError(len(text), cfg.MaxPromptBytes, len(following), len(chatReq.Tools))
			} else {
				pluginabi.HostLog(req.HostCallbackID, "warn", fmt.Sprintf("warning: acp-thin follow-up prompt is %d bytes (> max_prompt_bytes=%d) and does not stage to disk; use mode: acp-fat or max_prompt_action: error", len(text), cfg.MaxPromptBytes), map[string]any{"mode": config.ModeACPThin, "prompt_bytes": len(text), "max_prompt_bytes": cfg.MaxPromptBytes})
			}
		}
		if err == nil {
			plan.reuse = conv
			plan.follow = append([]media.PromptBlock{{"type": "text", "text": text}}, attachments...)
			plan.mediaRefs = append(plan.mediaRefs, media.PathsFromBlocks(attachments)...)
			return plan, nil
		}
		RestoreConv(key, conv)
		return nil, err
	}
	if _, err := plan.ensureFull(); err != nil {
		return nil, err
	}
	return plan, nil
}

func (p *thinPlan) retainConv(conv *Conv, reply, emittedContent string, toolCalls []openai.ToolCall, isToolCall bool) {
	if conv == nil {
		return
	}
	if !isToolCall && strings.TrimSpace(reply) == "" {
		pluginabi.SafeGo("closeConv", func() { conv.client.closeSession(conv.sessionID) })
		return
	}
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
	convDebug(p.debug, map[string]any{
		"event": "store", "profile": config.ModeACPThin, "key": key[:12],
		"n": len(history), "tools": len(p.tools), "scope": p.scope, "msgs": describeMessages(history, false),
	})
	PutConv(key, conv)
}

func runThin(parentCtx context.Context, cfg config.Config, opts agy.Options, plan *thinPlan, onDelta func(string) error, onPromptStart func(), canRetry func() bool) (agy.Result, *Conv, error) {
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
	result, conv, err, retryable := runThinOnce(ctx, cfg, opts, plan, wrappedDelta, onPromptStart, plan.reuse)
	if err != nil && !emitted && (canRetry == nil || canRetry()) && ctx.Err() == nil &&
		(retryable || (plan.reuse != nil && sessionGone(err))) {
		result, conv, err, _ = runThinOnce(ctx, cfg, opts, plan, wrappedDelta, onPromptStart, nil)
	}
	return result, conv, err
}

func runThinOnce(ctx context.Context, cfg config.Config, opts agy.Options, plan *thinPlan, onDelta func(string) error, onPromptStart func(), reuse *Conv) (agy.Result, *Conv, error, bool) {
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
		if blocks, err = plan.ensureFull(); err != nil {
			return agy.Result{}, nil, err, false
		}
		info, err := c.newSession(ctx, ResolveSessionWorkdir(cfg.Workdir), "")
		if err != nil {
			return agy.Result{}, nil, c.wrapErr(err), !c.alive()
		}
		sessionID = info.SessionID
		if err, retryable := setSessionModel(ctx, c, sessionID, opts, info.modelSet(), true); err != nil {
			return agy.Result{}, nil, err, retryable
		}
	}

	sink := c.register(sessionID)
	if onPromptStart != nil {
		onPromptStart()
	}
	result, err, retryable := runTurn(ctx, c, sessionID, sink, blocks, onDelta, nil, false)
	if err != nil {
		c.closeSession(sessionID)
		return result, nil, err, retryable
	}
	c.unregister(sessionID)
	return result, &Conv{client: c, sessionID: sessionID}, nil, false
}

func executeThinNonStream(req pluginabi.ExecutorRequest, cfg config.Config, opts agy.Options) (agy.Result, error) {
	return executeThinNonStreamContext(context.Background(), req, cfg, opts)
}

func executeThinNonStreamContext(parentCtx context.Context, req pluginabi.ExecutorRequest, cfg config.Config, opts agy.Options) (agy.Result, error) {
	plan, err := planThinRequest(req, opts, cfg)
	if err != nil {
		return agy.Result{}, err
	}
	defer plan.Release()

	result, conv, err := runThin(parentCtx, cfg, opts, plan, nil, nil, nil)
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
	toolCalls, isToolCall := openai.ExtractToolCallsForFormat(result.Response, len(declared) > 0, declared, nil, config.ToolCallFormatJSON)
	toolCalls = openai.NormalizeToolCalls(toolCalls, declared)
	plan.retainConv(conv, result.Response, "", toolCalls, isToolCall)
	return result, nil
}

func executeThinStream(req pluginabi.ExecutorRequest, cfg config.Config, opts agy.Options) {
	streamID := req.StreamID
	plan, err := planThinRequest(req, opts, cfg)
	if err != nil {
		openai.StreamClose(streamID, err)
		return
	}
	defer plan.Release()

	out := openai.NewChatStream(req, "")
	defer out.StopKeepalive()
	keepaliveInterval := config.StreamKeepaliveInterval(cfg)
	guard := &StreamGuard{}
	filter := openai.NewToolStreamFilterForFormat(opts.HasTools, config.ToolCallFormatJSON)
	onDelta := func(delta string) error {
		if ready := guard.Feed(delta); ready != "" {
			if pending := filter.Feed(ready); pending != "" {
				return out.Emit(map[string]any{"content": pending}, nil, nil)
			}
		}
		return nil
	}

	watchCtx, stopWatch := pluginabi.WatchHostContext(context.Background(), req.HostCallbackID)
	defer stopWatch()
	acpCtx, acpCancel := context.WithCancel(watchCtx)
	defer acpCancel()
	result, conv, err := runThin(
		acpCtx,
		cfg,
		opts,
		plan,
		onDelta,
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
	toolCalls, isToolCall := openai.ExtractToolCallsForFormat(fullResponse, opts.HasTools, declared, nil, config.ToolCallFormatJSON)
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
