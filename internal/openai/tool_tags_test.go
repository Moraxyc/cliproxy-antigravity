package openai

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
)

func testCodemodeAndSearchSchemas() ([]string, ToolSchemaMap, []json.RawMessage) {
	tools := []json.RawMessage{
		json.RawMessage(`{"type":"function","function":{"name":"codemode","parameters":{"type":"object","properties":{"code":{"type":"string"}}}}}`),
		json.RawMessage(`{"type":"function","function":{"name":"tool_search","parameters":{"type":"object","properties":{"query":{"type":"string"},"limit":{"type":"number"}}}}}`),
		json.RawMessage(`{"type":"function","function":{"name":"edit","parameters":{"type":"object","properties":{"path":{"type":"string"},"dryRun":{"type":"boolean"},"edits":{"type":"array"},"meta":{"type":"object"}}}}}`),
	}
	return ToolNamesFromSpecs(tools), ToolSchemasFromSpecs(tools), tools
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
	calls, ok := ExtractToolCallsWithSchemas(resp, true, declared, schemas)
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

	calls, ok := ExtractToolCallsWithSchemas(resp, true, declared, schemas)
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
	if calls, ok := ExtractToolCallsWithSchemas(proseDoc, true, declared, schemas); ok || len(calls) > 0 {
		t.Fatalf("prose example inside xml fence should not trigger tool call, got %+v", calls)
	}

	undeclared := "<tool_call name=\"not_a_tool\">\n<arg name=\"x\">1</arg>\n</tool_call>"
	if calls, ok := ExtractToolCallsWithSchemas(undeclared, true, declared, schemas); ok || len(calls) > 0 {
		t.Fatalf("undeclared tool should not trigger, got %+v", calls)
	}

	leadingXML := fence + "xml\n<tool_call name=\"tool_search\">\n<arg name=\"query\">nix</arg>\n</tool_call>\n" + fence
	calls, ok := ExtractToolCallsWithSchemas(leadingXML, true, declared, schemas)
	if !ok || len(calls) != 1 || calls[0].Function.Name != "tool_search" {
		t.Fatalf("leading xml fence failed: ok=%v calls=%+v", ok, calls)
	}

	withStatus := "Checking files\n<tool_call name=\"codemode\">\n<arg name=\"code\">return 42;</arg>\n</tool_call>"
	calls, ok = ExtractToolCallsWithSchemas(withStatus, true, declared, schemas)
	if !ok || len(calls) != 1 || calls[0].Function.Name != "codemode" {
		t.Fatalf("status + tag failed: ok=%v calls=%+v", ok, calls)
	}

	withToolFence := "Checking files\n" + fence + "tool_call\n<tool_call name=\"codemode\">\n<arg name=\"code\">return 7;</arg>\n</tool_call>\n" + fence
	calls, ok = ExtractToolCallsWithSchemas(withToolFence, true, declared, schemas)
	if !ok || len(calls) != 1 || calls[0].Function.Name != "codemode" {
		t.Fatalf("status + tool_call fence + tag failed: ok=%v calls=%+v", ok, calls)
	}

	legacyJSON := fence + "tool_calls\n[{\"name\":\"tool_search\",\"arguments\":{\"query\":\"legacy\"}}]\n" + fence
	calls, ok = ExtractToolCallsWithSchemas(legacyJSON, true, declared, schemas)
	if !ok || len(calls) != 1 || calls[0].Function.Name != "tool_search" {
		t.Fatalf("legacy JSON fallback failed: ok=%v calls=%+v", ok, calls)
	}

	selfClose := "<tool_call name=\"codemode\" />"
	calls, ok = ExtractToolCallsWithSchemas(selfClose, true, declared, schemas)
	if !ok || len(calls) != 1 || calls[0].Function.Arguments != "{}" {
		t.Fatalf("self-closing tag failed: ok=%v calls=%+v", ok, calls)
	}
	jsonInsideTag := "<tool_call>{\"name\":\"tool_search\",\"arguments\":{\"query\":\"inside\"}}</tool_call>"
	calls, ok = ExtractToolCallsWithSchemas(jsonInsideTag, true, declared, schemas)
	if !ok || len(calls) != 1 || calls[0].Function.Name != "tool_search" {
		t.Fatalf("json inside unnamed tool_call failed: ok=%v calls=%+v", ok, calls)
	}
}

func TestToolStreamFilterTagProtocol(t *testing.T) {
	fence := strings.Repeat(string(rune(96)), 3)
	f := NewToolStreamFilter(true)
	sample := "<tool_call name=\"codemode\">\n<arg name=\"code\">return 1;</arg>\n</tool_call>"
	var leaked strings.Builder
	for i := 0; i < len(sample); i++ {
		leaked.WriteString(f.Feed(sample[i : i+1]))
	}
	if leaked.Len() != 0 {
		t.Fatalf("leading <tool_call> leaked %q", leaked.String())
	}

	f2 := NewToolStreamFilter(true)
	s2 := "Working on it\n<tool_call name=\"codemode\">\n<arg name=\"code\">return 2;</arg>\n</tool_call>"
	var out2 strings.Builder
	for i := 0; i < len(s2); i++ {
		out2.WriteString(f2.Feed(s2[i : i+1]))
	}
	if out2.String() != "Working on it\n" {
		t.Fatalf("emitted = %q, want Working on it", out2.String())
	}

	f3 := NewToolStreamFilter(true)
	s3 := "<div>hello</div>\n<span>world</span>"
	var out3 strings.Builder
	for i := 0; i < len(s3); i++ {
		out3.WriteString(f3.Feed(s3[i : i+1]))
	}
	out3.WriteString(f3.Tail())
	if out3.String() != s3 {
		t.Fatalf("HTML output = %q, want %q", out3.String(), s3)
	}

	f4 := NewToolStreamFilter(true)
	s4 := fence + "xml\n<tool_call name=\"codemode\">\n<arg name=\"code\">return 3;</arg>\n</tool_call>\n" + fence
	var out4 strings.Builder
	for i := 0; i < len(s4); i++ {
		out4.WriteString(f4.Feed(s4[i : i+1]))
	}
	if out4.Len() != 0 {
		t.Fatalf("leading xml-fenced <tool_call> leaked %q", out4.String())
	}

	f5 := NewToolStreamFilter(true)
	s5 := "Example:\n" + fence + "xml\n<tool_call name=\"codemode\"/>\n" + fence + "\nEnd"
	var out5 strings.Builder
	for i := 0; i < len(s5); i++ {
		out5.WriteString(f5.Feed(s5[i : i+1]))
	}
	out5.WriteString(f5.Tail())
	if out5.String() != s5 {
		t.Fatalf("prose xml fence = %q, want %q", out5.String(), s5)
	}
}

func TestBuildChatPromptSplitForToolCallFormat(t *testing.T) {
	fence := strings.Repeat(string(rune(96)), 3)
	_, _, tools := testCodemodeAndSearchSchemas()
	req := CompletionRequest{
		Messages: []Message{{Role: "user", Content: json.RawMessage(`"hi"`)}},
		Tools:    tools,
	}
	sysTag, _, err := BuildChatPromptSplit(req, "", nil, config.ToolCallFormatTag)
	if err != nil || !strings.Contains(sysTag, "<tool_call name=") || strings.Contains(sysTag, fence+"tool_calls") {
		t.Fatalf("tag system prompt unexpected: err=%v\n%s", err, sysTag)
	}
	sysJSON, _, err := BuildChatPromptSplit(req, "", nil, config.ToolCallFormatJSON)
	if err != nil || !strings.Contains(sysJSON, fence+"tool_calls") {
		t.Fatalf("json system prompt unexpected: err=%v\n%s", err, sysJSON)
	}

	manyTools := make([]json.RawMessage, 25)
	for i := range manyTools {
		name := "tool_" + string(rune('a'+i))
		manyTools[i] = json.RawMessage(`{"type":"function","function":{"name":"` + name + `","parameters":{"type":"object"}}}`)
	}
	manyReq := CompletionRequest{
		Messages: []Message{{Role: "user", Content: json.RawMessage(`"hi"`)}},
		Tools:    manyTools,
	}
	sysMany, _, err := BuildChatPromptSplit(manyReq, "", nil, config.ToolCallFormatTag)
	if err != nil || !strings.Contains(sysMany, "tool_y") {
		t.Fatalf("BuildChatPromptSplit truncated tools: err=%v", err)
	}
}

func TestToolCallFormatJSONIgnoresTagBlocks(t *testing.T) {
	declared, schemas, _ := testCodemodeAndSearchSchemas()
	sample := "<tool_call name=\"codemode\">\n<arg name=\"code\">return 1;</arg>\n</tool_call>"
	if calls, ok := ExtractToolCallsForFormat(sample, true, declared, schemas, config.ToolCallFormatJSON); ok || len(calls) > 0 {
		t.Fatalf("json format must not parse <tool_call> tags, got %+v", calls)
	}
	f := NewToolStreamFilterForFormat(true, config.ToolCallFormatJSON)
	var streamed strings.Builder
	for i := 0; i < len(sample); i++ {
		streamed.WriteString(f.Feed(sample[i : i+1]))
	}
	streamed.WriteString(f.Tail())
	if streamed.String() != sample {
		t.Fatalf("json stream filter altered literal <tool_call> text: got %q, want %q", streamed.String(), sample)
	}
}

func TestToolSchemasComposedAndEnumTypes(t *testing.T) {
	tools := []json.RawMessage{
		json.RawMessage(`{"type":"function","function":{"name":"probe","parameters":{"type":"object","properties":{"optStr":{"anyOf":[{"type":"string"},{"type":"null"}]},"oneOfStr":{"oneOf":[{"type":"string"},{"type":"null"}]},"allOfStr":{"allOf":[{"type":"string","minLength":1}]},"strEnum":{"enum":["0","1","true"]},"strConst":{"const":"42"},"numWithStrDesc":{"type":"integer","description":"do not confuse with \"string\""},"mixed":{"anyOf":[{"type":"string"},{"type":"object"}]}}}}}`),
	}
	declared := ToolNamesFromSpecs(tools)
	schemas := ToolSchemasFromSpecs(tools)

	resp := `<tool_call name="probe">
<arg name="optStr">12345</arg>
<arg name="oneOfStr">true</arg>
<arg name="allOfStr">false</arg>
<arg name="strEnum">0</arg>
<arg name="strConst">42</arg>
<arg name="numWithStrDesc">99</arg>
<arg name="mixed">{"k":1}</arg>
</tool_call>`

	calls, ok := ExtractToolCallsWithSchemas(resp, true, declared, schemas)
	if !ok || len(calls) != 1 {
		t.Fatalf("expected 1 call, got ok=%v len=%d", ok, len(calls))
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(calls[0].Function.Arguments), &args); err != nil {
		t.Fatalf("unmarshal args: %v", err)
	}
	for _, key := range []string{"optStr", "oneOfStr", "allOfStr", "strEnum", "strConst"} {
		if _, isStr := args[key].(string); !isStr {
			t.Fatalf("expected %s to stay string, got %T (%#v)", key, args[key], args[key])
		}
	}
	if v, isNum := args["numWithStrDesc"].(float64); !isNum || v != 99 {
		t.Fatalf("expected numWithStrDesc=99, got %T (%#v)", args["numWithStrDesc"], args["numWithStrDesc"])
	}
	if m, isMap := args["mixed"].(map[string]any); !isMap || m["k"] != float64(1) {
		t.Fatalf("expected mixed object to parse as object, got %T (%#v)", args["mixed"], args["mixed"])
	}
}
