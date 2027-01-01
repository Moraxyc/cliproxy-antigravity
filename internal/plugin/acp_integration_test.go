package plugin

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/acp"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/agy"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/openai"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

const fakeACPAgy = `#!/bin/sh
if [ "$1" != "acp" ]; then
  if [ "$1" = "models" ]; then
    printf 'gemini-4-hydrogen-xhigh\tGemini 4 Hydrogen (XHigh)\n'
    exit 0
  fi
  exit 1
fi
echo "$$" >> "$ACP_PID_LOG"
session_n=0
prompt_n=0
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  method=$(printf '%s' "$line" | sed -n 's/.*"method":"\([^"]*\)".*/\1/p')
  case "$method" in
    initialize)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id"
      ;;
    session/new)
      session_n=$((session_n + 1))
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sess-%s","configOptions":[{"id":"model","category":"model","options":[{"value":"gemini-4-hydrogen","name":"Gemini 4 Hydrogen"}]}],"models":{"availableModels":[{"modelId":"gemini-4-hydrogen-xhigh","name":"Gemini 4 Hydrogen (XHigh)"},{"modelId":"gemini-4-hydrogen-max","name":"Gemini 4 Hydrogen (Max)"}]}}}\n' "$id" "$session_n"
      ;;
    session/set_model)
      model=$(printf '%s' "$line" | sed -n 's/.*"modelId":"\([^"]*\)".*/\1/p')
      printf '%s\n' "$model" >> "$ACP_MODEL_LOG"
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    session/prompt)
      printf '%s\n' "$line" >> "$ACP_PROMPT_LOG"
      sid=$(printf '%s' "$line" | sed -n 's/.*"sessionId":"\([^"]*\)".*/\1/p')
      if [ -f "$ACP_PROMPT_LOG.replies" ]; then
        prompt_n=$((prompt_n + 1))
        reply=$(sed -n "${prompt_n}p" "$ACP_PROMPT_LOG.replies")
        [ -n "$reply" ] || reply='"STOP"'
        if [ -n "$ACP_TEST_UPDATE" ]; then
          printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"%s","content":{"type":"text","text":"planning"}}}}\n' "$sid" "$ACP_TEST_UPDATE"
        fi
      else
        reply="\"acp ok ($sid)\""
      fi
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":%s}}}}\n' "$sid" "$reply"
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":10,"outputTokens":4,"cachedReadTokens":5,"thoughtTokens":1}}}\n' "$id"
      ;;
    session/close)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    session/resume)
      sid=$(printf '%s' "$line" | sed -n 's/.*"sessionId":"\([^"]*\)".*/\1/p')
      printf '%s\n' "$sid" >> "$ACP_PID_LOG.resume"
      case "$sid" in
        sess-missing) printf '{"jsonrpc":"2.0","id":%s,"error":{"code":-32002,"message":"Resource not found: session"}}\n' "$id" ;;
        *) printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id" ;;
      esac
      ;;
  esac
done
`

func setupFakeACP(t *testing.T) (config.Config, string, string, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("stub agy acp is a shell script")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "agy")
	if err := os.WriteFile(bin, []byte(fakeACPAgy), 0o755); err != nil {
		t.Fatal(err)
	}
	pidLog := filepath.Join(dir, "pids.log")
	modelLog := filepath.Join(dir, "models.log")
	promptLog := filepath.Join(dir, "prompts.log")
	t.Setenv("ACP_PID_LOG", pidLog)
	t.Setenv("ACP_MODEL_LOG", modelLog)
	t.Setenv("ACP_PROMPT_LOG", promptLog)

	useTempModelCache(t)
	cfg := config.Default()
	cfg.BinaryPath = bin
	cfg.Mode = config.ModeACP
	cfg.Workdir = dir
	acp.ResetSessionIndexForTest(t.TempDir())
	acp.ResetQuiesceForTest()
	SetConfig(cfg)
	t.Cleanup(func() {
		acp.CloseAll()
		acp.DropAllConvs()
		acp.ResetQuiesceForTest()
		SetConfig(config.Default())
	})
	return cfg, pidLog, modelLog, promptLog
}

func acpTestTurn(t *testing.T, authMeta map[string]any, messages string) string {
	t.Helper()
	resp, err := ExecuteNonStream(pluginabi.ExecutorRequest{
		Model:        "agy/gemini-4-hydrogen",
		AuthMetadata: authMeta,
		Payload:      []byte(`{"model":"agy/gemini-4-hydrogen","messages":` + messages + `}`),
	})
	if err != nil {
		t.Fatalf("turn failed: %v", err)
	}
	var body map[string]any
	if err := json.Unmarshal(resp.Payload, &body); err != nil {
		t.Fatal(err)
	}
	return body["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["content"].(string)
}

func lastPromptLine(t *testing.T, promptLog string) string {
	t.Helper()
	raw, err := os.ReadFile(promptLog)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	return lines[len(lines)-1]
}

func TestACPResidentExecutionAndSessionReuse(t *testing.T) {
	_, pidLog, modelLog, promptLog := setupFakeACP(t)
	acctHome := t.TempDir()
	signInAccount(t, acctHome, "acp@example.com")
	authMeta := map[string]any{"type": config.ProviderID, "home": acctHome}

	req1 := pluginabi.ExecutorRequest{
		Model:        "agy/gemini-4-hydrogen:xhigh",
		AuthMetadata: authMeta,
		Payload:      []byte(`{"model":"agy/gemini-4-hydrogen:xhigh","messages":[{"role":"user","content":"hello"}]}`),
	}
	resp1, err := ExecuteNonStream(req1)
	if err != nil {
		t.Fatalf("turn 1 failed: %v", err)
	}
	var body1 map[string]any
	if err := json.Unmarshal(resp1.Payload, &body1); err != nil {
		t.Fatal(err)
	}
	content1, _ := body1["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["content"].(string)
	if content1 != "acp ok (sess-2)" {
		t.Fatalf("unexpected turn 1 response: %s", resp1.Payload)
	}
	if _, exists := body1["conversation_id"]; exists {
		t.Fatalf("ACP response must not expose raw session ID as conversation_id: %s", resp1.Payload)
	}
	usage := body1["usage"].(map[string]any)
	if usage["prompt_tokens"] != float64(15) {
		t.Fatalf("prompt_tokens = %v, want 15", usage["prompt_tokens"])
	}

	req2 := pluginabi.ExecutorRequest{
		Model:        "agy/gemini-4-hydrogen:xhigh",
		AuthMetadata: authMeta,
		Payload: []byte(`{"model":"agy/gemini-4-hydrogen:xhigh","messages":[
			{"role":"user","content":"hello"},
			{"role":"assistant","content":"` + content1 + `"},
			{"role":"user","content":"follow up"}
		]}`),
	}
	resp2, err := ExecuteNonStream(req2)
	if err != nil {
		t.Fatalf("turn 2 failed: %v", err)
	}
	var body2 map[string]any
	_ = json.Unmarshal(resp2.Payload, &body2)
	if body2["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["content"] != content1 {
		t.Fatalf("expected %s reuse, got: %s", content1, resp2.Payload)
	}

	pidsRaw, _ := os.ReadFile(pidLog)
	if lines := strings.Fields(string(pidsRaw)); len(lines) != 1 {
		t.Fatalf("expected 1 resident process across turns, got %d (%v)", len(lines), lines)
	}
	modelsRaw, _ := os.ReadFile(modelLog)
	if !strings.Contains(string(modelsRaw), "gemini-4-hydrogen-xhigh") {
		t.Fatalf("expected xhigh model variant selected, got %q", string(modelsRaw))
	}
	promptsRaw, _ := os.ReadFile(promptLog)
	promptLines := strings.Split(strings.TrimSpace(string(promptsRaw)), "\n")
	if len(promptLines) != 2 {
		t.Fatalf("expected 2 prompts, got %d", len(promptLines))
	}
	if strings.Contains(promptLines[1], "hello") {
		t.Fatalf("reused session prompt should only send follow-up turn, got %s", promptLines[1])
	}
}

func TestACPQuiesceAndShutdown(t *testing.T) {
	cfg, pidLog, _, _ := setupFakeACP(t)
	_, release, err := acp.AcquireLease(cfg)
	if err != nil {
		t.Fatal(err)
	}
	release()
	if _, err := os.Stat(pidLog); err != nil {
		t.Fatal(err)
	}
	if _, err := HandleMethod(pluginabi.MethodPluginShutdown, nil); err != nil {
		t.Fatal(err)
	}
	if err := acp.BeginWork(); err == nil {
		t.Fatal("expected ACP work to be rejected after quiesce/shutdown")
	}
}

func TestACPMaxWorkersConfigReloadTrimsIdle(t *testing.T) {
	base, pidLog, _, _ := setupFakeACP(t)
	cfgA := base
	cfgA.AccountHome = t.TempDir()
	cfgB := base
	cfgB.AccountHome = t.TempDir()

	_, relA, err := acp.AcquireLease(cfgA)
	if err != nil {
		t.Fatal(err)
	}
	relA()
	time.Sleep(15 * time.Millisecond)
	_, relB, err := acp.AcquireLease(cfgB)
	if err != nil {
		t.Fatal(err)
	}
	relB()

	// Lowering acp_max_workers to 1 trims the older idle resident (cfgA) without restarting cfgB.
	lowered := base
	lowered.ACPMaxWorkers = 1
	SetConfig(lowered)

	// Acquiring cfgB must reuse its existing resident (no new process PID).
	pidsBefore, _ := os.ReadFile(pidLog)
	_, relB2, err := acp.AcquireLease(cfgB)
	if err != nil {
		t.Fatal(err)
	}
	relB2()
	pidsAfterB, _ := os.ReadFile(pidLog)
	if string(pidsBefore) != string(pidsAfterB) {
		t.Fatalf("expected cfgB resident to be reused after lowering cap; pids before=%q after=%q", pidsBefore, pidsAfterB)
	}

	// Acquiring cfgA must start a new resident because cfgA was evicted.
	_, relA2, err := acp.AcquireLease(cfgA)
	if err != nil {
		t.Fatal(err)
	}
	relA2()
	pidsAfterA, _ := os.ReadFile(pidLog)
	if string(pidsAfterA) == string(pidsAfterB) {
		t.Fatalf("expected evicted cfgA resident to restart on re-acquire; pids=%q", pidsAfterA)
	}
}

func TestReconcileAccountsRetiresDisabledAndLastAccount(t *testing.T) {
	env := newDiscoveryEnv(t)
	a := env.account(t, "acct-a", true)
	b := env.account(t, "acct-b", true)
	env.authFile(t, "a.json", `{"type":"agy","home":"`+a+`"}`)
	env.authFile(t, "b.json", `{"type":"agy","home":"`+b+`"}`)
	mustForAuth(t, "a", a)
	mustForAuth(t, "b", b)

	env.authFile(t, "b.json", `{"type":"agy","disabled":true,"home":"`+b+`"}`)
	ReconcileAccounts()
	homes := agy.CatalogHomesForTest()
	hasA, hasB := false, false
	for _, h := range homes {
		if h == a {
			hasA = true
		}
		if h == b {
			hasB = true
		}
	}
	if !hasA || hasB {
		t.Fatalf("expected only a in catalog after disabling b: hasA=%v hasB=%v", hasA, hasB)
	}

	env.authFile(t, "a.json", `{"type":"agy","disabled":true,"home":"`+a+`"}`)
	ReconcileAccounts()
	if remaining := len(agy.CatalogHomesForTest()); remaining != 0 {
		t.Fatalf("expected 0 catalog entries after disabling last account, got %d", remaining)
	}
}

func TestACPOversizedPromptsAreStaged(t *testing.T) {
	cfg, _, _, promptLog := setupFakeACP(t)
	cfg.Mode = config.ModeACPFat
	cfg.MaxPromptBytes = 4000
	SetConfig(cfg)
	acctHome := t.TempDir()
	signInAccount(t, acctHome, "stage@example.com")
	authMeta := map[string]any{"type": config.ProviderID, "home": acctHome}
	blob := strings.Repeat("y", 6000)

	reply := acpTestTurn(t, authMeta, `[{"role":"user","content":"`+blob+`"}]`)
	first := lastPromptLine(t, promptLog)
	stageRoot := filepath.Join(cfg.Workdir, acp.StageDirName, filepath.Base(acctHome))
	if !strings.Contains(first, "READ THIS FIRST") || !strings.Contains(first, stageRoot) || strings.Contains(first, blob) {
		t.Fatalf("full replay was not staged: %.300s", first)
	}

	acpTestTurn(t, authMeta, `[{"role":"user","content":"`+blob+`"},{"role":"assistant","content":"`+reply+`"},{"role":"user","content":"`+blob+`!"}]`)
	follow := lastPromptLine(t, promptLog)
	if !strings.Contains(follow, "For this turn only") || strings.Contains(follow, blob) {
		t.Fatalf("follow-up was not staged: %.300s", follow)
	}
	if entries, _ := os.ReadDir(stageRoot); len(entries) != 0 {
		t.Fatalf("staged turn directories left behind: %v", entries)
	}
}

func TestACPResumesSavedSessionAfterRestart(t *testing.T) {
	cfg, pidLog, _, promptLog := setupFakeACP(t)
	cfg.Mode = config.ModeACPFat
	SetConfig(cfg)
	acctHome := t.TempDir()
	signInAccount(t, acctHome, "resume@example.com")
	authMeta := map[string]any{"type": config.ProviderID, "home": acctHome}

	reply := acpTestTurn(t, authMeta, `[{"role":"user","content":"hello"}]`)
	acp.CloseAll()
	acp.DropAllConvs()
	acp.ReloadSessionIndexForTest()

	acpTestTurn(t, authMeta, `[{"role":"user","content":"hello"},{"role":"assistant","content":"`+reply+`"},{"role":"user","content":"follow up"}]`)
	resumed, _ := os.ReadFile(pidLog + ".resume")
	wantSession := strings.TrimSuffix(strings.TrimPrefix(reply, "acp ok ("), ")")
	if strings.TrimSpace(string(resumed)) != wantSession {
		t.Fatalf("resumed %q, want %q", resumed, wantSession)
	}
	if last := lastPromptLine(t, promptLog); !strings.Contains(last, `"text":"follow up"`) || strings.Contains(last, "hello") {
		t.Fatalf("resumed turn replayed history: %s", last)
	}
}

func TestACPFailedResumeReplaysInFull(t *testing.T) {
	cfg, pidLog, _, promptLog := setupFakeACP(t)
	cfg.Mode = config.ModeACPFat
	SetConfig(cfg)
	acctHome := t.TempDir()
	signInAccount(t, acctHome, "replay@example.com")
	authMeta := map[string]any{"type": config.ProviderID, "home": acctHome}

	reply := acpTestTurn(t, authMeta, `[{"role":"user","content":"hello"}]`)
	acp.CloseAll()
	acp.DropAllConvs()
	cfg = config.Current()
	cfg.AccountHome = acctHome
	key := acp.ConvKey(
		acp.ConvScope(cfg, agytypes.Options{NativeModel: "gemini-4-hydrogen", ReasoningEffort: "high"}),
		nil,
		[]openai.Message{
			{Role: "user", Content: json.RawMessage(`"hello"`)},
			{Role: "assistant", Content: json.RawMessage(`"` + reply + `"`)},
		},
	)
	acp.SetSavedSessionForTest(key, "sess-missing")

	acpTestTurn(t, authMeta, `[{"role":"user","content":"hello"},{"role":"assistant","content":"`+reply+`"},{"role":"user","content":"follow up"}]`)
	if resumed, _ := os.ReadFile(pidLog + ".resume"); strings.TrimSpace(string(resumed)) != "sess-missing" {
		t.Fatalf("saved session was not tried: %q", resumed)
	}
	if last := lastPromptLine(t, promptLog); !strings.Contains(last, reply) || !strings.Contains(last, "follow up") {
		t.Fatalf("failed resume did not replay the transcript: %s", last)
	}
}

func TestACPWarningBannerQuotaCooldownStreamAndNonStream(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stub agy acp is a shell script")
	}
	useTempModelCache(t)
	dir := t.TempDir()
	bin := filepath.Join(dir, "agy")
	script := `#!/bin/sh
if [ "$1" != "acp" ]; then
  if [ "$1" = "models" ]; then
    printf 'gemini-4-hydrogen-xhigh\tGemini 4 Hydrogen (XHigh)\n'
    exit 0
  fi
  exit 1
fi
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  method=$(printf '%s' "$line" | sed -n 's/.*"method":"\([^"]*\)".*/\1/p')
  case "$method" in
    initialize)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id"
      ;;
    session/new)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sess-quota","models":{"availableModels":[{"modelId":"gemini-4-hydrogen-xhigh","name":"Gemini 4 Hydrogen (XHigh)"}]}}}\n' "$id"
      ;;
    session/set_model)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    session/prompt)
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sess-quota","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"\\n"}}}}\n'
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sess-quota","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"⚠ Individual quota reached. upgrade your subscription to increase your limits. Resets in 1h31m59s.\\n"}}}}\n'
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":10,"outputTokens":0}}}\n' "$id"
      ;;
    session/close)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
  esac
done
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	acp.ResetSessionIndexForTest(t.TempDir())
	acp.ResetQuiesceForTest()
	cfg := config.Default()
	cfg.BinaryPath = bin
	cfg.Mode = config.ModeACP
	cfg.Workdir = dir
	cfg.EnforceLimits = true
	SetConfig(cfg)
	t.Cleanup(func() {
		acp.CloseAll()
		acp.DropAllConvs()
		acp.ResetQuiesceForTest()
		SetConfig(config.Default())
	})

	stubLimits(t, agy.Limits{
		Groups: []agy.LimitGroup{
			{
				Name:        "Gemini Models",
				Description: "Models within this group: Gemini 3.8 Flash, Gemini 4 Hydrogen (XHigh)",
				Buckets:     []agy.LimitBucket{{ID: "gemini-5h", Window: "5h", RemainingFraction: float64Ptr(0.5)}},
			},
			{
				Name:        "Claude + GPT models",
				Description: "Models within this group: Claude Sonnet 4.6",
				Buckets:     []agy.LimitBucket{{ID: "3p-5h", Window: "5h", RemainingFraction: float64Ptr(0.9)}},
			},
		},
	}, nil)

	acctHome := t.TempDir()
	signInAccount(t, acctHome, "quota-acp@example.com")
	authMeta := map[string]any{"type": config.ProviderID, "home": acctHome}

	prevEmit := openai.StreamEmitChunk
	prevClose := openai.StreamClose
	t.Cleanup(func() {
		openai.StreamEmitChunk = prevEmit
		openai.StreamClose = prevClose
	})
	var emitted [][]byte
	var closedErr error
	done := make(chan struct{})
	openai.StreamEmitChunk = func(_ string, payload []byte) error {
		emitted = append(emitted, append([]byte(nil), payload...))
		return nil
	}
	openai.StreamClose = func(_ string, err error) {
		closedErr = err
		close(done)
	}

	streamReq := pluginabi.ExecutorRequest{
		StreamID:     "stream-acp-quota",
		Model:        "agy/gemini-4-hydrogen:xhigh",
		AuthMetadata: authMeta,
		Payload:      []byte(`{"model":"agy/gemini-4-hydrogen:xhigh","stream":true,"messages":[{"role":"user","content":"hi"}]}`),
	}
	streamCfg, err := config.WithAccount(cfg, authMeta)
	if err != nil {
		t.Fatal(err)
	}
	streamOpts, _ := ResolveExecutionOptionsForRequest(streamReq, streamCfg)
	acp.ExecuteStream(streamReq, streamCfg, streamOpts)
	<-done
	if len(emitted) != 0 {
		t.Fatalf("expected zero chunks emitted on ACP quota banner, got %d (%q)", len(emitted), emitted)
	}
	pe := pluginabi.AsError(closedErr)
	if pe.HTTPStatus != http.StatusTooManyRequests || pe.Code != "agy_rate_limit" || !pe.Retryable || pe.RetryAfterSeconds != 5519 {
		t.Fatalf("unexpected ACP stream error: %#v", pe)
	}

	blocked := pluginabi.AsError(agy.CheckModelLimits(streamCfg, "gemini-3.8-flash"))
	if blocked.HTTPStatus != http.StatusTooManyRequests || blocked.Code != "agy_quota_exhausted" || blocked.RetryAfterSeconds <= 5400 {
		t.Fatalf("expected sibling model cooldown after ACP warning, got %#v", blocked)
	}
	if err := agy.CheckModelLimits(streamCfg, "claude-sonnet-4-6"); err != nil {
		t.Fatalf("unrelated quota group must not be blocked, got %v", err)
	}

	_, err = ExecuteNonStream(pluginabi.ExecutorRequest{
		Model:        "agy/gemini-4-hydrogen:xhigh",
		AuthMetadata: authMeta,
		Payload:      []byte(`{"model":"agy/gemini-4-hydrogen:xhigh","messages":[{"role":"user","content":"hi"}]}`),
	})
	peNonStream := pluginabi.AsError(err)
	if peNonStream.HTTPStatus != http.StatusTooManyRequests || peNonStream.RetryAfterSeconds != 5519 {
		t.Fatalf("unexpected non-stream ACP error: %#v", peNonStream)
	}
	if acp.TakeSavedSession(acp.ConvKey(acp.ConvScope(streamCfg, agytypes.Options{NativeModel: "gemini-4-hydrogen", ReasoningEffort: "xhigh"}), nil, []openai.Message{{Role: "user", Content: json.RawMessage(`"hi"`)}})) != "" {
		t.Fatal("failed ACP turn must not be retained in session index")
	}
}

func TestExecuteACPStreamCancelsOnHostContextWait(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stub agy acp is a shell script")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "agy")
	cancelLog := filepath.Join(dir, "cancel.log")
	promptStarted := make(chan struct{})
	script := `#!/bin/sh
if [ "$1" != "acp" ]; then exit 1; fi
pending_id=""
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  method=$(printf '%s' "$line" | sed -n 's/.*"method":"\([^"]*\)".*/\1/p')
  case "$method" in
    initialize)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id"
      ;;
    session/new)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sess-cancel"}}\n' "$id"
      ;;
    session/set_model)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    session/prompt)
      pending_id="$id"
      touch "` + filepath.Join(dir, "prompt-started") + `"
      ;;
    session/cancel)
      printf '%s\n' "$line" >> "` + cancelLog + `"
      if [ -n "$pending_id" ]; then
        printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"cancelled"}}\n' "$pending_id"
        pending_id=""
      fi
      ;;
    session/close)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
  esac
done
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	useTempModelCache(t)
	cfg := config.Default()
	cfg.BinaryPath = bin
	cfg.Mode = config.ModeACPThin
	cfg.Workdir = dir
	cfg.LimitsTracking = false
	acp.ResetSessionIndexForTest(t.TempDir())
	acp.ResetQuiesceForTest()
	SetConfig(cfg)
	t.Cleanup(func() {
		acp.CloseAll()
		SetConfig(config.Default())
	})

	triggerCancel := make(chan struct{})
	var cancelOnce sync.Once
	pluginabi.RegisterHostCaller(pluginTestHostCaller(func(method string, _ any) (json.RawMessage, error) {
		if method == pluginabi.MethodHostContextWait {
			<-triggerCancel
			return json.Marshal(pluginabi.HostContextWaitResponse{Done: true, Reason: "canceled"})
		}
		return json.RawMessage(`{}`), nil
	}))
	prevEmit := openai.StreamEmitChunk
	prevClose := openai.StreamClose
	var closedErr error
	done := make(chan struct{})
	openai.StreamEmitChunk = func(_ string, _ []byte) error { return nil }
	openai.StreamClose = func(_ string, err error) {
		closedErr = err
		close(done)
	}
	t.Cleanup(func() {
		cancelOnce.Do(func() { close(triggerCancel) })
		pluginabi.RegisterHostCaller(nil)
		openai.StreamEmitChunk = prevEmit
		openai.StreamClose = prevClose
	})

	go func() {
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(filepath.Join(dir, "prompt-started")); err == nil {
				close(promptStarted)
				cancelOnce.Do(func() { close(triggerCancel) })
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()

	streamReq := pluginabi.ExecutorRequest{
		StreamID:       "stream-acp-cancel",
		HostCallbackID: "cb-acp-cancel",
		Model:          "agy/default",
		Payload:        []byte(`{"model":"agy/default","stream":true,"messages":[{"role":"user","content":"hi"}]}`),
	}
	acp.ExecuteStream(streamReq, cfg, agytypes.Options{NativeModel: "gemini-4-hydrogen"})
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("ACP ExecuteStream hung after host.context.wait canceled")
	}
	select {
	case <-promptStarted:
	default:
		t.Fatal("session/prompt never started")
	}
	pe := pluginabi.AsError(closedErr)
	if pe.Code != pluginabi.ErrorCodeConnectionLifecycle || pe.HTTPStatus != pluginabi.StatusClientClosedRequest {
		t.Fatalf("got %#v, want %s/%d", pe, pluginabi.ErrorCodeConnectionLifecycle, pluginabi.StatusClientClosedRequest)
	}
	rawCancel, err := os.ReadFile(cancelLog)
	if err != nil || !strings.Contains(string(rawCancel), "session/cancel") {
		t.Fatalf("expected session/cancel notification, got err=%v content=%q", err, string(rawCancel))
	}
}
