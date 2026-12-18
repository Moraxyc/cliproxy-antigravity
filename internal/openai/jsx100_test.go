package openai

import (
	"encoding/json"
	"strings"
	"testing"
)

const badJSXReply = `<function_calls><invoke name="edit"><parameter name="change">{"text":"A{" "}B{" "}C"}</parameter></invoke></function_calls>`
const goodJSXReply = `<function_calls><invoke name="edit"><parameter name="change">{"text":"A{\" \"}B{\" \"}C"}</parameter></invoke></function_calls>`
const jsxEditTool = `{"type":"function","function":{"name":"edit","parameters":{"type":"object","properties":{"change":{"type":"object","properties":{"text":{"type":"string"}}}}}}}`

func TestJSXRepairBoundaries(t *testing.T) {
	tools := []json.RawMessage{json.RawMessage(jsxEditTool)}
	for _, unsafe := range []string{
		goodJSXReply,
		"<function_calls><invoke name=\"edit\"><parameter name=\"change\">{bad</parameter></invoke></function_calls>",
		strings.Replace(badJSXReply, "change", "unknown", 1),
		strings.Replace(badJSXReply, "</parameter>", "", 1),
		strings.Replace(badJSXReply, "</invoke>", `<parameter name="change">{}</parameter></invoke>`, 1),
		badJSXReply + " extra",
		strings.Replace(badJSXReply, `C"}`, `C",}`, 1),
	} {
		if _, n := RepairJSXReply(unsafe, tools); n != 0 {
			t.Fatalf("unsafe or unnecessary repair: %q", unsafe)
		}
	}
	array := []json.RawMessage{json.RawMessage(strings.Replace(jsxEditTool, `"type":"object"`, `"type":"array"`, 1))}
	// The top-level parameter kind is object; use an array tool for the array case.
	arrayTool := `{"type":"function","function":{"name":"edit","parameters":{"type":"object","properties":{"change":{"type":"array","items":{"type":"object"}}}}}}`
	array = []json.RawMessage{json.RawMessage(arrayTool)}
	msg := `<function_calls><invoke name="edit"><parameter name="change">[{"text":"x{\" \"}y{" "}z"}]</parameter></invoke></function_calls>`
	fixed, n := RepairJSXReply(msg, array)
	if n != 1 || fixed != strings.Replace(msg, `{" "}`, `{\" \"}`, 1) {
		t.Fatalf("mixed escaping: n=%d fixed=%q", n, fixed)
	}
	if _, n := RepairJSXReply(msg, tools); n != 0 {
		t.Fatal("wrong container")
	}
	_ = array
}
