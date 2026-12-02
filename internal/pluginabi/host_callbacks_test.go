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
	prevSchema := NegotiatedSchemaVersion()
	RegisterHostCaller(stubHostCaller{fn: fn})
	SetNegotiatedSchemaVersion(11)
	t.Cleanup(func() {
		RegisterHostCaller(prevCaller)
		SetNegotiatedSchemaVersion(prevSchema)
	})
}

func TestWatchHostContextNoopWhenUnavailable(t *testing.T) {
	ctx := context.Background()
	got, stop := WatchHostContext(ctx, "")
	defer stop()
	if got != ctx {
		t.Fatal("empty callbackID must return parent context unchanged")
	}

	called := false
	installStubHostCaller(t, func(method string, _ any) (json.RawMessage, error) {
		called = true
		return json.RawMessage(`{}`), nil
	})
	SetNegotiatedSchemaVersion(6)
	got6, stop6 := WatchHostContext(ctx, "cb-1")
	defer stop6()
	if got6 != ctx {
		t.Fatal("schema < 11 must not start host.context.wait")
	}
	if resp, ok, err := HostContextDone("cb-1"); ok || err != nil || resp.Done {
		t.Fatalf("HostContextDone under schema 6 = (%#v, %v, %v)", resp, ok, err)
	}
	if called {
		t.Fatal("host caller must not be invoked when schema < 11")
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
