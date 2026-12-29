package openai

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

func TestPriorToolCallsSynthesizeMissingIDsDeterministically(t *testing.T) {
	raw := json.RawMessage(`[{"type":"function","function":{"name":"read","arguments":"{}"}},{"type":"function","id":"given-2","function":{"name":"bash","arguments":"{\"command\":\"ls\"}"}}]`)
	var b strings.Builder
	writePriorToolCalls(&b, raw)
	out := b.String()
	if !strings.Contains(out, `<invoke name="read" id="call_1">`) {
		t.Fatalf("missing id not synthesized: %q", out)
	}
	if !strings.Contains(out, `<invoke name="bash" id="given-2">`) {
		t.Fatalf("declared id not preserved: %q", out)
	}
}

func TestDeclaredToolsAndNames(t *testing.T) {
	payload := []byte(`{"tools":[{"type":"function","function":{"name":"bash"}},{"type":"function","function":{"name":"subagent"}}]}`)
	got := ToolNamesFromSpecs(DeclaredTools(payload))
	if len(got) != 2 || got[0] != "bash" || got[1] != "subagent" {
		t.Fatalf("DeclaredTools names = %v", got)
	}
	if tools := DeclaredTools([]byte(`{"model":"agy/default"}`)); len(tools) != 0 {
		t.Fatalf("expected no tools, got %v", tools)
	}
}

func TestNormalizeArgumentsKeepsPlainObject(t *testing.T) {
	if got := NormalizeArguments(json.RawMessage(`{"command":"ls"}`)); got != `{"command":"ls"}` {
		t.Fatalf("got %q", got)
	}
	if got := NormalizeArguments(json.RawMessage(`"{\"command\":\"ls\"}"`)); got != `{"command":"ls"}` {
		t.Fatalf("unquoted got %q", got)
	}
	if got := NormalizeArguments(nil); got != "{}" {
		t.Fatalf("nil got %q", got)
	}
}

func TestResolveToolNameIsStrict(t *testing.T) {
	declared := []string{"read", "bash", "subagent", "codemode", "tools:search", "read-file"}
	cases := map[string]string{
		"subagent":       "subagent",
		"Subagent":       "subagent",
		"Agent":          "subagent",
		"task":           "subagent",
		"tools:subagent": "subagent",
		"search":         "tools:search",
		"readfile":       "read",
		"read-file":      "read-file",
		"shell":          "bash",
		"unknown_tool":   "unknown_tool",
		"code":           "code",
	}
	for in, want := range cases {
		if got := ResolveToolName(in, declared); got != want {
			t.Errorf("ResolveToolName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestResolveToolNameSkipsAmbiguousNamespace(t *testing.T) {
	declared := []string{"fs:read", "net:read"}
	if got := ResolveToolName("read", declared); got != "read" {
		t.Fatalf("ambiguous suffix resolved to %q", got)
	}
}

func TestParseToolCallsRewritesAlias(t *testing.T) {
	tools := DeclaredTools([]byte(`{"tools":[{"type":"function","function":{"name":"read"}},{"type":"function","function":{"name":"subagent","parameters":{"properties":{"agent":{"type":"string"}}}}}]}`))
	raw, err := MakeChatCompletion("agy/test", tools, agytypes.Result{
		Status:   "SUCCESS",
		Response: "<function_calls>\n<invoke name=\"Agent\">\n<parameter name=\"agent\">scout</parameter>\n</invoke>\n</function_calls>",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"name":"subagent"`) {
		t.Fatalf("expected Agent -> subagent rewrite, got %s", raw)
	}
}

func TestToolTagWhitespaceAndDiagnostics(t *testing.T) {
	tools := DeclaredTools([]byte(`{"tools":[{"type":"function","function":{"name":"codemode","parameters":{"properties":{"code":{"type":"string"}}}}}]}`))
	const open = "<invoke  name = \"codemode\" >\n"
	wrap := func(body string) string { return "<function_calls>" + open + body + "</invoke></function_calls>" }
	const param = "<parameter\tname = \"code\" >return 1</parameter>"
	calls, ok, err := DecodeToolReply(wrap(param), tools)
	if err != nil || !ok || len(calls) != 1 || calls[0].Function.Arguments != `{"code":"return 1"}` {
		t.Fatalf("unexpected calls: %v, %v", calls, err)
	}
	var pos toolPosition
	_, reason := parseToolCallsWithReason(wrap(param+"private-text"), tools, ToolNamesFromSpecs(tools), &pos)
	if reason != "invalid_parameter_tag" || pos.offset != len(open+param) || pos.token != "text" {
		t.Fatalf("unexpected diagnostic: %s %+v", reason, pos)
	}
	// Literal <parameter ...> inside a closed string parameter stays data (PR #110),
	// while duplicate parameters, extra attributes, and unclosed string parameters are rejected.
	for _, bad := range []string{param + param, `<parameter name="code" extra="x">x</parameter>`, `<parameter name="code">unclosed`} {
		if _, valid, err := DecodeToolReply(wrap(bad), tools); valid || err == nil {
			t.Fatal("accepted ambiguous tool call")
		}
	}
}

func TestParseToolCallsComplexJSNoEscaping(t *testing.T) {
	tools := DeclaredTools([]byte(`{"tools":[{"type":"function","function":{"name":"codemode","parameters":{"type":"object","properties":{"code":{"type":"string"}}}}}]}`))
	bt := string(rune(96))
	jsCode := strings.Join([]string{
		"const re = /^pkg_[^\"]+\\.deb$/gm;",
		"const msg = \"hello \\\"world\\\" and 'single'\";",
		"const tpl = " + bt + "line1" + "\n" + "line2 $" + "{1 + 2}" + bt + ";",
		"const fakeFence = \"" + bt + bt + bt + "tool_calls\\n[]\\n" + bt + bt + bt + "\";",
		"const closeInvoke = \"</invoke>\";",
		"return { re: String(re), msg, tpl, fakeFence, closeInvoke };",
	}, "\n")

	resp := "<function_calls>\n<invoke name=\"codemode\">\n<parameter name=\"code\">\n" + jsCode + "\n</parameter>\n</invoke>\n</function_calls>"
	calls, ok := ParseToolCalls(resp, tools)
	if !ok || len(calls) != 1 {
		t.Fatalf("expected 1 tool call, got ok=%v len=%d", ok, len(calls))
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(calls[0].Function.Arguments), &args); err != nil {
		t.Fatalf("invalid arguments JSON: %v (%s)", err, calls[0].Function.Arguments)
	}
	if got, _ := args["code"].(string); got != jsCode {
		t.Fatalf("code mismatch:\ngot:  %q\nwant: %q", got, jsCode)
	}
}

func TestParseToolCallsInvokeFormat(t *testing.T) {
	tools := DeclaredTools([]byte(`{"tools":[{"type":"function","function":{"name":"bash","parameters":{"properties":{"command":{"type":"string"},"timeout":{"type":"number"},"mode":{"enum":["42"]},"pattern":{"anyOf":[{"type":"string"}]}}}}}]}`))
	response := "<function_calls>\n<invoke name=\"Bash\">\n<parameter name=\"command\">rg -n 'version\\s*=' \"a b\"\necho done</parameter>\n<parameter name=\"timeout\">30</parameter>\n</invoke>\n<invoke name=\"bash\" id=\"call_1\">\n<parameter name=\"command\">printf '</invoke>'</parameter>\n<parameter name=\"mode\">42</parameter>\n<parameter name=\"pattern\">7</parameter>\n</invoke>\n</function_calls>"
	calls, ok := ParseToolCalls(response, tools)
	if !ok || len(calls) != 2 {
		t.Fatalf("expected two calls, got ok=%v calls=%v", ok, calls)
	}
	if calls[0].Function.Name != "bash" || calls[0].Function.Arguments != `{"command":"rg -n 'version\\s*=' \"a b\"\necho done","timeout":30}` {
		t.Fatalf("unexpected first call: %s %s", calls[0].Function.Name, calls[0].Function.Arguments)
	}
	if calls[1].Function.Arguments != `{"command":"printf '\u003c/invoke\u003e'","mode":"42","pattern":"7"}` {
		t.Fatalf("a closing tag in a value or a string enum must survive, got %s", calls[1].Function.Arguments)
	}
	if _, ok := ParseToolCalls(`Example: <invoke name="bash"></invoke>`, tools); ok {
		t.Fatal("a block quoted inside prose must stay text")
	}
	if calls, ok := ParseToolCalls("```tool_calls\n<invoke name=\"bash\">\n<parameter name=\"command\">ls</parameter>\n</invoke>\n```", tools); !ok || calls[0].Function.Arguments != `{"command":"ls"}` {
		t.Fatalf("the earlier ```tool_calls fence must still parse, got ok=%v calls=%v", ok, calls)
	}
}

func TestParseToolCallsDecodesOnlyKnownParameterKinds(t *testing.T) {
	for _, tt := range []struct{ name, schema, value, want string }{
		{"allOf string", `{"allOf":[{"type":"string"}]}`, `true`, `"true"`},
		{"allOf numeric with untyped branch", `{"allOf":[{"description":"count"},{"type":"integer"}]}`, `123`, `123`},
		{"allOf narrows a union", `{"type":["string","integer"],"allOf":[{"type":"string"}]}`, `123`, `"123"`},
		{"unresolved reference", `{"$ref":"#/$defs/label"}`, `123`, `"123"`},
		{"description only", `{"description":"label"}`, `123`, `"123"`},
		{"unconstrained union branch", `{"anyOf":[{"type":"integer"},{}]}`, `123`, `"123"`},
		{"declared boolean", `{"type":"boolean"}`, `true`, `true`},
		{"nullable integer", `{"type":["integer","null"]}`, `null`, `null`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tools := DeclaredTools([]byte(`{"tools":[{"type":"function","function":{"name":"sample","parameters":{"properties":{"value":` + tt.schema + `}}}}]}`))
			response := `<function_calls><invoke name="sample"><parameter name="value">` + tt.value + `</parameter></invoke></function_calls>`
			calls, ok := ParseToolCalls(response, tools)
			if !ok || len(calls) != 1 || calls[0].Function.Arguments != `{"value":`+tt.want+`}` {
				t.Fatalf("expected value %s, got ok=%v calls=%v", tt.want, ok, calls)
			}
		})
	}
}

func TestParseToolCallsRejectsMalformedTypedScalars(t *testing.T) {
	tools := DeclaredTools([]byte(`{"tools":[{"type":"function","function":{"name":"sample","parameters":{"properties":{"count":{"type":"integer"},"flag":{"type":"boolean"}}}}}]}`))
	for name, param := range map[string]string{
		"integer as text":   `<parameter name="count">oops</parameter>`,
		"integer as string": `<parameter name="count">"42"</parameter>`,
		"empty integer":     `<parameter name="count"></parameter>`,
		"boolean as text":   `<parameter name="flag">True</parameter>`,
	} {
		t.Run(name, func(t *testing.T) {
			response := `<function_calls><invoke name="sample">` + param + `</invoke></function_calls>`
			if calls, ok := ParseToolCalls(response, tools); ok || len(calls) != 0 {
				t.Fatalf("expected text, got ok=%v calls=%v", ok, calls)
			}
		})
	}
}

func TestBuildChatPromptKeepsUndecodableToolArguments(t *testing.T) {
	payload := []byte(`{"model":"agy/default","messages":[{"role":"system","content":"sys"},{"role":"user","content":"hi"},` +
		`{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"bash","arguments":"{\"command\":\"printf '\\x'\"}"}}]}],` +
		`"tools":[{"type":"function","function":{"name":"bash"}}]}`,
	)
	req, err := DecodeRequest(payload)
	if err != nil {
		t.Fatal(err)
	}
	prompt, err := BuildChatPromptWithAttachments(req, "", "", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prompt, `printf '\\x'`) || strings.Contains(prompt, `<invoke name="bash"`) {
		t.Fatalf("undecodable arguments were dropped from inline replay:\n%s", prompt)
	}
	_, splitUser, err := BuildChatPromptSplit(req, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(splitUser, `printf '\\x'`) || strings.Contains(splitUser, `<invoke name="bash"`) {
		t.Fatalf("undecodable arguments were dropped from split replay:\n%s", splitUser)
	}
}

func TestParseToolCallsTrimsOneBoundaryLineBreak(t *testing.T) {
	tools := DeclaredTools([]byte(`{"tools":[{"type":"function","function":{"name":"sample","parameters":{"properties":{"path":{"type":"string"}}}}}]}`))
	for _, tt := range []struct{ name, value, want string }{
		{"LF", "\n/tmp/a\n", "/tmp/a"},
		{"CRLF", "\r\n/tmp/a\r\n", "/tmp/a"},
		{"extra line breaks and spaces", "\r\n\n  a\nb  \r\n\n", "\n  a\nb  \r\n"},
		{"spaces and tabs", " \ta\t ", " \ta\t "},
		{"opening only", "\na", "a"},
		{"closing only", "a\n", "a"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			response := `<function_calls><invoke name="sample"><parameter name="path">` + tt.value + `</parameter></invoke></function_calls>`
			calls, ok := ParseToolCalls(response, tools)
			if !ok || len(calls) != 1 {
				t.Fatalf("expected one call, got ok=%v calls=%v", ok, calls)
			}
			var args map[string]string
			if err := json.Unmarshal([]byte(calls[0].Function.Arguments), &args); err != nil || args["path"] != tt.want {
				t.Fatalf("got path %q, err=%v; want %q", args["path"], err, tt.want)
			}
		})
	}
}

func TestParseToolCallsWrapperValidation(t *testing.T) {
	tools := DeclaredTools([]byte(`{"tools":[{"type":"function","function":{"name":"sample","parameters":{"properties":{"label":{"type":"string"}}}}},{"type":"function","function":{"name":"no_args"}}]}`))
	const invoke = `<invoke name="sample"></invoke>`
	const opening = `<function_calls>`
	const closing = `</function_calls>`
	if calls, ok := ParseToolCalls("```tool_calls\r\n"+invoke+"\r\n```", tools); !ok || len(calls) != 1 {
		t.Fatalf("expected the legacy fence with CRLF to parse, got ok=%v calls=%v", ok, calls)
	}
	for name, response := range map[string]string{
		"XML example in prose":    "Example: " + opening + invoke + closing,
		"fenced example in prose": "Example:\n```tool_calls\n" + invoke + "\n```",
		"unwrapped invoke":        invoke,
		"unclosed XML wrapper":    opening + invoke,
		"unclosed fence":          "```tool_calls\n" + invoke,
		"inline fence opening":    "```tool_calls" + invoke + "\n```",
		"inline fence closing":    "```tool_calls\n" + invoke + "```",
		"text after wrapper":      opening + invoke + closing + " Example text",
		"incomplete second call":  opening + invoke + `<invoke name="sample">` + closing,
		"unknown second tool":     opening + invoke + `<invoke name="other"></invoke>` + closing,
		"malformed parameter":     opening + invoke + `<invoke name="sample"><parameter name="label">note </parameter> more text</parameter></invoke>` + closing,
		"duplicate parameter":     opening + invoke + `<invoke name="sample"><parameter name="label">one</parameter><parameter name="label">two</parameter></invoke>` + closing,
		"undeclared parameter":    opening + invoke + `<invoke name="sample"><parameter name="extra">note</parameter></invoke>` + closing,
		"no parameters declared":  opening + invoke + `<invoke name="no_args"><parameter name="label">note</parameter></invoke>` + closing,
	} {
		t.Run(name, func(t *testing.T) {
			if calls, ok := ParseToolCalls(response, tools); ok || len(calls) != 0 {
				t.Fatalf("expected text, got ok=%v calls=%v", ok, calls)
			}
		})
	}
}

func TestParseToolCallsLeavesJSONExamplesAsText(t *testing.T) {
	tools := DeclaredTools([]byte(`{"tools":[{"type":"function","function":{"name":"sample"}}]}`))
	const object = `{"name":"sample","arguments":{"label":"a note"}}`
	for _, response := range []string{object, "```tool_calls\n" + object + "\n```", "```tool_calls\n[" + object + "]\n```"} {
		if calls, ok := ParseToolCalls(response, tools); ok || len(calls) != 0 {
			t.Errorf("expected %q as text, got ok=%v calls=%v", response, ok, calls)
		}
	}
}

func TestParseToolCallsRejectsMalformedContainerParameters(t *testing.T) {
	tools := DeclaredTools([]byte(`{"tools":[{"type":"function","function":{"name":"sample","parameters":{"properties":{"record":{"type":"object"},"items":{"type":"array"},"either":{"anyOf":[{"type":"object"},{"type":"array"}]},"note":{"type":["string","object"]},"count":{"oneOf":[{"type":"number"},{"type":"object"}]},"requiredRecord":{"type":"object","anyOf":[{"required":["label"]}]},"nullableRecord":{"type":["object","null"]},"unconstrainedChoice":{"anyOf":[{"type":"object"},{}]},"onlyRecord":{"type":["object","array"],"allOf":[{"type":"object"}]}}}}}]}`))
	const first = `<invoke name="sample"></invoke>`
	for _, tt := range []struct{ name, param, value, want string }{
		{"empty object", "record", "", ""},
		{"unfinished object", "record", `{"label":`, ""},
		{"unfinished array", "items", `["label"`, ""},
		{"array instead of object", "record", `[]`, ""},
		{"object instead of array", "items", `{}`, ""},
		{"quoted object", "record", `"{}"`, ""},
		{"scalar instead of container", "either", `5`, ""},
		{"string alternative stays verbatim", "note", "  {note \\s  ", `{"note":"  {note \\s  "}`},
		{"number alternative stays numeric", "count", `5`, `{"count":5}`},
		{"malformed object with an untyped subschema", "requiredRecord", `{"label":`, ""},
		{"malformed nullable object", "nullableRecord", `{"label":`, ""},
		{"null alternative stays null", "nullableRecord", `null`, `{"nullableRecord":null}`},
		{"unconstrained alternative allows text", "unconstrainedChoice", `note`, `{"unconstrainedChoice":"note"}`},
		{"allOf keeps the allowed container", "onlyRecord", `{}`, `{"onlyRecord":{}}`},
		{"allOf rejects the excluded container", "onlyRecord", `[]`, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			response := `<function_calls>` + first + `<invoke name="sample"><parameter name="` + tt.param + `">` + tt.value + `</parameter></invoke></function_calls>`
			calls, ok := ParseToolCalls(response, tools)
			if tt.want == "" {
				if ok || len(calls) != 0 {
					t.Fatalf("expected the entire batch to stay text, got ok=%v calls=%v", ok, calls)
				}
			} else if !ok || len(calls) != 2 || calls[1].Function.Arguments != tt.want {
				t.Fatalf("expected two calls and %s as the second call's arguments, got ok=%v calls=%v", tt.want, ok, calls)
			}
		})
	}
}

func TestParseToolCallsNestedStringSchemas(t *testing.T) {
	tools := DeclaredTools([]byte(`{"tools":[{"type":"function","function":{"name":"ask_user","parameters":{"properties":{"message":{"type":"string"},"requestedSchema":{"type":"object","properties":{"db":{"type":"string"}}},"items":{"type":"array","items":{"type":"object","properties":{"label":{"type":"string"}}}},"paths":{"anyOf":[{"type":"string"},{"type":"array","items":{"type":"string"}}]},"count":{"type":"integer","description":"number, not a \"string\""},"note":{"type":"string"}}}}}]}`))
	response := "<function_calls>\n" +
		"<invoke name=\"ask_user\">\n" +
		"<parameter name=\"message\">Pick one</parameter>\n" +
		"<parameter name=\"requestedSchema\">{\"properties\":{\"db\":{\"type\":\"string\"}}}</parameter>\n" +
		"<parameter name=\"items\">[{\"label\":\"first\"}]</parameter>\n" +
		"<parameter name=\"paths\">[\"src\",\"test\"]</parameter>\n" +
		"<parameter name=\"count\">5</parameter>\n" +
		"<parameter name=\"note\">{\"keep\":\"as string\"}</parameter>\n" +
		"</invoke>\n" +
		"</function_calls>"

	calls, ok := ParseToolCalls(response, tools)
	if !ok || len(calls) != 1 {
		t.Fatalf("expected one call, got ok=%v calls=%v", ok, calls)
	}
	const want = `{"count":5,"items":[{"label":"first"}],"message":"Pick one","note":"{\"keep\":\"as string\"}","paths":["src","test"],"requestedSchema":{"properties":{"db":{"type":"string"}}}}`
	if got := calls[0].Function.Arguments; got != want {
		t.Fatalf("arguments:\n got %s\nwant %s", got, want)
	}
}

func TestBuildChatPromptSplitForwardsAllToolsInFunctionCallsFormat(t *testing.T) {
	manyTools := make([]json.RawMessage, 25)
	for i := range manyTools {
		name := "tool_" + string(rune('a'+i))
		manyTools[i] = json.RawMessage(`{"type":"function","function":{"name":"` + name + `","parameters":{"type":"object"}}}`)
	}
	manyReq := CompletionRequest{
		Messages: []Message{{Role: "user", Content: json.RawMessage(`"hi"`)}},
		Tools:    manyTools,
	}
	sysMany, _, err := BuildChatPromptSplit(manyReq, "", nil)
	if err != nil || !strings.Contains(sysMany, "tool_y") || !strings.Contains(sysMany, "<function_calls>") {
		t.Fatalf("BuildChatPromptSplit unexpected: err=%v\n%s", err, sysMany)
	}
}

// Streaming clients require choices[].delta.tool_calls[].index on every call,
// including the first one at index 0 (issue #77).
func TestToolCallsMarshalIndex(t *testing.T) {
	tools := DeclaredTools([]byte(`{"tools":[{"type":"function","function":{"name":"bash","parameters":{"properties":{"command":{"type":"string"}}}}}]}`))
	invoke := func(cmd string) string {
		return "<invoke name=\"bash\">\n<parameter name=\"command\">" + cmd + "</parameter>\n</invoke>\n"
	}
	calls, ok := ParseToolCalls("<function_calls>\n"+invoke("ls")+invoke("pwd")+"</function_calls>", tools)
	if !ok || len(calls) != 2 {
		t.Fatalf("expected two calls, got ok=%v calls=%v", ok, calls)
	}
	raw, err := json.Marshal(map[string]any{"tool_calls": calls})
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		ToolCalls []map[string]any `json:"tool_calls"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	for i, call := range decoded.ToolCalls {
		if got, present := call["index"]; !present || got != float64(i) {
			t.Fatalf("tool call %d: index = %v (present=%v), want %d in %s", i, got, present, i, raw)
		}
	}
}

const typedEditTool = `{"type":"function","function":{"name":"edit","parameters":{"properties":{"change":{"type":"object"}}}}}`

const malformedEditCall = "<function_calls><invoke name=\"edit\"><parameter name=\"change\">{\"text\":\"line one\nline two\"}</parameter></invoke></function_calls>"

func TestMalformedToolCallNonStreaming(t *testing.T) {
	tools := []json.RawMessage{json.RawMessage(typedEditTool)}
	for _, response := range []string{
		malformedEditCall,
		strings.TrimSuffix(malformedEditCall, "</function_calls>"),
		`<function_calls><invoke name="edit"><parameter name="change">{"text":"</function_calls>private text`,
	} {
		payload, err := MakeChatCompletion("m", tools, agytypes.Result{Response: response})
		if err == nil || pluginabi.AsError(err).Code != "invalid_tool_call" || strings.Contains(err.Error(), "line one") || len(payload) != 0 {
			t.Fatalf("expected invalid_tool_call without raw arguments; got err=%v payload=%s", err, payload)
		}
	}
	for _, response := range []string{
		"Example: " + malformedEditCall,
		"<function_calls> is the opening tag.",
		"<function_calls>\nExample markup\n</function_calls>",
		`<function_calls><invoke name="edit"><parameter name="change">{"text":"ok"}</parameter></invoke></function_calls> followed by prose.`,
	} {
		if _, err := MakeChatCompletion("m", tools, agytypes.Result{Response: response}); err != nil {
			t.Fatalf("ordinary prose rejected (%q): %v", response, err)
		}
	}
	if _, err := MakeChatCompletion("m", nil, agytypes.Result{Response: malformedEditCall}); err != nil {
		t.Fatalf("markup with no client tools should stay text: %v", err)
	}
}

func TestToolStreamFilterReconcileMalformed(t *testing.T) {
	tools := []json.RawMessage{json.RawMessage(typedEditTool)}
	for _, tc := range []struct {
		name, delta, final string
	}{
		{name: "malformed typed call", delta: "<function_calls>", final: malformedEditCall},
		{name: "malformed final differs from held call", delta: `<function_calls><invoke name="edit"><parameter name="change">different`, final: malformedEditCall},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := NewToolStreamFilter(true)
			if out := f.Feed(tc.delta); out != "" {
				t.Fatalf("expected leading delta held, got %q", out)
			}
			_, calls, isTool, pending, err := f.ReconcileTerminal(tc.final, tools)
			if err == nil || pluginabi.AsError(err).Code != "invalid_tool_call" || isTool || len(calls) != 0 || pending != "" {
				t.Fatalf("got calls=%v isTool=%v pending=%q err=%v; want invalid_tool_call", calls, isTool, pending, err)
			}
		})
	}
}

func TestDecodeToolReplyRecoversMissingParameterClose(t *testing.T) {
	tools := []json.RawMessage{json.RawMessage(`{"type":"function","function":{"name":"edit","parameters":{"properties":{"change":{"type":"object"},"note":{"type":"string"}}}}}`)}
	const start = `<function_calls><invoke name="edit"><parameter name="change">`
	const end = `</invoke></function_calls>`
	large := `{"text":"` + strings.Repeat("a", 12*1024) + `"}`
	for _, tc := range []struct{ name, next, want string }{
		{"before invoke close", "", `{"change":` + large + `}`},
		{"before next parameter", `<parameter name="note">ok</parameter>`, `{"change":` + large + `,"note":"ok"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls, ok, err := DecodeToolReply(start+large+"\n"+tc.next+end, tools)
			if err != nil || !ok || len(calls) != 1 || calls[0].Function.Arguments != tc.want {
				t.Fatalf("expected one recovered call with unchanged arguments; ok=%v len=%d err=%v", ok, len(calls), err)
			}
		})
	}
}

func TestDecodeToolReplyMixedParameterClosures(t *testing.T) {
	tools := []json.RawMessage{json.RawMessage(`{"type":"function","function":{"name":"edit","parameters":{"properties":{"change":{"type":"object"},"note":{"type":"string"}}}}}`)}
	const call = `<invoke name="edit"><parameter name="change">`
	response := `<function_calls>
` + call + `{"order":1}</invoke>
` + call + `{"order":2}</parameter><parameter name="note">  keep spaces  </parameter></invoke>
` + call + `{"order":3}<parameter name="note">ok</parameter></invoke>
` + call + `{"order":4}</invoke>
` + call + `{"order":5}</invoke>
</function_calls>`
	want := []string{
		`{"change":{"order":1}}`,
		`{"change":{"order":2},"note":"  keep spaces  "}`,
		`{"change":{"order":3},"note":"ok"}`,
		`{"change":{"order":4}}`,
		`{"change":{"order":5}}`,
	}
	calls, ok, err := DecodeToolReply(response, tools)
	if err != nil || !ok || len(calls) != len(want) {
		t.Fatalf("expected %d calls; ok=%v len=%d err=%v", len(want), ok, len(calls), err)
	}
	for i, call := range calls {
		if call.Index != i || call.Function.Name != "edit" || call.Function.Arguments != want[i] {
			t.Fatalf("call %d: index=%d name=%q args=%s; want edit %s", i, call.Index, call.Function.Name, call.Function.Arguments, want[i])
		}
	}
}

func TestDecodeToolReplyRejectsUnsafeParameterRecovery(t *testing.T) {
	tools := []json.RawMessage{json.RawMessage(`{"type":"function","function":{"name":"edit","parameters":{"properties":{"change":{"type":"object"},"note":{"type":"string"}}}}}`)}
	const start = `<function_calls><invoke name="edit">`
	const end = `</invoke></function_calls>`
	for _, tc := range []struct{ name, params, reason string }{
		{"truncated large object", `<parameter name="change">{"text":"private` + strings.Repeat("a", 12*1024), "invalid_unclosed_parameter_value"},
		{"wrong container kind", `<parameter name="change">[]`, "invalid_unclosed_parameter_value"},
		{"raw text", `<parameter name="note">private`, "invalid_unclosed_parameter_value"},
		{"duplicate after missing close", `<parameter name="change">{}<parameter name="change">{}</parameter>`, "duplicate_parameter"},
		{"undeclared after missing close", `<parameter name="change">{}<parameter name="extra">private</parameter>`, "undeclared_parameter"},
		{"invoke delimiter inside JSON string", `<parameter name="change">{"text":"private </invoke>"}`, "invalid_unclosed_parameter_value"},
		{"invalid second invoke", `<parameter name="change">{}</invoke><invoke name="edit"><parameter name="change">{`, "invalid_unclosed_parameter_value"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := start + tc.params + end
			if calls, reason := parseToolCallsWithReason(response, tools, ToolNamesFromSpecs(tools), nil); len(calls) != 0 || reason != tc.reason {
				t.Fatalf("len=%d reason=%q, want no calls and reason %q", len(calls), reason, tc.reason)
			}
			calls, ok, err := DecodeToolReply(response, tools)
			if len(calls) != 0 || ok || err == nil || pluginabi.AsError(err).Code != "invalid_tool_call" || strings.Contains(err.Error(), "private") {
				t.Fatalf("expected sanitized rejection of the entire block; ok=%v len=%d err=%v", ok, len(calls), err)
			}
		})
	}
}
