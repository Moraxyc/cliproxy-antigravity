package openai

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

func TestParseToolChoiceAndPrompts(t *testing.T) {
	tools := []json.RawMessage{
		json.RawMessage(`{"type":"function","function":{"name":"alpha","parameters":{"type":"object"}}}`),
		json.RawMessage(`{"type":"function","function":{"name":"beta","parameters":{"type":"object"}}}`),
	}

	if tc, err := ParseToolChoice(nil, tools); err != nil || tc.Mode != "auto" {
		t.Fatalf("nil tool_choice = %+v, %v", tc, err)
	}
	if tc, err := ParseToolChoice("required", tools); err != nil || tc.Mode != "required" {
		t.Fatalf("required tool_choice = %+v, %v", tc, err)
	}
	if tc, err := ParseToolChoice(map[string]any{"type": "function", "function": map[string]any{"name": "beta"}}, tools); err != nil || tc.Mode != "function" || tc.FunctionName != "beta" {
		t.Fatalf("function tool_choice = %+v, %v", tc, err)
	}
	for _, bad := range []any{
		"bogus",
		map[string]any{"type": "function", "function": map[string]any{"name": "missing"}},
		map[string]any{"type": "function", "function": map[string]any{}},
		123,
	} {
		_, err := ParseToolChoice(bad, tools)
		var pe *pluginabi.Error
		if !errors.As(err, &pe) || pe.HTTPStatus != http.StatusBadRequest || pe.Code != pluginabi.ErrorCodeRequestScoped {
			t.Fatalf("bad tool_choice %#v -> got err=%v, want 400 %s", bad, err, pluginabi.ErrorCodeRequestScoped)
		}
	}

	reqNone := CompletionRequest{
		Model:      "agy/gemini-4-hydrogen",
		Tools:      tools,
		ToolChoice: "none",
		Messages:   []Message{{Role: "user", Content: json.RawMessage(`"hello"`)}},
	}
	sysNone, userNone, err := BuildChatPromptSplit(reqNone, "", nil, config.ToolCallFormatTag)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(sysNone, "CLIENT-SIDE TOOL CALLING") || !strings.Contains(sysNone, strings.TrimSpace(BridgeReadPolicyHybrid)) {
		t.Fatalf("tool_choice=none leaked tool declarations into system prompt:\n%s", sysNone)
	}
	if strings.Contains(userNone, "Tool choice") {
		t.Fatalf("unexpected directive for tool_choice=none on fresh prompt: %s", userNone)
	}

	reqFunc := CompletionRequest{
		Model:      "agy/gemini-4-hydrogen",
		Tools:      tools,
		ToolChoice: map[string]any{"type": "function", "function": map[string]any{"name": "alpha"}},
		Messages:   []Message{{Role: "user", Content: json.RawMessage(`"call alpha"`)}},
	}
	sysFunc, userFunc, err := BuildChatPromptSplit(reqFunc, "", nil, config.ToolCallFormatTag)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(sysFunc, "Tool choice for this turn") {
		t.Fatalf("per-turn tool_choice must not pollute systemPrompt.append: %s", sysFunc)
	}
	if !strings.Contains(userFunc, `MUST invoke the client-side tool "alpha"`) {
		t.Fatalf("userPrompt missing function directive: %s", userFunc)
	}

	// MakeChatCompletionForFormat respects tool_choice=none and tool_choice=function.
	payloadNone, _ := json.Marshal(reqNone)
	resTag := agytypes.Result{Status: "SUCCESS", Response: `<tool_call name="alpha"></tool_call>`}
	compNone, err := MakeChatCompletionForFormat("agy/gemini-4-hydrogen", payloadNone, resTag, config.ToolCallFormatTag)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(compNone), `"tool_calls"`) {
		t.Fatalf("tool_choice=none must not emit tool_calls: %s", string(compNone))
	}

	payloadAlpha, _ := json.Marshal(reqFunc)
	resWrong := agytypes.Result{Status: "SUCCESS", Response: `<tool_call name="beta"></tool_call>`}
	compWrong, err := MakeChatCompletionForFormat("agy/gemini-4-hydrogen", payloadAlpha, resWrong, config.ToolCallFormatTag)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(compWrong), `"tool_calls"`) {
		t.Fatalf("tool_choice=alpha must ignore unrequested beta call: %s", string(compWrong))
	}
}
