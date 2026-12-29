package openai

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/mcp"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

type CompletionRequest struct {
	ClientCatalog *mcp.Catalog      `json:"-"`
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
	WebSearch     bool   `json:"-"`
}

type Message struct {
	Role       string          `json:"role"`
	Name       string          `json:"name,omitempty"`
	Content    json.RawMessage `json:"content"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
	ToolCalls  json.RawMessage `json:"tool_calls,omitempty"`
}

type ToolCall struct {
	Index    int              `json:"index"`
	ID       string           `json:"id"`
	Type     string           `json:"type"`
	Function FunctionCallDesc `json:"function"`
}

type FunctionCallDesc struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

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

// EmptyPrintResponseError explains an empty print-mode turn. agy cancels the
// turn on the first soft-denied native tool call, so whenever it reports one,
// that tool is the cause and is named instead of guessing at the staged read.
func EmptyPrintResponseError(stagedBytes int, denied []agytypes.DeniedAction, denyEnabled bool) error {
	var names []string
	readDenied, covered := false, false
	for _, action := range denied {
		name := strings.TrimSpace(action.DisplayName)
		kind := strings.TrimSpace(action.Action)
		if kind == "read_file" || strings.EqualFold(name, "read") {
			readDenied = true
		}
		if agytypes.CoveredByNativeToolDeny(kind) {
			covered = true
		}
		switch {
		case name != "" && kind != "" && !strings.EqualFold(name, kind):
			name += " (" + kind + ")"
		case name == "":
			name = kind
		}
		if name != "" {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		if stagedBytes > 0 {
			return EmptyResponseErrorForStaged(stagedBytes)
		}
		return EmptyResponseError()
	}
	staged := ""
	if stagedBytes > 0 {
		staged = fmt.Sprintf(" after staging a %d-byte prompt", stagedBytes)
	}
	advice := "Retry the request or use mode: acp"
	if covered && !denyEnabled {
		advice = "Retry the request, use mode: acp, or set deny_native_tools: true so the model gets a tool error and can recover (it replaces the deny rules in agy's settings.json for each print run)"
	}
	if readDenied && stagedBytes > 0 {
		advice += "; if the denied read was the staged prompt file, allow read_file for the staging directory (agy >= 1.5.14 auto mode allows it) or set max_prompt_action: error or max_prompt_bytes: 0"
	}
	return pluginabi.NewRetryableError(
		"empty_assistant_response",
		fmt.Sprintf("agy returned no assistant text%s: print mode soft-denied the native tool call %s and cancelled the turn. %s", staged, strings.Join(names, ", "), advice),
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

func MakeChatCompletionForPayload(requestedModel string, payload []byte, result agytypes.Result) ([]byte, error) {
	return MakeChatCompletion(requestedModel, EffectiveTools(payload), result)
}

func MakeChatCompletion(requestedModel string, tools []json.RawMessage, result agytypes.Result) ([]byte, error) {
	model := DisplayModel(requestedModel)
	toolCalls, isToolCall, err := ResultCalls(result, tools)
	if err != nil {
		return nil, err
	}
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
	usage = usage.Reported()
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
