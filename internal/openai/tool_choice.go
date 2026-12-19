package openai

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

// ToolChoiceDirective represents a validated OpenAI tool_choice setting.
type ToolChoiceDirective struct {
	Native       bool
	Mode         string // "", "auto", "none", "required", "function"
	FunctionName string
}

// ParseToolChoice validates OpenAI tool_choice ("auto", "none", "required", or
// {"type":"function","function":{"name":...}}) against the declared tools.
func ParseToolChoice(raw any, tools []json.RawMessage) (ToolChoiceDirective, error) {
	if raw == nil {
		return ToolChoiceDirective{Mode: "auto"}, nil
	}
	switch v := raw.(type) {
	case string:
		mode := strings.ToLower(strings.TrimSpace(v))
		switch mode {
		case "", "auto":
			return ToolChoiceDirective{Mode: "auto"}, nil
		case "none", "required":
			return ToolChoiceDirective{Mode: mode}, nil
		default:
			return ToolChoiceDirective{}, pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, fmt.Sprintf("unsupported tool_choice %q", v), http.StatusBadRequest)
		}
	case map[string]any:
		kind, _ := v["type"].(string)
		kind = strings.ToLower(strings.TrimSpace(kind))
		if kind != "" && kind != "function" {
			return ToolChoiceDirective{}, pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, fmt.Sprintf("unsupported tool_choice type %q", kind), http.StatusBadRequest)
		}
		fn, _ := v["function"].(map[string]any)
		name, _ := fn["name"].(string)
		name = strings.TrimSpace(name)
		if name == "" {
			return ToolChoiceDirective{}, pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, "tool_choice.function.name is required", http.StatusBadRequest)
		}
		declared := ToolNamesFromSpecs(tools)
		if len(declared) == 0 {
			return ToolChoiceDirective{}, pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, fmt.Sprintf("tool_choice references %q, but no tools were declared", name), http.StatusBadRequest)
		}
		resolved := ResolveToolName(name, declared)
		matched := false
		for _, d := range declared {
			if d == resolved {
				matched = true
				break
			}
		}
		if !matched {
			return ToolChoiceDirective{}, pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, fmt.Sprintf("tool_choice function %q is not in declared tools", name), http.StatusBadRequest)
		}
		return ToolChoiceDirective{Mode: "function", FunctionName: resolved}, nil
	default:
		return ToolChoiceDirective{}, pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, "tool_choice must be a string or function selector object", http.StatusBadRequest)
	}
}

// ToolChoiceInstruction returns the per-turn prompt directive for non-default tool_choice modes.
func ToolChoiceInstruction(tc ToolChoiceDirective, hasTools bool) string {
	if !hasTools {
		return ""
	}
	switch tc.Mode {
	case "none":
		return "[Tool choice for this turn: none. Do NOT emit any tool calls; answer directly in plain text.]\n"
	case "required":
		return "[Tool choice for this turn: required. You MUST invoke at least one of the declared client-side tools instead of replying with plain text alone.]\n"
	case "function":
		if tc.FunctionName != "" {
			return fmt.Sprintf("[Tool choice for this turn: you MUST invoke the client-side tool %q and no other tool.]\n", tc.FunctionName)
		}
	}
	return ""
}

// EffectiveTools resolves the declared tool specs enabled for tool extraction
// on the request payload after applying tool_choice.
func EffectiveTools(payload []byte) []json.RawMessage {
	var req struct {
		Tools      []json.RawMessage `json:"tools"`
		ToolChoice any               `json:"tool_choice"`
	}
	if err := json.Unmarshal(payload, &req); err != nil || len(req.Tools) == 0 {
		return nil
	}
	tc, err := ParseToolChoice(req.ToolChoice, req.Tools)
	if err == nil && tc.Mode == "none" {
		return nil
	}
	if err == nil && tc.Mode == "function" && tc.FunctionName != "" {
		filtered := make([]json.RawMessage, 0, 1)
		for _, raw := range req.Tools {
			var tool struct {
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			}
			if json.Unmarshal(raw, &tool) == nil && tool.Function.Name == tc.FunctionName {
				filtered = append(filtered, raw)
			}
		}
		return filtered
	}
	return req.Tools
}
