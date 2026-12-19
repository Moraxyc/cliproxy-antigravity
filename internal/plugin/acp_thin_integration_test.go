package plugin

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/acp"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/openai"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

const fakeACPAgyThinMatrix = `#!/bin/sh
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
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentCapabilities":{"_meta":{"antigravity":{"systemPrompt":{"append":true}}}}}}\n' "$id"
      ;;
    session/new)
      session_n=$((session_n + 1))
      printf '%s\n' "$line" >> "$ACP_NEW_LOG"
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sess-%s","configOptions":[{"id":"model","category":"model","options":[{"value":"gemini-4-hydrogen","name":"Gemini 4 Hydrogen"}]}],"models":{"availableModels":[{"modelId":"gemini-4-hydrogen-xhigh","name":"Gemini 4 Hydrogen (XHigh)"}]}}}\n' "$id" "$session_n"
      ;;
    session/set_model)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    session/resume)
      printf '%s\n' "$line" >> "$ACP_RESUME_LOG"
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    session/prompt)
      printf '%s\n' "$line" >> "$ACP_PROMPT_LOG"
      sid=$(printf '%s' "$line" | sed -n 's/.*"sessionId":"\([^"]*\)".*/\1/p')
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"HIDDEN_THOUGHT"}}}}\n' "$sid"
      if [ -f "$ACP_EMIT_TAG_TEXT" ]; then
        printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"[{\\"name\\":\\"tool_01\\",\\"arguments\\":{\\"x\\":\\"1\\"}}]"}}}}\n' "$sid"
      else
        printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"reply (%s)"}}}}\n' "$sid" "$sid"
      fi
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":12,"outputTokens":6,"thoughtTokens":3}}}\n' "$id"
      ;;
    session/close)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
  esac
done
`

func setupFakeACPThinMatrix(t *testing.T, mode string) (config.Config, string, string, string, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("stub agy acp is a shell script")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "agy")
	if err := os.WriteFile(bin, []byte(fakeACPAgyThinMatrix), 0o755); err != nil {
		t.Fatal(err)
	}
	pidLog := filepath.Join(dir, "pids.log")
	newLog := filepath.Join(dir, "new.log")
	promptLog := filepath.Join(dir, "prompt.log")
	resumeLog := filepath.Join(dir, "resume.log")
	t.Setenv("ACP_PID_LOG", pidLog)
	t.Setenv("ACP_NEW_LOG", newLog)
	t.Setenv("ACP_PROMPT_LOG", promptLog)
	t.Setenv("ACP_RESUME_LOG", resumeLog)
	t.Setenv("ACP_EMIT_TAG_TEXT", filepath.Join(dir, "emit_tag.flag"))

	useTempModelCache(t)
	cfg := config.Default()
	cfg.BinaryPath = bin
	cfg.Mode = mode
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
	return cfg, pidLog, newLog, promptLog, resumeLog
}

func TestACPThinUpstreamAlignmentNonStreamAndStream(t *testing.T) {
	for _, mode := range []string{config.ModeACP, config.ModeACPThin} {
		t.Run(mode, func(t *testing.T) {
			cfg, _, newLog, promptLog, resumeLog := setupFakeACPThinMatrix(t, mode)
			// Configure fat-only options to prove acp-thin ignores all of them.
			cfg.DisableSystemPromptAppend = false
			cfg.SensitiveWords = []string{"SECRET_MARKER"}
			cfg.MaxPromptBytes = 150000
			cfg.MaxPromptAction = config.PromptActionStage
			SetConfig(cfg)

			acctHome := t.TempDir()
			signInAccount(t, acctHome, "thin@example.com")
			authMeta := map[string]any{"type": config.ProviderID, "home": acctHome}

			tools := make([]any, 25)
			for i := range tools {
				tools[i] = map[string]any{
					"type": "function",
					"function": map[string]any{
						"name": fmt.Sprintf("tool_%02d", i+1),
						"parameters": map[string]any{
							"type":       "object",
							"properties": map[string]any{"x": map[string]any{"type": "string"}},
						},
					},
				}
			}
			payload1, _ := json.Marshal(map[string]any{
				"model": "agy/gemini-4-hydrogen",
				"tools": tools,
				"messages": []any{
					map[string]any{"role": "system", "content": "SECRET_MARKER " + strings.Repeat("s", 1200)},
					map[string]any{"role": "user", "content": "hello thin"},
				},
			})

			// 1. Non-stream: checks agy_mode, no systemPrompt.append, no sanitization, no staging, all tools forwarded, no reasoning_content.
			resp, err := ExecuteNonStream(pluginabi.ExecutorRequest{
				Model:        "agy/gemini-4-hydrogen",
				AuthMetadata: authMeta,
				Payload:      payload1,
			})
			if err != nil {
				t.Fatalf("non-stream failed: %v", err)
			}
			if resp.Metadata["agy_mode"] != config.ModeACPThin {
				t.Fatalf("agy_mode = %v, want %q", resp.Metadata["agy_mode"], config.ModeACPThin)
			}
			var body map[string]any
			if err := json.Unmarshal(resp.Payload, &body); err != nil {
				t.Fatal(err)
			}
			msg := body["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)
			if _, hasThought := msg["reasoning_content"]; hasThought {
				t.Fatalf("acp-thin must not emit reasoning_content: %s", resp.Payload)
			}
			reply1, _ := msg["content"].(string)

			newRaw, _ := os.ReadFile(newLog)
			if strings.Contains(string(newRaw), "systemPrompt") {
				t.Fatalf("acp-thin must not send _meta.antigravity.systemPrompt.append: %s", string(newRaw))
			}
			promptRaw, _ := os.ReadFile(promptLog)
			for _, want := range []string{"SECRET_MARKER", "tool_25"} {
				if !strings.Contains(string(promptRaw), want) {
					t.Fatalf("acp-thin prompt missing %q", want)
				}
			}
			if !strings.Contains(string(promptRaw), "_tool_25") || strings.Contains(string(promptRaw), "function_calls") {
				t.Fatalf("acp-thin prompt invalid MCP instruction: %s", string(promptRaw))
			}
			if strings.Contains(string(promptRaw), "READ THIS FIRST") || strings.Contains(string(promptRaw), "```tool_calls") {
				t.Fatalf("acp-thin prompt unexpectedly staged or used removed JSON tool_calls protocol")
			}
			if acp.HasAffinity() {
				t.Fatal("acp-thin must not record affinity")
			}

			// 2. Restart simulation: acp-thin must NOT call session/resume (no disk session index).
			acp.CloseAll()
			acp.DropAllConvs()
			acp.ReloadSessionIndexForTest()
			payload2, _ := json.Marshal(map[string]any{
				"model": "agy/gemini-4-hydrogen",
				"tools": tools,
				"messages": []any{
					map[string]any{"role": "system", "content": "SECRET_MARKER " + strings.Repeat("s", 1200)},
					map[string]any{"role": "user", "content": "hello thin"},
					map[string]any{"role": "assistant", "content": reply1},
					map[string]any{"role": "user", "content": "after restart"},
				},
			})
			if hdrs := ConversationRoutingHeaders(payload2); len(hdrs) != 0 {
				t.Fatalf("acp-thin must not emit affinity routing headers, got %v", hdrs)
			}
			if _, err := ExecuteNonStream(pluginabi.ExecutorRequest{
				Model:        "agy/gemini-4-hydrogen",
				AuthMetadata: authMeta,
				Payload:      payload2,
			}); err != nil {
				t.Fatalf("turn 2 failed: %v", err)
			}
			if resumeRaw, _ := os.ReadFile(resumeLog); len(strings.TrimSpace(string(resumeRaw))) != 0 {
				t.Fatalf("acp-thin must not call session/resume, got: %s", string(resumeRaw))
			}

			// 3. Bare JSON tool-call text in acp-thin stays plain text (non-stream & stream), and stream forwards agent_thought_chunk as reasoning_content.
			if err := os.WriteFile(filepath.Join(cfg.Workdir, "emit_tag.flag"), []byte("1"), 0o600); err != nil {
				t.Fatal(err)
			}
			respTag, err := ExecuteNonStream(pluginabi.ExecutorRequest{
				Model:        "agy/gemini-4-hydrogen",
				AuthMetadata: authMeta,
				Payload:      payload1,
			})
			if err != nil {
				t.Fatalf("non-stream bare json text failed: %v", err)
			}
			var bodyTag map[string]any
			_ = json.Unmarshal(respTag.Payload, &bodyTag)
			choiceTag := bodyTag["choices"].([]any)[0].(map[string]any)
			if choiceTag["finish_reason"] != "stop" {
				t.Fatalf("acp-thin parsed bare JSON as tool call in non-stream: %s", respTag.Payload)
			}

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

			streamReq := pluginabi.ExecutorRequest{
				StreamID:     "thin-s1",
				Model:        "agy/gemini-4-hydrogen",
				AuthMetadata: authMeta,
				Metadata:     map[string]any{"request_path": "/v1/chat/completions"},
				Payload:      payload1,
			}
			opts, _ := ResolveExecutionOptionsForRequest(streamReq, cfg)
			acp.ExecuteStream(streamReq, cfg, opts)
			if closeErr != nil {
				t.Fatalf("stream failed: %v", closeErr)
			}
			var streamed strings.Builder
			var thoughts strings.Builder
			for _, raw := range chunks {
				var c map[string]any
				if json.Unmarshal([]byte(raw), &c) != nil {
					continue
				}
				choices, _ := c["choices"].([]any)
				if len(choices) == 0 {
					continue
				}
				choice := choices[0].(map[string]any)
				delta, _ := choice["delta"].(map[string]any)
				if rc, _ := delta["reasoning_content"].(string); rc != "" {
					thoughts.WriteString(rc)
				}
				if _, hasTC := delta["tool_calls"]; hasTC {
					t.Fatalf("acp-thin stream parsed bare JSON as tool_calls: %s", raw)
				}
				if text, _ := delta["content"].(string); text != "" {
					streamed.WriteString(text)
				}
			}
			if thoughts.String() != "HIDDEN_THOUGHT" {
				t.Fatalf("acp-thin stream reasoning_content = %q, want HIDDEN_THOUGHT", thoughts.String())
			}
			if !strings.Contains(streamed.String(), `"name":"tool_01"`) {
				t.Fatalf("acp-thin stream dropped literal JSON text, got %q", streamed.String())
			}

			// 4. Oversized prompt under max_prompt_action: stage stages to the private temp dir (not cpa-stage)
			// and reports X-AGY-Prompt-Staged / agy_prompt_staged_bytes on non-streaming responses.
			stagingDir := filepath.Join(t.TempDir(), "cliproxy-prompts")
			prevStaging := openai.SetStagingDirOverride(stagingDir)
			t.Cleanup(func() { openai.SetStagingDirOverride(prevStaging) })
			_ = os.Remove(filepath.Join(cfg.Workdir, "emit_tag.flag"))
			_ = os.WriteFile(promptLog, nil, 0o600)
			stageCfg := cfg
			stageCfg.MaxPromptBytes = 1000
			stageCfg.MaxPromptAction = config.PromptActionStage
			SetConfig(stageCfg)
			respStaged, err := ExecuteNonStream(pluginabi.ExecutorRequest{
				Model:        "agy/gemini-4-hydrogen",
				AuthMetadata: authMeta,
				Payload:      payload1,
			})
			if err != nil {
				t.Fatalf("staged non-stream failed: %v", err)
			}
			if respStaged.Headers.Get("X-AGY-Prompt-Staged") == "" {
				t.Fatalf("missing X-AGY-Prompt-Staged header: %v", respStaged.Headers)
			}
			if stagedMeta, _ := respStaged.Metadata["agy_prompt_staged_bytes"].(int); stagedMeta <= 1000 {
				t.Fatalf("agy_prompt_staged_bytes = %v, want > 1000", respStaged.Metadata["agy_prompt_staged_bytes"])
			}
			stagedPromptRaw, _ := os.ReadFile(promptLog)
			if !strings.Contains(string(stagedPromptRaw), "READ THIS FIRST") {
				t.Fatalf("expected staged handoff prompt, got: %s", string(stagedPromptRaw))
			}
			if paths, err := filepath.Glob(filepath.Join(cfg.Workdir, acp.StageDirName, "*", "turn-*", "prompt.txt")); err != nil || len(paths) > 0 {
				t.Fatalf("thin prompt leaked into manifest staging: %v %v", paths, err)
			}
			if entries, _ := os.ReadDir(stagingDir); len(entries) != 0 {
				t.Fatalf("temp staging dir not cleaned up after turn: %v", entries)
			}
		})
	}
}

func TestACPHotReloadThinFatKeepsResidentAndIsolatesSessions(t *testing.T) {
	cfg, pidLog, newLog, _, _ := setupFakeACPThinMatrix(t, config.ModeACPFat)
	acctHome := t.TempDir()
	signInAccount(t, acctHome, "reload@example.com")
	authMeta := map[string]any{"type": config.ProviderID, "home": acctHome}

	// Turn 1 under acp-fat.
	resp1, err := ExecuteNonStream(pluginabi.ExecutorRequest{
		Model:        "agy/gemini-4-hydrogen",
		AuthMetadata: authMeta,
		Payload:      []byte(`{"model":"agy/gemini-4-hydrogen","messages":[{"role":"system","content":"SYS"},{"role":"user","content":"hi"}]}`),
	})
	if err != nil {
		t.Fatalf("fat turn 1 failed: %v", err)
	}
	if resp1.Metadata["agy_mode"] != config.ModeACPFat {
		t.Fatalf("turn 1 agy_mode = %v, want %q", resp1.Metadata["agy_mode"], config.ModeACPFat)
	}
	var b1 map[string]any
	_ = json.Unmarshal(resp1.Payload, &b1)
	reply1 := b1["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["content"].(string)

	// Hot-reload to acp-thin: resident PID must be reused, but fat session must NOT be reused.
	thinCfg := cfg
	thinCfg.Mode = config.ModeACPThin
	SetConfig(thinCfg)

	resp2, err := ExecuteNonStream(pluginabi.ExecutorRequest{
		Model:        "agy/gemini-4-hydrogen",
		AuthMetadata: authMeta,
		Payload: []byte(`{"model":"agy/gemini-4-hydrogen","messages":[` +
			`{"role":"system","content":"SYS"},` +
			`{"role":"user","content":"hi"},` +
			`{"role":"assistant","content":"` + reply1 + `"},` +
			`{"role":"user","content":"follow up"}` +
			`]}`),
	})
	if err != nil {
		t.Fatalf("thin turn 2 failed: %v", err)
	}
	if resp2.Metadata["agy_mode"] != config.ModeACPThin {
		t.Fatalf("turn 2 agy_mode = %v, want %q", resp2.Metadata["agy_mode"], config.ModeACPThin)
	}
	var b2 map[string]any
	_ = json.Unmarshal(resp2.Payload, &b2)
	reply2 := b2["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["content"].(string)
	if reply2 == reply1 {
		t.Fatalf("thin turn 2 reused fat session %q instead of opening a fresh thin session", reply1)
	}

	pidsRaw, _ := os.ReadFile(pidLog)
	if pids := strings.Fields(string(pidsRaw)); len(pids) != 1 {
		t.Fatalf("expected 1 resident process across acp-fat -> acp-thin reload, got %d (%v)", len(pids), pids)
	}
	newLines := strings.Split(strings.TrimSpace(string(mustReadFile(t, newLog))), "\n")
	lastNew := newLines[len(newLines)-1]
	if strings.Contains(lastNew, "systemPrompt") {
		t.Fatalf("thin session/new after reload unexpectedly included systemPrompt: %s", lastNew)
	}
}

func TestPrintModeRejectsClientTools(t *testing.T) {
	tools := make([]any, 25)
	for i := range tools {
		tools[i] = map[string]any{"type": "function", "function": map[string]any{"name": fmt.Sprintf("tool_%02d", i+1)}}
	}
	payload, _ := json.Marshal(map[string]any{
		"model":    "agy/default",
		"tools":    tools,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	req := pluginabi.ExecutorRequest{Model: "agy/default", Payload: payload}

	SetConfig(config.Default())
	t.Cleanup(func() { SetConfig(config.Default()) })
	_, err := PrepareAgyExecutionWithOptions(req, false, true)
	if err == nil || pluginabi.AsError(err).HTTPStatus != 400 {
		t.Fatalf("print tools error: %v", err)
	}
}

func TestACPStreamTruncatedAfterChunksSent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stub agy acp is a shell script")
	}
	script := `#!/bin/sh
if [ "$1" != "acp" ]; then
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
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sess-trunc"}}\n' "$id"
      ;;
    session/set_model)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    session/prompt)
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sess-trunc","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"partial reply"}}}}\n'
      exit 1
      ;;
  esac
done
`
	for _, mode := range []string{config.ModeACPThin, config.ModeACPFat} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			bin := filepath.Join(dir, "agy")
			if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			useTempModelCache(t)
			cfg := config.Default()
			cfg.BinaryPath = bin
			cfg.Mode = mode
			cfg.Workdir = dir
			acp.ResetSessionIndexForTest(t.TempDir())
			acp.ResetQuiesceForTest()
			SetConfig(cfg)
			t.Cleanup(func() {
				acp.CloseAll()
				acp.DropAllConvs()
				SetConfig(config.Default())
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

			acctHome := t.TempDir()
			signInAccount(t, acctHome, "trunc@example.com")
			streamReq := pluginabi.ExecutorRequest{
				StreamID:     "trunc-" + mode,
				Model:        "agy/default",
				AuthMetadata: map[string]any{"type": config.ProviderID, "home": acctHome},
				Payload:      []byte(`{"model":"agy/default","messages":[{"role":"user","content":"hi"}]}`),
			}
			opts, _ := ResolveExecutionOptionsForRequest(streamReq, cfg)
			acp.ExecuteStream(streamReq, cfg, opts)
			if len(chunks) == 0 {
				t.Fatal("expected partial chunk before crash")
			}
			pe := pluginabi.AsError(closeErr)
			if pe.Code != pluginabi.ErrorCodeStreamTruncated || pe.HTTPStatus != 502 {
				t.Fatalf("got %#v, want %s/502", pe, pluginabi.ErrorCodeStreamTruncated)
			}
		})
	}
}

func TestACPDeferredStreamStartAcrossProfiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stub agy acp is a shell script")
	}
	const delayedScript = `#!/bin/sh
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
    initialize)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id"
      ;;
    session/new)
      server=$(printf '%s' "$line" | sed -n 's/.*"name":"\(client[0-9a-f]*\)".*/\1/p')
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sess-defer"}}\n' "$id"
      ;;
    session/set_model)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    session/prompt)
      sid=$(printf '%s' "$line" | sed -n 's/.*"sessionId":"\([^"]*\)".*/\1/p')
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"planning"}}}}\n' "$sid"
      sleep 0.06
      if [ -n "$ACP_TEST_ARGS" ];then printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"tool_call","name":"mcp_'"$server"'_edit","toolCallId":"call_1","args":%s}}}\n' "$sid" "$ACP_TEST_ARGS";else printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":%s}}}}\n' "$sid" "$ACP_TEST_REPLY_JSON";fi
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}\n' "$id"
      ;;
    session/close)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
  esac
done
`
	const malformedEditCall = `<function_calls><invoke name="edit"><parameter name="change">not-json</parameter></invoke></function_calls>`
	const validEditCall = `<function_calls><invoke name="edit"><parameter name="change">{"text":"ok"}</parameter></invoke></function_calls>`
	const typedEditTool = `{"type":"function","function":{"name":"edit","parameters":{"type":"object","properties":{"change":{"type":"object"}}}}}`

	for _, mode := range []string{config.ModeACPThin, config.ModeACPFat} {
		for _, tc := range []struct {
			name, reply, code string
			status            int
		}{
			{"capacity", "⚠ Our servers are experiencing high traffic right now, please try again in a minute. (UNAVAILABLE (code 503): No capacity available for model test on the server)", "agy_service_unavailable", 503},
			{"quota", "⚠ Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 30m.", "agy_rate_limit", 429},
			{"malformed", malformedEditCall, "invalid_tool_call", 502},
			{"text", "answer", "", 0},
			{"tool", validEditCall, "", 0},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				dir := t.TempDir()
				bin := filepath.Join(dir, "agy")
				if err := os.WriteFile(bin, []byte(delayedScript), 0o755); err != nil {
					t.Fatal(err)
				}
				reply, _ := json.Marshal(tc.reply)
				t.Setenv("ACP_TEST_REPLY_JSON", string(reply))
				if tc.name == "tool" {
					t.Setenv("ACP_TEST_ARGS", `{"change":{"text":"ok"}}`)
				} else if tc.name == "malformed" {
					t.Setenv("ACP_TEST_ARGS", `{"change":"wrong"}`)
				}
				useTempModelCache(t)
				cfg := config.Default()
				cfg.BinaryPath = bin
				cfg.Mode = mode
				cfg.Workdir = dir
				cfg.ACPDeferStreamStart = true
				acp.ResetSessionIndexForTest(t.TempDir())
				acp.ResetQuiesceForTest()
				SetConfig(cfg)
				t.Cleanup(func() {
					acp.CloseAll()
					acp.DropAllConvs()
					SetConfig(config.Default())
				})

				prevEmit, prevClose, prevInterval := openai.StreamEmitChunk, openai.StreamClose, config.StreamKeepaliveOverride
				t.Cleanup(func() {
					openai.StreamEmitChunk = prevEmit
					openai.StreamClose = prevClose
					config.StreamKeepaliveOverride = prevInterval
				})
				config.StreamKeepaliveOverride = 5 * time.Millisecond
				var stream strings.Builder
				openai.StreamEmitChunk = func(_ string, raw []byte) error { stream.Write(raw); return nil }
				var closeErr error
				openai.StreamClose = func(_ string, err error) { closeErr = err }

				acctHome := t.TempDir()
				signInAccount(t, acctHome, "defer@example.com")
				streamReq := pluginabi.ExecutorRequest{
					StreamID:     "defer-" + mode + "-" + tc.name,
					Model:        "agy/default",
					AuthMetadata: map[string]any{"type": config.ProviderID, "home": acctHome},
					Payload:      []byte(`{"model":"agy/default","messages":[{"role":"user","content":"hello"}],"tools":[` + typedEditTool + `]}`),
				}
				opts, _ := ResolveExecutionOptionsForRequest(streamReq, cfg)
				acp.ExecuteStream(streamReq, cfg, opts)

				if tc.code != "" {
					pe := pluginabi.AsError(closeErr)
					if pe.Code != tc.code || pe.HTTPStatus != tc.status || stream.Len() != 0 {
						t.Fatalf("want %s/%d before any payload, got %s/%d after %d bytes", tc.code, tc.status, pe.Code, pe.HTTPStatus, stream.Len())
					}
					if tc.status == 429 && pe.RetryAfterSeconds != 1800 {
						t.Fatalf("lost quota reset: %+v", pe)
					}
					return
				}
				want := `"content":"answer"`
				if tc.name == "tool" {
					want = `"tool_calls":[`
				}
				text := stream.String()
				thought := `"reasoning_content":"planning"`
				before, _, _ := strings.Cut(text, thought)
				if closeErr != nil || strings.Count(text, thought) != 1 || strings.Count(text, want) != 1 || strings.Index(text, thought) > strings.Index(text, want) || strings.Contains(before, `"content":""`) {
					t.Fatalf("unexpected response: err=%v stream=%.400s", closeErr, text)
				}
			})
		}
	}
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
