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

type acpStreamHooks struct {
	canRetry      func() bool
	prepareRepair func() bool
	parkConv      func(*Conv) bool
	onGrace       func() error
	recovery      *acpRecovery
	setMixedCalls func([]openai.ToolCall)
}

type acpStreamRunner func(
	ctx context.Context,
	onDelta func(string) error,
	onThought func(string) error,
	onPromptStart func(),
	hooks acpStreamHooks,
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
	allowXMLTools := allowTools && !cfg.UseNativeMCPTools()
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
	filter := openai.NewToolStreamFilterWithMixed(allowTools, allowXMLTools)
	var reasoningGuard acpReasoningGuard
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
	emitThoughtRaw := func(thought string) error {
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
	flushReasoningGuard := func() error {
		if !forwardThought || !allowXMLTools {
			return nil
		}
		if pending := reasoningGuard.drain(); pending != "" {
			return emitThoughtRaw(pending)
		}
		return nil
	}
	onDelta := func(delta string) error {
		if err := flushReasoningGuard(); err != nil {
			return err
		}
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
			if allowXMLTools {
				thought = reasoningGuard.visible(thought)
				if thought == "" {
					return nil
				}
			}
			return emitThoughtRaw(thought)
		}
	}

	var recovery *acpRecovery
	if cfg.ACPRecoveryTimeout > 0 && !cfg.UseNativeMCPTools() {
		recovery = &acpRecovery{timeout: cfg.ACPRecoveryTimeout, probe: out.Probe}
		defer recovery.close()
		recovery.reset = func() bool {
			if out.HasSent() || filter.EmittedText() != "" || !deferred {
				return false
			}
			guard = &StreamGuard{}
			filter = openai.NewToolStreamFilterWithMixed(allowTools, allowXMLTools)
			thoughts.Reset()
			reasoningGuard = acpReasoningGuard{}
			graceElapsed = false
			return true
		}
	}

	var mixedCalls []openai.ToolCall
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
	closeFailure := func(failure error) {
		if recovery != nil && pluginabi.AsError(failure).Code == "invalid_tool_call" {
			failure = pluginabi.NewError("request_scoped", "Could not safely complete this step. No actions from the rejected batch were sent.", http.StatusUnprocessableEntity)
		}
		out.CloseError(failure)
	}

	result, conv, err := run(
		acpCtx,
		onDelta,
		onThought,
		func() {
			if !out.HasSent() {
				guard = &StreamGuard{}
				filter = openai.NewToolStreamFilterWithMixed(allowTools, allowXMLTools)
				reasoningGuard = acpReasoningGuard{}
				if cfg.ACPDeferStreamStart {
					deferred = true
					thoughts.Reset()
				}
			}
			if !deferred {
				startKeepalive()
			}
		},
		acpStreamHooks{
			canRetry: func() bool { return !out.HasSent() },
			prepareRepair: func() bool {
				if filter.EmittedText() != "" {
					return false
				}
				guard = &StreamGuard{}
				filter = openai.NewToolStreamFilterWithMixed(allowTools, allowXMLTools)
				return true
			},
			parkConv:      registerParked,
			onGrace:       onGrace,
			recovery:      recovery,
			setMixedCalls: func(calls []openai.ToolCall) { mixedCalls = calls },
		},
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
		closeFailure(handled)
		return
	}
	if flushErr := flushReasoningGuard(); flushErr != nil {
		closeConvSession(conv)
		out.CloseError(flushErr)
		return
	}

	continued := recovery != nil && recovery.continued
	checkResponse := result.Response
	if len(mixedCalls) == 0 && !continued && strings.TrimSpace(checkResponse) == "" {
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
	if strings.TrimSpace(checkResponse) == "" && len(mixedCalls) == 0 && len(result.ClientCalls) == 0 && result.ClientCallError == "" {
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
	if len(mixedCalls) == 0 && !continued {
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
	}
	if result.NativeTools {
		effectiveTools = nil
	}
	var (
		fullResponse   string
		toolCalls      []openai.ToolCall
		isToolCall     bool
		pendingContent string
		toolErr        error
	)
	switch {
	case len(mixedCalls) > 0:
		fullResponse = result.Response
		toolCalls = mixedCalls
		isToolCall = true
		if len(result.Response) > len(filter.EmittedText()) {
			pendingContent = result.Response[len(filter.EmittedText()):]
		}
	case continued:
		fullResponse = result.Response
		if pending, extends := strings.CutPrefix(result.Response, filter.EmittedText()); extends {
			pendingContent = pending
		} else if len(result.Response) > len(filter.EmittedText()) {
			pendingContent = result.Response[len(filter.EmittedText()):]
		}
	default:
		fullResponse, toolCalls, isToolCall, pendingContent, toolErr = filter.ReconcileTerminal(result.Response, effectiveTools)
		if result.NativeTools && toolErr == nil {
			toolCalls, isToolCall, toolErr = openai.ResultCalls(result, nil)
		}
	}
	if toolErr != nil {
		if park != nil {
			park(conv, filter.EmittedText())
		} else {
			closeConvSession(conv)
		}
		closeFailure(toolErr)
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
		if len(mixedCalls) > 0 {
			retainedContent = result.Response
		} else {
			retainedContent = filter.EmittedText()
		}
	}
	retain(conv, fullResponse, retainedContent, toolCalls, isToolCall)

	finishReason := "stop"
	if isToolCall {
		finishReason = "tool_calls"
		if pendingContent != "" {
			if err := out.Emit(map[string]any{"content": pendingContent}, nil, nil); err != nil {
				out.CloseError(err)
				return
			}
		}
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
