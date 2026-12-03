package plugin

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/acp"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/openai"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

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
	if headers.Get(agytypes.ACPAffinityHeader) == "" {
		t.Fatalf("expected %s routing header for ACP follow-up, got %v", agytypes.ACPAffinityHeader, headers)
	}

	pickReq := pluginabi.SchedulerRequest{
		Providers: []string{"agy"},
		Candidates: []pluginabi.SchedulerCandidate{
			{ID: "acc1", Provider: "agy", Priority: 10, Attributes: map[string]string{agytypes.SessionHomeAttr: config.SessionHome(home1)}},
			{ID: "acc2", Provider: "agy", Priority: 0, Attributes: map[string]string{agytypes.SessionHomeAttr: config.SessionHome(home2)}},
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
	if headersAfterRestart.Get(agytypes.ACPAffinityHeader) == "" {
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
	if h := ConversationRoutingHeaders(payload2); h.Get(agytypes.ACPAffinityHeader) != "" {
		t.Fatalf("print mode must not emit %s, got %v", agytypes.ACPAffinityHeader, h)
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

	opts := agytypes.Options{NativeModel: "gemini-4-hydrogen", ReasoningEffort: "xhigh"}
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
	opts := agytypes.Options{NativeModel: "gemini-4-neon-high", ReasoningEffort: "high"}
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

func TestACPFatStreamRetriesAfterHeldPrefixAndCachesNoAppend(t *testing.T) {
	cfg, newLog, _, _ := setupFakeACPPhase2(t)
	script := `#!/bin/sh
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
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentCapabilities":{}}}\n' "$id"
      ;;
    session/new)
      session_n=$((session_n + 1))
      printf '%s\n' "$line" >> "$ACP_NEW_LOG"
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sess-retry-%s","models":{"availableModels":[{"modelId":"gemini-4-hydrogen-xhigh"}]}}}\n' "$id" "$session_n"
      ;;
    session/set_model)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    session/resume)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    session/prompt)
      sid=$(printf '%s' "$line" | sed -n 's/.*"sessionId":"\([^"]*\)".*/\1/p')
      if [ "$sid" = "sess-stale" ]; then
        printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"⚠ "}}}}\n' "$sid"
        printf '{"jsonrpc":"2.0","id":%s,"error":{"code":-32002,"message":"session not found"}}\n' "$id"
      else
        printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"clean replay"}}}}\n' "$sid"
        printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":5,"outputTokens":2}}}\n' "$id"
      fi
      ;;
    session/close)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
  esac
done
`
	if err := os.WriteFile(cfg.BinaryPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	acctHome := t.TempDir()
	signInAccount(t, acctHome, "retry@example.com")
	authMeta := map[string]any{"type": config.ProviderID, "home": acctHome}
	cfgAcct, err := config.WithAccount(cfg, authMeta)
	if err != nil {
		t.Fatal(err)
	}
	opts := agytypes.Options{NativeModel: "gemini-4-hydrogen", ReasoningEffort: "xhigh"}
	prior := []openai.Message{
		{Role: "user", Content: json.RawMessage(`"hi"`)},
		{Role: "assistant", Content: json.RawMessage(`"ok"`)},
	}
	key := acp.ConvKey(acp.ConvScope(cfgAcct, opts), nil, prior)
	acp.SaveSession(key, "sess-stale")

	var gotText strings.Builder
	var closeErr error
	origEmit, origClose := openai.StreamEmitChunk, openai.StreamClose
	openai.StreamEmitChunk = func(_ string, data []byte) error {
		var chunk map[string]any
		if json.Unmarshal(data, &chunk) == nil {
			if choices, _ := chunk["choices"].([]any); len(choices) > 0 {
				delta, _ := choices[0].(map[string]any)["delta"].(map[string]any)
				if c, _ := delta["content"].(string); c != "" {
					gotText.WriteString(c)
				}
			}
		}
		return nil
	}
	openai.StreamClose = func(_ string, err error) { closeErr = err }
	t.Cleanup(func() {
		openai.StreamEmitChunk = origEmit
		openai.StreamClose = origClose
	})

	payload, _ := json.Marshal(map[string]any{
		"model":  "agy/gemini-4-hydrogen:xhigh",
		"stream": true,
		"messages": []any{
			map[string]any{"role": "user", "content": "hi"},
			map[string]any{"role": "assistant", "content": "ok"},
			map[string]any{"role": "user", "content": "next"},
		},
	})
	req := pluginabi.ExecutorRequest{StreamID: "s-retry", Model: "agy/gemini-4-hydrogen:xhigh", AuthMetadata: authMeta, Metadata: map[string]any{"request_path": "/v1/chat/completions"}, Payload: payload}
	acp.ExecuteStream(req, cfgAcct, opts)
	if closeErr != nil {
		t.Fatalf("stream retry failed: %v", closeErr)
	}
	if gotText.String() != "clean replay" {
		t.Fatalf("got streamed text %q, want %q (held prefix leaked or retry skipped)", gotText.String(), "clean replay")
	}
	newRaw, _ := os.ReadFile(newLog)
	if strings.Contains(string(newRaw), "systemPrompt") {
		t.Fatalf("expected no systemPrompt.append when capability is false: %s", string(newRaw))
	}
}

func TestACPFatObservabilityHeadersMetadataAndStagedEmptyError(t *testing.T) {
	cfg, _, _, _ := setupFakeACPPhase2(t)
	cfg.MaxPromptBytes = 4000
	SetConfig(cfg)

	emptyFlag := filepath.Join(cfg.Workdir, "empty.flag")
	script := `#!/bin/sh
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
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentCapabilities":{"_meta":{"antigravity":{"systemPrompt":{"append":true}}}}}}\n' "$id"
      ;;
    session/new)
      session_n=$((session_n + 1))
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sess-obs-%s","models":{"availableModels":[{"modelId":"gemini-4-hydrogen-xhigh"}]}}}\n' "$id" "$session_n"
      ;;
    session/set_model|session/resume|session/close)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    session/prompt)
      sid=$(printf '%s' "$line" | sed -n 's/.*"sessionId":"\([^"]*\)".*/\1/p')
      if [ ! -f "` + emptyFlag + `" ]; then
        printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"obs ok"}}}}\n' "$sid"
      fi
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":5,"outputTokens":2}}}\n' "$id"
      ;;
  esac
done
`
	if err := os.WriteFile(cfg.BinaryPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	acctHome := t.TempDir()
	signInAccount(t, acctHome, "obs@example.com")
	authMeta := map[string]any{"type": config.ProviderID, "home": acctHome}

	// 1. Non-stream staged replay exposes prompt/staged headers and session=replay.
	big1 := strings.Repeat("x", 5000)
	p1, _ := json.Marshal(map[string]any{
		"model":    "agy/gemini-4-hydrogen:xhigh",
		"messages": []any{map[string]any{"role": "user", "content": big1}},
	})
	resp1, err := ExecuteNonStream(pluginabi.ExecutorRequest{Model: "agy/gemini-4-hydrogen:xhigh", AuthMetadata: authMeta, Payload: p1})
	if err != nil {
		t.Fatalf("staged replay failed: %v", err)
	}
	if resp1.Headers.Get(agytypes.ACPSessionHeader) != "replay" {
		t.Fatalf("got session header %q, want replay", resp1.Headers.Get(agytypes.ACPSessionHeader))
	}
	if resp1.Headers.Get(agytypes.PromptBytesHeader) == "" || resp1.Headers.Get(agytypes.PromptStagedHeader) == "" {
		t.Fatalf("missing prompt/staged headers: %+v", resp1.Headers)
	}
	if resp1.Metadata["agy_acp_session"] != "replay" || resp1.Metadata["agy_prompt_staged_bytes"] == nil {
		t.Fatalf("unexpected observability metadata: %+v", resp1.Metadata)
	}

	// 2. In-memory reuse exposes session=reuse.
	p2, _ := json.Marshal(map[string]any{
		"model": "agy/gemini-4-hydrogen:xhigh",
		"messages": []any{
			map[string]any{"role": "user", "content": big1},
			map[string]any{"role": "assistant", "content": "obs ok"},
			map[string]any{"role": "user", "content": "short follow"},
		},
	})
	resp2, err := ExecuteNonStream(pluginabi.ExecutorRequest{Model: "agy/gemini-4-hydrogen:xhigh", AuthMetadata: authMeta, Payload: p2})
	if err != nil {
		t.Fatalf("reuse failed: %v", err)
	}
	if resp2.Headers.Get(agytypes.ACPSessionHeader) != "reuse" || resp2.Headers.Get(agytypes.PromptStagedHeader) != "" {
		t.Fatalf("unexpected reuse headers: %+v", resp2.Headers)
	}

	// 3. Stream after restart exposes session=resume + staged header via MethodExecutorExecuteStream.
	acp.CloseAll()
	acp.DropAllConvs()
	acp.ReloadSessionIndexForTest()
	streamDone := make(chan error, 1)
	origEmit, origClose := openai.StreamEmitChunk, openai.StreamClose
	openai.StreamEmitChunk = func(_ string, _ []byte) error { return nil }
	openai.StreamClose = func(_ string, err error) { streamDone <- err }
	t.Cleanup(func() {
		openai.StreamEmitChunk = origEmit
		openai.StreamClose = origClose
	})
	bigFollow := strings.Repeat("y", 5000)
	p3, _ := json.Marshal(map[string]any{
		"model":  "agy/gemini-4-hydrogen:xhigh",
		"stream": true,
		"messages": []any{
			map[string]any{"role": "user", "content": big1},
			map[string]any{"role": "assistant", "content": "obs ok"},
			map[string]any{"role": "user", "content": "short follow"},
			map[string]any{"role": "assistant", "content": "obs ok"},
			map[string]any{"role": "user", "content": bigFollow},
		},
	})
	streamReqBytes, _ := json.Marshal(pluginabi.ExecutorRequest{
		StreamID:     "s-obs",
		Model:        "agy/gemini-4-hydrogen:xhigh",
		AuthMetadata: authMeta,
		Metadata:     map[string]any{"request_path": "/v1/chat/completions"},
		Payload:      p3,
	})
	envRaw, err := HandleMethod(pluginabi.MethodExecutorExecuteStream, streamReqBytes)
	if err != nil {
		t.Fatalf("MethodExecutorExecuteStream failed: %v", err)
	}
	var streamResp struct {
		Result pluginabi.ExecutorStreamResponse `json:"result"`
	}
	if err := json.Unmarshal(envRaw, &streamResp); err != nil {
		t.Fatal(err)
	}
	if got := streamResp.Result.Headers.Get(agytypes.ACPSessionHeader); got != "resume" {
		t.Fatalf("stream header %s = %q, want resume", agytypes.ACPSessionHeader, got)
	}
	if streamResp.Result.Headers.Get(agytypes.PromptStagedHeader) == "" || streamResp.Result.Headers.Get(agytypes.PromptBytesHeader) == "" {
		t.Fatalf("stream missing prompt/staged headers: %+v", streamResp.Result.Headers)
	}
	if serr := <-streamDone; serr != nil {
		t.Fatalf("stream closed with error: %v", serr)
	}

	// 4. Staged empty response returns EmptyResponseErrorForStaged with diagnostic message.
	if err := os.WriteFile(emptyFlag, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = ExecuteNonStream(pluginabi.ExecutorRequest{Model: "agy/gemini-4-hydrogen:xhigh", AuthMetadata: authMeta, Payload: p1})
	if err == nil || !strings.Contains(err.Error(), "after staging") {
		t.Fatalf("expected staged empty response diagnostic, got %v", err)
	}
}

func TestACPFatToolChoiceModesAndSessionReuse(t *testing.T) {
	cfg, newLog, promptLog, _ := setupFakeACPPhase2(t)
	script := `#!/bin/sh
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
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentCapabilities":{"_meta":{"antigravity":{"systemPrompt":{"append":true}}}}}}\n' "$id"
      ;;
    session/new)
      session_n=$((session_n + 1))
      printf '%s\n' "$line" >> "$ACP_NEW_LOG"
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sess-tc-%s","models":{"availableModels":[{"modelId":"gemini-4-hydrogen-xhigh"}]}}}\n' "$id" "$session_n"
      ;;
    session/set_model|session/close)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    session/prompt)
      printf '%s\n' "$line" >> "$ACP_PROMPT_LOG"
      sid=$(printf '%s' "$line" | sed -n 's/.*"sessionId":"\([^"]*\)".*/\1/p')
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"<tool_call name=\\"alpha\\"><arg name=\\"x\\">1</arg></tool_call>"}}}}\n' "$sid"
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":5,"outputTokens":4}}}\n' "$id"
      ;;
  esac
done
`
	if err := os.WriteFile(cfg.BinaryPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	acctHome := t.TempDir()
	signInAccount(t, acctHome, "tc@example.com")
	authMeta := map[string]any{"type": config.ProviderID, "home": acctHome}
	tools := []any{
		map[string]any{"type": "function", "function": map[string]any{"name": "alpha", "parameters": map[string]any{"type": "object"}}},
		map[string]any{"type": "function", "function": map[string]any{"name": "beta", "parameters": map[string]any{"type": "object"}}},
	}

	// Turn 1: tool_choice=required injects directive in prompt and extracts alpha tool_call.
	p1, _ := json.Marshal(map[string]any{
		"model":       "agy/gemini-4-hydrogen:xhigh",
		"tools":       tools,
		"tool_choice": "required",
		"messages":    []any{map[string]any{"role": "user", "content": "start"}},
	})
	resp1, err := ExecuteNonStream(pluginabi.ExecutorRequest{Model: "agy/gemini-4-hydrogen:xhigh", AuthMetadata: authMeta, Payload: p1})
	if err != nil {
		t.Fatalf("turn 1 failed: %v", err)
	}
	var body1 map[string]any
	_ = json.Unmarshal(resp1.Payload, &body1)
	choice1 := body1["choices"].([]any)[0].(map[string]any)
	if choice1["finish_reason"] != "tool_calls" {
		t.Fatalf("turn 1 finish_reason = %v, want tool_calls", choice1["finish_reason"])
	}
	tc1 := choice1["message"].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)
	callID, _ := tc1["id"].(string)
	callArgs, _ := tc1["function"].(map[string]any)["arguments"].(string)
	if !strings.Contains(lastPromptLine(t, promptLog), "Tool choice for this turn: required") {
		t.Fatalf("turn 1 prompt missing required directive")
	}
	newRaw1, _ := os.ReadFile(newLog)
	newCount1 := len(strings.Split(strings.TrimSpace(string(newRaw1)), "\n"))

	// Turn 2: tool_choice=none reuses the warm session, forbids tools in follow-up, and ignores tool_call output.
	p2, _ := json.Marshal(map[string]any{
		"model":       "agy/gemini-4-hydrogen:xhigh",
		"tools":       tools,
		"tool_choice": "none",
		"messages": []any{
			map[string]any{"role": "user", "content": "start"},
			map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{"id": callID, "type": "function", "function": map[string]any{"name": "alpha", "arguments": callArgs}}}},
			map[string]any{"role": "tool", "tool_call_id": callID, "content": "done"},
		},
	})
	resp2, err := ExecuteNonStream(pluginabi.ExecutorRequest{Model: "agy/gemini-4-hydrogen:xhigh", AuthMetadata: authMeta, Payload: p2})
	if err != nil {
		t.Fatalf("turn 2 failed: %v", err)
	}
	if resp2.Headers.Get(agytypes.ACPSessionHeader) != "reuse" {
		t.Fatalf("expected session reuse across tool_choice change, got %q", resp2.Headers.Get(agytypes.ACPSessionHeader))
	}
	var body2 map[string]any
	_ = json.Unmarshal(resp2.Payload, &body2)
	choice2 := body2["choices"].([]any)[0].(map[string]any)
	if choice2["finish_reason"] != "stop" {
		t.Fatalf("turn 2 with tool_choice=none finish_reason = %v, want stop", choice2["finish_reason"])
	}
	if !strings.Contains(lastPromptLine(t, promptLog), "Tool choice for this turn: none") {
		t.Fatalf("turn 2 prompt missing none directive")
	}
	newRaw2, _ := os.ReadFile(newLog)
	if lines := strings.Split(strings.TrimSpace(string(newRaw2)), "\n"); len(lines) != newCount1 {
		t.Fatalf("expected session/new count to stay %d across reuse, got %d", newCount1, len(lines))
	}

	// Invalid tool_choice returns 400.
	pBad, _ := json.Marshal(map[string]any{
		"model":       "agy/gemini-4-hydrogen:xhigh",
		"tools":       tools,
		"tool_choice": map[string]any{"type": "function", "function": map[string]any{"name": "missing"}},
		"messages":    []any{map[string]any{"role": "user", "content": "hi"}},
	})
	_, err = ExecuteNonStream(pluginabi.ExecutorRequest{Model: "agy/gemini-4-hydrogen:xhigh", AuthMetadata: authMeta, Payload: pBad})
	if pe := pluginabi.AsError(err); pe.HTTPStatus != 400 {
		t.Fatalf("expected HTTP 400 for unknown tool_choice function, got %#v", pe)
	}
}

func TestACPFatTOSWarningClosesPreStreamAndSkipsSessionCache(t *testing.T) {
	cfg, _, _, _ := setupFakeACPPhase2(t)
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
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentCapabilities":{}}}\n' "$id"
      ;;
    session/new)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sess-tos","models":{"availableModels":[{"modelId":"gemini-4-hydrogen-xhigh"}]}}}\n' "$id"
      ;;
    session/set_model|session/close)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    session/prompt)
      sid=$(printf '%s' "$line" | sed -n 's/.*"sessionId":"\([^"]*\)".*/\1/p')
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"⚠ This service has been disabled in this account for violation\\n"}}}}\n' "$sid"
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":" of Terms of Service. Please submit an appeal to continue using\\n this product."}}}}\n' "$sid"
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":0,"outputTokens":0}}}\n' "$id"
      ;;
  esac
done
`
	if err := os.WriteFile(cfg.BinaryPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	acctHome := t.TempDir()
	signInAccount(t, acctHome, "tos@example.com")
	authMeta := map[string]any{"type": config.ProviderID, "home": acctHome}
	SetConfig(cfg)

	payload, _ := json.Marshal(map[string]any{
		"model":    "agy/gemini-4-hydrogen:xhigh",
		"stream":   true,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})

	emittedChunks := 0
	streamDone := make(chan error, 1)
	origEmit, origClose := openai.StreamEmitChunk, openai.StreamClose
	openai.StreamEmitChunk = func(_ string, _ []byte) error {
		emittedChunks++
		return nil
	}
	openai.StreamClose = func(_ string, err error) { streamDone <- err }
	t.Cleanup(func() {
		openai.StreamEmitChunk = origEmit
		openai.StreamClose = origClose
	})

	streamReqBytes, _ := json.Marshal(pluginabi.ExecutorRequest{
		StreamID:     "s-tos",
		Model:        "agy/gemini-4-hydrogen:xhigh",
		AuthMetadata: authMeta,
		Metadata:     map[string]any{"request_path": "/v1/chat/completions"},
		Payload:      payload,
	})
	if _, err := HandleMethod(pluginabi.MethodExecutorExecuteStream, streamReqBytes); err != nil {
		t.Fatalf("MethodExecutorExecuteStream failed: %v", err)
	}
	pe := pluginabi.AsError(<-streamDone)
	if pe.Code != "tos_violation" || pe.HTTPStatus != 403 || !pe.Retryable || !pe.CredentialScoped {
		t.Fatalf("expected 403 tos_violation stream close, got %#v", pe)
	}
	if emittedChunks != 0 {
		t.Fatalf("expected 0 SSE chunks before tos_violation close, got %d", emittedChunks)
	}
	if acp.HasAffinity() {
		t.Fatal("tos_violation must not save conversation affinity")
	}

	_, err := ExecuteNonStream(pluginabi.ExecutorRequest{
		Model:        "agy/gemini-4-hydrogen:xhigh",
		AuthMetadata: authMeta,
		Payload:      payload,
	})
	peNonStream := pluginabi.AsError(err)
	if peNonStream.Code != "tos_violation" || peNonStream.HTTPStatus != 403 || !peNonStream.Retryable || !peNonStream.CredentialScoped {
		t.Fatalf("expected 403 tos_violation non-stream error, got %#v", peNonStream)
	}
	if acp.HasAffinity() {
		t.Fatal("tos_violation non-stream must not save conversation affinity")
	}
}

func TestACPFatVerificationRequiredExtractsURLFromLog(t *testing.T) {
	cfg, _, _, _ := setupFakeACPPhase2(t)
	verifyURL := "https://accounts.google.com/v3/signin/continue?sarp=1&continue=https://developers.google.com/gemini-code-assist/auth/auth_success_gemini&plt=live-plt-99"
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
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentCapabilities":{}}}\n' "$id"
      ;;
    session/new)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sess-verify","models":{"availableModels":[{"modelId":"gemini-4-hydrogen-xhigh"}]}}}\n' "$id"
      ;;
    session/set_model|session/close)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    session/prompt)
      sid=$(printf '%s' "$line" | sed -n 's/.*"sessionId":"\([^"]*\)".*/\1/p')
      mkdir -p "$HOME/.gemini/antigravity-cli/log"
      printf 'I1203 10:00:00.000000 1 server.go:1] Sending user message to conversation %s\n{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"reason":"VALIDATION_REQUIRED","metadata":{"validation_url":"https://accounts.google.com/v3/signin/continue?sarp=1\\u0026continue=https://developers.google.com/gemini-code-assist/auth/auth_success_gemini\\u0026plt=live-plt-99"}}]}}\n' "$sid" > "$HOME/.gemini/antigravity-cli/log/acp-server-1.log"
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"⚠ Verification Required"}}}}\n' "$sid"
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":0,"outputTokens":0}}}\n' "$id"
      ;;
  esac
done
`
	if err := os.WriteFile(cfg.BinaryPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	acctHome := t.TempDir()
	signInAccount(t, acctHome, "verify@example.com")
	authMeta := map[string]any{"type": config.ProviderID, "home": acctHome}
	SetConfig(cfg)

	payload, _ := json.Marshal(map[string]any{
		"model":    "agy/gemini-4-hydrogen:xhigh",
		"stream":   true,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})

	emittedChunks := 0
	streamDone := make(chan error, 1)
	origEmit, origClose := openai.StreamEmitChunk, openai.StreamClose
	openai.StreamEmitChunk = func(_ string, _ []byte) error {
		emittedChunks++
		return nil
	}
	openai.StreamClose = func(_ string, err error) { streamDone <- err }
	t.Cleanup(func() {
		openai.StreamEmitChunk = origEmit
		openai.StreamClose = origClose
	})

	streamReqBytes, _ := json.Marshal(pluginabi.ExecutorRequest{
		StreamID:     "s-verify",
		Model:        "agy/gemini-4-hydrogen:xhigh",
		AuthMetadata: authMeta,
		Metadata:     map[string]any{"request_path": "/v1/chat/completions"},
		Payload:      payload,
	})
	if _, err := HandleMethod(pluginabi.MethodExecutorExecuteStream, streamReqBytes); err != nil {
		t.Fatalf("MethodExecutorExecuteStream failed: %v", err)
	}
	pe := pluginabi.AsError(<-streamDone)
	if pe.Code != "agy_verification_required" || pe.HTTPStatus != 403 || !pe.Retryable || !pe.CredentialScoped {
		t.Fatalf("expected 403 agy_verification_required stream close, got %#v", pe)
	}
	if !strings.Contains(pe.Message, verifyURL) {
		t.Fatalf("expected verification URL %q in stream error message %q", verifyURL, pe.Message)
	}
	if emittedChunks != 0 {
		t.Fatalf("expected 0 SSE chunks before verification close, got %d", emittedChunks)
	}
	if acp.HasAffinity() {
		t.Fatal("verification_required must not save conversation affinity")
	}

	_, err := ExecuteNonStream(pluginabi.ExecutorRequest{
		Model:        "agy/gemini-4-hydrogen:xhigh",
		AuthMetadata: authMeta,
		Payload:      payload,
	})
	peNonStream := pluginabi.AsError(err)
	if peNonStream.Code != "agy_verification_required" || peNonStream.HTTPStatus != 403 || !peNonStream.Retryable || !peNonStream.CredentialScoped {
		t.Fatalf("expected 403 agy_verification_required non-stream error, got %#v", peNonStream)
	}
	if !strings.Contains(peNonStream.Message, verifyURL) {
		t.Fatalf("expected verification URL %q in non-stream error message %q", verifyURL, peNonStream.Message)
	}
	if acp.HasAffinity() {
		t.Fatal("verification_required non-stream must not save conversation affinity")
	}
}
