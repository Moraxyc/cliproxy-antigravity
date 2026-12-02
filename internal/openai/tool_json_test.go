package openai

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
)

func TestExtractToolCalls(t *testing.T) {
	textWithFence := "Here is the tool call:\n```tool_calls\n[\n  {\n    \"name\": \"calc\",\n    \"arguments\": {\"expr\": \"2+2\"}\n  }\n]\n```"
	calls, ok := ExtractToolCalls(textWithFence, true)
	if !ok || len(calls) != 1 {
		t.Fatalf("failed to extract fenced tool calls: ok=%v, len=%d", ok, len(calls))
	}
	if calls[0].Function.Name != "calc" {
		t.Fatalf("call name = %q, want 'calc'", calls[0].Function.Name)
	}
	if !strings.Contains(calls[0].Function.Arguments, "2+2") {
		t.Fatalf("call args = %q", calls[0].Function.Arguments)
	}
}

func TestExtractToolCallsWithEmbeddedFences(t *testing.T) {
	response := "```tool_calls\n[\n  {\n    \"name\": \"subagent\",\n    \"arguments\": {\n" +
		"      \"agent\": \"worker\",\n" +
		"      \"task\": \"Please do this:\\n```bash\\nmake test\\n```\\nAnd also ```json\\n{\\\"a\\\":1}\\n```\\nthanks\"\n" +
		"    }\n  }\n]\n```"
	calls, ok := ExtractToolCalls(response, true)
	if !ok || len(calls) != 1 {
		t.Fatalf("expected one recovered tool call, got ok=%v len=%d", ok, len(calls))
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(calls[0].Function.Arguments), &args); err != nil {
		t.Fatalf("arguments are not valid JSON: %v (%s)", err, calls[0].Function.Arguments)
	}
	if args["agent"] != "worker" {
		t.Fatalf("agent = %v, want worker", args["agent"])
	}
}

func TestExtractToolCallsUnquotesStringArguments(t *testing.T) {
	calls, ok := ExtractToolCalls("```tool_calls\n[{\"name\":\"bash\",\"arguments\":\"{\\\"command\\\":\\\"ls\\\"}\"}]\n```", true)
	if !ok || len(calls) != 1 {
		t.Fatalf("ok=%v len=%d", ok, len(calls))
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(calls[0].Function.Arguments), &args); err != nil {
		t.Fatalf("arguments are not a JSON object: %v (raw=%s)", err, calls[0].Function.Arguments)
	}
	if args["command"] != "ls" {
		t.Fatalf("command = %v, want ls", args["command"])
	}
}

func TestExtractToolCallsUnfencedWithTrailingProse(t *testing.T) {
	calls, ok := ExtractToolCalls("[{\"name\":\"bash\",\"arguments\":{\"command\":\"ls\"}}]\n\n以上是调用说明。", true)
	if !ok || len(calls) != 1 {
		t.Fatalf("bare payload with trailing prose was not recovered: ok=%v len=%d", ok, len(calls))
	}

	if _, ok := ExtractToolCalls("[{\"name\":\"bash\",\"arguments\":{\"command\":\"ls\"}}]", false); ok {
		t.Fatalf("bare JSON must not become a tool call when no tools were declared")
	}
}

func TestNormalizeArgumentsKeepsPlainObject(t *testing.T) {
	if got := NormalizeArguments(json.RawMessage(`{"command":"ls"}`)); got != `{"command":"ls"}` {
		t.Fatalf("got %q", got)
	}
	if got := NormalizeArguments(nil); got != "{}" {
		t.Fatalf("nil arguments = %q, want {}", got)
	}
	if got := NormalizeArguments(json.RawMessage(`"not json"`)); got != `"not json"` {
		t.Fatalf("non-JSON string should be left alone, got %q", got)
	}
	if got := NormalizeArguments(json.RawMessage(`"null"`)); got != "{}" {
		t.Fatalf("quoted null arguments = %q, want {}", got)
	}
}

func TestNormalizeArgumentsCompactsPrettyJSON(t *testing.T) {
	pretty := json.RawMessage("{\n  \"command\": \"ls -la\",\n  \"nested\": {\n    \"ok\": true\n  }\n}")
	got := NormalizeArguments(pretty)
	if strings.ContainsAny(got, "\r\n") {
		t.Fatalf("expected single-line JSON, got %q", got)
	}
	if got != `{"command":"ls -la","nested":{"ok":true}}` {
		t.Fatalf("unexpected compacted JSON: %q", got)
	}

	doublePretty := json.RawMessage(`"{\n  \"expr\": \"2+2\"\n}"`)
	if got := NormalizeArguments(doublePretty); got != `{"expr":"2+2"}` {
		t.Fatalf("unexpected compacted double-encoded JSON: %q", got)
	}
}

func TestDeclaredToolNames(t *testing.T) {
	payload := []byte(`{"tools":[{"type":"function","function":{"name":"bash"}},{"type":"function","function":{"name":"subagent"}}]}`)
	got := DeclaredToolNames(payload)
	if len(got) != 2 || got[0] != "bash" || got[1] != "subagent" {
		t.Fatalf("DeclaredToolNames = %v", got)
	}
	if names := DeclaredToolNames([]byte(`{"model":"agy/default"}`)); len(names) != 0 {
		t.Fatalf("expected no names, got %v", names)
	}
}

func TestFencedJSONOnlyCountsAtTheStart(t *testing.T) {
	response := "Here is an example payload your API accepts:\n\n```json\n{\"name\":\"bash\",\"arguments\":{\"command\":\"ls\"}}\n```\n\nThat is all."
	if calls, ok := ExtractToolCalls(response, true); ok {
		t.Fatalf("embedded example block became a tool call: %+v", calls)
	}

	payload := "```json\n[{\"name\":\"bash\",\"arguments\":{\"command\":\"ls\"}}]\n```"
	calls, ok := ExtractToolCalls(payload, true)
	if !ok || len(calls) != 1 || calls[0].Function.Name != "bash" {
		t.Fatalf("leading ```json payload was not accepted: ok=%v calls=%v", ok, calls)
	}
}

func TestToolCallsFenceAllowsLeadingProse(t *testing.T) {
	calls, ok := ExtractToolCalls("Here is the call:\n\n```tool_calls\n[{\"name\":\"bash\",\"arguments\":{\"command\":\"ls\"}}]\n```", true)
	if !ok || len(calls) != 1 {
		t.Fatalf("leading prose before the fence broke extraction: ok=%v", ok)
	}
}

func TestFencedPayloadDoesNotLeakPastTheClosingFence(t *testing.T) {
	response := "```json\nnull\n```\nExample: {\"name\":\"bash\",\"arguments\":{\"command\":\"ls\"}}"
	if calls, ok := ExtractToolCalls(response, false); ok {
		t.Fatalf("prose after the closing fence became a tool call: %+v", calls)
	}
	if calls, ok := ExtractToolCalls(response, true); ok {
		t.Fatalf("prose after the closing fence became a tool call: %+v", calls)
	}
}

func TestBarePayloadWithFenceMarkerInArguments(t *testing.T) {
	response := "[{\"name\":\"bash\",\"arguments\":{\"command\":\"echo ```json {}\"}}]"
	calls, ok := ExtractToolCalls(response, true)
	if !ok || len(calls) != 1 {
		t.Fatalf("bare payload with a fence marker in its arguments was dropped: ok=%v", ok)
	}
	if calls[0].Function.Name != "bash" {
		t.Fatalf("name = %q, want bash", calls[0].Function.Name)
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(calls[0].Function.Arguments), &args); err != nil {
		t.Fatalf("arguments invalid: %v", err)
	}
	if args["command"] != "echo ```json {}" {
		t.Fatalf("command = %v", args["command"])
	}
}

func TestBareCandidateFailureFallsBackToFence(t *testing.T) {
	cases := []string{
		"[not json]\n\n```tool_calls\n[{\"name\":\"bash\",\"arguments\":{\"command\":\"ls\"}}]\n```",
		"[]\n\n```tool_calls\n[{\"name\":\"bash\",\"arguments\":{\"command\":\"ls\"}}]\n```",
		"[{}]\n\n```tool_calls\n[{\"name\":\"bash\",\"arguments\":{\"command\":\"ls\"}}]\n```",
		"[{\"name\":\"   \"}]\n\n```tool_calls\n[{\"name\":\"bash\",\"arguments\":{\"command\":\"ls\"}}]\n```",
	}
	for _, response := range cases {
		calls, ok := ExtractToolCalls(response, true)
		if !ok || len(calls) != 1 || calls[0].Function.Name != "bash" {
			t.Fatalf("fenced fallback lost for %q: ok=%v calls=%v", response, ok, calls)
		}
	}
}

func TestLeadingJSONFenceWithToolCallsMarkerInArguments(t *testing.T) {
	response := "```json\n[{\"name\":\"bash\",\"arguments\":{\"command\":\"echo ```tool_calls {}\"}}]\n```"
	calls, ok := ExtractToolCalls(response, false)
	if !ok || len(calls) != 1 {
		t.Fatalf("leading json payload with a marker in its arguments was dropped: ok=%v", ok)
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(calls[0].Function.Arguments), &args); err != nil {
		t.Fatalf("arguments invalid: %v", err)
	}
	if args["command"] != "echo ```tool_calls {}" {
		t.Fatalf("command = %v", args["command"])
	}
}

func TestLeadingJSONExampleThenRealToolCallsFence(t *testing.T) {
	response := "```json\n{\"note\":\"example only\"}\n```\n\nHere is the call:\n\n```tool_calls\n[{\"name\":\"bash\",\"arguments\":{\"command\":\"ls\"}}]\n```"
	calls, ok := ExtractToolCalls(response, false)
	if !ok || len(calls) != 1 || calls[0].Function.Name != "bash" {
		t.Fatalf("genuine fence after a leading example block was lost: ok=%v calls=%v", ok, calls)
	}
}

func TestResolveToolNameIsStrict(t *testing.T) {
	declared := []string{"read", "bash", "subagent", "codemode", "tools:search", "read-file"}
	cases := map[string]string{
		"subagent":      "subagent",
		"Bash":          "bash",
		"Agent":         "subagent",
		"agent":         "subagent",
		"tools:search":  "tools:search",
		"search":        "tools:search",
		"mcp:read-file": "read-file",
		"write-file":    "write-file",
		"file":          "file",
		"write_file":    "write_file",
		"readSomething": "readSomething",
	}
	for input, want := range cases {
		if got := ResolveToolName(input, declared); got != want {
			t.Fatalf("ResolveToolName(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestResolveToolNameSkipsAmbiguousNamespace(t *testing.T) {
	declared := []string{"fs:read", "net:read"}
	if got := ResolveToolName("read", declared); got != "read" {
		t.Fatalf("ambiguous segment match must not be guessed, got %q", got)
	}
}

func TestNormalizeToolCallsRewritesAlias(t *testing.T) {
	raw, err := MakeChatCompletion("agy/test", []string{"read", "subagent"}, nil, agytypes.Result{
		Status:   "SUCCESS",
		Response: "```tool_calls\n[{\"name\":\"Agent\",\"arguments\":{\"agent\":\"scout\",\"task\":\"look\"}}]\n```",
	})
	if err != nil {
		t.Fatal(err)
	}
	var payload struct {
		Choices []struct {
			Message struct {
				ToolCalls []ToolCall `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Choices) == 0 || len(payload.Choices[0].Message.ToolCalls) != 1 {
		t.Fatalf("no tool call in payload: %s", raw)
	}
	if got := payload.Choices[0].Message.ToolCalls[0].Function.Name; got != "subagent" {
		t.Fatalf("tool name = %q, want subagent", got)
	}
}

func TestExtractToolCallsFencedVariants(t *testing.T) {
	bareLeading := "```\n[{\"name\":\"read\",\"arguments\":{\"path\":\"a.nix\"}}]\n```"
	if calls, ok := ExtractToolCalls(bareLeading, true); !ok || len(calls) != 1 || calls[0].Function.Name != "read" {
		t.Fatalf("leading bare fence not recovered: ok=%v calls=%+v", ok, calls)
	}
	if _, ok := ExtractToolCalls(bareLeading, false); ok {
		t.Fatalf("leading bare fence must not become a tool call when allowBare=false")
	}

	variants := []string{
		"```tool_call\n[{\"name\":\"bash\",\"arguments\":{\"command\":\"ls\"}}]\n```",
		"````tool_calls\n[{\"name\":\"bash\",\"arguments\":{\"command\":\"echo ```md```\"}}]\n````",
		"```JSON\n[{\"name\":\"bash\",\"arguments\":{\"command\":\"ls\"}}]\n```",
		"~~~tool_calls\n[{\"name\":\"bash\",\"arguments\":{\"command\":\"ls\"}}]\n~~~",
		"```\n```tool_calls\n[{\"name\":\"bash\",\"arguments\":{\"command\":\"ls\"}}]\n```\n```",
		"```\n```json\n[{\"name\":\"bash\",\"arguments\":{\"command\":\"ls\"}}]\n```\n```",
		"Do not mention ```tool_calls``` inline.\n\n```tool_calls\n[{\"name\":\"bash\",\"arguments\":{\"command\":\"ls\"}}]\n```",
	}
	for _, resp := range variants {
		calls, ok := ExtractToolCalls(resp, true)
		if !ok || len(calls) != 1 || calls[0].Function.Name != "bash" {
			t.Fatalf("variant failed: %q -> ok=%v calls=%+v", resp, ok, calls)
		}
	}

	for _, resp := range []string{
		"⏵ Reading file\n```json\n[{\"name\":\"read\",\"arguments\":{\"path\":\"a.nix\"}}]\n```",
		"Let me check:\n\n```\n[{\"name\":\"read\",\"arguments\":{\"path\":\"a.nix\"}}]\n```",
	} {
		calls, ok := ExtractToolCalls(resp, true)
		if !ok || len(calls) != 1 || calls[0].Function.Name != "read" {
			t.Fatalf("terminal fence after prose failed: %q -> ok=%v calls=%+v", resp, ok, calls)
		}
	}

	plainJSON := "Here is user object:\n\n```json\n{\"name\":\"alice\",\"age\":30}\n```"
	if calls, ok := ExtractToolCalls(plainJSON, true); ok {
		t.Fatalf("plain JSON object without arguments hijacked as tool call: %+v", calls)
	}

	wrapped := "```tool_calls\n{\"tool_calls\":[{\"type\":\"function\",\"function\":{\"name\":\"read\",\"arguments\":{\"path\":\"x\"}}}]}\n```"
	if calls, ok := ExtractToolCalls(wrapped, true); !ok || len(calls) != 1 || calls[0].Function.Name != "read" {
		t.Fatalf("wrapped tool_calls failed: ok=%v calls=%+v", ok, calls)
	}
	multi := "```tool_calls\n{\"name\":\"read\",\"arguments\":{\"path\":\"a\"}}\n{\"name\":\"read\",\"arguments\":{\"path\":\"b\"}}\n```"
	if calls, ok := ExtractToolCalls(multi, true); !ok || len(calls) != 2 {
		t.Fatalf("concatenated objects failed: ok=%v calls=%+v", ok, calls)
	}

	escapedSingleQuote := "```tool_calls\n[{\"name\":\"bash\",\"arguments\":{\"command\":\"python3 -c \\\"o.get(\\'k\\')\\\"\",},},]\n```"
	calls, ok := ExtractToolCalls(escapedSingleQuote, true)
	if !ok || len(calls) != 1 || calls[0].Function.Name != "bash" {
		t.Fatalf("invalid \\' + trailing comma not recovered: ok=%v calls=%+v", ok, calls)
	}
	var parsedArgs struct {
		Command string `json:"command"`
	}
	if err := json.Unmarshal([]byte(calls[0].Function.Arguments), &parsedArgs); err != nil || parsedArgs.Command != "python3 -c \"o.get('k')\"" {
		t.Fatalf("unexpected repaired command: err=%v cmd=%q", err, parsedArgs.Command)
	}

	regexEscapeAndRawNewline := "```tool_calls\n[{\"name\":\"grep\",\"arguments\":{\"pattern\":\"\\d+\",\"note\":\"line1\nline2\"}}]\n```"
	grepCalls, ok := ExtractToolCalls(regexEscapeAndRawNewline, true)
	if !ok || len(grepCalls) != 1 || grepCalls[0].Function.Name != "grep" {
		t.Fatalf("regex escape + raw newline not recovered: ok=%v calls=%+v", ok, grepCalls)
	}
	var grepArgs struct {
		Pattern string `json:"pattern"`
		Note    string `json:"note"`
	}
	if err := json.Unmarshal([]byte(grepCalls[0].Function.Arguments), &grepArgs); err != nil || grepArgs.Pattern != "\\d+" || grepArgs.Note != "line1\nline2" {
		t.Fatalf("unexpected repaired grep args: err=%v args=%+v", err, grepArgs)
	}

	backslashRawNewline := "```tool_calls\n[{\"name\":\"bash\",\"arguments\":{\"command\":\"git commit -- \\\n  a.nix \\\n  b.nix\",\"timeout\":60}}]\n```"
	contCalls, ok := ExtractToolCalls(backslashRawNewline, true)
	if !ok || len(contCalls) != 1 || contCalls[0].Function.Name != "bash" {
		t.Fatalf("backslash+raw newline not recovered: ok=%v calls=%+v", ok, contCalls)
	}
	var contArgs struct {
		Command string `json:"command"`
		Timeout int    `json:"timeout"`
	}
	if err := json.Unmarshal([]byte(contCalls[0].Function.Arguments), &contArgs); err != nil || contArgs.Command != "git commit -- \\\n  a.nix \\\n  b.nix" || contArgs.Timeout != 60 {
		t.Fatalf("unexpected repaired continuation args: err=%v args=%+v", err, contArgs)
	}

	extraBrace := "```tool_calls\n[{\"name\":\"codemode\",\"arguments\":{\"code\":\"return 1;\"}}}\n]\n```"
	if braceCalls, ok := ExtractToolCalls(extraBrace, true); !ok || len(braceCalls) != 1 || braceCalls[0].Function.Name != "codemode" {
		t.Fatalf("stray closing brace not recovered: ok=%v calls=%+v", ok, braceCalls)
	}

	unescapedNix := "```tool_calls\n[{\"name\":\"write\",\"arguments\":{\"path\":\"pkg.nix\",\"content\":\"pname = \"arcmd\";\\nver = \"1.0\";\"}}]\n```"
	nixCalls, ok := ExtractToolCalls(unescapedNix, true)
	if !ok || len(nixCalls) != 1 || nixCalls[0].Function.Name != "write" {
		t.Fatalf("unescaped quotes in Nix content not recovered: ok=%v calls=%+v", ok, nixCalls)
	}
	var nixArgs struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal([]byte(nixCalls[0].Function.Arguments), &nixArgs); err != nil || nixArgs.Path != "pkg.nix" || nixArgs.Content != "pname = \"arcmd\";\nver = \"1.0\";" {
		t.Fatalf("unexpected repaired Nix args: err=%v args=%+v", err, nixArgs)
	}

	oddQuoteRegex := "```tool_calls\n[{\"name\":\"bash\",\"arguments\":{\"command\":\"grep -oE 'pkg_[^\"]+\\.deb'\",\"timeout\":20}},{\"name\":\"read\",\"arguments\":{\"path\":\"x\"}}]\n```"
	oddCalls, ok := ExtractToolCalls(oddQuoteRegex, true)
	if !ok || len(oddCalls) != 2 || oddCalls[0].Function.Name != "bash" || oddCalls[1].Function.Name != "read" {
		t.Fatalf("odd unescaped quote with ] not recovered: ok=%v calls=%+v", ok, oddCalls)
	}
	var oddArgs struct {
		Command string `json:"command"`
		Timeout int    `json:"timeout"`
	}
	if err := json.Unmarshal([]byte(oddCalls[0].Function.Arguments), &oddArgs); err != nil || oddArgs.Command != "grep -oE 'pkg_[^\"]+\\.deb'" || oddArgs.Timeout != 20 {
		t.Fatalf("unexpected repaired regex args: err=%v args=%+v", err, oddArgs)
	}

	bareOddQuote := "[{\"name\":\"bash\",\"arguments\":{\"command\":\"grep -oE '[^\"]+'\"}}]"
	if bareCalls, ok := ExtractToolCalls(bareOddQuote, true); !ok || len(bareCalls) != 1 || bareCalls[0].Function.Name != "bash" {
		t.Fatalf("bare odd unescaped quote not recovered: ok=%v calls=%+v", ok, bareCalls)
	}
}

func feedCharByChar(f *ToolStreamFilter, s string) string {
	var out strings.Builder
	for i := 0; i < len(s); i++ {
		out.WriteString(f.Feed(s[i : i+1]))
	}
	return out.String()
}
