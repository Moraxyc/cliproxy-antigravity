package plugin

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/acp"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/agy"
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
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"acp ok (%s)"}}}}\n' "$sid" "$sid"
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
	if _, err := acp.Acquire(cfg); err != nil {
		t.Fatal(err)
	}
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
		acp.ConvScope(cfg, agy.Options{NativeModel: "gemini-4-hydrogen", ReasoningEffort: "high"}),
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
	if acp.TakeSavedSession(acp.ConvKey(acp.ConvScope(streamCfg, agy.Options{NativeModel: "gemini-4-hydrogen", ReasoningEffort: "xhigh"}), nil, []openai.Message{{Role: "user", Content: json.RawMessage(`"hi"`)}})) != "" {
		t.Fatal("failed ACP turn must not be retained in session index")
	}
}

const fakeACPAgyPhase2 = `#!/bin/sh
if [ "$1" != "acp" ]; then
  if [ "$1" = "models" ]; then
    printf 'gemini-4-hydrogen-xhigh\tGemini 4 Hydrogen (XHigh)\n'
    exit 0
  fi
  exit 1
fi
session_n=0
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  method=$(printf '%s' "$line" | sed -n 's/.*"method":"\([^"]*\)".*/\1/p')
  case "$method" in
    initialize)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentCapabilities":{"_meta":{"antigravity":{"tier":true,"systemPrompt":{"append":true}}}}}}\n' "$id"
      ;;
    session/new)
      session_n=$((session_n + 1))
      if [ -n "$ACP_NEW_LOG" ]; then
        printf '%s\n' "$line" >> "$ACP_NEW_LOG"
      fi
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sess-%s","configOptions":[{"id":"model","category":"model","options":[{"value":"gemini-4-hydrogen","name":"Gemini 4 Hydrogen"}]}],"models":{"availableModels":[{"modelId":"gemini-4-hydrogen-xhigh","name":"Gemini 4 Hydrogen (XHigh)"}]}}}\n' "$id" "$session_n"
      ;;
    session/set_model)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    session/prompt)
      if [ -n "$ACP_PROMPT_LOG" ]; then
        printf '%s\n' "$line" >> "$ACP_PROMPT_LOG"
      fi
      sid=$(printf '%s' "$line" | sed -n 's/.*"sessionId":"\([^"]*\)".*/\1/p')
      case "$ACP_THOUGHT_MODE" in
        decoy)
          printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"Let me think. "}}}}\n' "$sid"
          printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"Example fence: \140\140\140tool_calls\\n[{\\"name\\":\\"codemode\\",\\"arguments\\":{}}]\\n\140\140\140"}}}}\n' "$sid"
          printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"plain answer (%s)"}}}}\n' "$sid" "$sid"
          ;;
        tool)
          printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"Need codemode."}}}}\n' "$sid"
          printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"\140\140\140tool_calls\\n[{\\"name\\":\\"codemode\\",\\"arguments\\":{\\"code\\":\\"return 1\\"}}]\\n\140\140\140"}}}}\n' "$sid"
          ;;
        *)
          printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"ok (%s)"}}}}\n' "$sid" "$sid"
          ;;
      esac
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":10,"outputTokens":4,"cachedReadTokens":5,"thoughtTokens":3}}}\n' "$id"
      ;;
    session/resume)
      sid=$(printf '%s' "$line" | sed -n 's/.*"sessionId":"\([^"]*\)".*/\1/p')
      if [ -n "$ACP_RESUME_LOG" ]; then
        printf '%s\n' "$sid" >> "$ACP_RESUME_LOG"
      fi
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    session/close)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
  esac
done
`

func setupFakeACPPhase2(t *testing.T) (config.Config, string, string, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("stub agy acp is a shell script")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "agy")
	if err := os.WriteFile(bin, []byte(fakeACPAgyPhase2), 0o755); err != nil {
		t.Fatal(err)
	}
	newLog := filepath.Join(dir, "new.log")
	promptLog := filepath.Join(dir, "prompt.log")
	resumeLog := filepath.Join(dir, "resume.log")
	t.Setenv("ACP_NEW_LOG", newLog)
	t.Setenv("ACP_PROMPT_LOG", promptLog)
	t.Setenv("ACP_RESUME_LOG", resumeLog)
	t.Setenv("ACP_THOUGHT_MODE", "")

	useTempModelCache(t)
	cfg := config.Default()
	cfg.BinaryPath = bin
	cfg.Mode = config.ModeACPFat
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
	return cfg, newLog, promptLog, resumeLog
}

func TestACPSystemPromptAppendAndStagingBudget(t *testing.T) {
	cfg, newLog, promptLog, resumeLog := setupFakeACPPhase2(t)
	cfg.MaxPromptBytes = 4000
	SetConfig(cfg)
	acctHome := t.TempDir()
	signInAccount(t, acctHome, "sys@example.com")
	authMeta := map[string]any{"type": config.ProviderID, "home": acctHome}

	bigDev := "DEV_RULES_START " + strings.Repeat("a", 5000) + " DEV_RULES_END"
	payload1, _ := json.Marshal(map[string]any{
		"model": "agy/gemini-4-hydrogen",
		"tools": []any{map[string]any{"type": "function", "function": map[string]any{"name": "codemode", "description": "Run JS"}}},
		"messages": []any{
			map[string]any{"role": "developer", "content": bigDev},
			map[string]any{"role": "user", "content": "first question"},
			map[string]any{"role": "system", "content": "MID_REMINDER_KEEP_INLINE"},
			map[string]any{"role": "user", "content": "second question"},
		},
	})
	resp1, err := ExecuteNonStream(pluginabi.ExecutorRequest{Model: "agy/gemini-4-hydrogen", AuthMetadata: authMeta, Payload: payload1})
	if err != nil {
		t.Fatalf("turn 1 failed: %v", err)
	}
	var body1 map[string]any
	_ = json.Unmarshal(resp1.Payload, &body1)
	reply1 := body1["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["content"].(string)

	newRaw, err := os.ReadFile(newLog)
	if err != nil {
		t.Fatalf("read newLog: %v", err)
	}
	newLines := strings.Split(strings.TrimSpace(string(newRaw)), "\n")
	lastNew := newLines[len(newLines)-1]
	var newRPC struct {
		Params struct {
			Meta struct {
				Antigravity struct {
					SystemPrompt struct {
						Append string `json:"append"`
					} `json:"systemPrompt"`
				} `json:"antigravity"`
			} `json:"_meta"`
		} `json:"params"`
	}
	if err := json.Unmarshal([]byte(lastNew), &newRPC); err != nil {
		t.Fatalf("unmarshal session/new: %v", err)
	}
	appended := newRPC.Params.Meta.Antigravity.SystemPrompt.Append
	if !strings.Contains(appended, "DEV_RULES_START") || !strings.Contains(appended, "DEV_RULES_END") {
		t.Fatalf("systemPrompt.append missing leading developer text (len=%d)", len(appended))
	}
	if !strings.Contains(appended, "[SYSTEM INSTRUCTION: CLIENT-SIDE TOOL CALLING]") || !strings.Contains(appended, "codemode") {
		t.Fatalf("systemPrompt.append missing tool instructions")
	}
	if strings.Contains(appended, "MID_REMINDER_KEEP_INLINE") {
		t.Fatalf("mid-conversation system message must stay inline in user prompt, not systemPrompt.append")
	}

	promptLine := lastPromptLine(t, promptLog)
	if strings.Contains(promptLine, "DEV_RULES_START") || strings.Contains(promptLine, "CLIENT-SIDE TOOL CALLING") {
		t.Fatalf("session/prompt duplicated system prompt/tools: %.300s", promptLine)
	}
	if strings.Contains(promptLine, "READ THIS FIRST") {
		t.Fatalf("small user prompt should not have been staged when developer prompt went to systemPrompt.append: %.300s", promptLine)
	}
	if !strings.Contains(promptLine, "MID_REMINDER_KEEP_INLINE") || !strings.Contains(promptLine, "second question") {
		t.Fatalf("session/prompt missing inline messages: %.300s", promptLine)
	}

	acp.CloseAll()
	acp.DropAllConvs()
	newCountBeforeResume := len(newLines)
	payload2, _ := json.Marshal(map[string]any{
		"model": "agy/gemini-4-hydrogen",
		"tools": []any{map[string]any{"type": "function", "function": map[string]any{"name": "codemode", "description": "Run JS"}}},
		"messages": []any{
			map[string]any{"role": "developer", "content": bigDev},
			map[string]any{"role": "user", "content": "first question"},
			map[string]any{"role": "system", "content": "MID_REMINDER_KEEP_INLINE"},
			map[string]any{"role": "user", "content": "second question"},
			map[string]any{"role": "assistant", "content": reply1},
			map[string]any{"role": "user", "content": "third question"},
		},
	})
	if _, err := ExecuteNonStream(pluginabi.ExecutorRequest{Model: "agy/gemini-4-hydrogen", AuthMetadata: authMeta, Payload: payload2}); err != nil {
		t.Fatalf("resumed turn failed: %v", err)
	}
	resumeRaw, err := os.ReadFile(resumeLog)
	if err != nil || strings.TrimSpace(string(resumeRaw)) == "" {
		t.Fatalf("expected session/resume after restart, got %q (%v)", string(resumeRaw), err)
	}
	newRaw2, _ := os.ReadFile(newLog)
	if len(strings.Split(strings.TrimSpace(string(newRaw2)), "\n")) != newCountBeforeResume {
		t.Fatalf("resumed turn should not call session/new")
	}

	bigUser := strings.Repeat("z", 5000)
	payload3, _ := json.Marshal(map[string]any{
		"model": "agy/gemini-4-hydrogen",
		"messages": []any{
			map[string]any{"role": "system", "content": "SYS_KEEP_OUT_OF_STAGE"},
			map[string]any{"role": "user", "content": bigUser},
		},
	})
	if _, err := ExecuteNonStream(pluginabi.ExecutorRequest{Model: "agy/gemini-4-hydrogen", AuthMetadata: authMeta, Payload: payload3}); err != nil {
		t.Fatalf("oversized split turn failed: %v", err)
	}
	stagedPromptLine := lastPromptLine(t, promptLog)
	if !strings.Contains(stagedPromptLine, "READ THIS FIRST") || !strings.Contains(stagedPromptLine, "already provided in your system prompt") || strings.Contains(stagedPromptLine, bigUser) {
		t.Fatalf("oversized user turn was not staged with split handoff: %.300s", stagedPromptLine)
	}
}

func TestACPAccountAffinityRoutingAndSoftFailover(t *testing.T) {
	indexDir := t.TempDir()
	_, _, _, _ = setupFakeACPPhase2(t)
	acp.ResetSessionIndexForTest(indexDir)

	home1 := t.TempDir()
	home2 := t.TempDir()
	signInAccount(t, home1, "acc1@example.com")
	signInAccount(t, home2, "acc2@example.com")

	payload1 := []byte(`{"model":"agy/gemini-4-hydrogen","messages":[{"role":"developer","content":"be concise"},{"role":"user","content":"hello affinity"}]}`)
	resp1, err := ExecuteNonStream(pluginabi.ExecutorRequest{
		Model:        "agy/gemini-4-hydrogen",
		AuthMetadata: map[string]any{"type": config.ProviderID, "home": home2},
		Payload:      payload1,
	})
	if err != nil {
		t.Fatalf("turn 1 on acc2 failed: %v", err)
	}
	var body1 map[string]any
	_ = json.Unmarshal(resp1.Payload, &body1)
	reply1 := body1["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["content"].(string)

	payload2, _ := json.Marshal(map[string]any{
		"model": "agy/gemini-4-hydrogen",
		"messages": []any{
			map[string]any{"role": "developer", "content": "be concise"},
			map[string]any{"role": "user", "content": "§1§ hello affinity"},
			map[string]any{"role": "assistant", "content": "§2§ " + reply1},
			map[string]any{"role": "user", "content": "follow up"},
		},
	})
	headers := ConversationRoutingHeaders(payload2)
	if headers.Get(agy.ACPAffinityHeader) == "" {
		t.Fatalf("expected %s routing header for ACP follow-up, got %v", agy.ACPAffinityHeader, headers)
	}

	pickReq := pluginabi.SchedulerRequest{
		Providers: []string{"agy"},
		Candidates: []pluginabi.SchedulerCandidate{
			{ID: "acc1", Provider: "agy", Priority: 10, Attributes: map[string]string{agy.SessionHomeAttr: config.SessionHome(home1)}},
			{ID: "acc2", Provider: "agy", Priority: 0, Attributes: map[string]string{agy.SessionHomeAttr: config.SessionHome(home2)}},
		},
	}
	pickReq.Options.Headers = headers
	pick, err := PickConversationAccount(pickReq)
	if err != nil || !pick.Handled || pick.AuthID != "acc2" {
		t.Fatalf("expected affinity pin to acc2, got %+v, err=%v", pick, err)
	}

	failoverReq := pickReq
	failoverReq.Candidates = []pluginabi.SchedulerCandidate{pickReq.Candidates[0]}
	pick, err = PickConversationAccount(failoverReq)
	if err != nil || pick.Handled {
		t.Fatalf("expected soft failover (Handled=false, err=nil), got %+v, err=%v", pick, err)
	}

	acp.ResetSessionIndexForTest(indexDir)
	headersAfterRestart := ConversationRoutingHeaders(payload2)
	if headersAfterRestart.Get(agy.ACPAffinityHeader) == "" {
		t.Fatalf("expected persisted ACP affinity header after restart")
	}
	pickReq.Options.Headers = headersAfterRestart
	pick, err = PickConversationAccount(pickReq)
	if err != nil || !pick.Handled || pick.AuthID != "acc2" {
		t.Fatalf("expected persisted affinity pin to acc2 after restart, got %+v, err=%v", pick, err)
	}

	printCfg := config.Current()
	printCfg.Mode = config.ModePrint
	SetConfig(printCfg)
	if h := ConversationRoutingHeaders(payload2); h.Get(agy.ACPAffinityHeader) != "" {
		t.Fatalf("print mode must not emit %s, got %v", agy.ACPAffinityHeader, h)
	}
}

func TestACPThoughtChunkPassthroughStreamAndNonStream(t *testing.T) {
	_, _, promptLog, _ := setupFakeACPPhase2(t)
	acctHome := t.TempDir()
	signInAccount(t, acctHome, "thought@example.com")
	authMeta := map[string]any{"type": config.ProviderID, "home": acctHome}

	respPlain, err := ExecuteNonStream(pluginabi.ExecutorRequest{
		Model:        "agy/gemini-4-hydrogen",
		AuthMetadata: authMeta,
		Payload:      []byte(`{"model":"agy/gemini-4-hydrogen","messages":[{"role":"user","content":"no thought"}]}`),
	})
	if err != nil {
		t.Fatalf("plain non-stream failed: %v", err)
	}
	var plainBody map[string]any
	_ = json.Unmarshal(respPlain.Payload, &plainBody)
	plainMsg := plainBody["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)
	if _, exists := plainMsg["reasoning_content"]; exists {
		t.Fatalf("reasoning_content must be omitted when empty: %s", respPlain.Payload)
	}

	t.Setenv("ACP_THOUGHT_MODE", "decoy")
	acp.CloseAll()
	payloadDecoy := []byte(`{"model":"agy/gemini-4-hydrogen","tools":[{"type":"function","function":{"name":"codemode","description":"Run JS"}}],"messages":[{"role":"user","content":"answer plainly"}]}`)
	respDecoy, err := ExecuteNonStream(pluginabi.ExecutorRequest{
		Model:        "agy/gemini-4-hydrogen",
		AuthMetadata: authMeta,
		Payload:      payloadDecoy,
	})
	if err != nil {
		t.Fatalf("decoy non-stream failed: %v", err)
	}
	var decoyBody map[string]any
	_ = json.Unmarshal(respDecoy.Payload, &decoyBody)
	decoyChoice := decoyBody["choices"].([]any)[0].(map[string]any)
	decoyMsg := decoyChoice["message"].(map[string]any)
	if decoyChoice["finish_reason"] != "stop" {
		t.Fatalf("decoy tool fence in thought must not trigger tool_calls: %s", respDecoy.Payload)
	}
	if rc, _ := decoyMsg["reasoning_content"].(string); !strings.Contains(rc, "Let me think.") || !strings.Contains(rc, "Example fence") {
		t.Fatalf("unexpected non-stream reasoning_content: %q", rc)
	}
	if content, _ := decoyMsg["content"].(string); !strings.HasPrefix(content, "plain answer") {
		t.Fatalf("unexpected non-stream content: %q", content)
	}

	var chunks []map[string]any
	var closeErr error
	oldEmit := openai.StreamEmitChunk
	oldClose := openai.StreamClose
	openai.StreamEmitChunk = func(_ string, raw []byte) error {
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("invalid stream chunk JSON: %s", raw)
		}
		chunks = append(chunks, m)
		return nil
	}
	openai.StreamClose = func(_ string, err error) { closeErr = err }
	t.Cleanup(func() {
		openai.StreamEmitChunk = oldEmit
		openai.StreamClose = oldClose
	})

	cfg, err := config.WithAccount(config.Current(), authMeta)
	if err != nil {
		t.Fatal(err)
	}
	streamReq := pluginabi.ExecutorRequest{
		StreamID:     "s-decoy",
		Model:        "agy/gemini-4-hydrogen",
		AuthMetadata: authMeta,
		Metadata:     map[string]any{"request_path": "/v1/chat/completions"},
		Payload:      payloadDecoy,
	}
	opts, _ := ResolveExecutionOptionsForRequest(streamReq, cfg)
	acp.ExecuteStream(streamReq, cfg, opts)
	if closeErr != nil {
		t.Fatalf("decoy stream closed with error: %v", closeErr)
	}
	var gotReasoning, gotContent strings.Builder
	firstReasoningIdx, firstContentIdx := -1, -1
	for i, ch := range chunks {
		choices, _ := ch["choices"].([]any)
		if len(choices) == 0 {
			continue
		}
		delta, _ := choices[0].(map[string]any)["delta"].(map[string]any)
		if rc, _ := delta["reasoning_content"].(string); rc != "" {
			if firstReasoningIdx < 0 {
				firstReasoningIdx = i
			}
			gotReasoning.WriteString(rc)
		}
		if ct, _ := delta["content"].(string); ct != "" {
			if firstContentIdx < 0 {
				firstContentIdx = i
			}
			gotContent.WriteString(ct)
		}
	}
	if firstReasoningIdx < 0 || firstContentIdx < 0 || firstReasoningIdx >= firstContentIdx {
		t.Fatalf("expected reasoning_content before content (r=%d, c=%d)", firstReasoningIdx, firstContentIdx)
	}
	if !strings.Contains(gotReasoning.String(), "Let me think.") || !strings.HasPrefix(gotContent.String(), "plain answer") {
		t.Fatalf("unexpected streamed reasoning=%q content=%q", gotReasoning.String(), gotContent.String())
	}

	t.Setenv("ACP_THOUGHT_MODE", "tool")
	acp.CloseAll()
	acp.DropAllConvs()
	chunks = nil
	closeErr = nil
	payloadTool := []byte(`{"model":"agy/gemini-4-hydrogen","tools":[{"type":"function","function":{"name":"codemode","description":"Run JS"}}],"messages":[{"role":"user","content":"run code"}]}`)
	streamToolReq := pluginabi.ExecutorRequest{
		StreamID:     "s-tool",
		Model:        "agy/gemini-4-hydrogen",
		AuthMetadata: authMeta,
		Metadata:     map[string]any{"request_path": "/v1/chat/completions"},
		Payload:      payloadTool,
	}
	optsTool, _ := ResolveExecutionOptionsForRequest(streamToolReq, cfg)
	acp.ExecuteStream(streamToolReq, cfg, optsTool)
	if closeErr != nil {
		t.Fatalf("tool stream closed with error: %v", closeErr)
	}
	sawThought, sawToolCall := false, false
	var toolCallID string
	for _, ch := range chunks {
		choices, _ := ch["choices"].([]any)
		if len(choices) == 0 {
			continue
		}
		delta, _ := choices[0].(map[string]any)["delta"].(map[string]any)
		if rc, _ := delta["reasoning_content"].(string); rc == "Need codemode." {
			sawThought = true
		}
		if tcs, ok := delta["tool_calls"].([]any); ok && len(tcs) == 1 {
			sawToolCall = true
			toolCallID, _ = tcs[0].(map[string]any)["id"].(string)
		}
	}
	if !sawThought || !sawToolCall {
		t.Fatalf("expected both reasoning_content and tool_calls (thought=%v, tool=%v)", sawThought, sawToolCall)
	}

	payloadToolFollow, _ := json.Marshal(map[string]any{
		"model": "agy/gemini-4-hydrogen",
		"tools": []any{map[string]any{"type": "function", "function": map[string]any{"name": "codemode", "description": "Run JS"}}},
		"messages": []any{
			map[string]any{"role": "user", "content": "run code"},
			map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{"id": toolCallID, "type": "function", "function": map[string]any{"name": "codemode", "arguments": `{"code":"return 1"}`}}}},
			map[string]any{"role": "tool", "tool_call_id": toolCallID, "content": "1"},
		},
	})
	if _, err := ExecuteNonStream(pluginabi.ExecutorRequest{Model: "agy/gemini-4-hydrogen", AuthMetadata: authMeta, Payload: payloadToolFollow}); err != nil {
		t.Fatalf("tool follow-up failed: %v", err)
	}
	followPrompt := lastPromptLine(t, promptLog)
	if strings.Contains(followPrompt, "run code") {
		t.Fatalf("expected session reuse after thought+tool turn, got full replay: %.300s", followPrompt)
	}
}

func TestACPSystemPromptSanitizeAndToggle(t *testing.T) {
	cfg, newLog, promptLog, _ := setupFakeACPPhase2(t)
	cfg.SensitiveWords = []string{"system-conventions"}
	cfg.SensitivePatternsReplace = []config.SensitivePatternRule{{
		Pattern:     `(?i)You are a coding assistant running inside pi,\s*a coding agent harness\.?`,
		Replacement: "You are a helpful coding assistant.",
	}}
	SetConfig(cfg)
	acctHome := t.TempDir()
	signInAccount(t, acctHome, "san@example.com")
	authMeta := map[string]any{"type": config.ProviderID, "home": acctHome}

	payload, _ := json.Marshal(map[string]any{
		"model": "agy/gemini-4-hydrogen",
		"messages": []any{
			map[string]any{"role": "developer", "content": "You are a coding assistant running inside pi, a coding agent harness. See <system-conventions>."},
			map[string]any{"role": "user", "content": "User mentions running inside pi and system-conventions verbatim."},
		},
	})
	resp, err := ExecuteNonStream(pluginabi.ExecutorRequest{Model: "agy/gemini-4-hydrogen", Payload: payload, AuthMetadata: authMeta})
	if err != nil {
		t.Fatalf("sanitized turn failed: %v", err)
	}
	if !strings.Contains(string(resp.Payload), "ok (sess-") {
		t.Fatalf("unexpected reply: %s", string(resp.Payload))
	}

	newRaw, err := os.ReadFile(newLog)
	if err != nil {
		t.Fatalf("read newLog: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(newRaw)), "\n")
	var newRPC struct {
		Params struct {
			Meta struct {
				Antigravity struct {
					SystemPrompt struct {
						Append string `json:"append"`
					} `json:"systemPrompt"`
				} `json:"antigravity"`
			} `json:"_meta"`
		} `json:"params"`
	}
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &newRPC); err != nil {
		t.Fatalf("unmarshal session/new: %v", err)
	}
	appended := newRPC.Params.Meta.Antigravity.SystemPrompt.Append
	if strings.Contains(appended, "running inside pi") || !strings.Contains(appended, "You are a helpful coding assistant.") {
		t.Fatalf("systemPrompt.append was not sanitized: %q", appended)
	}
	if !strings.Contains(appended, "s\u034Fystem-c\u034Fonventions") {
		t.Fatalf("systemPrompt.append missing CGJ obfuscation: %q", appended)
	}
	promptLine := lastPromptLine(t, promptLog)
	if !strings.Contains(promptLine, "User mentions running inside pi and system-conventions verbatim.") {
		t.Fatalf("user prompt should not be mutated by systemPrompt sanitizer: %.300s", promptLine)
	}

	opts := agy.Options{NativeModel: "gemini-4-hydrogen", ReasoningEffort: "xhigh"}
	cfg2 := cfg
	cfg2.SensitiveWords = []string{"system-directive"}
	if acp.ConvScope(cfg, opts) == acp.ConvScope(cfg2, opts) {
		t.Fatal("expected ConvScope to differ when sensitive rules change")
	}
	cfgInline := cfg
	cfgInline.DisableSystemPromptAppend = true
	if acp.ConvScope(cfg, opts) == acp.ConvScope(cfgInline, opts) {
		t.Fatal("expected ConvScope to differ when system_prompt_append is disabled")
	}

	SetConfig(cfgInline)
	if _, err := ExecuteNonStream(pluginabi.ExecutorRequest{Model: "agy/gemini-4-hydrogen", Payload: payload, AuthMetadata: authMeta}); err != nil {
		t.Fatalf("inline fallback turn failed: %v", err)
	}
	newRaw2, _ := os.ReadFile(newLog)
	lines2 := strings.Split(strings.TrimSpace(string(newRaw2)), "\n")
	var newRPC2 struct {
		Params struct {
			Meta map[string]any `json:"_meta"`
		} `json:"params"`
	}
	if err := json.Unmarshal([]byte(lines2[len(lines2)-1]), &newRPC2); err != nil {
		t.Fatalf("unmarshal inline session/new: %v", err)
	}
	if len(newRPC2.Params.Meta) != 0 {
		t.Fatalf("system_prompt_append=false should not send _meta.antigravity.systemPrompt.append, got %#v", newRPC2.Params.Meta)
	}
	if !strings.Contains(lastPromptLine(t, promptLog), "role=developer") {
		t.Fatalf("system_prompt_append=false should keep developer message inline")
	}
}

func TestToolCallFormatConfigAndConvScope(t *testing.T) {
	cfgDefault, err := config.Parse(nil)
	if err != nil || config.EffectiveToolCallFormat(cfgDefault) != config.ToolCallFormatTag {
		t.Fatalf("default tool_call_format = %q, err=%v", config.EffectiveToolCallFormat(cfgDefault), err)
	}
	cfgJSON, err := config.Parse([]byte("tool_call_format: json\n"))
	if err != nil || config.EffectiveToolCallFormat(cfgJSON) != config.ToolCallFormatJSON {
		t.Fatalf("top-level json: cfg=%q err=%v", cfgJSON.ToolCallFormat, err)
	}
	opts := agy.Options{NativeModel: "gemini-4-neon-high", ReasoningEffort: "high"}
	if acp.ConvScope(cfgDefault, opts) == acp.ConvScope(cfgJSON, opts) {
		t.Fatalf("ConvScope did not change when tool_call_format changed")
	}
}

const fakeACPAgyTag = `#!/bin/sh
if [ "$1" != "acp" ]; then exit 1; fi
session_n=0
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  method=$(printf '%s' "$line" | sed -n 's/.*"method":"\([^"]*\)".*/\1/p')
  case "$method" in
    initialize)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentCapabilities":{"_meta":{"antigravity":{"tier":true,"systemPrompt":{"append":true}}}}}}\n' "$id"
      ;;
    session/new)
      session_n=$((session_n + 1))
      printf "%s\n" "$line" >> "$ACP_NEW_LOG"
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sess-%s","configOptions":[{"id":"model","category":"model","options":[{"value":"gemini-4-hydrogen","name":"Gemini 4 Hydrogen"}]}],"models":{"availableModels":[{"modelId":"gemini-4-hydrogen-xhigh","name":"Gemini 4 Hydrogen (XHigh)"}]}}}\n' "$id" "$session_n"
      ;;
    session/set_model)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    session/prompt)
      printf "%s\n" "$line" >> "$ACP_PROMPT_LOG"
      sid=$(printf '%s' "$line" | sed -n 's/.*"sessionId":"\([^"]*\)".*/\1/p')
      if [ -f "$ACP_TAG_TURN2" ]; then
        printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"done"}}}}\n' "$sid"
      else
        printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"<tool_"}}}}\n' "$sid"
        printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"%s"}}}}\n' "$sid" 'call name=\"codemode\">\n<arg name=\"code\">\nconst s = \"hi\";\nreturn s;\n</arg>\n</tool_call>'
      fi
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":10,"outputTokens":8,"cachedReadTokens":5}}}\n' "$id"
      ;;
    session/close)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
  esac
done
`

func TestACPTagToolCallEndToEnd(t *testing.T) {
	_, newLog, promptLog, _ := setupFakeACPPhase2(t)
	cfg := config.Current()
	if err := os.WriteFile(cfg.BinaryPath, []byte(fakeACPAgyTag), 0o755); err != nil {
		t.Fatal(err)
	}
	turn2Flag := cfg.Workdir + "/turn2.flag"
	t.Setenv("ACP_TAG_TURN2", turn2Flag)

	tools := []json.RawMessage{
		json.RawMessage(`{"type":"function","function":{"name":"codemode","parameters":{"type":"object","properties":{"code":{"type":"string"}}}}}`),
	}
	payload1, _ := json.Marshal(map[string]any{
		"model":  "agy/gemini-4-hydrogen-xhigh",
		"stream": true,
		"tools":  tools,
		"messages": []any{
			map[string]any{"role": "system", "content": "SYS_RULES"},
			map[string]any{"role": "user", "content": "run js"},
		},
	})

	var chunks []string
	var closeErr error
	origEmit, origClose := openai.StreamEmitChunk, openai.StreamClose
	openai.StreamEmitChunk = func(_ string, data []byte) error {
		chunks = append(chunks, string(data))
		return nil
	}
	openai.StreamClose = func(_ string, err error) { closeErr = err }
	t.Cleanup(func() {
		openai.StreamEmitChunk = origEmit
		openai.StreamClose = origClose
	})

	req1 := pluginabi.ExecutorRequest{StreamID: "s1", Model: "agy/gemini-4-hydrogen-xhigh", Metadata: map[string]any{"request_path": "/v1/chat/completions"}, Payload: payload1}
	opts, _ := ResolveExecutionOptionsForRequest(req1, cfg)
	acp.ExecuteStream(req1, cfg, opts)
	if closeErr != nil {
		t.Fatalf("turn 1 stream error: %v", closeErr)
	}

	var callID, gotCode string
	for _, raw := range chunks {
		var chunk map[string]any
		if json.Unmarshal([]byte(raw), &chunk) != nil {
			continue
		}
		choices, _ := chunk["choices"].([]any)
		if len(choices) == 0 {
			continue
		}
		delta, _ := choices[0].(map[string]any)["delta"].(map[string]any)
		if content, _ := delta["content"].(string); content != "" {
			t.Fatalf("tag tool_call leaked into delta.content: %q", content)
		}
		if tcs, ok := delta["tool_calls"].([]any); ok && len(tcs) == 1 {
			tc := tcs[0].(map[string]any)
			callID, _ = tc["id"].(string)
			fn := tc["function"].(map[string]any)
			var args map[string]any
			if err := json.Unmarshal([]byte(fn["arguments"].(string)), &args); err != nil {
				t.Fatalf("args unmarshal: %v", err)
			}
			gotCode, _ = args["code"].(string)
		}
	}
	wantCode := "const s = \"hi\";\nreturn s;"
	if gotCode != wantCode {
		t.Fatalf("gotCode = %q, want %q", gotCode, wantCode)
	}
	newBytes, _ := os.ReadFile(newLog)
	newLines1 := strings.Split(strings.TrimSpace(string(newBytes)), "\n")
	if !strings.Contains(string(newBytes), `\u003ctool_call name=`) && !strings.Contains(string(newBytes), "<tool_call name=") {
		t.Fatalf("session/new missing tag instruction: %s", string(newBytes))
	}

	if err := os.WriteFile(turn2Flag, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	chunks = nil
	argsTurn1, _ := json.Marshal(map[string]string{"code": wantCode})
	payload2, _ := json.Marshal(map[string]any{
		"model":  "agy/gemini-4-hydrogen-xhigh",
		"stream": true,
		"tools":  tools,
		"messages": []any{
			map[string]any{"role": "system", "content": "SYS_RULES"},
			map[string]any{"role": "user", "content": "run js"},
			map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{"id": callID, "type": "function", "function": map[string]any{"name": "codemode", "arguments": string(argsTurn1)}}}},
			map[string]any{"role": "tool", "tool_call_id": callID, "content": "hi"},
		},
	})
	req2 := pluginabi.ExecutorRequest{StreamID: "s2", Model: "agy/gemini-4-hydrogen-xhigh", Metadata: map[string]any{"request_path": "/v1/chat/completions"}, Payload: payload2}
	opts2, _ := ResolveExecutionOptionsForRequest(req2, cfg)
	acp.ExecuteStream(req2, cfg, opts2)
	if closeErr != nil {
		t.Fatalf("turn 2 stream error: %v", closeErr)
	}
	promptBytes, _ := os.ReadFile(promptLog)
	if !strings.Contains(string(promptBytes), `\u003ctool_call name=`) && !strings.Contains(string(promptBytes), "<tool_call name=") {
		t.Fatalf("follow-up prompt missing tag reminder: %s", string(promptBytes))
	}
	newBytes2, _ := os.ReadFile(newLog)
	newLines2 := strings.Split(strings.TrimSpace(string(newBytes2)), "\n")
	if len(newLines2) != len(newLines1) {
		t.Fatalf("expected session/new count to stay %d (reused), got %d:\n%s", len(newLines1), len(newLines2), string(newBytes2))
	}
}
