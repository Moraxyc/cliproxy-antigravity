package openai

import (
	"encoding/json"
	"testing"
)

const (
	testReadFileTool = `{"type":"function","function":{"name":"read_file","parameters":{"properties":{"path":{"type":"string"},"start_line":{"type":"integer"},"end_line":{"type":"integer"}},"required":["path"]}}}`
	testTerminalTool = `{"type":"function","function":{"name":"terminal","parameters":{"properties":{"command":{"type":"string"},"timeout_ms":{"type":"integer"}}}}}`
	testStepsTool    = `{"type":"function","function":{"name":"steps","parameters":{"properties":{"steps":{"type":"array"}}}}}`
	testTypedEdit    = `{"type":"function","function":{"name":"edit","parameters":{"properties":{"change":{"type":"object"}}}}}`
)

func TestRepairParameterTags(t *testing.T) {
	tools := []json.RawMessage{json.RawMessage(testReadFileTool), json.RawMessage(testTerminalTool), json.RawMessage(testStepsTool), json.RawMessage(testTypedEdit)}
	const read = `<invoke name="read_file">` + "\n" + `<parameter name="path">README.md</parameter>` + "\n"
	const second = `<invoke name="read_file">` + "\n" + `<parameter name="path">go.mod</parameter>` + "\n</invoke>\n"
	for _, tc := range []struct {
		name, reply string
		want        []string
	}{
		{"element tags", "<function_calls>\n" + read + "<start_line>1</start_line>\n<end_line>200</end_line>\n</invoke>\n" + second + "</function_calls>", []string{`{"end_line":200,"path":"README.md","start_line":1}`, `{"path":"go.mod"}`}},
		{"unterminated name quote", "<function_calls>\n" + read + "<start_line>1</start_line>\n" + `<parameter name="end_line>200</parameter>` + "\n</invoke>\n</function_calls>", []string{`{"end_line":200,"path":"README.md","start_line":1}`}},
		{"shorthand tag", "<function_calls>\n<invoke name=\"terminal\">\n<parameter name=\"command\">pnpm build</parameter>\n<timeout_ms\">180000</parameter>\n</invoke>\n</function_calls>", []string{`{"command":"pnpm build","timeout_ms":180000}`}},
		{"duplicate closing wrapper", "<function_calls>\n" + second + "</function_calls>\n</function_calls>", []string{`{"path":"go.mod"}`}},
		{"element closed by parameter", "<function_calls>\n" + read + "<start_line>1</parameter>\n</invoke>\n</function_calls>", []string{`{"path":"README.md","start_line":1}`}},
		{"unquoted name", "<function_calls>\n<invoke name=\"terminal\">\n<parameter name=command>pnpm build</parameter>\n</invoke>\n</function_calls>", []string{`{"command":"pnpm build"}`}},
		{"single quoted unclosed name", "<function_calls>\n<invoke name=\"terminal\">\n<parameter name='command>pnpm build</parameter>\n</invoke>\n</function_calls>", []string{`{"command":"pnpm build"}`}},
		{"extra type attribute", "<function_calls>\n<invoke name=\"terminal\">\n<parameter name=\"command\" type=\"string\">pnpm build</parameter>\n</invoke>\n</function_calls>", []string{`{"command":"pnpm build"}`}},
		{"steps element", "<function_calls>\n<invoke name=\"steps\">\n<steps>[\"one\"]</steps>\n</invoke>\n</function_calls>", []string{`{"steps":["one"]}`}},
		{"code-bearing value", "<function_calls>\n<invoke name=\"edit\">\n<change>{\"code\":\"Array<string> PolicyClass typeof\"}</change>\n</invoke>\n</function_calls>", []string{`{"change":{"code":"Array\u003cstring\u003e PolicyClass typeof"}}`}},
		{"undeclared element", "<function_calls>\n" + read + "<offset>1</offset>\n</invoke>\n</function_calls>", nil},
		{"key of another tool", "<function_calls>\n" + read + "<timeout_ms>1</timeout_ms>\n</invoke>\n</function_calls>", nil},
		{"element without close", "<function_calls>\n" + read + "<start_line>1\n</invoke>\n</function_calls>", nil},
		{"protocol marker in value", "<function_calls>\n" + read + "<start_line>1<invoke name=\"read_file\"></start_line>\n</invoke>\n</function_calls>", nil},
		{"missing invoke close", "<function_calls>\n" + read + "<start_line>1</start_line>\n</function_calls>", nil},
		{"already valid", "<function_calls>\n" + second + "</function_calls>", nil},
		{"prose before block", "Checking.\n<function_calls>\n" + read + "<start_line>1</start_line>\n</invoke>\n</function_calls>", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixed, n := RepairParameterTags(tc.reply, tools)
			if tc.want == nil {
				if n != 0 {
					t.Fatalf("repaired %d tag(s): %q", n, fixed)
				}
				return
			}
			calls, ok := ParseToolCalls(fixed, tools)
			if n == 0 || !ok || len(calls) != len(tc.want) {
				t.Fatalf("n=%d ok=%t calls=%d fixed=%q", n, ok, len(calls), fixed)
			}
			for i, c := range calls {
				if CompactJSON(c.Function.Arguments) != tc.want[i] {
					t.Fatalf("call %d args = %s, want %s", i, c.Function.Arguments, tc.want[i])
				}
			}
		})
	}
}

func TestRepairParameterTagsLeavesValuesAlone(t *testing.T) {
	tools := []json.RawMessage{json.RawMessage(testTerminalTool)}
	reply := "<function_calls>\n<invoke name=\"terminal\">\n<parameter name=\"command\">echo '<timeout_ms>5</timeout_ms>'</parameter>\n<timeout_ms>10</timeout_ms>\n</invoke>\n</function_calls>"
	fixed, n := RepairParameterTags(reply, tools)
	calls, ok := ParseToolCalls(fixed, tools)
	if n != 1 || !ok || len(calls) != 1 {
		t.Fatalf("n=%d ok=%t fixed=%q", n, ok, fixed)
	}
	var args struct {
		Command   string
		TimeoutMS int `json:"timeout_ms"`
	}
	if err := json.Unmarshal([]byte(calls[0].Function.Arguments), &args); err != nil || args.Command != "echo '<timeout_ms>5</timeout_ms>'" || args.TimeoutMS != 10 {
		t.Fatalf("args = %s", calls[0].Function.Arguments)
	}
}

func TestDecodeToolFrameHardening(t *testing.T) {
	tools := []json.RawMessage{json.RawMessage(testReadFileTool)}
	var reason string
	if _, ok, err := DecodeToolFrame(`<invoke name="read_file"><parameter name="path">a</parameter></invoke>`, tools, &reason, nil); err == nil || ok || reason != "unclosed_wrapper" {
		t.Fatalf("bare invoke: ok=%t reason=%q err=%v", ok, reason, err)
	}
	calls, ok, err := DecodeToolFrame(`<function_calls><invoke name="read_file"><parameter name='path'>a</parameter></invoke></function_calls>`, tools, &reason, nil)
	if err != nil || !ok || len(calls) != 1 {
		t.Fatalf("single quote param: ok=%t len=%d err=%v", ok, len(calls), err)
	}
	reason = ""
	bad := `<function_calls><invoke name="read_file"><parameter name="path">a</invoke><invoke name="read_file"><parameter name="path">b</parameter></invoke></function_calls>`
	if _, ok, err := DecodeToolFrame(bad, tools, &reason, nil); err == nil || ok || reason != "invalid_unclosed_parameter_value" {
		t.Fatalf("invocation transition: ok=%t reason=%q err=%v", ok, reason, err)
	}
}

func TestParseToolCallsKeepsLiteralParameterOpeningInStringValue(t *testing.T) {
	tools := []json.RawMessage{json.RawMessage(`{"type":"function","function":{"name":"write","parameters":{"properties":{"content":{"type":"string"}}}}}`)}
	response := "<function_calls><invoke name=\"write\"><parameter name=\"content\">Literal: <parameter\nname=\"x\"></parameter></invoke></function_calls>"
	calls, ok, err := DecodeToolReply(response, tools)
	if err != nil || !ok || len(calls) != 1 {
		t.Fatalf("parse failed: ok=%v err=%v calls=%v", ok, err, calls)
	}
	var args map[string]string
	if err := json.Unmarshal([]byte(calls[0].Function.Arguments), &args); err != nil {
		t.Fatal(err)
	}
	if args["content"] != "Literal: <parameter\nname=\"x\">" {
		t.Fatalf("content = %q", args["content"])
	}
	editTools := []json.RawMessage{json.RawMessage(testTypedEdit)}
	object := `<function_calls><invoke name="edit"><parameter name="change">{"text":"Literal: <parameter name=\"x\">"}</parameter></invoke></function_calls>`
	calls, ok, err = DecodeToolReply(object, editTools)
	if err != nil || !ok || len(calls) != 1 {
		t.Fatalf("object parse failed: ok=%v err=%v calls=%v", ok, err, calls)
	}
	var objectArgs struct {
		Change struct{ Text string }
	}
	if err := json.Unmarshal([]byte(calls[0].Function.Arguments), &objectArgs); err != nil {
		t.Fatal(err)
	}
	if objectArgs.Change.Text != `Literal: <parameter name="x">` {
		t.Fatalf("argument value changed: %s", calls[0].Function.Arguments)
	}
}

func TestDecodeToolReplyRejectsRestartedWrapperTransition(t *testing.T) {
	tools := []json.RawMessage{
		json.RawMessage(`{"type":"function","function":{"name":"write","parameters":{"properties":{"path":{"type":"string"},"content":{"type":"string"}}}}}`),
		json.RawMessage(testReadFileTool),
	}
	response := `<function_calls><invoke name="write"><parameter name="path">out.txt</parameter><parameter name="content">a</invoke></function_calls><function_calls><invoke name="read_file"><parameter name="path">b</parameter></invoke></function_calls>`
	var reason string
	calls, ok, err := DecodeToolFrame(response, tools, &reason, nil)
	if len(calls) != 0 || ok || err == nil || reason != "invalid_unclosed_parameter_value" {
		t.Fatalf("expected restarted-wrapper batch rejection; ok=%v len=%d reason=%q err=%v", ok, len(calls), reason, err)
	}
	literal := `<function_calls><invoke name="write"><parameter name="path">out.txt</parameter><parameter name="content"><invoked>finished</invoked></parameter></invoke></function_calls>`
	calls, ok, err = DecodeToolReply(literal, tools)
	if err != nil || !ok || len(calls) != 1 {
		t.Fatalf("literal <invoked> text should stay valid; ok=%v len=%d err=%v", ok, len(calls), err)
	}
}
