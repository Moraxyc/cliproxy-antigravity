package openai

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agy"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

func testChatPrompt(t *testing.T, payload []byte, nativeID, workdir string) (string, error) {
	t.Helper()
	req, err := DecodeRequest(payload)
	if err != nil {
		return "", err
	}
	return BuildChatPrompt(req, nativeID, workdir)
}

func TestBuildPromptPreservesConversationRoles(t *testing.T) {
	payload := []byte(`{
      "model":"agy/default",
      "messages":[
        {"role":"system","content":"Be concise."},
        {"role":"user","content":"Hello"},
        {"role":"assistant","content":"Hi"},
        {"role":"user","content":[{"type":"text","text":"Explain Go."}]}
      ]
    }`)
	prompt, err := testChatPrompt(t, payload, "", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"role=system", "Be concise.", "role=user", "Explain Go."} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("prompt missing %q:\n%s", want, prompt)
		}
	}
}

func TestBuildPromptResumedConversation(t *testing.T) {
	payload := []byte(`{
      "model":"agy/default",
      "conversation_id":"conv-abc",
      "messages":[
        {"role":"user","content":"First turn"},
        {"role":"assistant","content":"First answer"},
        {"role":"user","content":"Second turn"}
      ]
    }`)
	prompt, err := testChatPrompt(t, payload, "conv-abc", "")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(prompt, "First turn") {
		t.Fatalf("resumed prompt should not duplicate prior user message:\n%s", prompt)
	}
	if strings.Contains(prompt, "First answer") {
		t.Fatalf("resumed prompt should not duplicate prior assistant message:\n%s", prompt)
	}
	if !strings.Contains(prompt, "Second turn") {
		t.Fatalf("resumed prompt missing latest user turn:\n%s", prompt)
	}
}

func TestBuildPromptStagesBase64Image(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "cliproxy-img-test-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tmpDir)

	fakePNG := "ZmFrZS1wbmctY29udGVudC1kYXRh"
	payload := []byte(`{
      "model":"agy/default",
      "messages":[
        {
          "role":"user",
          "content":[
            {"type":"text","text":"Look at this image"},
            {"type":"image_url","image_url":{"url":"data:image/png;base64,` + fakePNG + `"}}
          ]
        }
      ]
    }`)

	prompt, err := testChatPrompt(t, payload, "", tmpDir)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prompt, "[Attached image:") || !strings.Contains(prompt, ".png") {
		t.Fatalf("expected staged image tag in prompt, got:\n%s", prompt)
	}
}

func TestBuildPromptInjectsClientToolsInstruction(t *testing.T) {
	payload := []byte(`{
      "model":"agy/default",
      "messages":[{"role":"user","content":"What is the weather?"}],
      "tools":[
        {
          "type":"function",
          "function":{"name":"get_weather","description":"Get current weather"}
        }
      ]
    }`)

	prompt, err := testChatPrompt(t, payload, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prompt, "[SYSTEM INSTRUCTION: CLIENT-SIDE TOOL CALLING]") {
		t.Fatalf("expected tool calling instructions in prompt:\n%s", prompt)
	}
	if !strings.Contains(prompt, "get_weather") {
		t.Fatalf("expected tool schema in prompt:\n%s", prompt)
	}
}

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

func TestMakeChatCompletionRejectsEmptyResponse(t *testing.T) {
	for _, response := range []string{"", "   \n\t "} {
		_, err := MakeChatCompletion("agy/gemini-4-argon-high", nil, agy.Result{
			Status:   "SUCCESS",
			Response: response,
		})
		if err == nil {
			t.Fatalf("empty response %q produced a completion instead of an error", response)
		}
		var coded *pluginabi.Error
		if !errors.As(err, &coded) || coded.Code != "empty_assistant_response" {
			t.Fatalf("error = %v, want empty_assistant_response", err)
		}
		if coded.HTTPStatus != http.StatusBadGateway {
			t.Fatalf("status = %d, want 502", coded.HTTPStatus)
		}
	}
}

func TestMakeChatCompletionMapsToolCalls(t *testing.T) {
	raw, err := MakeChatCompletion("gemini-3.8-flash-high", nil, agy.Result{
		Status:   "SUCCESS",
		Response: "```tool_calls\n[{\"name\":\"search\",\"arguments\":{\"query\":\"golang\"}}]\n```",
	})
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	choices := body["choices"].([]any)
	choice0 := choices[0].(map[string]any)
	if choice0["finish_reason"] != "tool_calls" {
		t.Fatalf("finish_reason = %v, want 'tool_calls'", choice0["finish_reason"])
	}
	msg := choice0["message"].(map[string]any)
	if msg["content"] != nil {
		t.Fatalf("content should be nil for tool_calls, got %v", msg["content"])
	}
	toolCalls := msg["tool_calls"].([]any)
	if len(toolCalls) != 1 {
		t.Fatalf("expected 1 tool call, got %d", len(toolCalls))
	}
}

func TestMakeChatCompletionMapsUsageAndConversation(t *testing.T) {
	raw, err := MakeChatCompletion("agy/test", nil, agy.Result{
		ConversationID: "conv-xyz-99",
		Status:         "SUCCESS",
		Response:       "done",
		Usage: agy.Usage{
			InputTokens: 10, OutputTokens: 5, ThinkingTokens: 2, CacheReadTokens: 3, TotalTokens: 15,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	if body["model"] != "agy/test" {
		t.Fatalf("model = %#v", body["model"])
	}
	if body["conversation_id"] != "conv-xyz-99" {
		t.Fatalf("conversation_id = %#v, want 'conv-xyz-99'", body["conversation_id"])
	}
	choices := body["choices"].([]any)
	message := choices[0].(map[string]any)["message"].(map[string]any)
	if message["content"] != "done" {
		t.Fatalf("content = %#v", message["content"])
	}
}

func TestMakeChatChunkIncludesConversationID(t *testing.T) {
	raw := MakeChatChunk("id", 1, "agy/test", map[string]any{"content": "hello"}, nil, nil, "conv-stream-1")
	if !json.Valid(raw) || !strings.Contains(string(raw), `"conversation_id":"conv-stream-1"`) {
		t.Fatalf("expected conversation_id in JSON chunk: %s", raw)
	}
}

func TestMakeChatUsageChunkHasEmptyChoices(t *testing.T) {
	raw := MakeChatChunk("id", 1, "agy/test", map[string]any{}, nil, map[string]any{"total_tokens": 1}, "")
	if !json.Valid(raw) || !strings.Contains(string(raw), `"choices":[]`) {
		t.Fatalf("unexpected usage chunk: %s", raw)
	}
}

func TestBuildPromptPutsToolInstructionBeforeMessages(t *testing.T) {
	payload := []byte(`{
      "model":"agy/default",
      "messages":[{"role":"user","content":"Hello"}],
      "tools":[{"type":"function","function":{"name":"bash","description":"Run commands"}}]
    }`)

	prompt, err := testChatPrompt(t, payload, "", "")
	if err != nil {
		t.Fatal(err)
	}
	toolIdx := strings.Index(prompt, "[SYSTEM INSTRUCTION: CLIENT-SIDE TOOL CALLING]")
	msgIdx := strings.Index(prompt, "--- message 1")
	if toolIdx < 0 || msgIdx < 0 {
		t.Fatalf("prompt is missing the tool instruction or the first message:\n%s", prompt[:200])
	}
	if toolIdx > msgIdx {
		t.Fatalf("tool instruction must precede the conversation so tail truncation cannot drop it")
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

func TestStreamWantsUsage(t *testing.T) {
	noInclude := []byte(`{"model":"agy/default","messages":[{"role":"user","content":"hi"}]}`)
	withInclude := []byte(`{"model":"agy/default","stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hi"}]}`)

	cases := []struct {
		name string
		req  pluginabi.ExecutorRequest
		want bool
	}{
		{"openai path without include_usage", pluginabi.ExecutorRequest{Payload: noInclude, Metadata: map[string]any{"request_path": "/v1/chat/completions"}}, false},
		{"openai path with include_usage", pluginabi.ExecutorRequest{Payload: withInclude, Metadata: map[string]any{"request_path": "/v1/chat/completions"}}, true},
		{"completions path without include_usage", pluginabi.ExecutorRequest{Payload: noInclude, Metadata: map[string]any{"request_path": "/v1/completions"}}, false},
		{"gemini path even with SourceFormat openai", pluginabi.ExecutorRequest{Payload: noInclude, SourceFormat: "openai", Metadata: map[string]any{"request_path": "/v1beta/models/agy/default:streamGenerateContent"}}, true},
		{"claude path without include_usage", pluginabi.ExecutorRequest{Payload: noInclude, SourceFormat: "openai", Metadata: map[string]any{"request_path": "/v1/messages"}}, true},
		{"responses path without include_usage", pluginabi.ExecutorRequest{Payload: noInclude, SourceFormat: "openai", Metadata: map[string]any{"request_path": "/v1/responses"}}, true},
		{"non-openai source format without path", pluginabi.ExecutorRequest{Payload: noInclude, SourceFormat: "gemini"}, true},
		{"empty path and openai format", pluginabi.ExecutorRequest{Payload: noInclude, SourceFormat: "openai"}, false},
	}
	for _, tc := range cases {
		if got := StreamWantsUsage(tc.req); got != tc.want {
			t.Errorf("%s: StreamWantsUsage = %v, want %v", tc.name, got, tc.want)
		}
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
	raw, err := MakeChatCompletion("agy/test", []string{"read", "subagent"}, agy.Result{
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

func TestToolInstructionPinsExactNames(t *testing.T) {
	payload := []byte(`{"model":"agy/default","messages":[{"role":"user","content":"hi"}],
      "tools":[{"type":"function","function":{"name":"subagent","description":"delegate"}},
               {"type":"function","function":{"name":"bash","description":"run"}}]}`)
	prompt, err := testChatPrompt(t, payload, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prompt, "never a paraphrase") || !strings.Contains(prompt, "subagent, bash") {
		t.Fatalf("tool instruction does not pin exact names:\n%s", prompt[:400])
	}
}

func useTempStagingDir(t *testing.T) {
	t.Helper()
	previous := StagingDirOverride
	dir := filepath.Join(t.TempDir(), "cliproxy-prompts")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	StagingDirOverride = dir
	t.Cleanup(func() { StagingDirOverride = previous })
}

func TestBuildChatPromptCompactsToolsAndToolCalls(t *testing.T) {
	payload := []byte(`{
		"model": "agy/default",
		"messages": [
			{"role": "user", "content": "hi"},
			{"role": "assistant", "content": null, "tool_calls": [
				{
					"id": "call_1",
					"type": "function",
					"function": {
						"name": "bash",
						"arguments": "{\"cmd\":\"ls\"}"
					}
				}
			]}
		],
		"tools": [
			{
				"type": "function",
				"function": {
					"name": "bash",
					"description": "run command",
					"parameters": {
						"type": "object",
						"properties": {
							"cmd": {"type": "string"}
						}
					}
				}
			}
		]
	}`)
	req, err := DecodeRequest(payload)
	if err != nil {
		t.Fatal(err)
	}
	prompt, err := BuildChatPrompt(req, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(prompt, "\n\t") || strings.Contains(prompt, "\n\t\t") {
		t.Fatalf("expected tools/tool_calls JSON to be compacted, got:\n%s", prompt)
	}
	if !strings.Contains(prompt, `"name":"bash"`) || !strings.Contains(prompt, `"id":"call_1"`) {
		t.Fatalf("expected compacted tool schema and tool call in prompt:\n%s", prompt)
	}
}

func TestFileHandoffPromptOmitsToolFenceWhenNoTools(t *testing.T) {
	withoutTools := FileHandoffPromptFor("/tmp/cliproxy-prompts/turn-1/prompt.txt", 1234, false)
	if strings.Contains(withoutTools, "tool_call") {
		t.Fatalf("did not expect tool_call instructions when hasTools=false: %s", withoutTools)
	}
	withTools := FileHandoffPromptFor("/tmp/cliproxy-prompts/turn-1/prompt.txt", 1234, true)
	if !strings.Contains(withTools, "<tool_call>") {
		t.Fatalf("expected <tool_call> instructions when hasTools=true: %s", withTools)
	}
	withJSONTools := FileHandoffPromptForFormat("/tmp/cliproxy-prompts/turn-1/prompt.txt", 1234, true, config.ToolCallFormatJSON)
	if !strings.Contains(withJSONTools, "tool_calls") {
		t.Fatalf("expected tool_calls instructions in json mode: %s", withJSONTools)
	}
}

func TestStagedPromptKeepsContractAndReadPolicy(t *testing.T) {
	payload := []byte(`{"model":"agy/default","messages":[{"role":"user","content":"hi"}],
      "tools":[{"type":"function","function":{"name":"bash","description":"run"}}]}`)
	req, err := DecodeRequest(payload)
	if err != nil {
		t.Fatal(err)
	}
	staged, err := BuildChatPromptFor(req, "", "", true)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(staged, BridgeReadPolicyStaged) {
		t.Fatal("staged prompt does not use the staged read policy")
	}
	if strings.Contains(staged, BridgeReadPolicy) {
		t.Fatal("staged prompt still carries the no-read policy")
	}
	toolIdx := strings.Index(staged, "[SYSTEM INSTRUCTION: CLIENT-SIDE TOOL CALLING]")
	msgIdx := strings.Index(staged, "--- message 1")
	if toolIdx < 0 || msgIdx < 0 || toolIdx > msgIdx {
		t.Fatalf("tool contract must lead the staged file (%d vs %d)", toolIdx, msgIdx)
	}
	handoff := FileHandoffPrompt(filepath.Join(PromptStagingDir(), "prompt_x.txt"), 1234)
	if !strings.Contains(handoff, "Do not read any other file") {
		t.Fatal("handoff does not forbid reading other files")
	}
}

func TestEnsurePrivateStagingDirRejectsLoosePermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows reports 0777 for every writable directory")
	}
	previous := StagingDirOverride
	base := t.TempDir()
	dir := filepath.Join(base, "cliproxy-prompts")
	if err := os.MkdirAll(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	StagingDirOverride = dir
	t.Cleanup(func() { StagingDirOverride = previous })

	if _, err := EnsurePrivateStagingDir(); err == nil {
		t.Fatal("expected a 0777 staging directory to be rejected")
	}
	if _, err := WritePromptFile("payload"); err == nil {
		t.Fatal("expected staging into a world-writable directory to fail")
	}
}

func TestWritePromptFileIsolatesEachTurn(t *testing.T) {
	useTempStagingDir(t)
	first, err := WritePromptFile("same payload")
	if err != nil {
		t.Fatal(err)
	}
	second, err := WritePromptFile("same payload")
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(first) == filepath.Dir(second) {
		t.Fatalf("two turns share a staging directory: %s", filepath.Dir(first))
	}
	if !strings.HasPrefix(filepath.Base(filepath.Dir(first)), "turn-") {
		t.Fatalf("staging directory is not per-turn: %s", filepath.Dir(first))
	}
	RemoveStagedPrompt(first)
	RemoveStagedPrompt(second)
	if entries, _ := os.ReadDir(PromptStagingDir()); len(entries) != 0 {
		t.Fatalf("staging root not empty: %v", entries)
	}
}

func TestIsPathUnder(t *testing.T) {
	base := filepath.Join(string(filepath.Separator), "home", "user")
	cases := map[string]bool{
		filepath.Join(base, "cliproxy-prompts"): true,
		base:                                    true,
		filepath.Join(base, "cliproxy-prompts", "x"):                         true,
		filepath.Join(string(filepath.Separator), "tmp", "cliproxy-prompts"): false,
		filepath.Join(string(filepath.Separator), "home", "user2"):           false,
	}
	for path, want := range cases {
		if got := isPathUnder(path, base); got != want {
			t.Fatalf("isPathUnder(%q, %q) = %v, want %v", path, base, got, want)
		}
	}
}

func TestChatStreamKeepaliveAndStopOrdering(t *testing.T) {
	req := pluginabi.ExecutorRequest{
		StreamID: "stream-keepalive",
		Model:    "agy/default",
	}
	out := NewChatStream(req, "")

	var mu sync.Mutex
	var events []string
	var sawKeepalive = make(chan struct{})
	var closeOnce sync.Once
	out.emitChunk = func(_ string, payload []byte) error {
		mu.Lock()
		defer mu.Unlock()
		text := string(payload)
		events = append(events, text)
		if strings.Contains(text, `"content":""`) {
			closeOnce.Do(func() { close(sawKeepalive) })
		}
		return nil
	}
	out.closeStream = func(_ string, _ error) {
		mu.Lock()
		events = append(events, "CLOSE")
		mu.Unlock()
	}

	out.StartKeepalive(5*time.Millisecond, nil)
	select {
	case <-sawKeepalive:
	case <-time.After(time.Second):
		out.StopKeepalive()
		t.Fatal("timed out waiting for keepalive chunk")
	}
	out.SetConversationID("agy.v1.updated")
	out.StopKeepalive()

	finish := "stop"
	if err := out.Emit(map[string]any{}, &finish, nil); err != nil {
		t.Fatal(err)
	}
	out.Finish()

	mu.Lock()
	defer mu.Unlock()
	if len(events) < 5 {
		t.Fatalf("expected role, keepalive, finish, [DONE], CLOSE; got %d events: %v", len(events), events)
	}
	if !strings.Contains(events[0], `"role":"assistant"`) {
		t.Fatalf("first event should be role delta, got %s", events[0])
	}
	if !strings.Contains(events[len(events)-3], `"finish_reason":"stop"`) {
		t.Fatalf("expected finish_reason=stop before [DONE], got %s", events[len(events)-3])
	}
	if events[len(events)-2] != "data: [DONE]\n\n" || events[len(events)-1] != "CLOSE" {
		t.Fatalf("expected [DONE] then CLOSE at end, got %v", events[len(events)-2:])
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

func TestToolStreamFilter(t *testing.T) {
	f1 := NewToolStreamFilter(true)
	s1 := "```\n[{\"name\":\"read\",\"arguments\":{\"path\":\"a.nix\"}}]\n```"
	if emitted := feedCharByChar(f1, s1); emitted != "" {
		t.Fatalf("leading bare tool call leaked content: %q", emitted)
	}
	if f1.Text() != s1 {
		t.Fatalf("text mismatch: %q", f1.Text())
	}

	f2 := NewToolStreamFilter(true)
	s2 := "```\nhello world\n```"
	emitted2 := feedCharByChar(f2, s2) + f2.Tail()
	if emitted2 != s2 {
		t.Fatalf("non-JSON bare block got %q, want %q", emitted2, s2)
	}

	f3 := NewToolStreamFilter(true)
	s3 := "⏵ Reading\n```tool_calls\n[{\"name\":\"read\",\"arguments\":{\"path\":\"a.nix\"}}]\n```"
	emitted3 := feedCharByChar(f3, s3)
	if emitted3 != "⏵ Reading\n" {
		t.Fatalf("expected only leading prose emitted, got %q", emitted3)
	}
	if f3.EmittedText() != "⏵ Reading\n" {
		t.Fatalf("EmittedText = %q", f3.EmittedText())
	}

	f4 := NewToolStreamFilter(true)
	s4 := "Here is example:\n```json\n{\"name\":\"bash\",\"arguments\":{\"command\":\"ls\"}}\n```\n\nThat is all."
	emitted4 := feedCharByChar(f4, s4) + f4.Tail()
	if emitted4 != s4 {
		t.Fatalf("example ```json block got %q, want %q", emitted4, s4)
	}

	f5 := NewToolStreamFilter(true)
	s5 := "Let me check:\n```json\n[{\"name\":\"read\",\"arguments\":{\"path\":\"a.nix\"}}]\n```\n"
	emitted5 := feedCharByChar(f5, s5)
	if emitted5 != "Let me check:\n" {
		t.Fatalf("expected only leading prose emitted, got %q", emitted5)
	}

	f6 := NewToolStreamFilter(true)
	s6 := "Note:\n```go\nfmt.Println(1)\n```\n```tool_calls\n[{\"name\":\"read\",\"arguments\":{\"path\":\"a.nix\"}}]\n```"
	emitted6 := feedCharByChar(f6, s6)
	want6 := "Note:\n```go\nfmt.Println(1)\n```\n"
	if emitted6 != want6 {
		t.Fatalf("got %q, want %q", emitted6, want6)
	}

	f7 := NewToolStreamFilter(true)
	s7 := "⏵ Checking\n```\n```json\n[{\"name\":\"read\",\"arguments\":{\"path\":\"a.nix\"}}]\n```\n```"
	if emitted7 := feedCharByChar(f7, s7); emitted7 != "⏵ Checking\n" {
		t.Fatalf("expected only leading prose emitted, got %q", emitted7)
	}

	f8 := NewToolStreamFilter(true)
	s8 := "⏵ Checking\n```json\n[{\"name\":\"bash\",\"arguments\":{\"command\":\"echo \\'hi\\'\",},}]\n```"
	if emitted8 := feedCharByChar(f8, s8); emitted8 != "⏵ Checking\n" {
		t.Fatalf("expected only leading prose emitted, got %q", emitted8)
	}
}

func TestToolCallPrefixState(t *testing.T) {
	tests := map[string]ToolPrefixState{
		"":                  toolPrefixPending,
		"  ":                toolPrefixPending,
		"`":                 toolPrefixPending,
		"```tool":           toolPrefixPending,
		"```tool_calls\n[":  toolPrefixMatch,
		"```json":           toolPrefixMatch,
		"\n[{":              toolPrefixMatch,
		"Hello":             toolPrefixNone,
		"```python\nprint)": toolPrefixNone,
		"```\n":             toolPrefixPending,
		"```\n[{":           toolPrefixMatch,
		"```\nhello":        toolPrefixNone,
		"```tool_call\n[":   toolPrefixMatch,
		"````tool_calls\n[": toolPrefixMatch,
		"```JSON\n[":        toolPrefixMatch,
		"``` json\n[":       toolPrefixMatch,
		"~~~tool_calls\n[":  toolPrefixMatch,
		"```\r":             toolPrefixPending,
	}
	for text, want := range tests {
		if got := toolCallPrefixState(text); got != want {
			t.Errorf("toolCallPrefixState(%q) = %v, want %v", text, got, want)
		}
	}
}

func TestSanitizeStagedPromptAndWritePromptFile(t *testing.T) {
	clean := "line1\tcol2\r\n中文🚀"
	if got := SanitizeStagedPrompt(clean); got != clean {
		t.Fatalf("clean text changed: got %q, want %q", got, clean)
	}

	dirty := "rodata:\x00\x01\x1b[31mred\x7f" + string([]byte{0xff, 0xfe}) + "\nend"
	got := SanitizeStagedPrompt(dirty)
	want := "rodata:\\x00\\x01\\x1b[31mred\\x7f\ufffd\ufffd\nend"
	if got != want {
		t.Fatalf("SanitizeStagedPrompt = %q, want %q", got, want)
	}
	if !utf8.ValidString(got) {
		t.Fatalf("sanitized prompt is not valid UTF-8: %q", got)
	}
	if SanitizeStagedPrompt(got) != got {
		t.Fatalf("SanitizeStagedPrompt is not idempotent")
	}

	useTempStagingDir(t)
	path, err := WritePromptFile(dirty)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	RemoveStagedPrompt(path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.IndexByte(raw, 0) >= 0 || !utf8.Valid(raw) {
		t.Fatalf("staged prompt file contains NUL or invalid UTF-8: %q", raw)
	}
	if string(raw) != want {
		t.Fatalf("staged file content = %q, want %q", string(raw), want)
	}
}
