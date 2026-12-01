package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func testCodemodeAndSearchSchemas() ([]string, toolSchemaMap, []json.RawMessage) {
	tools := []json.RawMessage{
		json.RawMessage(`{"type":"function","function":{"name":"codemode","parameters":{"type":"object","properties":{"code":{"type":"string"}}}}}`),
		json.RawMessage(`{"type":"function","function":{"name":"tool_search","parameters":{"type":"object","properties":{"query":{"type":"string"},"limit":{"type":"number"}}}}}`),
		json.RawMessage(`{"type":"function","function":{"name":"edit","parameters":{"type":"object","properties":{"path":{"type":"string"},"dryRun":{"type":"boolean"},"edits":{"type":"array"},"meta":{"type":"object"}}}}}`),
	}
	return toolNamesFromSpecs(tools), toolSchemasFromSpecs(tools), tools
}

func TestExtractTagToolCallsComplexJSNoEscaping(t *testing.T) {
	declared, schemas, _ := testCodemodeAndSearchSchemas()
	bt := string(rune(96))
	jsCode := strings.Join([]string{
		"const re = /^pkg_[^\"]+\\.deb$/gm;",
		"const msg = \"hello \\\"world\\\" and 'single'\";",
		"const tpl = " + bt + "line1" + "\n" + "line2 ${1 + 2}" + bt + ";",
		"const fakeFence = \"" + bt + bt + bt + "tool_calls\\n[]\\n" + bt + bt + bt + "\";",
		"const fakeTags = \"<arg name=\\\"x\\\">1</arg> and </arg> and </tool_call>\";",
		"return { re: String(re), msg, tpl, fakeFence, fakeTags };",
	}, "\n")

	resp := "<tool_call name=\"codemode\">\n<arg name=\"code\">\n" + jsCode + "\n</arg>\n</tool_call>"
	calls, ok := extractToolCallsWithSchemas(resp, true, declared, schemas)
	if !ok || len(calls) != 1 {
		t.Fatalf("expected 1 tool call, got ok=%v len=%d", ok, len(calls))
	}
	if calls[0].Function.Name != "codemode" {
		t.Fatalf("name = %q, want codemode", calls[0].Function.Name)
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(calls[0].Function.Arguments), &args); err != nil {
		t.Fatalf("invalid arguments JSON: %v (%s)", err, calls[0].Function.Arguments)
	}
	if got, _ := args["code"].(string); got != jsCode {
		t.Fatalf("code mismatch:\ngot:  %q\nwant: %q", got, jsCode)
	}
}

func TestExtractTagToolCallsMultipleAndSchemaCoercion(t *testing.T) {
	declared, schemas, _ := testCodemodeAndSearchSchemas()
	resp := strings.Join([]string{
		"<tool_call name=\"tool_search\">",
		"<arg name=\"query\">12345</arg>",
		"<arg name=\"limit\">8</arg>",
		"</tool_call>",
		"<tool_call name=\"edit\">",
		"<arg name=\"path\">/tmp/example.txt</arg>",
		"<arg name=\"dryRun\">true</arg>",
		"<arg name=\"edits\">[{\"oldText\":\"a\",\"newText\":\"b\"}]</arg>",
		"<arg name=\"meta\">{\"k\":1}</arg>",
		"</tool_call>",
	}, "\n")

	calls, ok := extractToolCallsWithSchemas(resp, true, declared, schemas)
	if !ok || len(calls) != 2 {
		t.Fatalf("expected 2 calls, got ok=%v len=%d", ok, len(calls))
	}
	var args0 map[string]any
	if err := json.Unmarshal([]byte(calls[0].Function.Arguments), &args0); err != nil {
		t.Fatalf("args0 unmarshal: %v", err)
	}
	if q, ok := args0["query"].(string); !ok || q != "12345" {
		t.Fatalf("query = %#v, want string 12345", args0["query"])
	}
	if lim, ok := args0["limit"].(float64); !ok || lim != 8 {
		t.Fatalf("limit = %#v, want float64(8)", args0["limit"])
	}

	var args1 map[string]any
	if err := json.Unmarshal([]byte(calls[1].Function.Arguments), &args1); err != nil {
		t.Fatalf("args1 unmarshal: %v", err)
	}
	if dry, ok := args1["dryRun"].(bool); !ok || !dry {
		t.Fatalf("dryRun = %#v, want true", args1["dryRun"])
	}
	edits, ok := args1["edits"].([]any)
	if !ok || len(edits) != 1 {
		t.Fatalf("edits = %#v, want 1-elem array", args1["edits"])
	}
	meta, ok := args1["meta"].(map[string]any)
	if !ok || meta["k"] != float64(1) {
		t.Fatalf("meta = %#v, want {k:1}", args1["meta"])
	}
}

func TestExtractTagToolCallsProseFencesAndWrappers(t *testing.T) {
	declared, schemas, _ := testCodemodeAndSearchSchemas()
	fence := strings.Repeat(string(rune(96)), 3)

	proseDoc := "Here is how tool calls work:\n" + fence + "xml\n<tool_call name=\"codemode\">\n<arg name=\"code\">return 1</arg>\n</tool_call>\n" + fence + "\nDone."
	if calls, ok := extractToolCallsWithSchemas(proseDoc, true, declared, schemas); ok || len(calls) > 0 {
		t.Fatalf("prose example inside xml fence should not trigger tool call, got %+v", calls)
	}

	undeclared := "<tool_call name=\"not_a_tool\">\n<arg name=\"x\">1</arg>\n</tool_call>"
	if calls, ok := extractToolCallsWithSchemas(undeclared, true, declared, schemas); ok || len(calls) > 0 {
		t.Fatalf("undeclared tool should not trigger, got %+v", calls)
	}

	leadingXML := fence + "xml\n<tool_call name=\"tool_search\">\n<arg name=\"query\">nix</arg>\n</tool_call>\n" + fence
	calls, ok := extractToolCallsWithSchemas(leadingXML, true, declared, schemas)
	if !ok || len(calls) != 1 || calls[0].Function.Name != "tool_search" {
		t.Fatalf("leading xml fence failed: ok=%v calls=%+v", ok, calls)
	}

	withStatus := "Checking files\n<tool_call name=\"codemode\">\n<arg name=\"code\">return 42;</arg>\n</tool_call>"
	calls, ok = extractToolCallsWithSchemas(withStatus, true, declared, schemas)
	if !ok || len(calls) != 1 || calls[0].Function.Name != "codemode" {
		t.Fatalf("status + tag failed: ok=%v calls=%+v", ok, calls)
	}

	withToolFence := "Checking files\n" + fence + "tool_call\n<tool_call name=\"codemode\">\n<arg name=\"code\">return 7;</arg>\n</tool_call>\n" + fence
	calls, ok = extractToolCallsWithSchemas(withToolFence, true, declared, schemas)
	if !ok || len(calls) != 1 || calls[0].Function.Name != "codemode" {
		t.Fatalf("status + tool_call fence + tag failed: ok=%v calls=%+v", ok, calls)
	}

	legacyJSON := fence + "tool_calls\n[{\"name\":\"tool_search\",\"arguments\":{\"query\":\"legacy\"}}]\n" + fence
	calls, ok = extractToolCallsWithSchemas(legacyJSON, true, declared, schemas)
	if !ok || len(calls) != 1 || calls[0].Function.Name != "tool_search" {
		t.Fatalf("legacy JSON fallback failed: ok=%v calls=%+v", ok, calls)
	}

	selfClose := "<tool_call name=\"codemode\" />"
	calls, ok = extractToolCallsWithSchemas(selfClose, true, declared, schemas)
	if !ok || len(calls) != 1 || calls[0].Function.Arguments != "{}" {
		t.Fatalf("self-closing tag failed: ok=%v calls=%+v", ok, calls)
	}
	jsonInsideTag := "<tool_call>{\"name\":\"tool_search\",\"arguments\":{\"query\":\"inside\"}}</tool_call>"
	calls, ok = extractToolCallsWithSchemas(jsonInsideTag, true, declared, schemas)
	if !ok || len(calls) != 1 || calls[0].Function.Name != "tool_search" {
		t.Fatalf("json inside unnamed tool_call failed: ok=%v calls=%+v", ok, calls)
	}
}

func TestToolStreamFilterTagProtocol(t *testing.T) {
	fence := strings.Repeat(string(rune(96)), 3)
	f := newToolStreamFilter(true)
	sample := "<tool_call name=\"codemode\">\n<arg name=\"code\">return 1;</arg>\n</tool_call>"
	var leaked strings.Builder
	for i := 0; i < len(sample); i++ {
		leaked.WriteString(f.feed(sample[i : i+1]))
	}
	if leaked.Len() != 0 {
		t.Fatalf("leading <tool_call> leaked %q", leaked.String())
	}

	f2 := newToolStreamFilter(true)
	s2 := "Working on it\n<tool_call name=\"codemode\">\n<arg name=\"code\">return 2;</arg>\n</tool_call>"
	var out2 strings.Builder
	for i := 0; i < len(s2); i++ {
		out2.WriteString(f2.feed(s2[i : i+1]))
	}
	if out2.String() != "Working on it\n" {
		t.Fatalf("emitted = %q, want Working on it", out2.String())
	}

	f3 := newToolStreamFilter(true)
	s3 := "<div>hello</div>\n<span>world</span>"
	var out3 strings.Builder
	for i := 0; i < len(s3); i++ {
		out3.WriteString(f3.feed(s3[i : i+1]))
	}
	out3.WriteString(f3.tail())
	if out3.String() != s3 {
		t.Fatalf("HTML output = %q, want %q", out3.String(), s3)
	}

	f4 := newToolStreamFilter(true)
	s4 := fence + "xml\n<tool_call name=\"codemode\">\n<arg name=\"code\">return 3;</arg>\n</tool_call>\n" + fence
	var out4 strings.Builder
	for i := 0; i < len(s4); i++ {
		out4.WriteString(f4.feed(s4[i : i+1]))
	}
	if out4.Len() != 0 {
		t.Fatalf("leading xml-fenced <tool_call> leaked %q", out4.String())
	}

	f5 := newToolStreamFilter(true)
	s5 := "Example:\n" + fence + "xml\n<tool_call name=\"codemode\"/>\n" + fence + "\nEnd"
	var out5 strings.Builder
	for i := 0; i < len(s5); i++ {
		out5.WriteString(f5.feed(s5[i : i+1]))
	}
	out5.WriteString(f5.tail())
	if out5.String() != s5 {
		t.Fatalf("prose xml fence = %q, want %q", out5.String(), s5)
	}
}

func TestToolCallFormatConfigAndConvScope(t *testing.T) {
	fence := strings.Repeat(string(rune(96)), 3)
	cfgDefault, err := parsePluginConfig(nil)
	if err != nil {
		t.Fatalf("parse default: %v", err)
	}
	if effectiveToolCallFormat(cfgDefault) != toolCallFormatTag {
		t.Fatalf("default format = %q, want tag", effectiveToolCallFormat(cfgDefault))
	}

	cfgJSON, err := parsePluginConfig([]byte("tool_call_format: json\n"))
	if err != nil || effectiveToolCallFormat(cfgJSON) != toolCallFormatJSON {
		t.Fatalf("top-level json: cfg=%q err=%v", cfgJSON.ToolCallFormat, err)
	}
	cfgNested, err := parsePluginConfig([]byte("antigravity:\n  tool-call-format: json\n"))
	if err != nil || effectiveToolCallFormat(cfgNested) != toolCallFormatJSON {
		t.Fatalf("nested json: cfg=%q err=%v", cfgNested.ToolCallFormat, err)
	}
	if _, err := parsePluginConfig([]byte("tool_call_format: yaml\n")); err == nil {
		t.Fatalf("expected error for invalid tool_call_format")
	}

	opts := agyOptions{NativeModel: "gemini-4-neon-high", ReasoningEffort: "high"}
	sTag := convScope(cfgDefault, opts)
	sJSON := convScope(cfgJSON, opts)
	if sTag == sJSON {
		t.Fatalf("convScope did not change when tool_call_format changed: %q", sTag)
	}

	_, _, tools := testCodemodeAndSearchSchemas()
	req := chatCompletionRequest{
		Messages: []chatMessage{{Role: "user", Content: json.RawMessage(`"hi"`)}},
		Tools:    tools,
	}
	sysTag, _, err := buildChatPromptSplitFor(req, "", nil, toolCallFormatTag)
	if err != nil || !strings.Contains(sysTag, "<tool_call name=") || strings.Contains(sysTag, fence+"tool_calls") {
		t.Fatalf("tag system prompt unexpected: err=%v\n%s", err, sysTag)
	}
	sysJSON, _, err := buildChatPromptSplitFor(req, "", nil, toolCallFormatJSON)
	if err != nil || !strings.Contains(sysJSON, fence+"tool_calls") {
		t.Fatalf("json system prompt unexpected: err=%v\n%s", err, sysJSON)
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
	cfg := currentConfig()
	if err := os.WriteFile(cfg.BinaryPath, []byte(fakeACPAgyTag), 0o755); err != nil {
		t.Fatal(err)
	}
	turn2Flag := cfg.Workdir + "/turn2.flag"
	t.Setenv("ACP_TAG_TURN2", turn2Flag)

	_, _, tools := testCodemodeAndSearchSchemas()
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
	origEmit, origClose := chatStreamEmitChunk, chatStreamClose
	chatStreamEmitChunk = func(_ string, data []byte) error {
		chunks = append(chunks, string(data))
		return nil
	}
	chatStreamClose = func(_ string, err error) { closeErr = err }
	t.Cleanup(func() {
		chatStreamEmitChunk = origEmit
		chatStreamClose = origClose
	})

	req1 := rpcExecutorRequest{StreamID: "s1", Model: "agy/gemini-4-hydrogen-xhigh", Metadata: map[string]any{"request_path": "/v1/chat/completions"}, Payload: payload1}
	opts, _ := resolveExecutionOptionsForRequest(req1, cfg)
	executeStreamACP(req1, cfg, opts)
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
	req2 := rpcExecutorRequest{StreamID: "s2", Model: "agy/gemini-4-hydrogen-xhigh", Metadata: map[string]any{"request_path": "/v1/chat/completions"}, Payload: payload2}
	opts2, _ := resolveExecutionOptionsForRequest(req2, cfg)
	executeStreamACP(req2, cfg, opts2)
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
