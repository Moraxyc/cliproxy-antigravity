package pluginabi

import (
	"context"
	"encoding/json"
	"log"
	"strings"
	"sync/atomic"
)

const schemaVersionContextWait = 11

var negotiatedSchemaVersion atomic.Uint32

// SetNegotiatedSchemaVersion records the schema version agreed upon during plugin registration.
func SetNegotiatedSchemaVersion(version uint32) {
	negotiatedSchemaVersion.Store(version)
}

// NegotiatedSchemaVersion returns the last negotiated schema version, or 0 if unset.
func NegotiatedSchemaVersion() uint32 {
	return negotiatedSchemaVersion.Load()
}

// ContextErr returns the cancellation cause when available (preserving
// context.DeadlineExceeded across WithCancelCause), or ctx.Err() otherwise.
func ContextErr(ctx context.Context) error {
	if ctx == nil || ctx.Err() == nil {
		return nil
	}
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	return ctx.Err()
}

func supportsHostContextWait() bool {
	if currentHostCaller() == nil {
		return false
	}
	v := negotiatedSchemaVersion.Load()
	return v == 0 || v >= schemaVersionContextWait
}

// HostContextDone queries the host once to see whether callbackID has been canceled or closed.
func HostContextDone(callbackID string) (HostContextDoneResponse, bool, error) {
	callbackID = strings.TrimSpace(callbackID)
	if callbackID == "" || !supportsHostContextWait() {
		return HostContextDoneResponse{}, false, nil
	}
	raw, err := CallHost(MethodHostContextDone, HostContextDoneRequest{HostCallbackID: callbackID})
	if err != nil {
		return HostContextDoneResponse{}, false, err
	}
	var resp HostContextDoneResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return HostContextDoneResponse{}, false, err
	}
	return resp, true, nil
}

// WatchHostContext returns a child context that cancels when the host reports
// callbackID done via host.context.wait. It degrades to a no-op when no callback
// ID, host caller, or schema v11+ support is available.
func WatchHostContext(parent context.Context, callbackID string) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	callbackID = strings.TrimSpace(callbackID)
	if callbackID == "" || !supportsHostContextWait() {
		return parent, func() {}
	}
	ctx, cancel := context.WithCancelCause(parent)
	SafeGo("watchHostContext", func() {
		for ctx.Err() == nil {
			raw, err := CallHost(MethodHostContextWait, HostContextWaitRequest{HostCallbackID: callbackID})
			if err != nil {
				return
			}
			var resp HostContextWaitResponse
			if err := json.Unmarshal(raw, &resp); err != nil {
				return
			}
			if resp.TimedOut && !resp.Done {
				continue
			}
			if resp.Done {
				if resp.Reason == "deadline_exceeded" {
					cancel(context.DeadlineExceeded)
				} else {
					cancel(context.Canceled)
				}
			}
			return
		}
	})
	return ctx, func() { cancel(nil) }
}

// HostLog emits a structured log through host.log when a host callback caller is
// available, and falls back to standard library log.Printf otherwise.
func HostLog(callbackID, level, message string, fields map[string]any) {
	callbackID = strings.TrimSpace(callbackID)
	if callbackID != "" && currentHostCaller() != nil {
		_, err := CallHost(MethodHostLog, HostLogRequest{
			HostCallbackID: callbackID,
			Level:          level,
			Message:        message,
			Fields:         fields,
		})
		if err == nil {
			return
		}
	}
	log.Printf("cliproxy-antigravity: %s", message)
}
