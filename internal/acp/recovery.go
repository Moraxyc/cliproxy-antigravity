package acp

import (
	"context"
	"strings"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agy"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/openai"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

// acpRecovery owns one lazy deadline shared by all recovery stages of a stream.
type acpRecovery struct {
	timeout   time.Duration
	ctx       context.Context
	cancel    context.CancelFunc
	reset     func() bool
	probe     func() error
	continued bool // A validated text-only continuation replaces held protocol bytes.
}

func (r *acpRecovery) begin(parent context.Context) context.Context {
	if r == nil || r.timeout <= 0 {
		return parent
	}
	if r.ctx == nil {
		r.ctx, r.cancel = context.WithTimeout(parent, r.timeout)
	}
	return r.ctx
}

func (r *acpRecovery) check() error {
	if r == nil || r.ctx == nil {
		return nil
	}
	if r.ctx.Err() == nil && r.probe != nil && r.probe() != nil {
		r.cancel()
	}
	if err := r.ctx.Err(); err != nil {
		if err == context.Canceled {
			return ErrClientGone
		}
		return agy.ClassifyError(err, "")
	}
	return nil
}

// boundedReplayMessages reports whether reconstructing a full replay stays
// purely local without fetching historical media URLs outside the recovery window.
func boundedReplayMessages(hasFull bool, messages []openai.Message) bool {
	if hasFull {
		return true
	}
	for _, m := range messages {
		if len(m.Content) > 0 && m.Content[0] != '"' && string(m.Content) != "null" {
			return false
		}
	}
	return true
}

func (r *acpRecovery) close() {
	if r != nil && r.cancel != nil {
		r.cancel()
	}
}

// retryIdle retries a completed upstream idle timeout without native tool activity.
func (r *acpRecovery) retryIdle(ctx context.Context, result agytypes.Result, err error) bool {
	if r == nil || r.reset == nil || result.Completion.Stop != "end_turn" || !result.Completion.CanContinue() {
		return false
	}
	pe := pluginabi.AsError(err)
	if pe.Code != "agy_upstream_stream_timeout" || !pe.Retryable || pe.RetryAfterSeconds != 0 {
		return false
	}
	const delay = 250 * time.Millisecond
	ctx = r.begin(ctx)
	deadline, _ := ctx.Deadline()
	return time.Until(deadline) > delay && r.reset() && waitACPRecovery(ctx, delay) == nil
}

// lateInspectionEligible permits only a new read-only inspection after native
// tool activity was already observed.
func lateInspectionEligible(result agytypes.Result, recoveryEnabled bool) bool {
	c := result.Completion
	return recoveryEnabled && c.Stop == "end_turn" && !c.UnsupportedRequest && c.Permissions == 0 && (c.Calls > 0 || c.Updates > 0)
}

func (r *acpRecovery) permitCorrection(result agytypes.Result, reason string, rejected bool, attempt, immediate int, webSearch bool) bool {
	if immediate <= 0 {
		return false
	}
	if r == nil || r.timeout <= 0 {
		return attempt <= immediate
	}
	confirmedHandoff := reason == "confirmation" && attempt == 1 && result.Completion.StagedReadOnly
	if (!result.Completion.CanContinue() && !confirmedHandoff) || reason == "simulated_tool_turn" {
		return false
	}
	for _, wrapper := range openai.ToolCallWrappers() {
		if end := strings.LastIndex(result.Response, wrapper.Close); end >= 0 && openai.SimulatedToolTurn(result.Response[end+len(wrapper.Close):]) {
			return false
		}
	}
	if attempt > immediate && webSearch {
		return false
	}
	return rejected || strings.TrimSpace(result.Response) == ""
}

func (r *acpRecovery) waitForRepair(round int) error {
	delay := time.Second << min(round-1, 4)
	for delay > 0 {
		step := min(delay, time.Second)
		if err := waitACPRecovery(r.ctx, step); err != nil || r.ctx.Err() != nil {
			return r.check()
		}
		delay -= step
		if delay > 0 {
			if err := r.check(); err != nil {
				return err
			}
		}
	}
	return nil
}

func waitACPRecovery(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return ctx.Err()
	}
}
