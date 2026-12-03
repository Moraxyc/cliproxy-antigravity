package pluginabi

import (
	"context"
	"encoding/json"
	"log"
	"strings"
)

// HasHostCaller reports whether the C-ABI host callback bridge is registered.
func HasHostCaller() bool {
	return currentHostCaller() != nil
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

// HostContextDone queries the host once to see whether callbackID has been canceled or closed.
func HostContextDone(callbackID string) (HostContextDoneResponse, bool, error) {
	callbackID = strings.TrimSpace(callbackID)
	if callbackID == "" || !HasHostCaller() {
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
// ID or host caller is available.
func WatchHostContext(parent context.Context, callbackID string) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	callbackID = strings.TrimSpace(callbackID)
	if callbackID == "" || !HasHostCaller() {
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
	if callbackID != "" && HasHostCaller() {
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

// HostAuthList returns all credential entries known to the host auth manager.
func HostAuthList() ([]HostAuthFileEntry, error) {
	raw, err := CallHost(MethodHostAuthList, struct{}{})
	if err != nil {
		return nil, err
	}
	var resp HostAuthListResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, err
	}
	return resp.Files, nil
}

// HostAuthGet returns the physical credential JSON for authIndex.
func HostAuthGet(authIndex string) (HostAuthGetResponse, error) {
	raw, err := CallHost(MethodHostAuthGet, HostAuthGetRequest{AuthIndex: authIndex})
	if err != nil {
		return HostAuthGetResponse{}, err
	}
	var resp HostAuthGetResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return HostAuthGetResponse{}, err
	}
	return resp, nil
}

// HostAuthGetRuntime returns the live runtime credential entry for authIndex.
func HostAuthGetRuntime(authIndex string) (HostAuthFileEntry, error) {
	raw, err := CallHost(MethodHostAuthGetRuntime, HostAuthGetRequest{AuthIndex: authIndex})
	if err != nil {
		return HostAuthFileEntry{}, err
	}
	var resp HostAuthGetRuntimeResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return HostAuthFileEntry{}, err
	}
	return resp.Auth, nil
}

// HostAuthSave asks the host to persist credential JSON to its auth directory and
// register/update the record in the host auth manager.
func HostAuthSave(name string, rawJSON json.RawMessage) (HostAuthSaveResponse, error) {
	raw, err := CallHost(MethodHostAuthSave, HostAuthSaveRequest{Name: name, JSON: rawJSON})
	if err != nil {
		return HostAuthSaveResponse{}, err
	}
	var resp HostAuthSaveResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return HostAuthSaveResponse{}, err
	}
	return resp, nil
}

// HostAuthModels returns the models registered in the host global registry for
// authIndex, or for all credentials when authIndex is empty.
func HostAuthModels(authIndex string) ([]HostAuthModelsEntry, error) {
	raw, err := CallHost(MethodHostAuthModels, HostAuthModelsRequest{AuthIndex: strings.TrimSpace(authIndex)})
	if err != nil {
		return nil, err
	}
	var resp HostAuthModelsResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, err
	}
	return resp.Credentials, nil
}

// HostRoutingResetCooldown asks the host to clear quota and cooldown routing state
// for authIndex without modifying token files.
func HostRoutingResetCooldown(authIndex string) (HostRoutingResetCooldownResponse, error) {
	raw, err := CallHost(MethodHostRoutingResetCooldown, HostRoutingResetCooldownRequest{AuthIndex: strings.TrimSpace(authIndex)})
	if err != nil {
		return HostRoutingResetCooldownResponse{}, err
	}
	var resp HostRoutingResetCooldownResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return HostRoutingResetCooldownResponse{}, err
	}
	return resp, nil
}
