package plugin

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agy"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/media"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/openai"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

func stagedRequest(t *testing.T, bytes int) pluginabi.ExecutorRequest {
	t.Helper()
	blob := strings.Repeat("x", bytes)
	payload := []byte(`{"model":"agy/default","messages":[{"role":"user","content":"` + blob + `"}]}`)
	return pluginabi.ExecutorRequest{Model: "agy/default", Payload: payload}
}

func useTempStagingDir(t *testing.T) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "cliproxy-prompts")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	previous := openai.SetStagingDirOverride(dir)
	t.Cleanup(func() { openai.SetStagingDirOverride(previous) })
}

func stagedPathFromHandoff(t *testing.T, handoff string) string {
	t.Helper()
	start := strings.Index(handoff, openai.PromptStagingDir())
	if start < 0 {
		t.Fatalf("handoff does not reference the staging dir: %s", handoff)
	}
	rest := handoff[start:]
	end := strings.IndexAny(rest, " \n")
	if end < 0 {
		end = len(rest)
	}
	return rest[:end]
}

func TestPrepareAgyExecutionStagesOnlyWhenConfigured(t *testing.T) {
	useTempStagingDir(t)
	SetConfig(config.Config{BinaryPath: "agy", MaxPromptBytes: 200000})
	t.Cleanup(func() { SetConfig(config.Default()) })

	run, err := PrepareAgyExecution(stagedRequest(t, 1000))
	if err != nil {
		t.Fatal(err)
	}
	if run.stagedBytes != 0 || run.cleanup != nil {
		t.Fatalf("small request was staged: %d", run.stagedBytes)
	}

	run, err = PrepareAgyExecution(stagedRequest(t, 220000))
	if err != nil {
		t.Fatal(err)
	}
	if run.stagedBytes <= 200000 {
		t.Fatalf("stagedBytes = %d, want the full prompt size", run.stagedBytes)
	}
	if len(run.prompt) > 4096 {
		t.Fatalf("handoff prompt is %d bytes, expected the short wrapper", len(run.prompt))
	}
	path := stagedPathFromHandoff(t, run.prompt)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("staged file missing: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("staged file mode = %04o, want 0600", perm)
	}
	if run.stagedBytes != int(info.Size()) {
		t.Fatalf("stagedBytes = %d, file size = %d", run.stagedBytes, info.Size())
	}
	run.cleanup()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("staged file not removed: %v", err)
	}
	if entries, _ := os.ReadDir(openai.PromptStagingDir()); len(entries) != 0 {
		t.Fatalf("staging root not empty after cleanup: %v", entries)
	}
}

func TestPrepareAgyExecutionStagesByDefaultAndRespectsZeroDisable(t *testing.T) {
	useTempStagingDir(t)
	SetConfig(config.Default())
	t.Cleanup(func() { SetConfig(config.Default()) })

	run, err := PrepareAgyExecution(stagedRequest(t, 220000))
	if err != nil {
		t.Fatal(err)
	}
	if run.cleanup != nil {
		defer run.cleanup()
	}
	if run.stagedBytes <= 200000 || run.promptBytes <= 200000 {
		t.Fatalf("expected default config to stage oversized prompt, got staged=%d prompt=%d", run.stagedBytes, run.promptBytes)
	}

	disabled := config.Default()
	disabled.MaxPromptBytes = 0
	SetConfig(disabled)
	runDisabled, err := PrepareAgyExecution(stagedRequest(t, 220000))
	if err != nil {
		t.Fatal(err)
	}
	if runDisabled.stagedBytes != 0 || runDisabled.cleanup != nil {
		t.Fatalf("max_prompt_bytes=0 still staged a request: %d", runDisabled.stagedBytes)
	}
}

// Issue #106: a staged print turn that agy cancels after soft-denying a native
// Bash call must name the denied tool, not blame the staged file read.
func TestStagedEmptyResponseReportsDeniedNativeTool(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stub is a shell script")
	}
	useTempStagingDir(t)
	bin := filepath.Join(t.TempDir(), "agy")
	script := "#!/bin/sh\ncat >/dev/null 2>&1\nprintf '%s\\n' '{\"status\":\"SUCCESS\",\"response\":\"\",\"denied_actions\":[{\"action\":\"command\",\"display_name\":\"Bash\"}]}'\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	SetConfig(config.Config{BinaryPath: bin, MaxPromptBytes: 4096, MaxPromptAction: config.PromptActionStage})
	t.Cleanup(func() { SetConfig(config.Default()) })

	_, err := ExecuteNonStream(stagedRequest(t, 8000))
	var pe *pluginabi.Error
	if !errors.As(err, &pe) || pe.Code != "empty_assistant_response" || !pe.Retryable {
		t.Fatalf("expected retryable empty_assistant_response, got %#v", err)
	}
	if !strings.Contains(pe.Message, "Bash (command)") || !strings.Contains(pe.Message, "deny_native_tools") {
		t.Fatalf("expected the denied native tool in the message, got %q", pe.Message)
	}
	if strings.Contains(pe.Message, "staged temp file") {
		t.Fatalf("must not blame the staged file read, got %q", pe.Message)
	}
}

func TestStreamEmptyResponseReportsDeniedNativeTool(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stub is a shell script")
	}
	for _, tc := range []struct {
		name   string
		output string
	}{
		{
			name:   "result event",
			output: `{"event":"result","result":{"status":"SUCCESS","response":"","denied_actions":[{"action":"command","display_name":"Bash"}]}}`,
		},
		{
			name:   "legacy wrapperless terminal event",
			output: `{"status":"SUCCESS","response":"","denied_actions":[{"action":"command","display_name":"Bash"}]}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := filepath.Join(t.TempDir(), "agy")
			script := "#!/bin/sh\ncat >/dev/null\ncat <<'NDJSON'\n" + tc.output + "\nNDJSON\n"
			if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			prevEmit, prevClose := openai.StreamEmitChunk, openai.StreamClose
			t.Cleanup(func() { openai.StreamEmitChunk, openai.StreamClose = prevEmit, prevClose })
			openai.StreamEmitChunk = func(string, []byte) error { return nil }
			var closeErr error
			openai.StreamClose = func(_ string, err error) { closeErr = err }
			ExecuteStream(pluginabi.ExecutorRequest{StreamID: "s-denied", Model: "agy/default", Payload: []byte(`{"messages":[{"role":"user","content":"hi"}]}`)}, AgyExecution{
				cfg:         config.Config{BinaryPath: bin, PrintTimeout: "3s"},
				opts:        agytypes.Options{OutputFormat: "stream-json"},
				prompt:      "hi",
				stagedBytes: 9000,
			})
			var pe *pluginabi.Error
			if !errors.As(closeErr, &pe) || pe.Code != "empty_assistant_response" || !strings.Contains(pe.Message, "Bash (command)") || strings.Contains(pe.Message, "staged temp file") {
				t.Fatalf("expected denied-tool diagnosis, got %#v", closeErr)
			}
		})
	}
}

func TestStagedEmptyResponseIncludesRemediationAndPromptHeaders(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stub is a shell script")
	}
	useTempStagingDir(t)
	dir := t.TempDir()
	bin := filepath.Join(dir, "agy")
	script := "#!/bin/sh\ncat >/dev/null 2>&1\nprintf '{\"status\":\"SUCCESS\",\"response\":\"\"}\n'\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	SetConfig(config.Config{BinaryPath: bin, MaxPromptBytes: 4096, MaxPromptAction: config.PromptActionStage})
	t.Cleanup(func() { SetConfig(config.Default()) })

	_, err := ExecuteNonStream(stagedRequest(t, 8000))
	var pe *pluginabi.Error
	if !errors.As(err, &pe) || pe.Code != "empty_assistant_response" {
		t.Fatalf("expected empty_assistant_response, got %#v", err)
	}
	if !strings.Contains(pe.Message, "staging") || !strings.Contains(pe.Message, "max_prompt_bytes: 0") {
		t.Fatalf("expected staged remediation in error message, got %q", pe.Message)
	}
}

func TestPromptForTokenCountUsesFullPromptWhenStaged(t *testing.T) {
	SetConfig(config.Config{BinaryPath: "agy", MaxPromptBytes: 200000})
	t.Cleanup(func() { SetConfig(config.Default()) })
	req := stagedRequest(t, 220000)
	run, err := PrepareAgyExecution(req)
	if err != nil {
		t.Fatal(err)
	}
	if run.cleanup != nil {
		defer run.cleanup()
	}
	full := PromptForTokenCount(req, run)
	if len(full) <= len(run.prompt) {
		t.Fatalf("token count prompt = %d bytes, want the full conversation (%d)", len(full), len(run.prompt))
	}
	if openai.EstimateTokens(full) <= openai.EstimateTokens(run.prompt) {
		t.Fatal("estimated tokens were computed from the handoff")
	}
}

func TestStagedPromptRemovedOnFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stub is a shell script")
	}
	useTempStagingDir(t)
	dir := t.TempDir()
	bin := filepath.Join(dir, "agy")
	marker := filepath.Join(dir, "invoked")
	script := "#!/bin/sh\ncat >/dev/null 2>&1\ntouch " + marker + "\nexit 1\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	SetConfig(config.Config{BinaryPath: bin, MaxPromptBytes: 4096})
	t.Cleanup(func() { SetConfig(config.Default()) })

	req := stagedRequest(t, 8000)
	prepared, err := PrepareAgyExecution(req)
	if err != nil {
		t.Fatal(err)
	}
	if prepared.stagedBytes == 0 {
		t.Fatal("request was not staged, so this test would not exercise cleanup")
	}
	prepared.cleanup()

	if _, err := ExecuteNonStream(req); err == nil {
		t.Fatal("expected the stubbed agy failure to surface")
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("stub agy was not invoked: %v", err)
	}
	if entries, _ := os.ReadDir(openai.PromptStagingDir()); len(entries) != 0 {
		t.Fatalf("staged file leaked after a failed turn: %v", entries)
	}
}

func TestMaxPromptActionErrorReturns413WithoutStaging(t *testing.T) {
	useTempStagingDir(t)
	SetConfig(config.Config{BinaryPath: "agy", MaxPromptBytes: 20000, MaxPromptAction: config.PromptActionError})
	t.Cleanup(func() { SetConfig(config.Default()) })

	req := stagedRequest(t, 40000)
	_, err := PrepareAgyExecution(req)
	var pe *pluginabi.Error
	if !errors.As(err, &pe) || pe.HTTPStatus != http.StatusRequestEntityTooLarge || pe.Code != pluginabi.ErrorCodeRequestScoped || pe.Retryable {
		t.Fatalf("expected non-retryable 413 %s, got %#v", pluginabi.ErrorCodeRequestScoped, err)
	}
	if entries, _ := os.ReadDir(openai.PromptStagingDir()); len(entries) != 0 {
		t.Fatalf("error action wrote a staging file: %v", entries)
	}

	body, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := HandleMethod(pluginabi.MethodExecutorCountTokens, body)
	if err != nil {
		t.Fatalf("count_tokens failed under max_prompt_action=error: %v", err)
	}
	var env struct {
		OK     bool `json:"ok"`
		Result struct {
			Payload []byte `json:"Payload"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &env); err != nil || !env.OK {
		t.Fatalf("unexpected count_tokens envelope: %s (%v)", raw, err)
	}
	var tok struct {
		TotalTokens int `json:"total_tokens"`
	}
	if err := json.Unmarshal(env.Result.Payload, &tok); err != nil {
		t.Fatal(err)
	}
	if tok.TotalTokens < 5000 {
		t.Fatalf("expected full-prompt token count >= 5000, got %d", tok.TotalTokens)
	}
}

func TestPromptForTokenCountUsesFullPromptOnManagedResumeAndHandoff(t *testing.T) {
	useTempStagingDir(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	SetConfig(config.Config{BinaryPath: "agy", MaxPromptBytes: 20000})
	t.Cleanup(func() { SetConfig(config.Default()) })

	origDir := t.TempDir()
	handoffHome := t.TempDir()
	convID := ConversationRef{NativeID: "native-123", Home: config.SessionHome(origDir), Managed: true}.ClientID()
	if convID == "" {
		t.Fatal("failed to mint conversation ID")
	}

	blob := strings.Repeat("b", 30000)
	payload := []byte(`{"model":"agy/default","conversation_id":"` + convID + `","messages":[{"role":"user","content":"earlier"},{"role":"assistant","content":"ok"},{"role":"user","content":"` + blob + `"}]}`)

	resumeReq := pluginabi.ExecutorRequest{
		Model:        "agy/default",
		AuthID:       "auth-1",
		AuthMetadata: map[string]any{"home": origDir},
		Payload:      payload,
	}

	run, err := PrepareAgyExecution(resumeReq)
	if err != nil {
		t.Fatal(err)
	}
	if run.cleanup != nil {
		defer run.cleanup()
	}
	if run.stagedBytes == 0 {
		t.Fatal("expected resume request to be staged")
	}
	full := PromptForTokenCount(resumeReq, run)
	if len(full) <= len(run.prompt) || !strings.Contains(full, blob) {
		t.Fatalf("resume PromptForTokenCount returned %d bytes instead of full prompt", len(full))
	}

	earlyPayload := []byte(`{"model":"agy/default","conversation_id":"` + convID + `","messages":[{"role":"user","content":"` + blob + `"},{"role":"assistant","content":"ok"},{"role":"user","content":"next"}]}`)
	earlyResumeReq := pluginabi.ExecutorRequest{
		Model:        "agy/default",
		AuthID:       "auth-1",
		AuthMetadata: map[string]any{"home": origDir},
		Payload:      earlyPayload,
	}
	earlyRun, err := PrepareAgyExecution(earlyResumeReq)
	if err != nil {
		t.Fatal(err)
	}
	if earlyRun.stagedBytes != 0 {
		t.Fatalf("short follow-up on native resume should not stage, got %d", earlyRun.stagedBytes)
	}
	earlyCountPrompt := PromptForTokenCount(earlyResumeReq, earlyRun)
	if !strings.Contains(earlyCountPrompt, blob) {
		t.Fatalf("expected native-resume count_tokens prompt to include earlier history, got %d bytes", len(earlyCountPrompt))
	}
	earlyBody, err := json.Marshal(earlyResumeReq)
	if err != nil {
		t.Fatal(err)
	}
	earlyRaw, err := HandleMethod(pluginabi.MethodExecutorCountTokens, earlyBody)
	if err != nil {
		t.Fatalf("count_tokens failed on native resume: %v", err)
	}
	var earlyEnv struct {
		OK     bool `json:"ok"`
		Result struct {
			Payload []byte `json:"Payload"`
		} `json:"result"`
	}
	if err := json.Unmarshal(earlyRaw, &earlyEnv); err != nil || !earlyEnv.OK {
		t.Fatalf("unexpected count_tokens envelope: %s (%v)", earlyRaw, err)
	}
	var earlyTok struct {
		TotalTokens int `json:"total_tokens"`
	}
	if err := json.Unmarshal(earlyEnv.Result.Payload, &earlyTok); err != nil {
		t.Fatal(err)
	}
	if earlyTok.TotalTokens < 7000 {
		t.Fatalf("expected count_tokens on native resume with 30KB earlier history >= 7000, got %d", earlyTok.TotalTokens)
	}

	headers := http.Header{}
	headers.Set(agytypes.HandoffHeader, "true")
	handoffReq := pluginabi.ExecutorRequest{
		Model:        "agy/default",
		AuthID:       "auth-2",
		AuthMetadata: map[string]any{"home": handoffHome},
		Headers:      headers,
		Payload:      payload,
	}
	handoffRun, err := PrepareAgyExecution(handoffReq)
	if err != nil {
		t.Fatal(err)
	}
	if handoffRun.cleanup != nil {
		defer handoffRun.cleanup()
	}
	if handoffRun.stagedBytes == 0 {
		t.Fatal("expected handoff request to be staged")
	}
	fullHandoff := PromptForTokenCount(handoffReq, handoffRun)
	if len(fullHandoff) <= len(handoffRun.prompt) || !strings.Contains(fullHandoff, blob) {
		t.Fatalf("handoff PromptForTokenCount returned %d bytes instead of full prompt", len(fullHandoff))
	}
}

func TestExecuteStreamKillsSilentAgyOnKeepaliveError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stub is a shell script")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "agy")
	script := "#!/bin/sh\ncat >/dev/null 2>&1\nprintf '{\"event\":\"init\",\"conversation_id\":\"c1\"}\n'\nsleep 30\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	prevInterval := config.StreamKeepaliveOverride
	prevEmit := openai.StreamEmitChunk
	prevClose := openai.StreamClose
	config.StreamKeepaliveOverride = 10 * time.Millisecond
	t.Cleanup(func() {
		config.StreamKeepaliveOverride = prevInterval
		openai.StreamEmitChunk = prevEmit
		openai.StreamClose = prevClose
	})

	emitErr := errors.New("client disconnected")
	var closedErr error
	var mu sync.Mutex
	openai.StreamEmitChunk = func(_ string, _ []byte) error {
		return emitErr
	}
	openai.StreamClose = func(_ string, err error) {
		mu.Lock()
		closedErr = err
		mu.Unlock()
	}

	run := AgyExecution{
		cfg:    config.Config{BinaryPath: bin, PrintTimeout: "30s"},
		opts:   agytypes.Options{OutputFormat: "stream-json"},
		prompt: "hi",
	}
	req := pluginabi.ExecutorRequest{StreamID: "s-keepalive-err", Model: "agy/default"}

	done := make(chan struct{})
	go func() {
		ExecuteStream(req, run)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("ExecuteStream hung after keepalive emission failed")
	}

	mu.Lock()
	defer mu.Unlock()
	if !errors.Is(closedErr, emitErr) {
		t.Fatalf("expected stream to close with %v, got %v", emitErr, closedErr)
	}
}

type pluginTestHostCaller func(method string, payload any) (json.RawMessage, error)

func (f pluginTestHostCaller) Call(method string, payload any) (json.RawMessage, error) {
	return f(method, payload)
}

func TestExecuteStreamCancelsSilentAgyOnHostContextWait(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stub is a shell script")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "agy")
	script := "#!/bin/sh\ncat >/dev/null 2>&1\nprintf '{\"event\":\"init\",\"conversation_id\":\"c1\"}\n'\nsleep 30\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	prevEmit := openai.StreamEmitChunk
	prevClose := openai.StreamClose
	triggerCancel := make(chan struct{})
	var cancelOnce sync.Once
	var logged []pluginabi.HostLogRequest
	var mu sync.Mutex
	pluginabi.RegisterHostCaller(pluginTestHostCaller(func(method string, payload any) (json.RawMessage, error) {
		switch method {
		case pluginabi.MethodHostContextWait:
			<-triggerCancel
			return json.Marshal(pluginabi.HostContextWaitResponse{Done: true, Reason: "canceled"})
		case pluginabi.MethodHostLog:
			if req, ok := payload.(pluginabi.HostLogRequest); ok {
				mu.Lock()
				logged = append(logged, req)
				mu.Unlock()
			}
			return json.RawMessage(`{}`), nil
		default:
			return json.RawMessage(`{}`), nil
		}
	}))
	t.Cleanup(func() {
		cancelOnce.Do(func() { close(triggerCancel) })
		pluginabi.RegisterHostCaller(nil)
		openai.StreamEmitChunk = prevEmit
		openai.StreamClose = prevClose
	})

	var closedErr error
	openai.StreamEmitChunk = func(_ string, _ []byte) error { return nil }
	openai.StreamClose = func(_ string, err error) {
		mu.Lock()
		closedErr = err
		mu.Unlock()
	}

	useTempStagingDir(t)
	cfg := config.Default()
	cfg.BinaryPath = bin
	cfg.PrintTimeout = "30s"
	cfg.Workdir = dir
	cfg.MaxPromptBytes = 10
	SetConfig(cfg)
	t.Cleanup(func() { SetConfig(config.Default()) })
	req := pluginabi.ExecutorRequest{
		StreamID:       "s-host-cancel",
		HostCallbackID: "cb-print-cancel",
		Model:          "agy/default",
		Payload:        []byte(`{"model":"agy/default","messages":[{"role":"user","content":"0123456789abcdef"}]}`),
	}
	run, err := PrepareAgyExecutionWithContext(context.Background(), req, false, true)
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	go func() {
		ExecuteStream(req, run)
		close(done)
	}()
	time.AfterFunc(40*time.Millisecond, func() { cancelOnce.Do(func() { close(triggerCancel) }) })

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("ExecuteStream hung after host.context.wait canceled")
	}

	mu.Lock()
	defer mu.Unlock()
	pe := pluginabi.AsError(closedErr)
	if pe.Code != pluginabi.ErrorCodeConnectionLifecycle || pe.HTTPStatus != pluginabi.StatusClientClosedRequest {
		t.Fatalf("got %#v, want %s/%d", pe, pluginabi.ErrorCodeConnectionLifecycle, pluginabi.StatusClientClosedRequest)
	}
	if len(logged) == 0 || logged[0].HostCallbackID != "cb-print-cancel" {
		t.Fatalf("expected host.log for staged prompt with callback ID, got %#v", logged)
	}
}

func TestMethodExecutorExecuteStreamCancelsDiscoveryOnHostContextWait(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stub is a shell script")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "agy")
	script := "#!/bin/sh\nif [ \"$1\" = \"models\" ]; then\n  sleep 10\n  exit 0\nfi\nexit 1\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	prevCache := agy.ModelCacheDirOverride
	agy.ModelCacheDirOverride = t.TempDir()
	t.Cleanup(func() { agy.ModelCacheDirOverride = prevCache })

	triggerCancel := make(chan struct{})
	var cancelOnce sync.Once
	pluginabi.RegisterHostCaller(pluginTestHostCaller(func(method string, _ any) (json.RawMessage, error) {
		if method == pluginabi.MethodHostContextWait {
			<-triggerCancel
			return json.Marshal(pluginabi.HostContextWaitResponse{Done: true, Reason: "canceled"})
		}
		return json.RawMessage(`{}`), nil
	}))
	t.Cleanup(func() {
		cancelOnce.Do(func() { close(triggerCancel) })
		pluginabi.RegisterHostCaller(nil)
	})

	cfg := config.Default()
	cfg.BinaryPath = bin
	cfg.Workdir = dir
	SetConfig(cfg)
	t.Cleanup(func() { SetConfig(config.Default()) })
	agy.InvalidateModels()
	t.Cleanup(agy.InvalidateModels)

	reqBytes, _ := json.Marshal(pluginabi.ExecutorRequest{
		StreamID:       "s-discovery-cancel",
		HostCallbackID: "cb-discovery-cancel",
		Model:          "agy/gemini-4-hydrogen",
		Payload:        []byte(`{"model":"agy/gemini-4-hydrogen","messages":[{"role":"user","content":"hi"}]}`),
	})

	time.AfterFunc(40*time.Millisecond, func() { cancelOnce.Do(func() { close(triggerCancel) }) })
	start := time.Now()
	_, err := HandleMethod(pluginabi.MethodExecutorExecuteStream, reqBytes)
	if elapsed := time.Since(start); elapsed >= 2*time.Second {
		t.Fatalf("MethodExecutorExecuteStream waited %v instead of canceling discovery", elapsed)
	}
	pe := pluginabi.AsError(err)
	if pe.Code != pluginabi.ErrorCodeConnectionLifecycle || pe.HTTPStatus != pluginabi.StatusClientClosedRequest {
		t.Fatalf("got %#v, want %s/%d", pe, pluginabi.ErrorCodeConnectionLifecycle, pluginabi.StatusClientClosedRequest)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestOversizedPrintMediaStagesOnceAndReleasesRefs(t *testing.T) {
	useTempStagingDir(t)
	workdir := t.TempDir()
	cfg := config.Default()
	cfg.Workdir = workdir
	cfg.MaxPromptBytes = 100
	cfg.MaxPromptAction = config.PromptActionStage
	SetConfig(cfg)
	t.Cleanup(func() { SetConfig(config.Default()) })

	fetches := 0
	prevClient := media.RemoteFetchClientOverride
	media.RemoteFetchClientOverride = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			fetches++
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"video/mp4"}},
				Body:       io.NopCloser(strings.NewReader("\x00\x00\x00\x18ftypmp42")),
			}, nil
		}),
	}
	t.Cleanup(func() { media.RemoteFetchClientOverride = prevClient })

	beforeRefs := media.ActiveMediaRefCount()
	filler := strings.Repeat("a", 200)
	audio := base64.StdEncoding.EncodeToString([]byte("RIFF\x00\x00\x00\x00WAVEfmt "))
	payload := []byte(`{"model":"agy/default","messages":[{"role":"user","content":[{"type":"text","text":"` + filler + `"},{"type":"video_url","video_url":{"url":"https://cdn.example.com/clip.mp4"}},{"type":"input_audio","input_audio":{"data":"` + audio + `","format":"wav"}}]}]}`)

	request := pluginabi.ExecutorRequest{Model: "agy/default", Payload: payload}
	preview, err := PrepareAgyExecutionWithOptions(request, false, false)
	if err != nil || fetches != 0 || preview.cleanup != nil || media.ActiveMediaRefCount() != beforeRefs || !strings.Contains(preview.fullPrompt, filler) {
		t.Fatalf("preview fetched %d times, refs=%d, err=%v", fetches, media.ActiveMediaRefCount(), err)
	}
	if _, err := os.Stat(filepath.Join(workdir, media.MediaDirName)); !os.IsNotExist(err) {
		t.Fatalf("preview touched media cache: %v", err)
	}

	run, err := PrepareAgyExecutionWithOptions(request, false, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if run.cleanup != nil {
			run.cleanup()
		}
	})
	if fetches != 1 {
		t.Fatalf("remote attachment fetched %d times, want 1 (must not re-render oversized prompt)", fetches)
	}
	if run.stagedBytes == 0 {
		t.Fatal("expected oversized print media prompt to be staged")
	}
	if !strings.Contains(run.prompt, "Allowed attachment paths (and no others):") {
		t.Fatalf("outer handoff prompt must permit reading staged media attachments:\n%s", run.prompt)
	}
	if got := media.ActiveMediaRefCount(); got != beforeRefs+2 {
		t.Fatalf("ActiveMediaRefCount before cleanup = %d, want %d", got, beforeRefs+2)
	}

	// Verify the staged prompt file on disk carries the staged+media policy and @path mentions.
	idx := strings.Index(run.prompt, "stored in the file ")
	if idx < 0 {
		t.Fatalf("could not locate staged path in handoff prompt: %s", run.prompt)
	}
	rest := run.prompt[idx+len("stored in the file "):]
	stagedPath := strings.TrimSpace(strings.SplitN(rest, " .", 2)[0])
	stagedRaw, err := os.ReadFile(stagedPath)
	if err != nil {
		t.Fatalf("reading staged prompt %q: %v", stagedPath, err)
	}
	stagedText := string(stagedRaw)
	if !strings.Contains(stagedText, openai.BridgeReadPolicyStagedMedia) {
		t.Fatalf("staged file missing BridgeReadPolicyStagedMedia:\n%s", stagedText)
	}
	if !strings.Contains(stagedText, "[Attached video]\n@") || !strings.Contains(stagedText, "[Attached audio]\n@") {
		t.Fatalf("staged file missing media @path mentions:\n%s", stagedText)
	}

	allowed := "Allowed attachment paths (and no others):\n"
	for _, line := range strings.Split(stagedText, "\n") {
		if path, ok := strings.CutPrefix(line, "@"); ok {
			allowed += fmt.Sprintf("- %q\n", path)
		}
	}
	if !strings.Contains(run.prompt, allowed) || strings.Count(allowed, "\n") != 3 {
		t.Fatalf("incorrect attachment allowlist: %s", run.prompt)
	}
	run.cleanup()
	run.cleanup = nil
	if got := media.ActiveMediaRefCount(); got != beforeRefs {
		t.Fatalf("ActiveMediaRefCount after cleanup = %d, want %d", got, beforeRefs)
	}
	if _, err := os.Stat(stagedPath); !os.IsNotExist(err) {
		t.Fatalf("staged prompt file was not removed by cleanup: err=%v", err)
	}
}

func TestExecuteStreamReconcilesTerminalResponse(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stub is a shell script")
	}
	const wrapper = `<function_calls><invoke name="sample"></invoke></function_calls>`
	const prefix = `<function_calls>`
	const rejected = wrapper + "\nA plain note."
	const parameter = `<function_calls><invoke name="sample"><parameter name="label">`
	const parameterEnd = `</parameter></invoke></function_calls>`
	const toolPayload = `{"tools":[{"type":"function","function":{"name":"sample","parameters":{"properties":{"label":{"type":"string"}}}}}]}`
	for _, tt := range []struct {
		name, delta, final, content string
		calls                       int
	}{
		{name: "sent prose cannot become a call", delta: "A plain note.", final: wrapper, content: "A plain note."},
		{name: "held delta disagrees with final call", delta: prefix + " ", final: wrapper, content: wrapper},
		{name: "final completes held call", delta: prefix, final: wrapper, calls: 1},
		{name: "final trims leading whitespace from held prefix", delta: " \n" + prefix, final: wrapper, calls: 1},
		{name: "final trims outer whitespace from complete held call", delta: "\n" + wrapper + "\r\n", final: wrapper, calls: 1},
		{name: "final changes whitespace inside held parameter", delta: parameter + "note ", final: parameter + "note" + parameterEnd, content: parameter + "note" + parameterEnd},
		{name: "final only call", final: wrapper, calls: 1},
		{name: "final only prose", final: "A plain note.", content: "A plain note."},
		{name: "blank final falls back to delta call", delta: wrapper, final: " \n", calls: 1},
		{name: "blank final falls back to sent prose", delta: "A plain note.", final: " \n", content: "A plain note."},
		{name: "held wrapper rejected by final suffix", delta: wrapper, final: rejected, content: rejected},
		{name: "held prefix replaced by terminal text", delta: prefix, final: "A plain note.", content: "A plain note."},
		{name: "sent prose extended by final suffix", delta: "A plain", final: "A plain note.", content: "A plain note."},
		{name: "sent prose not repeated", delta: "A plain note.", final: "A plain note.", content: "A plain note."},
	} {
		t.Run(tt.name, func(t *testing.T) {
			bin := filepath.Join(t.TempDir(), "agy")
			delta, err := json.Marshal(map[string]any{"event": "step_update", "step_update": map[string]any{"step_type": "agent_response", "text_delta": tt.delta}})
			if err != nil {
				t.Fatal(err)
			}
			result, err := json.Marshal(map[string]any{"event": "result", "result": agytypes.Result{Status: "SUCCESS", Response: tt.final}})
			if err != nil {
				t.Fatal(err)
			}
			script := "#!/bin/sh\ncat >/dev/null\ncat <<'NDJSON'\n" + string(delta) + "\n" + string(result) + "\nNDJSON\n"
			if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			prevEmit, prevClose := openai.StreamEmitChunk, openai.StreamClose
			t.Cleanup(func() { openai.StreamEmitChunk, openai.StreamClose = prevEmit, prevClose })
			var content strings.Builder
			var calls int
			var finish string
			var closed bool
			var closeErr error
			openai.StreamEmitChunk = func(_ string, raw []byte) error {
				payload := strings.TrimSpace(strings.TrimPrefix(string(raw), "data: "))
				if payload == "[DONE]" {
					return nil
				}
				var chunk struct {
					Choices []struct {
						Delta struct {
							Content   string            `json:"content"`
							ToolCalls []openai.ToolCall `json:"tool_calls"`
						} `json:"delta"`
						Finish string `json:"finish_reason"`
					} `json:"choices"`
				}
				if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
					return err
				}
				for _, choice := range chunk.Choices {
					content.WriteString(choice.Delta.Content)
					calls += len(choice.Delta.ToolCalls)
					if choice.Finish != "" {
						finish = choice.Finish
					}
				}
				return nil
			}
			openai.StreamClose = func(_ string, err error) { closed, closeErr = true, err }
			ExecuteStream(pluginabi.ExecutorRequest{StreamID: "s-terminal", Model: "agy/default", Payload: []byte(toolPayload)}, AgyExecution{
				cfg:    config.Config{BinaryPath: bin, PrintTimeout: "3s"},
				opts:   agytypes.Options{HasTools: true, OutputFormat: "stream-json"},
				prompt: "hi",
			})
			wantFinish := "stop"
			if tt.calls > 0 {
				wantFinish = "tool_calls"
			}
			if !closed || closeErr != nil || content.String() != tt.content || calls != tt.calls || finish != wantFinish {
				t.Fatalf("closed=%v err=%v: got content=%q calls=%d finish=%q; want content=%q calls=%d finish=%q", closed, closeErr, content.String(), calls, finish, tt.content, tt.calls, wantFinish)
			}
		})
	}
}
