package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agy"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/media"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

var (
	ErrClientGone   = errors.New("client stream closed")
	ErrResumeFailed = errors.New("agy acp could not resume saved session")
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
func runTurn(ctx context.Context, c *acpClient, sessionID string, sink *acpSink, blocks []media.PromptBlock, onDelta, onThought func(string) error, captureThought bool) (agytypes.Result, error, bool) {
	done := make(chan acpPromptOutcome, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				done <- acpPromptOutcome{err: fmt.Errorf("acp prompt panic: %v", r)}
			}
		}()
		raw, err := c.call(ctx, "session/prompt", map[string]any{"sessionId": sessionID, "prompt": blocks})
		done <- acpPromptOutcome{raw: raw, err: err}
	}()

	var text strings.Builder
	var thinking strings.Builder
	lastUsedTokens := 0
	sawToolCall := false
	cancelTurn := func() {
		c.notify("session/cancel", map[string]any{"sessionId": sessionID})
	}
	handle := func(items []acpUpdate) error {
		for _, u := range items {
			switch u.Kind {
			case "usage_update":
				if u.Used > 0 {
					lastUsedTokens = u.Used
				}
			case "tool_call", "tool_call_update":
				sawToolCall = true
			case "agent_thought_chunk":
				if u.Text == "" || !captureThought {
					continue
				}
				thinking.WriteString(u.Text)
				if onThought != nil {
					if err := onThought(u.Text); err != nil {
						return err
					}
				}
			case "agent_message_chunk":
				if u.Text == "" {
					continue
				}
				text.WriteString(u.Text)
				if onDelta != nil {
					if err := onDelta(u.Text); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}

	for {
		select {
		case <-sink.notify:
			if err := handle(sink.drain()); err != nil {
				cancelTurn()
				waitPrompt(done)
				return agytypes.Result{}, ErrClientGone, false
			}
		case out := <-done:
			if err := handle(sink.drain()); err != nil {
				return agytypes.Result{}, ErrClientGone, false
			}
			if out.err != nil {
				if errCtx := pluginabi.ContextErr(ctx); errCtx != nil {
					cancelTurn()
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
			if res.StopReason == "cancelled" {
				return agytypes.Result{}, pluginabi.NewRetryableError("agy_cancelled", "Antigravity turn was cancelled", http.StatusBadGateway), false
			}
			if res.StopReason == "refusal" {
				return agytypes.Result{}, pluginabi.NewError("agy_refusal", "Antigravity refused the request", http.StatusBadRequest), false
			}
			return agytypes.Result{
				ConversationID: sessionID,
				Status:         "SUCCESS",
				Response:       text.String(),
				Thinking:       thinking.String(),
				Usage:          clampACPUsage(acpUsageToAgy(res.Usage), lastUsedTokens, sawToolCall),
			}, nil, false
		case <-ctx.Done():
			cancelTurn()
			waitPrompt(done)
			errCtx := pluginabi.ContextErr(ctx)
			if errCtx == nil {
				errCtx = context.DeadlineExceeded
			}
			return agytypes.Result{}, agy.ClassifyError(errCtx, ""), false
		}
	}
}

type acpPromptOutcome struct {
	raw json.RawMessage
	err error
}

// waitPrompt lets a cancelled turn settle so the session can be closed cleanly.
func waitPrompt(done <-chan acpPromptOutcome) {
	select {
	case <-done:
	case <-time.After(acpCancelGrace):
	}
}
