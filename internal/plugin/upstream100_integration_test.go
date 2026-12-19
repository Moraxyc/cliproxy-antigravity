package plugin

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/acp"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

func TestACPSuccessfulTurnsWriteCacheMetrics(t *testing.T) {
	cfg, _, _, _ := setupFakeACP(t)
	path := t.TempDir() + "/metrics.jsonl"
	cfg.ACPCacheMetricsFile = path
	SetConfig(cfg)
	acctHome := t.TempDir()
	signInAccount(t, acctHome, "metrics@example.com")
	authMeta := map[string]any{"type": config.ProviderID, "home": acctHome}
	req := pluginabi.ExecutorRequest{
		Model:        "agy/gemini-4-hydrogen:xhigh",
		AuthMetadata: authMeta,
		Payload:      []byte(`{"model":"agy/gemini-4-hydrogen:xhigh","messages":[{"role":"user","content":"first"}]}`),
	}
	firstResp, err := ExecuteNonStream(req)
	if err != nil {
		t.Fatal(err)
	}
	var firstBody map[string]any
	if err := json.Unmarshal(firstResp.Payload, &firstBody); err != nil {
		t.Fatal(err)
	}
	assistant := firstBody["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["content"].(string)
	var first map[string]any
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(strings.Split(strings.TrimSpace(string(data)), "\n")[0]), &first); err != nil {
		t.Fatal(err)
	}
	if first["cache"] != "fresh" || first["prompt_tokens"] != float64(15) || first["cached_tokens"] != float64(5) {
		t.Fatalf("first turn metrics = %#v", first)
	}
	req.Payload = []byte(`{"model":"agy/gemini-4-hydrogen:xhigh","messages":[{"role":"user","content":"first"},{"role":"assistant","content":` + string(mustJSON100(assistant)) + `},{"role":"user","content":"follow"}]}`)
	if _, err := ExecuteNonStream(req); err != nil {
		t.Fatal(err)
	}
	data, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	var second map[string]any
	if len(lines) != 2 {
		t.Fatalf("got metrics %q", data)
	}
	if err := json.Unmarshal([]byte(lines[1]), &second); err != nil {
		t.Fatal(err)
	}
	if _, ok := first["idle_ms"]; ok {
		t.Fatal("fresh request must not report a previous turn")
	}
	if gap, ok := second["idle_ms"].(float64); !ok || gap < 0 || second["followup_bytes"].(float64) <= 0 || second["previous_prompt_tokens"] != float64(15) || second["previous_cached_tokens"] != float64(5) {
		t.Errorf("missing previous-turn measurements: %v", second)
	}
	if second["cache"] != "lookup_reuse" {
		t.Fatalf("second turn metrics = %#v", second)
	}
}

func mustJSON100(v any) []byte {
	raw, _ := json.Marshal(v)
	return raw
}

func TestACPTextCannotTriggerClientTools(t *testing.T) {
	// Stub agy returns a malformed JSX tool call exactly once; local repair must
	// accept it without a second model turn.
	script := `#!/bin/sh
if [ "$1" != "acp" ]; then
  if [ "$1" = "models" ]; then
    printf 'gemini-4-hydrogen\tGemini 4 Hydrogen\n'
    exit 0
  fi
  exit 1
fi
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  method=$(printf '%s' "$line" | sed -n 's/.*"method":"\([^"]*\)".*/\1/p')
  case "$method" in
    initialize) printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id" ;;
    session/new) printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sess-jsx"}}\n' "$id" ;;
    session/set_model) printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id" ;;
    session/prompt)
      printf '%s\n' "$line" >> "$ACP_PROMPT_LOG"
      sid=$(printf '%s' "$line" | sed -n 's/.*"sessionId":"\([^"]*\)".*/\1/p')
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":%s}}}}\n' "$sid" "$ACP_TEST_REPLY_JSON"
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}\n' "$id"
      ;;
    session/close) printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id" ;;
  esac
done
`
	dir := t.TempDir()
	bin := dir + "/agy"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	promptLog := dir + "/prompts.log"
	t.Setenv("ACP_PROMPT_LOG", promptLog)
	reply, _ := json.Marshal(`<function_calls><invoke name="edit"><parameter name="change">{"text":"A{" "}B"}</parameter></invoke></function_calls>`)
	t.Setenv("ACP_TEST_REPLY_JSON", string(reply))
	useTempModelCache(t)
	cfg := config.Default()
	cfg.BinaryPath = bin
	cfg.Mode = config.ModeACP
	cfg.Workdir = dir
	cfg.ACPRepairJSXSpaces = true
	cfg.ToolCallRepairAttempts = 2
	cfg.LimitsTracking = false
	acp.ResetSessionIndexForTest(t.TempDir())
	acp.ResetQuiesceForTest()
	SetConfig(cfg)
	t.Cleanup(func() {
		acp.CloseAll()
		acp.DropAllConvs()
		acp.ResetQuiesceForTest()
		SetConfig(config.Default())
	})
	acctHome := t.TempDir()
	signInAccount(t, acctHome, "jsx@example.com")
	tool := `{"type":"function","function":{"name":"edit","parameters":{"type":"object","properties":{"change":{"type":"object","properties":{"text":{"type":"string"}}}}}}}`
	req := pluginabi.ExecutorRequest{
		Model:        "agy/default",
		AuthMetadata: map[string]any{"type": config.ProviderID, "home": acctHome},
		Payload:      []byte(`{"model":"agy/default","tools":[` + tool + `],"messages":[{"role":"user","content":"edit"}]}`),
	}
	resp, err := ExecuteNonStream(req)
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	if err := json.Unmarshal(resp.Payload, &body); err != nil {
		t.Fatal(err)
	}
	message := body["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)
	if message["tool_calls"] != nil || !strings.Contains(message["content"].(string), "function_calls") {
		t.Fatalf("unexpected native call: %s", resp.Payload)
	}
	if raw, err := os.ReadFile(promptLog); err != nil || strings.Count(string(raw), "\n") != 1 {
		t.Fatalf("expected exactly one generation: %v %q", err, raw)
	}
	_ = time.Second
}

const retryStubACP = `#!/bin/sh
if [ "$1" != "acp" ]; then
  if [ "$1" = "models" ]; then printf 'gemini-4-hydrogen\tGemini 4 Hydrogen\n'; exit 0; fi
  exit 1
fi
prompt_n=0
session_n=0
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  method=$(printf '%s' "$line" | sed -n 's/.*"method":"\([^"]*\)".*/\1/p')
  case "$method" in
    initialize) printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id" ;;
    session/new)
      session_n=$((session_n + 1))
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sess-%s"}}\n' "$id" "$session_n"
      ;;
    session/set_model) printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id" ;;
    session/prompt)
      printf '%s\n' "$line" >> "$ACP_PROMPT_LOG"
      prompt_n=$((prompt_n + 1))
      sid=$(printf '%s' "$line" | sed -n 's/.*"sessionId":"\([^"]*\)".*/\1/p')
      if [ "$prompt_n" = "2" ]; then
        printf '{"jsonrpc":"2.0","id":%s,"error":{"code":-32002,"message":"Resource not found: session"}}\n' "$id"
        continue
      fi
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"reply %s"}}}}\n' "$sid" "$sid"
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":10,"outputTokens":4,"cachedReadTokens":5,"thoughtTokens":1}}}\n' "$id"
      ;;
    session/close) printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id" ;;
  esac
done
`

func TestACPRetryFullReplayIsRecorded(t *testing.T) {
	cfg, promptLog, _ := setupStubACP(t, retryStubACP, func(cfg *config.Config) {
		cfg.Mode = config.ModeACPThin
		cfg.ACPCacheMetricsFile = t.TempDir() + "/metrics.jsonl"
	})
	SetConfig(cfg)
	acctHome := t.TempDir()
	signInAccount(t, acctHome, "retry-metrics@example.com")
	authMeta := map[string]any{"type": config.ProviderID, "home": acctHome}
	firstReq := pluginabi.ExecutorRequest{
		Model:        "agy/default",
		AuthMetadata: authMeta,
		Payload:      []byte("{\"model\":\"agy/default\",\"messages\":[{\"role\":\"user\",\"content\":\"first\"}]}"),
	}
	firstResp, err := ExecuteNonStream(firstReq)
	if err != nil {
		t.Fatal(err)
	}
	var firstBody map[string]any
	if err := json.Unmarshal(firstResp.Payload, &firstBody); err != nil {
		t.Fatal(err)
	}
	assistant := firstBody["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["content"].(string)
	req := firstReq
	req.Payload = []byte("{\"model\":\"agy/default\",\"messages\":[{\"role\":\"user\",\"content\":\"first\"},{\"role\":\"assistant\",\"content\":" + string(mustJSON100(assistant)) + "},{\"role\":\"user\",\"content\":\"follow\"}]}")
	if _, err := ExecuteNonStream(req); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(cfg.ACPCacheMetricsFile)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 {
		t.Fatalf("got %d records: %s", len(lines), data)
	}
	var metric map[string]any
	if err := json.Unmarshal([]byte(lines[1]), &metric); err != nil {
		t.Fatal(err)
	}
	if metric["cache"] != "retry_full_replay" {
		t.Fatalf("retry metric = %#v", metric)
	}
	if raw, err := os.ReadFile(promptLog); err != nil || strings.Count(string(raw), "\n") != 3 {
		t.Fatalf("expected 3 prompt attempts: %v %q", err, raw)
	}
}
