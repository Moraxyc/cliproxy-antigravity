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
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

// acpPermissionCancelDelay waits briefly for agy's own CancelCascadeInvocation
// triggered by the rejected permission before sending a fallback session/cancel,
// avoiding concurrent ForceStopCascadeTree races on agy >= 1.6.
var acpPermissionCancelDelay = 500 * time.Millisecond

var (
	ErrClientGone         = errors.New("client stream closed")
	errACPCancelConfirmed = errors.New("ACP confirmed cancellation before answer text")
	ErrResumeFailed       = errors.New("agy acp could not resume saved session")
)

// acpModelChoice maps the plugin's model and effort to an ACP model ID, preferring the effort
// variant (e.g. gemini-4-hydrogen-xhigh) and falling back to the bare model.
func acpModelChoice(opts agytypes.Options, models acpModelSet) string {
	native := strings.TrimSpace(opts.NativeModel)
	if native == "" {
		return ""
	}
	effort := strings.TrimSpace(opts.ReasoningEffort)
	if effort != "" && agy.ExtractEffortSuffix(native) == "" {
		candidates := []string{native + "-" + effort}
		switch effort {
		case "max":
			candidates = append(candidates, native+"-xhigh", native+"-x-high", native+"-extra-high", native+"-high")
		case "xhigh":
			candidates = append(candidates, native+"-x-high", native+"-extra-high", native+"-high")
		case "medium":
			candidates = append(candidates, native+"-med")
		}
		for _, candidate := range candidates {
			if models.has(candidate) {
				return candidate
			}
		}
	}
	// A bare Gemini family ID that the session does not offer directly resolves to
	// a concrete variant in CLIProxyAPI's default variant order.
	if !models.has(native) && agy.IsBareGeminiFamilyID(native) {
		for _, suffix := range agy.DefaultBareGeminiVariantSuffixes() {
			if candidate := native + "-" + suffix; models.has(candidate) {
				return candidate
			}
		}
	}
	return native
}

func acpUsageToAgy(raw json.RawMessage) agytypes.Usage {
	var u struct {
		InputTokens      int `json:"inputTokens"`
		OutputTokens     int `json:"outputTokens"`
		CachedReadTokens int `json:"cachedReadTokens"`
		ThoughtTokens    int `json:"thoughtTokens"`
		TotalTokens      int `json:"totalTokens"`
	}
	_ = json.Unmarshal(raw, &u)
	// ACP inputTokens excludes cache reads; OpenAI prompt_tokens counts them (cached_tokens is a subset).
	input := u.InputTokens + u.CachedReadTokens
	return agytypes.Usage{
		InputTokens:     input,
		OutputTokens:    u.OutputTokens,
		ThinkingTokens:  u.ThoughtTokens,
		CacheReadTokens: u.CachedReadTokens,
		TotalTokens:     input + u.OutputTokens,
	}
}

// clampACPUsage repairs missing or multi-step-accumulated session/prompt usage using
// the latest usage_update context window reading so clients track context occupancy accurately.
func clampACPUsage(usage agytypes.Usage, lastUsedTokens int, multiStep bool) agytypes.Usage {
	if lastUsedTokens <= 0 {
		return usage
	}
	if multiStep || usage.InputTokens == 0 || usage.InputTokens > lastUsedTokens*2 {
		rawInput := usage.InputTokens
		usage.InputTokens = lastUsedTokens
		if rawInput > 0 && usage.CacheReadTokens > 0 {
			scaledCache := int(int64(usage.CacheReadTokens) * int64(lastUsedTokens) / int64(rawInput))
			if scaledCache > usage.InputTokens {
				scaledCache = usage.InputTokens
			}
			usage.CacheReadTokens = scaledCache
		} else if usage.CacheReadTokens > usage.InputTokens {
			usage.CacheReadTokens = usage.InputTokens
		}
		usage.TotalTokens = usage.InputTokens + usage.OutputTokens
	}
	return usage
}

func sessionGone(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "session") && (strings.Contains(msg, "not found") || strings.Contains(msg, "unknown") || strings.Contains(msg, "no such"))
}

func setSessionModel(ctx context.Context, c *acpClient, sessionID string, opts agytypes.Options, models acpModelSet, canChoose bool) (error, bool) {
	model := acpModelChoice(opts, models)
	if !canChoose || model == "" {
		return nil, false
	}
	if _, err := c.call(ctx, "session/set_model", map[string]any{"sessionId": sessionID, "modelId": model}); err != nil {
		c.closeSession(sessionID)
		var rpcErr *acpRPCError
		if errors.As(err, &rpcErr) && isACPModelRejection(rpcErr) && acpStructuredAccountError(rpcErr) == nil {
			return pluginabi.NewError(pluginabi.ErrorCodeModelNotFound, "Antigravity model not available: "+model+" ("+rpcErr.Message+")", http.StatusNotFound), false
		}
		return c.wrapErr(err), !c.alive()
	}
	return nil, false
}

// runTurn sends one prompt on an open session and streams its reply (and optionally thought chunks).
func runTurn(ctx context.Context, c *acpClient, sessionID string, sink *acpSink, blocks []media.PromptBlock, onDelta, onThought func(string) error, captureThought bool, cfg config.Config, onGrace func() error, bindings ...*toolBinding) (agytypes.Result, error, bool) {
	// Keep the reply registered until the CLI acknowledges cancellation, not just
	// until the downstream context ends. The select below owns the deadline.
	if errCtx := pluginabi.ContextErr(ctx); errCtx != nil {
		if errors.Is(errCtx, context.Canceled) {
			return agytypes.Result{}, ErrClientGone, false
		}
		return agytypes.Result{}, agy.ClassifyError(errCtx, ""), false
	}
	rpcCtx, stop := context.WithCancel(context.WithoutCancel(ctx))
	defer stop()
	written := make(chan struct{})
	done := make(chan acpPromptOutcome, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				done <- acpPromptOutcome{err: fmt.Errorf("acp prompt panic: %v", r)}
			}
		}()
		raw, err := c.callWithWriteSignal(rpcCtx, "session/prompt", map[string]any{"sessionId": sessionID, "prompt": blocks}, written)
		done <- acpPromptOutcome{raw: raw, err: err}
	}()

	start := time.Now()
	watch := acpProgress{start: start, last: start, idle: cfg.ACPInactivityTimeout, phase: "first response"}
	defer watch.finish(cfg.ACPCacheMetricsFile != "")
	watch.arm(cfg.ACPFirstResponseTimeout)
	// Run the grace callback on the update loop, never concurrently with output or cancellation.
	var grace <-chan time.Time
	if onGrace != nil && cfg.ACPStreamGracePeriod > 0 {
		timer := time.NewTimer(cfg.ACPStreamGracePeriod)
		defer timer.Stop()
		grace = timer.C
	}
	var text strings.Builder
	var thinking strings.Builder
	lastUsedTokens := 0

	sawToolCall := false
	var completion acpCompletion
	var batch toolBatch
	if len(bindings) > 0 {
		batch.binding = bindings[0]
	}
	var fallbackCancelTimer *time.Timer
	var fallbackCancel <-chan time.Time
	var drainTimeoutTimer *time.Timer
	var drainTimeout <-chan time.Time
	toolIntercepted := false
	turnFinished := false
	defer func() {
		if fallbackCancelTimer != nil {
			fallbackCancelTimer.Stop()
		}
		if drainTimeoutTimer != nil {
			drainTimeoutTimer.Stop()
		}
	}()
	cancelTurn := func() error {
		// Never send cancel ahead of the prompt on a busy worker.
		select {
		case <-written:
		case <-done:
			return ErrClientGone
		case <-time.After(acpCancelGrace):
			return ErrClientGone
		}
		c.notify("session/cancel", map[string]any{"sessionId": sessionID})
		confirmed := waitPrompt(done)
		if confirmed && text.Len() == 0 && !errors.Is(pluginabi.ContextErr(ctx), context.DeadlineExceeded) {
			for _, u := range sink.drain() {
				if u.Kind == "agent_message_chunk" && u.Text != "" {
					return ErrClientGone
				}
			}
			return errACPCancelConfirmed
		}
		return ErrClientGone
	}
	handle := func(items []acpUpdate) error {
		var deliveryErr error
		for _, u := range items {
			if u.Kind == "__dead" {
				continue
			}
			sink.observedUpdate = true
			completion.observe(u)
			if sink.stagedReads != nil {
				sink.stagedReads.observe(u)
			}
			watch.observe(u)
			switch u.Kind {
			case "usage_update":
				if u.Used > 0 {
					lastUsedTokens = u.Used
				}
			case "tool_call", "tool_call_update", "permission":
				sawToolCall = true
				if batch.add(u) && u.Kind == "permission" && !toolIntercepted && ctx.Err() == nil {
					toolIntercepted = true
					if !turnFinished {
						fallbackCancelTimer = time.NewTimer(acpPermissionCancelDelay)
						fallbackCancel = fallbackCancelTimer.C
					}
				}
			case "agent_thought_chunk":
				if u.Text == "" || !captureThought {
					continue
				}
				thinking.WriteString(u.Text)
				if onThought != nil && deliveryErr == nil {
					deliveryErr = onThought(u.Text)
				}
			case "agent_message_chunk":
				if u.Text == "" {
					continue
				}
				text.WriteString(u.Text)
				if onDelta != nil && deliveryErr == nil {
					deliveryErr = onDelta(u.Text)
				}
			}
		}
		return deliveryErr
	}

	var out acpPromptOutcome
	for {
		select {
		case <-fallbackCancel:
			fallbackCancel = nil
			select {
			case out = <-done:
			default:
				if ctx.Err() == nil {
					c.notify("session/cancel", map[string]any{"sessionId": sessionID})
					drainTimeoutTimer = time.NewTimer(acpCancelGrace)
					drainTimeout = drainTimeoutTimer.C
				}
				continue
			}
		case <-drainTimeout:
			drainTimeout = nil
			select {
			case out = <-done:
			default:
				return agytypes.Result{}, pluginabi.NewError("tool_cancel_timeout", "ACP did not acknowledge tool cancellation", http.StatusGatewayTimeout), false
			}
		case <-sink.notify:
			if err := handle(sink.drain()); err != nil {
				return agytypes.Result{}, cancelTurn(), false
			}
			continue
		case <-grace:
			grace = nil
			select {
			case out = <-done:
			default:
				if errCtx := pluginabi.ContextErr(ctx); errCtx == nil {
					if err := onGrace(); err != nil {
						return agytypes.Result{}, cancelTurn(), false
					}
				}
				continue
			}
		case <-watch.tick:
			// Prefer already queued progress and a completed RPC over a simultaneous tick.
			previous := watch.last
			if err := handle(sink.drain()); err != nil {
				return agytypes.Result{}, cancelTurn(), false
			}
			if watch.last != previous {
				continue
			}
			select {
			case out = <-done:
			default:
				disconnect := cancelTurn()
				if errCtx := pluginabi.ContextErr(ctx); errors.Is(errCtx, context.Canceled) {
					return agytypes.Result{}, disconnect, false
				}
				c.retireAfterStall()
				log.Printf("cliproxy-antigravity: ACP %s timeout", watch.phase)
				return agytypes.Result{}, pluginabi.NewRetryableError("agy_timeout", "Antigravity ACP "+watch.phase+" timeout", http.StatusGatewayTimeout), false
			}
		case out = <-done:
		case <-ctx.Done():
			disconnect := cancelTurn()
			errCtx := pluginabi.ContextErr(ctx)
			if errCtx == nil {
				errCtx = context.DeadlineExceeded
			}
			if errors.Is(errCtx, context.Canceled) {
				return agytypes.Result{}, disconnect, false
			}
			return agytypes.Result{}, agy.ClassifyError(errCtx, ""), false
		}
		turnFinished = true
		if err := handle(sink.drain()); err != nil {
			return agytypes.Result{}, ErrClientGone, false
		}
		if out.err != nil {
			if errCtx := pluginabi.ContextErr(ctx); errCtx != nil {
				if errors.Is(errCtx, context.Canceled) {
					return agytypes.Result{}, ErrClientGone, false
				}
				return agytypes.Result{}, agy.ClassifyError(errCtx, ""), false
			}
			classified := c.classifyErrForSession(out.err, sessionID)
			var violation *agy.StructuredTOSError
			if errors.As(classified, &violation) {
				// Contradictory entitlement or eligibility output is not ToS evidence.
				if message := text.String(); agy.IsLicenseUnavailableMessage(message) || agy.IsAccountNotEligibleMessage(message) {
					classified = agy.ClassifyError(errors.New(strings.TrimSpace(message)), "")
				}
			}
			if agy.NoteAccountCooldownFromError(c.home, classified) {
				RetireAccount(c.home, "agy acp account cooling down")
			}
			return agytypes.Result{}, classified, !c.alive()
		}
		var res struct {
			StopReason string          `json:"stopReason"`
			Usage      json.RawMessage `json:"usage"`
		}
		_ = json.Unmarshal(out.raw, &res)
		if batch.active() {
			if err := pluginabi.ContextErr(ctx); err != nil {
				if errors.Is(err, context.Canceled) {
					return agytypes.Result{}, ErrClientGone, false
				}
				return agytypes.Result{}, agy.ClassifyError(err, ""), false
			}
		}
		if res.StopReason == "cancelled" && !(batch.active() && toolIntercepted) {
			return agytypes.Result{}, pluginabi.NewRetryableError("agy_cancelled", "Antigravity turn was cancelled", http.StatusBadGateway), false
		}
		if res.StopReason == "refusal" {
			return agytypes.Result{}, pluginabi.NewError("agy_refusal", "Antigravity refused the request", http.StatusBadRequest), false
		}
		if batch.reason != "" {
			pluginabi.HostLog(sink.callbackID, "warn", fmt.Sprintf("ACP client tool rejected final_reason=%s repair_limit=%d %s", batch.reason, cfg.ToolCallRepairAttempts, batch.diagnostic), nil)
		}
		completion.stop = res.StopReason
		if reads := sink.stagedReads; reads != nil && completion.calls > 0 && len(reads.pending) == 0 && !completion.unsupportedRequest && completion.permissions == 0 && completion.stop == "end_turn" && reads.complete() {
			completion.stagedReadOnly = true
		}
		if reads := sink.stagedReads; reads != nil && reads.complete() {
			completion.stagedRead = true
		}
		result := agytypes.Result{
			CanContinueEmpty: res.StopReason == "end_turn" && !completion.unsupportedRequest && !sawToolCall && !batch.active() && strings.TrimSpace(text.String()) == "",
			ConversationID:   sessionID, NativeTools: batch.binding != nil, ClientCalls: batch.calls, ClientCallError: batch.reason,
			Completion: completion.summary(),
			Status:     "SUCCESS",
			Response:   text.String(),
			Thinking:   thinking.String(),
			Usage:      clampACPUsage(acpUsageToAgy(res.Usage), lastUsedTokens, sawToolCall),
		}
		if strings.TrimSpace(result.Response) == "" && len(result.ClientCalls) == 0 && result.ClientCallError == "" {
			completion.logEmpty()
		}
		if cfg.ACPCacheMetricsFile != "" {
			var metricsUsage acpCacheMetricsUsage
			if json.Unmarshal(res.Usage, &metricsUsage) == nil {
				result.CacheMetrics = &metricsUsage
			}
		}
		c.lastDone.Store(time.Now().UnixNano())
		// Replay is decided before the stream's final warning classification.
		if cfg.ACPRecoveryTimeout > 0 && !cfg.UseNativeMCPTools() && onDelta != nil {
			if err := agy.StreamIdleError(result.Response); err != nil {
				return result, err, false
			}
		}
		return result, nil, false
	}
}

// cancelConfirmedError keeps local cancellation classification (connection_lifecycle
// 499 for a canceled context) while a stream callback failure stays silent.
func cancelConfirmedError(ctx context.Context) error {
	if errCtx := pluginabi.ContextErr(ctx); errCtx != nil {
		return agy.ClassifyError(errCtx, "")
	}
	return ErrClientGone
}

type acpPromptOutcome struct {
	raw json.RawMessage
	err error
}

// waitPrompt lets a cancelled turn settle so the session can be closed cleanly.
// It reports whether the CLI acknowledged cancellation before the grace period expired.
func waitPrompt(done <-chan acpPromptOutcome) bool {
	select {
	case out := <-done:
		var res struct {
			StopReason string `json:"stopReason"`
		}
		confirmed := out.err == nil && json.Unmarshal(out.raw, &res) == nil && res.StopReason == "cancelled"
		log.Printf("cliproxy-antigravity: ACP cancel confirmed=%t", confirmed)
		return confirmed
	case <-time.After(acpCancelGrace):
		log.Print("cliproxy-antigravity: ACP cancel acknowledgement timed out")
		return false
	}
}
