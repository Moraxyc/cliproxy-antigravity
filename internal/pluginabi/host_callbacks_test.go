package pluginabi

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"
)

type stubHostCaller struct {
	fn func(method string, payload any) (json.RawMessage, error)
}

func (s stubHostCaller) Call(method string, payload any) (json.RawMessage, error) {
	return s.fn(method, payload)
}

func installStubHostCaller(t *testing.T, fn func(method string, payload any) (json.RawMessage, error)) {
	t.Helper()
	prevCaller := currentHostCaller()
	RegisterHostCaller(stubHostCaller{fn: fn})
	t.Cleanup(func() {
		RegisterHostCaller(prevCaller)
	})
}

func TestWatchHostContextNoopWhenUnavailable(t *testing.T) {
	ctx := context.Background()
	got, stop := WatchHostContext(ctx, "")
	defer stop()
	if got != ctx {
		t.Fatal("empty callbackID must return parent context unchanged")
	}

	prevCaller := currentHostCaller()
	RegisterHostCaller(nil)
	defer RegisterHostCaller(prevCaller)
	gotNoCaller, stopNoCaller := WatchHostContext(ctx, "cb-1")
	defer stopNoCaller()
	if gotNoCaller != ctx {
		t.Fatal("missing host caller must return parent context unchanged")
	}
	if resp, ok, err := HostContextDone("cb-1"); ok || err != nil || resp.Done {
		t.Fatalf("HostContextDone without caller = (%#v, %v, %v)", resp, ok, err)
	}
}

func TestWatchHostContextCancelsAndPreservesCause(t *testing.T) {
	var waitCalls int
	installStubHostCaller(t, func(method string, payload any) (json.RawMessage, error) {
		if method != MethodHostContextWait {
			t.Fatalf("unexpected method %s", method)
		}
		waitCalls++
		if waitCalls == 1 {
			return json.Marshal(HostContextWaitResponse{Done: false, TimedOut: true})
		}
		return json.Marshal(HostContextWaitResponse{Done: true, Reason: "canceled"})
	})

	ctx, stop := WatchHostContext(context.Background(), "cb-cancel")
	defer stop()
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("WatchHostContext did not cancel on host.context.wait done")
	}
	if !errors.Is(ContextErr(ctx), context.Canceled) {
		t.Fatalf("ContextErr = %v, want context.Canceled", ContextErr(ctx))
	}

	installStubHostCaller(t, func(string, any) (json.RawMessage, error) {
		return json.Marshal(HostContextWaitResponse{Done: true, Reason: "deadline_exceeded"})
	})
	dCtx, dStop := WatchHostContext(context.Background(), "cb-deadline")
	defer dStop()
	child, childCancel := context.WithTimeout(dCtx, time.Minute)
	defer childCancel()
	select {
	case <-child.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("deadline_exceeded did not cancel child context")
	}
	if !errors.Is(ContextErr(child), context.DeadlineExceeded) {
		t.Fatalf("ContextErr(child) = %v, want context.DeadlineExceeded", ContextErr(child))
	}
}

func TestHostContextDoneAndHostLog(t *testing.T) {
	var mu sync.Mutex
	var logged HostLogRequest
	installStubHostCaller(t, func(method string, payload any) (json.RawMessage, error) {
		switch method {
		case MethodHostContextDone:
			return json.Marshal(HostContextDoneResponse{Done: true, Reason: "canceled"})
		case MethodHostLog:
			mu.Lock()
			logged = payload.(HostLogRequest)
			mu.Unlock()
			return json.RawMessage(`{}`), nil
		default:
			return nil, errors.New("unexpected method")
		}
	})

	resp, ok, err := HostContextDone("cb-done")
	if err != nil || !ok || !resp.Done || resp.Reason != "canceled" {
		t.Fatalf("HostContextDone = (%#v, %v, %v)", resp, ok, err)
	}

	HostLog("cb-log", "warn", "staged oversized", map[string]any{"prompt_bytes": 42})
	mu.Lock()
	defer mu.Unlock()
	if logged.HostCallbackID != "cb-log" || logged.Level != "warn" || logged.Message != "staged oversized" || logged.Fields["prompt_bytes"] != 42 {
		t.Fatalf("unexpected HostLogRequest: %#v", logged)
	}
}

func TestHostAuthCallbacks(t *testing.T) {
	installStubHostCaller(t, func(method string, payload any) (json.RawMessage, error) {
		switch method {
		case MethodHostAuthList:
			return json.Marshal(HostAuthListResponse{Files: []HostAuthFileEntry{{
				AuthIndex:      "idx-1",
				Name:           "antigravity-a.json",
				Provider:       "agy",
				Email:          "a@example.com",
				Unavailable:    true,
				RecentRequests: []HostRecentRequestEntry{{Time: "15:00-15:10", Success: 3, Failed: 1}},
			}}})
		case MethodHostAuthGet:
			req := payload.(HostAuthGetRequest)
			return json.Marshal(HostAuthGetResponse{AuthIndex: req.AuthIndex, Name: "antigravity-a.json", JSON: json.RawMessage(`{"type":"agy","home":"/accounts/a"}`)})
		case MethodHostAuthGetRuntime:
			req := payload.(HostAuthGetRequest)
			return json.Marshal(HostAuthGetRuntimeResponse{Auth: HostAuthFileEntry{
				AuthIndex:      req.AuthIndex,
				Name:           "antigravity-a.json",
				Status:         "cooldown",
				Unavailable:    true,
				RecentRequests: []HostRecentRequestEntry{{Time: "15:00-15:10", Success: 3, Failed: 1}},
			}})
		case MethodHostAuthSave:
			req := payload.(HostAuthSaveRequest)
			return json.Marshal(HostAuthSaveResponse{Name: req.Name, Path: "/auth/" + req.Name})
		default:
			return nil, errors.New("unexpected method")
		}
	})

	files, err := HostAuthList()
	if err != nil || len(files) != 1 || files[0].AuthIndex != "idx-1" || !files[0].Unavailable ||
		len(files[0].RecentRequests) != 1 || files[0].RecentRequests[0].Time != "15:00-15:10" || files[0].RecentRequests[0].Success != 3 {
		t.Fatalf("HostAuthList = (%#v, %v)", files, err)
	}
	got, err := HostAuthGet("idx-1")
	if err != nil || got.Name != "antigravity-a.json" || !json.Valid(got.JSON) {
		t.Fatalf("HostAuthGet = (%#v, %v)", got, err)
	}
	rt, err := HostAuthGetRuntime("idx-1")
	if err != nil || rt.Status != "cooldown" || !rt.Unavailable ||
		len(rt.RecentRequests) != 1 || rt.RecentRequests[0].Time != "15:00-15:10" || rt.RecentRequests[0].Failed != 1 {
		t.Fatalf("HostAuthGetRuntime = (%#v, %v)", rt, err)
	}
	saved, err := HostAuthSave("antigravity-b.json", json.RawMessage(`{"type":"agy"}`))
	if err != nil || saved.Path != "/auth/antigravity-b.json" {
		t.Fatalf("HostAuthSave = (%#v, %v)", saved, err)
	}
}

func TestHostAuthModelsAndRoutingResetCooldown(t *testing.T) {
	installStubHostCaller(t, func(method string, payload any) (json.RawMessage, error) {
		switch method {
		case MethodHostAuthModels:
			req := payload.(HostAuthModelsRequest)
			return json.Marshal(HostAuthModelsResponse{
				Credentials: []HostAuthModelsEntry{{
					ID:        "auth-1",
					AuthIndex: req.AuthIndex,
					Provider:  "agy",
					Models:    []string{"agy/gemini-4-neon", "agy/claude-opus-5-5"},
				}},
			})
		case MethodHostRoutingResetCooldown:
			req := payload.(HostRoutingResetCooldownRequest)
			return json.Marshal(HostRoutingResetCooldownResponse{
				AuthIndex: req.AuthIndex,
				Models:    []string{"agy/gemini-4-neon"},
			})
		default:
			return nil, errors.New("unexpected method")
		}
	})

	creds, err := HostAuthModels(" idx-1 ")
	if err != nil || len(creds) != 1 || creds[0].AuthIndex != "idx-1" || len(creds[0].Models) != 2 {
		t.Fatalf("HostAuthModels = (%#v, %v)", creds, err)
	}
	reset, err := HostRoutingResetCooldown(" idx-1 ")
	if err != nil || reset.AuthIndex != "idx-1" || len(reset.Models) != 1 || reset.Models[0] != "agy/gemini-4-neon" {
		t.Fatalf("HostRoutingResetCooldown = (%#v, %v)", reset, err)
	}
}

func TestModelInfoSupportsDecisionsJSON(t *testing.T) {
	m := ModelInfo{ID: "agy/gemini-4-neon", ContextLength: 1048576, MaxCompletionTokens: 65536}
	if m.GetSupportsDecisions() {
		t.Fatal("default SupportsDecisions must be false")
	}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if json.Unmarshal(raw, &m) != nil {
		t.Fatal("round-trip failed")
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatal(err)
	}
	if _, exists := obj["supports_decisions"]; exists {
		t.Fatalf("expected supports_decisions to be omitted when false: %s", raw)
	}
	m.SupportsDecisions = true
	if !m.GetSupportsDecisions() {
		t.Fatal("GetSupportsDecisions must return true")
	}
	raw, err = json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatal(err)
	}
	if got, ok := obj["supports_decisions"].(bool); !ok || !got {
		t.Fatalf("expected supports_decisions=true: %s", raw)
	}
}
