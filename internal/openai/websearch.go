package openai

import (
	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

// RequestsWebSearch detects and validates built-in web search in the untranslated request.
func RequestsWebSearch(raw []byte) (bool, error) {
	return agytypes.RequestsWebSearch(raw)
}

// DecodeExecutorRequest decodes the chat-completions payload and records whether the
// client asked for built-in web search.
func DecodeExecutorRequest(req pluginabi.ExecutorRequest) (CompletionRequest, error) {
	return DecodeExecutorRequestWithOptions(req, false)
}

// DecodeExecutorRequestWithOptions decodes the chat-completions payload, optionally
// stripping standalone Anthropic client transport header lines from system/developer
// messages when stripMeta (strip_client_metadata) is enabled, and records web search.
func DecodeExecutorRequestWithOptions(req pluginabi.ExecutorRequest, stripMeta bool) (CompletionRequest, error) {
	chatReq, err := DecodeRequest(req.Payload)
	if err != nil {
		return chatReq, err
	}
	if stripMeta {
		StripClientMetadata(chatReq.Messages)
	}
	chatReq.WebSearch = agytypes.ExecutorWebSearch(req)
	return chatReq, nil
}
