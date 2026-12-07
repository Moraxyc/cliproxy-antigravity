package acp

import (
	"context"
	"net/http"
	"strings"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agy"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/openai"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

type acpStreamRunner func(
	ctx context.Context,
	onDelta func(string) error,
	onThought func(string) error,
	onPromptStart func(),
	canRetry func() bool,
) (agytypes.Result, *Conv, error)

type acpRetainFunc func(conv *Conv, fullResponse, retainedContent string, toolCalls []openai.ToolCall, isToolCall bool)

// runACPStream executes the shared ACP streaming lifecycle for both acp-thin and acp-fat.
func runACPStream(
	parentCtx context.Context,
	req pluginabi.ExecutorRequest,
	cfg config.Config,
	opts agytypes.Options,
	toolFormat string,
	forwardThought bool,
	stagedBytes func() int,
	run acpStreamRunner,
	retain acpRetainFunc,
	release func(),
) {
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
	var onThought func(string) error
	if forwardThought {
		onThought = func(thought string) error {
			return out.Emit(map[string]any{"reasoning_content": thought}, nil, nil)
		}
	}

	acpCtx, acpCancel := context.WithCancel(parentCtx)
	defer acpCancel()
	result, conv, err := run(
		acpCtx,
		onDelta,
		onThought,
		func() {
			if !out.HasSent() {
				guard = &StreamGuard{}
				filter = openai.NewToolStreamFilterForFormat(opts.HasTools, toolFormat)
			}
			out.StartKeepalive(keepaliveInterval, func(error) { acpCancel() })
		},
		func() bool { return !out.HasSent() },
	)
	out.StopKeepalive()
	if release != nil {
		release()
	}
	if kErr := out.KeepaliveFailure(); kErr != nil {
		closeConvSession(conv)
		out.CloseError(kErr)
		return
	}
	if err == ErrClientGone {
		return
	}
	if err != nil {
		handled := agy.HandleExecutionError(cfg, opts.NativeModel, err)
		ClearAffinityOnFatalError(cfg, handled)
		RetireAccountOnError(cfg, handled)
		if out.HasSent() {
			pe := pluginabi.AsError(handled)
			if pe.Code == "agy_execution_error" || pe.Code == "agy_cancelled" || pe.Code == pluginabi.ErrorCodeTransientTransport {
				handled = pluginabi.NewError(pluginabi.ErrorCodeStreamTruncated, pe.Message, http.StatusBadGateway)
			}
		}
		out.CloseError(handled)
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
	if acpErr := ClassifyWarningReplyForTurn(cfg, conv, fullResponse); acpErr != nil {
		closeConvSession(conv)
		handled := agy.HandleExecutionError(cfg, opts.NativeModel, acpErr)
		ClearAffinityOnFatalError(cfg, handled)
		RetireAccountOnError(cfg, handled)
		out.CloseError(handled)
		return
	}
	declared, schemas, allowTools := openai.EffectiveDeclaredTools(req.Payload)
	allowTools = allowTools && opts.HasTools
	if toolFormat != config.ToolCallFormatTag {
		schemas = nil
	}
	toolCalls, isToolCall := openai.ExtractToolCallsForFormat(fullResponse, allowTools, declared, schemas, toolFormat)
	toolCalls = openai.NormalizeToolCalls(toolCalls, declared)
	isToolCall = isToolCall && allowTools
	if !isToolCall && strings.TrimSpace(fullResponse) == "" {
		retain(conv, fullResponse, "", toolCalls, false)
		if stagedBytes != nil {
			if n := stagedBytes(); n > 0 {
				out.CloseError(openai.EmptyResponseErrorForStaged(n))
				return
			}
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
	retain(conv, fullResponse, retainedContent, toolCalls, isToolCall)

	finishReason := "stop"
	if isToolCall {
		finishReason = "tool_calls"
		if err := out.Emit(map[string]any{"tool_calls": toolCalls}, nil, nil); err != nil {
			out.CloseError(err)
			return
		}
	} else if tail := filter.Tail(); tail != "" {
		if err := out.Emit(map[string]any{"content": tail}, nil, nil); err != nil {
			out.CloseError(err)
			return
		}
	}
	var finishMeasurements []pluginabi.UsageMeasurement
	if stagedBytes != nil {
		finishMeasurements = agy.StagedPromptMeasurements(stagedBytes())
	}
	// Attach measurements on the finish_reason emit (not host.stream.close) so
	// CLIProxyAPI records them atomically before terminalDelivered can finalize the collector.
	if err := out.EmitWithMeasurements(map[string]any{}, &finishReason, nil, finishMeasurements); err != nil {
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

func closeConvSession(conv *Conv) {
	if conv != nil {
		pluginabi.SafeGo("closeConv", func() { conv.client.closeSession(conv.sessionID) })
	}
}
