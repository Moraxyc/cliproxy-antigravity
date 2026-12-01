package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// fakeACPAgyPhase2 advertises _meta.antigravity.systemPrompt.append, logs session/new,
// and optionally emits agent_thought_chunk updates.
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

func setupFakeACPPhase2(t *testing.T) (pluginConfig, string, string, string) {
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

	cfg := defaultConfig()
	cfg.BinaryPath = bin
	cfg.Mode = modeACP
	cfg.Workdir = dir
	resetACPSessionIndexForTest(t.TempDir())
	resetACPQuiesceForTest()
	setConfig(cfg)
	t.Cleanup(func() {
		closeAllACP()
		dropAllConvs()
		resetACPQuiesceForTest()
		setConfig(defaultConfig())
	})
	return cfg, newLog, promptLog, resumeLog
}

func TestACPSystemPromptAppendAndStagingBudget(t *testing.T) {
	useTempModelCache(t)
	cfg, newLog, promptLog, resumeLog := setupFakeACPPhase2(t)
	cfg.MaxPromptBytes = 4000
	setConfig(cfg)
	acctHome := t.TempDir()
	signInAccount(t, acctHome, "sys@example.com")
	authMeta := map[string]any{"type": providerID, "home": acctHome}

	// Leading developer message is larger than MaxPromptBytes, while the user turn is small.
	// With systemPrompt.append, it moves into session/new _meta and does NOT trigger staging.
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
	resp1, err := executeNonStream(rpcExecutorRequest{Model: "agy/gemini-4-hydrogen", AuthMetadata: authMeta, Payload: payload1})
	if err != nil {
		t.Fatalf("turn 1 failed: %v", err)
	}
	var body1 map[string]any
	_ = json.Unmarshal(resp1.Payload, &body1)
	reply1 := body1["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["content"].(string)

	newRaw, err := os.ReadFile(newLog)
	if err != nil {
		t.Fatalf("missing session/new log: %v", err)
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

	// Simulate restart and verify session/resume continues without creating a new session.
	closeAllACP()
	dropAllConvs()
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
	if _, err := executeNonStream(rpcExecutorRequest{Model: "agy/gemini-4-hydrogen", AuthMetadata: authMeta, Payload: payload2}); err != nil {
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

	// Oversized user message STILL stages only the user transcript while keeping systemPrompt.append.
	bigUser := strings.Repeat("z", 5000)
	payload3, _ := json.Marshal(map[string]any{
		"model": "agy/gemini-4-hydrogen",
		"messages": []any{
			map[string]any{"role": "system", "content": "SYS_KEEP_OUT_OF_STAGE"},
			map[string]any{"role": "user", "content": bigUser},
		},
	})
	if _, err := executeNonStream(rpcExecutorRequest{Model: "agy/gemini-4-hydrogen", AuthMetadata: authMeta, Payload: payload3}); err != nil {
		t.Fatalf("oversized split turn failed: %v", err)
	}
	stagedPromptLine := lastPromptLine(t, promptLog)
	if !strings.Contains(stagedPromptLine, "READ THIS FIRST") || !strings.Contains(stagedPromptLine, "already provided in your system prompt") || strings.Contains(stagedPromptLine, bigUser) {
		t.Fatalf("oversized user turn was not staged with split handoff: %.300s", stagedPromptLine)
	}
}

func TestACPAccountAffinityRoutingAndSoftFailover(t *testing.T) {
	useTempModelCache(t)
	indexDir := t.TempDir()
	_, _, _, _ = setupFakeACPPhase2(t)
	resetACPSessionIndexForTest(indexDir)

	home1 := t.TempDir()
	home2 := t.TempDir()
	signInAccount(t, home1, "acc1@example.com")
	signInAccount(t, home2, "acc2@example.com")

	// Turn 1 executes on acc2.
	payload1 := []byte(`{"model":"agy/gemini-4-hydrogen","messages":[{"role":"developer","content":"be concise"},{"role":"user","content":"hello affinity"}]}`)
	resp1, err := executeNonStream(rpcExecutorRequest{
		Model:        "agy/gemini-4-hydrogen",
		AuthMetadata: map[string]any{"type": providerID, "home": home2},
		Payload:      payload1,
	})
	if err != nil {
		t.Fatalf("turn 1 on acc2 failed: %v", err)
	}
	var body1 map[string]any
	_ = json.Unmarshal(resp1.Payload, &body1)
	reply1 := body1["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["content"].(string)

	// Turn 2 includes Magic Context tags in echoed history; interceptor emits affinity header.
	payload2, _ := json.Marshal(map[string]any{
		"model": "agy/gemini-4-hydrogen",
		"messages": []any{
			map[string]any{"role": "developer", "content": "be concise"},
			map[string]any{"role": "user", "content": "§1§ hello affinity"},
			map[string]any{"role": "assistant", "content": "§2§ " + reply1},
			map[string]any{"role": "user", "content": "follow up"},
		},
	})
	headers := conversationRoutingHeaders(payload2)
	if headers.Get(acpAffinityHeader) == "" {
		t.Fatalf("expected %s routing header for ACP follow-up, got %v", acpAffinityHeader, headers)
	}

	// Scheduler pins to acc2 even though acc1 has higher priority.
	pickReq := schedulerRequest{
		Providers: []string{"agy"},
		Candidates: []schedulerCandidate{
			{ID: "acc1", Provider: "agy", Priority: 10, Attributes: map[string]string{sessionHomeAttr: sessionHome(home1)}},
			{ID: "acc2", Provider: "agy", Priority: 0, Attributes: map[string]string{sessionHomeAttr: sessionHome(home2)}},
		},
	}
	pickReq.Options.Headers = headers
	pick, err := pickConversationAccount(pickReq)
	if err != nil || !pick.Handled || pick.AuthID != "acc2" {
		t.Fatalf("expected affinity pin to acc2, got %+v, err=%v", pick, err)
	}

	// Soft failover: when acc2 is unavailable (e.g. cooldown), scheduler defers without 409.
	failoverReq := pickReq
	failoverReq.Candidates = []schedulerCandidate{pickReq.Candidates[0]}
	pick, err = pickConversationAccount(failoverReq)
	if err != nil || pick.Handled {
		t.Fatalf("expected soft failover (Handled=false, err=nil), got %+v, err=%v", pick, err)
	}

	// Affinity survives restart via persisted acp-affinity.json.
	resetACPSessionIndexForTest(indexDir)
	headersAfterRestart := conversationRoutingHeaders(payload2)
	if headersAfterRestart.Get(acpAffinityHeader) == "" {
		t.Fatalf("expected persisted ACP affinity header after restart")
	}
	pickReq.Options.Headers = headersAfterRestart
	pick, err = pickConversationAccount(pickReq)
	if err != nil || !pick.Handled || pick.AuthID != "acc2" {
		t.Fatalf("expected persisted affinity pin to acc2 after restart, got %+v, err=%v", pick, err)
	}

	// Print mode must not emit ACP affinity header.
	printCfg := currentConfig()
	printCfg.Mode = modePrint
	setConfig(printCfg)
	if h := conversationRoutingHeaders(payload2); h.Get(acpAffinityHeader) != "" {
		t.Fatalf("print mode must not emit %s, got %v", acpAffinityHeader, h)
	}
}

func TestACPThoughtChunkPassthroughStreamAndNonStream(t *testing.T) {
	useTempModelCache(t)
	_, _, promptLog, _ := setupFakeACPPhase2(t)
	acctHome := t.TempDir()
	signInAccount(t, acctHome, "thought@example.com")
	authMeta := map[string]any{"type": providerID, "home": acctHome}

	// 1. Non-stream with no thought chunks omits reasoning_content.
	respPlain, err := executeNonStream(rpcExecutorRequest{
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

	// 2. Non-stream with decoy tool fence inside thinking does not trigger tool_calls.
	t.Setenv("ACP_THOUGHT_MODE", "decoy")
	closeAllACP() // pick up updated env on fresh resident
	payloadDecoy := []byte(`{"model":"agy/gemini-4-hydrogen","tools":[{"type":"function","function":{"name":"codemode","description":"Run JS"}}],"messages":[{"role":"user","content":"answer plainly"}]}`)
	respDecoy, err := executeNonStream(rpcExecutorRequest{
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

	// 3. Stream with decoy thought fence streams reasoning_content before content.
	var chunks []map[string]any
	var closeErr error
	oldEmit := chatStreamEmitChunk
	oldClose := chatStreamClose
	chatStreamEmitChunk = func(_ string, raw []byte) error {
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("invalid stream chunk JSON: %s", raw)
		}
		chunks = append(chunks, m)
		return nil
	}
	chatStreamClose = func(_ string, err error) { closeErr = err }
	t.Cleanup(func() {
		chatStreamEmitChunk = oldEmit
		chatStreamClose = oldClose
	})

	cfg, err := withAccount(currentConfig(), authMeta)
	if err != nil {
		t.Fatal(err)
	}
	streamReq := rpcExecutorRequest{
		StreamID:     "s-decoy",
		Model:        "agy/gemini-4-hydrogen",
		AuthMetadata: authMeta,
		Metadata:     map[string]any{"request_path": "/v1/chat/completions"},
		Payload:      payloadDecoy,
	}
	opts, _ := resolveExecutionOptionsForRequest(streamReq, cfg)
	executeStreamACP(streamReq, cfg, opts)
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

	// 4. Stream with thought + real tool_calls still emits tool_calls and retains session for reuse.
	t.Setenv("ACP_THOUGHT_MODE", "tool")
	closeAllACP()
	dropAllConvs()
	chunks = nil
	closeErr = nil
	payloadTool := []byte(`{"model":"agy/gemini-4-hydrogen","tools":[{"type":"function","function":{"name":"codemode","description":"Run JS"}}],"messages":[{"role":"user","content":"run code"}]}`)
	streamToolReq := rpcExecutorRequest{
		StreamID:     "s-tool",
		Model:        "agy/gemini-4-hydrogen",
		AuthMetadata: authMeta,
		Metadata:     map[string]any{"request_path": "/v1/chat/completions"},
		Payload:      payloadTool,
	}
	optsTool, _ := resolveExecutionOptionsForRequest(streamToolReq, cfg)
	executeStreamACP(streamToolReq, cfg, optsTool)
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

	// Follow-up turn with tool result reuses the live ACP session (prompt omits "run code").
	payloadToolFollow, _ := json.Marshal(map[string]any{
		"model": "agy/gemini-4-hydrogen",
		"tools": []any{map[string]any{"type": "function", "function": map[string]any{"name": "codemode", "description": "Run JS"}}},
		"messages": []any{
			map[string]any{"role": "user", "content": "run code"},
			map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{"id": toolCallID, "type": "function", "function": map[string]any{"name": "codemode", "arguments": `{"code":"return 1"}`}}}},
			map[string]any{"role": "tool", "tool_call_id": toolCallID, "content": "1"},
		},
	})
	if _, err := executeNonStream(rpcExecutorRequest{Model: "agy/gemini-4-hydrogen", AuthMetadata: authMeta, Payload: payloadToolFollow}); err != nil {
		t.Fatalf("tool follow-up failed: %v", err)
	}
	followPrompt := lastPromptLine(t, promptLog)
	if strings.Contains(followPrompt, "run code") {
		t.Fatalf("expected session reuse after thought+tool turn, got full replay: %.300s", followPrompt)
	}
}
