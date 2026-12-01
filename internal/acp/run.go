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
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/media"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

// acpModelChoice maps the plugin's model and effort to an ACP model ID, preferring the effort
// variant (e.g. gemini-4-hydrogen-xhigh) and falling back to the bare model.
func acpModelChoice(opts agy.Options, models acpModelSet) string {
	native := strings.TrimSpace(opts.NativeModel)
	if native == "" {
		return ""
	}
	effort := strings.TrimSpace(opts.ReasoningEffort)
	if effort != "" && agy.ExtractEffortSuffix(native) == "" {
		candidates := []string{native + "-" + effort}
		switch effort {
		case "xhigh":
			candidates = append(candidates, native+"-x-high", native+"-extra-high")
		case "medium":
			candidates = append(candidates, native+"-med")
		}
		for _, candidate := range candidates {
			if models.has(candidate) {
				return candidate
			}
		}
	}
	return native
}

func acpUsageToAgy(raw json.RawMessage) agy.Usage {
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
	return agy.Usage{
		InputTokens:     input,
		OutputTokens:    u.OutputTokens,
		ThinkingTokens:  u.ThoughtTokens,
		CacheReadTokens: u.CachedReadTokens,
		TotalTokens:     input + u.OutputTokens,
	}
}

var (
	ErrClientGone   = errors.New("client stream closed")
	ErrResumeFailed = errors.New("agy acp could not resume saved session")
)

// Run executes one prompt on the resident agy for cfg's account. onDelta and onThought,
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
	result, conv, err, retryable := runOnce(ctx, cfg, opts, plan, wrappedDelta, wrappedThought, onPromptStart, plan.reuse, plan.resumeID)
	// A reused session that is gone (agy restarted, session evicted) or a saved one that cannot be
	// resumed is replayed in full, as is a fresh session whose resident died; all only before any
	// chunk reached the client.
	continued := plan.reuse != nil || plan.resumeID != ""
	if err != nil && !emitted && (canRetry == nil || canRetry()) && ctx.Err() == nil &&
		(retryable || errors.Is(err, ErrResumeFailed) || (continued && sessionGone(err))) {
		result, conv, err, _ = runOnce(ctx, cfg, opts, plan, wrappedDelta, wrappedThought, onPromptStart, nil, "")
	}
	return result, conv, err
}

func sessionGone(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "session") && (strings.Contains(msg, "not found") || strings.Contains(msg, "unknown") || strings.Contains(msg, "no such"))
}

// runOnce runs one turn on reuse's live session, on saved session resumeID, or on a fresh
// one. A successful turn leaves the session open for the caller to retain; retryable=true only when
// the resident died under the request.
func runOnce(ctx context.Context, cfg config.Config, opts agy.Options, plan *Plan, onDelta, onThought func(string) error, onPromptStart func(), reuse *Conv, resumeID string) (agy.Result, *Conv, error, bool) {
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
		if model := acpModelChoice(opts, models); canChoose && model != "" {
			if _, err := c.call(ctx, "session/set_model", map[string]any{"sessionId": sessionID, "modelId": model}); err != nil {
				c.closeSession(sessionID)
				var rpcErr *acpRPCError
				if errors.As(err, &rpcErr) && isACPModelRejection(rpcErr) {
					return agy.Result{}, nil, pluginabi.NewError(pluginabi.ErrorCodeModelNotFound, "Antigravity model not available: "+model+" ("+rpcErr.Message+")", http.StatusNotFound), false
				}
				return agy.Result{}, nil, c.wrapErr(err), !c.alive()
			}
		}
	}

	sink := c.register(sessionID)
	if onPromptStart != nil {
		onPromptStart()
	}
	result, err, retryable := runTurn(ctx, c, sessionID, sink, blocks, onDelta, onThought)
	if err != nil {
		c.closeSession(sessionID)
		return result, nil, err, retryable
	}
	c.unregister(sessionID)
	return result, &Conv{client: c, sessionID: sessionID}, nil, false
}

// runTurn sends one prompt on an open session and streams its reply and thought chunks.
func runTurn(ctx context.Context, c *acpClient, sessionID string, sink *acpSink, blocks []media.PromptBlock, onDelta, onThought func(string) error) (agy.Result, error, bool) {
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
	cancelTurn := func() {
		c.notify("session/cancel", map[string]any{"sessionId": sessionID})
	}
	handle := func(items []acpUpdate) error {
		for _, u := range items {
			if u.Text == "" {
				continue
			}
			switch u.Kind {
			case "agent_thought_chunk":
				thinking.WriteString(u.Text)
				if onThought != nil {
					if err := onThought(u.Text); err != nil {
						return err
					}
				}
			case "agent_message_chunk":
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
				return agy.Result{}, ErrClientGone, false
			}
		case out := <-done:
			if err := handle(sink.drain()); err != nil {
				return agy.Result{}, ErrClientGone, false
			}
			if out.err != nil {
				if ctx.Err() != nil {
					cancelTurn()
					return agy.Result{}, agy.ClassifyError(context.DeadlineExceeded, ""), false
				}
				return agy.Result{}, c.wrapErr(out.err), !c.alive()
			}
			var res struct {
				StopReason string          `json:"stopReason"`
				Usage      json.RawMessage `json:"usage"`
			}
			_ = json.Unmarshal(out.raw, &res)
			if res.StopReason == "cancelled" {
				return agy.Result{}, pluginabi.NewRetryableError("agy_cancelled", "Antigravity turn was cancelled", http.StatusBadGateway), false
			}
			if res.StopReason == "refusal" {
				return agy.Result{}, pluginabi.NewError("agy_refusal", "Antigravity refused the request", http.StatusBadRequest), false
			}
			return agy.Result{
				ConversationID: sessionID,
				Status:         "SUCCESS",
				Response:       text.String(),
				Thinking:       thinking.String(),
				Usage:          acpUsageToAgy(res.Usage),
			}, nil, false
		case <-ctx.Done():
			cancelTurn()
			waitPrompt(done)
			return agy.Result{}, agy.ClassifyError(context.DeadlineExceeded, ""), false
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
