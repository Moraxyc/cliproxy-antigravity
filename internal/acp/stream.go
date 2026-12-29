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
	canRetry, prepareRepair func() bool,
	parkConv func(*Conv) bool,
	onGrace func() error,
) (agytypes.Result, *Conv, error)

type acpRetainFunc func(conv *Conv, fullResponse, retainedContent string, toolCalls []openai.ToolCall, isToolCall bool)
type acpParkFunc func(conv *Conv, emitted string)

// runACPStream executes the shared ACP streaming lifecycle for both acp-thin and acp-fat.
func runACPStream(
	parentCtx context.Context,
	req pluginabi.ExecutorRequest,
	cfg config.Config,
	opts agytypes.Options,
	forwardThought bool,
	stagedBytes func() int,
	run acpStreamRunner,
	retain acpRetainFunc,
	park acpParkFunc,
	release func(),
) {
	out := openai.NewChatStream(req, "")
	defer out.StopKeepalive()
	keepaliveInterval := config.StreamKeepaliveInterval(cfg)
	effectiveTools := openai.EffectiveTools(req.Payload)
	if !opts.HasTools {
		effectiveTools = nil
	}
	allowTools := len(effectiveTools) > 0
	acpCtx, acpCancel := context.WithCancel(parentCtx)
	defer acpCancel()
	startKeepalive := func() {
		out.StartKeepalive(keepaliveInterval, func(error) { acpCancel() })
	}
	// CLIProxyAPI stops failing over once any payload reaches the client, even a
	// role-only chunk, an empty keepalive, or an initial reasoning update.
	deferred := cfg.ACPDeferStreamStart
	var thoughts strings.Builder
	flushThoughts := func() error {
		deferred = false
		if thoughts.Len() == 0 {
			return nil
		}
		err := out.Emit(map[string]any{"reasoning_content": thoughts.String()}, nil, nil)
		thoughts.Reset()
		return err
	}

	guard := &StreamGuard{}
	filter := openai.NewToolStreamFilter(allowTools)
	graceElapsed := false
	releaseReasoning := func() error {
		if !deferred || strings.TrimSpace(thoughts.String()) == "" || (guard.Text() != "" && streamHeldForLeadingBanner(guard.Text())) {
			return nil
		}
		if err := flushThoughts(); err != nil {
			return err
		}
		startKeepalive()
		return nil
	}
	var onGrace func() error
	if deferred && cfg.ACPStreamGracePeriod > 0 {
		onGrace = func() error { graceElapsed = true; return releaseReasoning() }
	}
	onDelta := func(delta string) error {
		if !deferred && cfg.ACPFirstResponseTimeout > 0 && !out.HasSent() {
			if strings.TrimSpace(delta) == "" {
				return nil
			}
			startKeepalive()
		}
		if ready := guard.Feed(delta); ready != "" {
			if pending := filter.Feed(ready); pending != "" {
				if deferred {
					if err := flushThoughts(); err != nil {
						return err
					}
					startKeepalive()
				}
				return out.Emit(map[string]any{"content": pending}, nil, nil)
			}
		}
		return nil
	}
	var onThought func(string) error
	if forwardThought {
		onThought = func(thought string) error {
			if !deferred && cfg.ACPFirstResponseTimeout > 0 && !out.HasSent() {
				if strings.TrimSpace(thought) == "" {
					return nil
				}
				startKeepalive()
			}
			if deferred {
				const maxDeferredThoughtBytes = 64 << 10
				if len(thought) <= maxDeferredThoughtBytes-thoughts.Len() {
					thoughts.WriteString(thought)
					if graceElapsed {
						return releaseReasoning()
					}
					return nil
				}
				if err := flushThoughts(); err != nil {
					return err
				}
				startKeepalive()
			}
			return out.Emit(map[string]any{"reasoning_content": thought}, nil, nil)
		}
	}

	var parked *Conv
	registerParked := func(c *Conv) bool {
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
	parkPending := func() {
		if parked == nil {
			return
		}
		c := parked
		parked = nil
		if park != nil {
			park(c, filter.EmittedText())
		} else {
			closeConvSession(c)
		}
	}

	result, conv, err := run(
		acpCtx,
		onDelta,
		onThought,
		func() {
			if !out.HasSent() {
				guard = &StreamGuard{}
				filter = openai.NewToolStreamFilter(allowTools)
				if cfg.ACPDeferStreamStart {
					deferred = true
					thoughts.Reset()
				}
			}
			if !deferred {
				startKeepalive()
			}
		},
		func() bool { return !out.HasSent() },
		func() bool {
			// Reasoning and keepalives commit the stream, not the answer.
			// Discard only the rejected markup held by the stream filters.
			if filter.EmittedText() != "" {
				return false
			}
			guard = &StreamGuard{}
			filter = openai.NewToolStreamFilter(allowTools)
			return true
		},
		registerParked,
		onGrace,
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
		parkPending()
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

	checkResponse := result.Response
	if strings.TrimSpace(checkResponse) == "" {
		if filter.Len() > 0 {
			checkResponse = filter.Text()
		} else {
			checkResponse = guard.buf.String()
		}
	}
	if acpErr := ClassifyWarningReplyForTurn(cfg, conv, checkResponse); acpErr != nil {
		closeConvSession(conv)
		acpErr = agy.ApplyAccountError(cfg.AccountHome, acpErr)
		handled := agy.HandleExecutionError(cfg, opts.NativeModel, acpErr)
		ClearAffinityOnFatalError(cfg, handled)
		RetireAccountOnError(cfg, handled)
		out.CloseError(handled)
		return
	}
	if strings.TrimSpace(checkResponse) == "" && len(result.ClientCalls) == 0 && result.ClientCallError == "" {
		retain(conv, checkResponse, "", nil, false)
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
		if pending := filter.Feed(rem); pending != "" {
			if deferred {
				if err := flushThoughts(); err != nil {
					out.CloseError(err)
					return
				}
			}
			if err := out.Emit(map[string]any{"content": pending}, nil, nil); err != nil {
				out.CloseError(err)
				return
			}
		}
	}
	if result.NativeTools {
		effectiveTools = nil
	}
	fullResponse, toolCalls, isToolCall, pendingContent, toolErr := filter.ReconcileTerminal(result.Response, effectiveTools)
	if result.NativeTools && toolErr == nil {
		toolCalls, isToolCall, toolErr = openai.ResultCalls(result, nil)
	}
	if toolErr != nil {
		if park != nil {
			park(conv, filter.EmittedText())
		} else {
			closeConvSession(conv)
		}
		out.CloseError(toolErr)
		return
	}
	if deferred {
		if err := flushThoughts(); err != nil {
			out.CloseError(err)
			return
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
	} else if pendingContent != "" {
		if err := out.Emit(map[string]any{"content": pendingContent}, nil, nil); err != nil {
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
	if conv == nil {
		return
	}
	rememberClosedConv(conv, "error_reset")
	forgetInFlightConv(conv)
	ClearActiveSession(conv.sessionID)
	if conv.client != nil && conv.client.in != nil {
		pluginabi.SafeGo("closeConv", func() { conv.client.closeSession(conv.sessionID) })
	}
}
