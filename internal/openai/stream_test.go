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
		_, err := MakeChatCompletion("agy/gemini-4-argon-high", nil, nil, agytypes.Result{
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
	raw, err := MakeChatCompletion("gemini-3.8-flash-high", nil, nil, agytypes.Result{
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
	raw, err := MakeChatCompletion("agy/test", nil, nil, agytypes.Result{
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
