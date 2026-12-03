package openai

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

type CompletionRequest struct {
	Model         string            `json:"model"`
	Messages      []Message         `json:"messages"`
	Tools         []json.RawMessage `json:"tools,omitempty"`
	ToolChoice    any               `json:"tool_choice,omitempty"`
	Stream        bool              `json:"stream"`
	StreamOptions struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
	agytypes.ConversationFields
	ReplaySummary string `json:"agy_replay_summary,omitempty"`
}

type Message struct {
	Role       string          `json:"role"`
	Name       string          `json:"name,omitempty"`
	Content    json.RawMessage `json:"content"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
	ToolCalls  json.RawMessage `json:"tool_calls,omitempty"`
}

type ToolCall struct {
	Index    int              `json:"index,omitempty"`
	ID       string           `json:"id"`
	Type     string           `json:"type"`
	Function FunctionCallDesc `json:"function"`
}

type FunctionCallDesc struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type toolCallCandidate struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

type rawToolCallCandidate struct {
	Name       string          `json:"name"`
	Arguments  json.RawMessage `json:"arguments"`
	Args       json.RawMessage `json:"args"`
	Parameters json.RawMessage `json:"parameters"`
	Input      json.RawMessage `json:"input"`
	Function   *struct {
		Name       string          `json:"name"`
		Arguments  json.RawMessage `json:"arguments"`
		Args       json.RawMessage `json:"args"`
		Parameters json.RawMessage `json:"parameters"`
		Input      json.RawMessage `json:"input"`
	} `json:"function"`
}

// ToolSchemaMap maps tool name -> parameter name -> primary JSON Schema type.
type ToolSchemaMap map[string]map[string]string

func DecodeRequest(raw []byte) (CompletionRequest, error) {
	var req CompletionRequest
	if len(raw) == 0 {
		return req, pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, "chat-completions payload is empty", http.StatusBadRequest)
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return req, pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, "invalid chat-completions JSON: "+err.Error(), http.StatusBadRequest)
	}
	if len(req.Messages) == 0 {
		return req, pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, "messages must contain at least one message", http.StatusBadRequest)
	}
	return req, nil
}

func AddHandoffContext(req *CompletionRequest) error {
	if summary := strings.TrimSpace(req.ReplaySummary); summary != "" {
		content, _ := json.Marshal("Summary of the prior conversation:\n" + summary)
		req.Messages = append([]Message{{Role: "user", Content: content}}, req.Messages...)
		return nil
	}
	for _, msg := range req.Messages[:len(req.Messages)-1] {
		if strings.EqualFold(strings.TrimSpace(msg.Role), "assistant") {
			return nil
		}
	}
	return pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, "Continuing on another account requires earlier chat messages or an agy_replay_summary, not just the latest turn.", http.StatusBadRequest)
}

func LastAssistantIndex(messages []Message) int {
	for i := len(messages) - 1; i >= 0; i-- {
		if strings.EqualFold(strings.TrimSpace(messages[i].Role), "assistant") {
			return i
		}
	}
	return -1
}

func CanonRole(role string) string {
	switch r := strings.ToLower(strings.TrimSpace(role)); r {
	case "", "user":
		return "user"
	case "developer":
		return "system"
	default:
		return r
	}
}

func StartsWithSlash(text string) bool {
	return strings.HasPrefix(strings.TrimLeftFunc(text, unicode.IsSpace), "/")
}

// DeclaredToolNames lists the tool names the client advertised. Bare JSON tool
// calls are only recovered when the request actually declared tools, so ordinary
// prose that happens to start with "[" is never mistaken for a tool call.
func DeclaredToolNames(payload []byte) []string {
	var req struct {
		Tools []json.RawMessage `json:"tools"`
	}
	if err := json.Unmarshal(payload, &req); err != nil {
		return nil
	}
	return ToolNamesFromSpecs(req.Tools)
}

// ToolNamesFromSpecs extracts the advertised function names from tools[].
func ToolNamesFromSpecs(tools []json.RawMessage) []string {
	names := make([]string, 0, len(tools))
	for _, raw := range tools {
		var tool struct {
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		}
		if err := json.Unmarshal(raw, &tool); err == nil && strings.TrimSpace(tool.Function.Name) != "" {
			names = append(names, tool.Function.Name)
		}
	}
	return names
}

func DeclaredToolSchemas(payload []byte) ToolSchemaMap {
	var req struct {
		Tools []json.RawMessage `json:"tools"`
	}
	if err := json.Unmarshal(payload, &req); err != nil {
		return nil
	}
	return ToolSchemasFromSpecs(req.Tools)
}

type jsonSchemaNode struct {
	Type  json.RawMessage   `json:"type"`
	Enum  []json.RawMessage `json:"enum"`
	Const json.RawMessage   `json:"const"`
	AnyOf []jsonSchemaNode  `json:"anyOf"`
	OneOf []jsonSchemaNode  `json:"oneOf"`
	AllOf []jsonSchemaNode  `json:"allOf"`
}

func ToolSchemasFromSpecs(tools []json.RawMessage) ToolSchemaMap {
	if len(tools) == 0 {
		return nil
	}
	out := make(ToolSchemaMap, len(tools))
	for _, raw := range tools {
		var spec struct {
			Function struct {
				Name       string `json:"name"`
				Parameters struct {
					Properties map[string]jsonSchemaNode `json:"properties"`
				} `json:"parameters"`
			} `json:"function"`
		}
		if err := json.Unmarshal(raw, &spec); err != nil || strings.TrimSpace(spec.Function.Name) == "" {
			continue
		}
		params := make(map[string]string, len(spec.Function.Parameters.Properties))
		for pname, prop := range spec.Function.Parameters.Properties {
			if typ := inferSchemaType(prop, 0); typ != "" {
				params[pname] = typ
			}
		}
		out[spec.Function.Name] = params
	}
	return out
}

func nonNullSchemaTypes(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		t := strings.ToLower(strings.TrimSpace(s))
		if t == "" || t == "null" {
			return nil
		}
		return []string{t}
	}
	var list []string
	if json.Unmarshal(raw, &list) == nil {
		var out []string
		for _, item := range list {
			t := strings.ToLower(strings.TrimSpace(item))
			if t != "" && t != "null" {
				out = append(out, t)
			}
		}
		return out
	}
	return nil
}

func schemaLiteralType(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	var v any
	if json.Unmarshal([]byte(trimmed), &v) != nil {
		return ""
	}
	switch v.(type) {
	case string:
		return "string"
	case bool:
		return "boolean"
	case float64:
		return "number"
	default:
		return ""
	}
}

func isNullOnlySchemaNode(node jsonSchemaNode) bool {
	if len(node.Type) == 0 || len(node.Enum) > 0 || len(node.Const) > 0 ||
		len(node.AnyOf) > 0 || len(node.OneOf) > 0 || len(node.AllOf) > 0 {
		return false
	}
	var s string
	if json.Unmarshal(node.Type, &s) == nil {
		return strings.EqualFold(strings.TrimSpace(s), "null")
	}
	var list []string
	if json.Unmarshal(node.Type, &list) == nil && len(list) > 0 {
		for _, item := range list {
			if !strings.EqualFold(strings.TrimSpace(item), "null") {
				return false
			}
		}
		return true
	}
	return false
}

func inferSchemaType(node jsonSchemaNode, depth int) string {
	if depth > 4 {
		return ""
	}
	if types := nonNullSchemaTypes(node.Type); len(types) == 1 {
		return types[0]
	} else if len(types) > 1 {
		return ""
	}
	if typ := schemaLiteralType(node.Const); typ != "" {
		return typ
	}
	if len(node.Enum) > 0 {
		enumType := ""
		mixed := false
		for _, elem := range node.Enum {
			if strings.TrimSpace(string(elem)) == "null" {
				continue
			}
			t := schemaLiteralType(elem)
			if t == "" {
				mixed = true
				break
			}
			if enumType == "" {
				enumType = t
			} else if enumType != t {
				mixed = true
				break
			}
		}
		if !mixed && enumType != "" {
			return enumType
		}
	}
	for _, group := range [][]jsonSchemaNode{node.AnyOf, node.OneOf, node.AllOf} {
		if len(group) == 0 {
			continue
		}
		resolved := ""
		conflict := false
		for _, sub := range group {
			if isNullOnlySchemaNode(sub) {
				continue
			}
			t := inferSchemaType(sub, depth+1)
			if t == "" {
				conflict = true
				break
			}
			if resolved == "" {
				resolved = t
			} else if resolved != t {
				conflict = true
				break
			}
		}
		if !conflict && resolved != "" {
			return resolved
		}
	}
	return ""
}

// CompactJSON removes insignificant whitespace from valid JSON so multi-line
// tool arguments cannot split single-line SSE frames on translated routes.
func CompactJSON(s string) string {
	var out bytes.Buffer
	if json.Compact(&out, []byte(s)) == nil && out.Len() > 0 {
		return out.String()
	}
	return s
}

// NormalizeArguments renders tool arguments as the single-line JSON text clients expect. Some
// models double-encode them as a JSON string ({"command":"ls"} quoted) or pretty-print newlines,
// which breaks translated SSE frames when embedded raw.
func NormalizeArguments(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return "{}"
	}
	if strings.HasPrefix(trimmed, "\"") {
		var inner string
		if err := json.Unmarshal(raw, &inner); err == nil {
			unquoted := strings.TrimSpace(inner)
			if unquoted == "" || unquoted == "null" {
				return "{}"
			}
			if json.Valid([]byte(unquoted)) {
				return CompactJSON(unquoted)
			}
		}
	}
	if json.Valid([]byte(trimmed)) {
		return CompactJSON(trimmed)
	}
	return trimmed
}

// EmptyResponseError marks a turn where agy finished successfully without any
// assistant text. The CLI usually spent that turn running its own built-in
// tools, so the bridge has nothing to forward and an empty completion would make
// clients retry the identical request in a loop. Retryable: a fresh attempt, or
// a fallback model, can still answer.
func EmptyResponseError() error {
	return pluginabi.NewRetryableError(
		"empty_assistant_response",
		"agy returned no assistant text: it likely executed its own tools instead of answering. Retry the request or switch models.",
		http.StatusBadGateway,
	)
}

func EmptyResponseErrorForStaged(stagedBytes int) error {
	return pluginabi.NewRetryableError(
		"empty_assistant_response",
		fmt.Sprintf("agy returned no assistant text after staging a %d-byte prompt: agy may have blocked reading the staged temp file (requires agy >= 1.5.14 auto mode or dangerously_skip_permissions: true without sandbox blocking temp reads); you can also set max_prompt_action: error or max_prompt_bytes: 0", stagedBytes),
		http.StatusBadGateway,
	)
}

// PromptTooLargeError marks a request that exceeded max_prompt_bytes when
// max_prompt_action is set to error. Non-retryable at the same payload so
// clients know to compact before retrying.
func PromptTooLargeError(promptBytes, limit, msgCount, toolCount int) error {
	if msgCount > 0 || toolCount > 0 {
		return pluginabi.NewError(
			pluginabi.ErrorCodeRequestScoped,
			fmt.Sprintf("built prompt is %d bytes (%d messages, %d tools), exceeding max_prompt_bytes (%d); compact the conversation or raise max_prompt_bytes", promptBytes, msgCount, toolCount, limit),
			http.StatusRequestEntityTooLarge,
		)
	}
	return pluginabi.NewError(
		pluginabi.ErrorCodeRequestScoped,
		fmt.Sprintf("built prompt is %d bytes, exceeding max_prompt_bytes (%d); compact the conversation or raise max_prompt_bytes", promptBytes, limit),
		http.StatusRequestEntityTooLarge,
	)
}

func newCallID() string {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err == nil {
		return hex.EncodeToString(buf)
	}
	return fmt.Sprintf("%d", time.Now().UnixNano())
}

// StreamWantsUsage reports whether a stream should end with a usage chunk.
// Direct OpenAI routes honor stream_options.include_usage; translated routes
// (Gemini, Claude, Responses) always need the usage chunk so CLIProxyAPI can
// populate usageMetadata and cached-token counts even when SourceFormat is "openai".
func StreamWantsUsage(req pluginabi.ExecutorRequest) bool {
	path, _ := req.Metadata["request_path"].(string)
	if path == "/v1/chat/completions" || path == "/v1/completions" {
		return RequestWantsUsage(req.Payload)
	}
	if path != "" {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(req.SourceFormat)) {
	case "", "openai", "chat-completions", "openai-chat":
		return RequestWantsUsage(req.Payload)
	default:
		return true
	}
}

func RequestWantsUsage(raw []byte) bool {
	req, err := DecodeRequest(raw)
	return err == nil && req.StreamOptions.IncludeUsage
}

func EstimateTokens(text string) int {
	n := utf8.RuneCountInString(text)
	if n == 0 {
		return 0
	}
	return (n + 3) / 4
}

func MakeChatCompletionForFormat(requestedModel string, payload []byte, result agytypes.Result, toolFormat string) ([]byte, error) {
	declared, schemas, allowTools := EffectiveDeclaredTools(payload)
	if !allowTools {
		declared = nil
		schemas = nil
	}
	return MakeChatCompletionWithFormat(requestedModel, declared, schemas, result, toolFormat)
}

func MakeChatCompletion(requestedModel string, declared []string, schemas ToolSchemaMap, result agytypes.Result) ([]byte, error) {
	return MakeChatCompletionWithFormat(requestedModel, declared, schemas, result, config.ToolCallFormatTag)
}

func MakeChatCompletionWithFormat(requestedModel string, declared []string, schemas ToolSchemaMap, result agytypes.Result, toolFormat string) ([]byte, error) {
	model := DisplayModel(requestedModel)
	toolCalls, isToolCall := ExtractToolCallsForFormat(result.Response, len(declared) > 0, declared, schemas, toolFormat)
	toolCalls = NormalizeToolCalls(toolCalls, declared)
	if !isToolCall && strings.TrimSpace(result.Response) == "" {
		return nil, EmptyResponseError()
	}

	var message map[string]any
	var finishReason string
	if isToolCall {
		finishReason = "tool_calls"
		message = map[string]any{
			"role":       "assistant",
			"content":    nil,
			"tool_calls": toolCalls,
		}
	} else {
		finishReason = "stop"
		message = map[string]any{
			"role":    "assistant",
			"content": result.Response,
		}
	}
	if result.Thinking != "" {
		message["reasoning_content"] = result.Thinking
	}

	payload := map[string]any{
		"id":      newCompletionID(),
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []any{map[string]any{
			"index":         0,
			"message":       message,
			"finish_reason": finishReason,
		}},
		"usage": OpenAIUsage(result.Usage),
	}
	if result.ConversationID != "" {
		payload["conversation_id"] = result.ConversationID
	}
	return json.Marshal(payload)
}

func OpenAIUsage(usage agytypes.Usage) map[string]any {
	total := usage.TotalTokens
	if total == 0 {
		total = usage.InputTokens + usage.OutputTokens
	}
	out := map[string]any{
		"prompt_tokens":     usage.InputTokens,
		"completion_tokens": usage.OutputTokens,
		"total_tokens":      total,
	}
	if usage.ThinkingTokens > 0 {
		out["completion_tokens_details"] = map[string]any{"reasoning_tokens": usage.ThinkingTokens}
	}
	if usage.CacheReadTokens > 0 {
		out["prompt_tokens_details"] = map[string]any{"cached_tokens": usage.CacheReadTokens}
	}
	return out
}

func DisplayModel(model string) string {
	if strings.TrimSpace(model) == "" {
		return "agy/default"
	}
	return model
}

func newCompletionID() string {
	buf := make([]byte, 12)
	if _, err := rand.Read(buf); err == nil {
		return "chatcmpl-agy-" + hex.EncodeToString(buf)
	}
	return fmt.Sprintf("chatcmpl-agy-%d", time.Now().UnixNano())
}

func MakeChatChunk(id string, created int64, model string, delta map[string]any, finishReason *string, usage map[string]any, conversationID string) []byte {
	choice := map[string]any{
		"index": 0,
		"delta": delta,
	}
	if finishReason == nil {
		choice["finish_reason"] = nil
	} else {
		choice["finish_reason"] = *finishReason
	}
	body := map[string]any{
		"id":      id,
		"object":  "chat.completion.chunk",
		"created": created,
		"model":   model,
		"choices": []any{choice},
	}
	if strings.TrimSpace(conversationID) != "" {
		body["conversation_id"] = strings.TrimSpace(conversationID)
	}
	if usage != nil {
		body["choices"] = []any{}
		body["usage"] = usage
	}
	raw, _ := json.Marshal(body)
	return raw
}
