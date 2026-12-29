package openai

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

func TestMakeChatCompletionRejectsEmptyResponse(t *testing.T) {
	for _, response := range []string{"", "   \n\t "} {
		_, err := MakeChatCompletion("agy/gemini-4-argon-high", nil, agytypes.Result{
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

func TestEmptyPrintResponseErrorVariants(t *testing.T) {
	cases := []struct {
		name   string
		staged int
		denied []agytypes.DeniedAction
		on     bool
		want   []string
		reject []string
	}{
		{name: "no denial, not staged", want: []string{"executed its own tools"}},
		{name: "no denial, staged", staged: 10, want: []string{"may have blocked reading the staged temp file"}},
		{name: "read denied, staged", staged: 10, denied: []agytypes.DeniedAction{{Action: "read_file", DisplayName: "Read"}}, want: []string{"Read (read_file)", "if the denied read was the staged prompt"}, reject: []string{"deny_native_tools"}},
		{name: "command denied, staged", staged: 10, denied: []agytypes.DeniedAction{{Action: "command", DisplayName: "Bash"}}, want: []string{"Bash (command)", "deny_native_tools", "replaces the deny rules"}, reject: []string{"staged prompt file", "staged temp file"}},
		{name: "read denied, unstaged", denied: []agytypes.DeniedAction{{Action: "read_file", DisplayName: "Read"}}, want: []string{"Read (read_file)"}, reject: []string{"staging"}},
		{name: "option already on", denied: []agytypes.DeniedAction{{Action: "execute_url"}}, on: true, want: []string{"execute_url"}, reject: []string{"deny_native_tools"}},
	}
	for _, tc := range cases {
		var pe *pluginabi.Error
		err := EmptyPrintResponseError(tc.staged, tc.denied, tc.on)
		if !errors.As(err, &pe) || pe.Code != "empty_assistant_response" || !pe.Retryable {
			t.Fatalf("%s: got %#v", tc.name, err)
		}
		for _, w := range tc.want {
			if !strings.Contains(pe.Message, w) {
				t.Fatalf("%s: missing %q in %q", tc.name, w, pe.Message)
			}
		}
		for _, r := range tc.reject {
			if strings.Contains(pe.Message, r) {
				t.Fatalf("%s: unexpected %q in %q", tc.name, r, pe.Message)
			}
		}
	}
}

func TestMakeChatCompletionMapsToolCalls(t *testing.T) {
	tools := DeclaredTools([]byte(`{"tools":[{"type":"function","function":{"name":"search","parameters":{"properties":{"query":{"type":"string"}}}}}]}`))
	raw, err := MakeChatCompletion("gemini-3.8-flash-high", tools, agytypes.Result{
		Status:   "SUCCESS",
		Response: "<function_calls>\n<invoke name=\"search\">\n<parameter name=\"query\">golang</parameter>\n</invoke>\n</function_calls>",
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
	raw, err := MakeChatCompletion("agy/test", nil, agytypes.Result{
		ConversationID: "conv-xyz-99",
		Status:         "SUCCESS",
		Response:       "done",
		Usage: agytypes.Usage{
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

func TestOpenAIUsageReportsLatestTurnOnly(t *testing.T) {
	usage := agytypes.Usage{InputTokens: 100, OutputTokens: 10, CacheReadTokens: 80, TotalTokens: 110}
	usage.AddTurn(agytypes.Usage{InputTokens: 120, OutputTokens: 25, ThinkingTokens: 5, CacheReadTokens: 100, TotalTokens: 145})
	got := OpenAIUsage(usage)
	if got["prompt_tokens"] != 120 || got["completion_tokens"] != 25 || got["total_tokens"] != 145 {
		t.Fatalf("OpenAIUsage reported cumulative instead of latest: %#v", got)
	}
	if details, _ := got["prompt_tokens_details"].(map[string]any); details["cached_tokens"] != 100 {
		t.Fatalf("cached_tokens = %#v, want 100", details)
	}
}

func TestResultCallsReturns422OnInvalidNativeCall(t *testing.T) {
	_, ok, err := ResultCalls(agytypes.Result{NativeTools: true, ClientCallError: "unknown_client_tool"}, nil)
	if ok || err == nil {
		t.Fatalf("expected error, got ok=%v err=%v", ok, err)
	}
	pe := pluginabi.AsError(err)
	if pe.Code != "invalid_tool_call" || pe.HTTPStatus != http.StatusUnprocessableEntity {
		t.Fatalf("got %s/%d, want invalid_tool_call/422", pe.Code, pe.HTTPStatus)
	}
}

func TestMakeChatUsageChunkHasEmptyChoices(t *testing.T) {
	raw := MakeChatChunk("id", 1, "agy/test", map[string]any{}, nil, map[string]any{"total_tokens": 1}, "")
	if !json.Valid(raw) || !strings.Contains(string(raw), `"choices":[]`) {
		t.Fatalf("unexpected usage chunk: %s", raw)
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

func feedCharByChar(f *ToolStreamFilter, s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		b.WriteString(f.Feed(s[i : i+1]))
	}
	return b.String()
}

func TestToolStreamFilter(t *testing.T) {
	f1 := NewToolStreamFilter(true)
	s1 := "<function_calls>\n<invoke name=\"read\">\n<parameter name=\"path\">a.nix</parameter>\n</invoke>\n</function_calls>"
	if emitted := feedCharByChar(f1, s1); emitted != "" {
		t.Fatalf("leading <function_calls> leaked content: %q", emitted)
	}
	if f1.Text() != s1 {
		t.Fatalf("text mismatch: %q", f1.Text())
	}

	f2 := NewToolStreamFilter(true)
	s2 := "```\nhello world\n```"
	emitted2 := feedCharByChar(f2, s2) + f2.Tail()
	if emitted2 != s2 {
		t.Fatalf("non-tool bare block got %q, want %q", emitted2, s2)
	}

	f3 := NewToolStreamFilter(true)
	s3 := "```tool_calls\n<invoke name=\"read\"><parameter name=\"path\">a.nix</parameter></invoke>\n```"
	if emitted3 := feedCharByChar(f3, s3); emitted3 != "" {
		t.Fatalf("leading ```tool_calls leaked content: %q", emitted3)
	}

	f4 := NewToolStreamFilter(true)
	s4 := "Here is an example:\n<function_calls><invoke name=\"bash\"></invoke></function_calls>\nDone."
	emitted4 := feedCharByChar(f4, s4) + f4.Tail()
	if emitted4 != s4 {
		t.Fatalf("prose example block got %q, want %q", emitted4, s4)
	}

	f5 := NewToolStreamFilter(false)
	if emitted5 := feedCharByChar(f5, s1); emitted5 != s1 {
		t.Fatalf("no-tools filter held text: got %q, want %q", emitted5, s1)
	}
}

func TestChatStreamEmitWithMeasurements(t *testing.T) {
	origEmit := StreamEmitChunk
	origEmitMeas := StreamEmitChunkWithMeasurements
	origClose := StreamClose
	t.Cleanup(func() {
		StreamEmitChunk = origEmit
		StreamEmitChunkWithMeasurements = origEmitMeas
		StreamClose = origClose
	})

	var gotPayloads []string
	var gotMeas []pluginabi.UsageMeasurement
	StreamEmitChunk = func(_ string, payload []byte) error {
		gotPayloads = append(gotPayloads, string(payload))
		return nil
	}
	StreamEmitChunkWithMeasurements = func(_ string, payload []byte, measurements []pluginabi.UsageMeasurement) error {
		gotPayloads = append(gotPayloads, string(payload))
		gotMeas = append(gotMeas, measurements...)
		return nil
	}
	StreamClose = func(string, error) {}

	out := NewChatStream(pluginabi.ExecutorRequest{
		StreamID: "s-meas",
		Model:    "agy/default",
		Metadata: map[string]any{"request_path": "/v1/chat/completions"},
	}, "")
	finish := "stop"
	if err := out.EmitWithMeasurements(map[string]any{}, &finish, nil, []pluginabi.UsageMeasurement{{
		Name:  "staged_prompt_bytes",
		Value: pluginabi.Float64Ptr(4096),
		Unit:  "bytes",
	}}); err != nil {
		t.Fatalf("EmitWithMeasurements: %v", err)
	}
	if len(gotPayloads) != 2 || !strings.Contains(gotPayloads[1], `"finish_reason":"stop"`) {
		t.Fatalf("gotPayloads = %v, want role + finish_reason", gotPayloads)
	}
	if len(gotMeas) != 1 || gotMeas[0].Name != "staged_prompt_bytes" || gotMeas[0].Value == nil || *gotMeas[0].Value != 4096 {
		t.Fatalf("gotMeas = %#v", gotMeas)
	}
}

func TestToolCallPrefixState(t *testing.T) {
	tests := map[string]ToolPrefixState{
		"":                   toolPrefixPending,
		"  ":                 toolPrefixPending,
		"`":                  toolPrefixPending,
		"```tool":            toolPrefixPending,
		"```tool_calls":      toolPrefixPending,
		"```tool_calls\r":    toolPrefixPending,
		"```tool_calls\n<":   toolPrefixMatch,
		"```tool_calls\r\n<": toolPrefixMatch,
		"```tool_calls<":     toolPrefixNone,
		"\n<invoke":          toolPrefixNone,
		"<function_c":        toolPrefixPending,
		"<function_calls>":   toolPrefixMatch,
		"\n[{":               toolPrefixNone,
		"Hello":              toolPrefixNone,
		"```python\nprint)":  toolPrefixNone,
	}
	for text, want := range tests {
		if got := toolCallPrefixState(text); got != want {
			t.Errorf("toolCallPrefixState(%q) = %v, want %v", text, got, want)
		}
	}
}
