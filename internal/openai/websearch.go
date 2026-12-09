package openai

import (
	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

// RequestsGoogleSearch reports whether an untranslated Gemini request body declares
// a Google Search built-in tool (googleSearch, google_search, or googleSearchRetrieval).
func RequestsGoogleSearch(raw []byte) bool {
	return agytypes.RequestsGoogleSearch(raw)
}

// DecodeExecutorRequest decodes the chat-completions payload and records whether the
// client asked for Google Search. CLIProxyAPI drops Gemini built-in tools when translating
// a Gemini request to chat-completions, so the flag is read from OriginalRequest.
func DecodeExecutorRequest(req pluginabi.ExecutorRequest) (CompletionRequest, error) {
	return DecodeExecutorRequestWithOptions(req, false)
}

// DecodeExecutorRequestWithOptions decodes the chat-completions payload, optionally
// stripping standalone Anthropic client transport header lines from system/developer
// messages when stripMeta (strip_client_metadata) is enabled, and records Google Search.
func DecodeExecutorRequestWithOptions(req pluginabi.ExecutorRequest, stripMeta bool) (CompletionRequest, error) {
	chatReq, err := DecodeRequest(req.Payload)
	if err != nil {
		return chatReq, err
	}
	if stripMeta {
		StripClientMetadata(chatReq.Messages)
	}
	chatReq.WebSearch = RequestsGoogleSearch(req.OriginalRequest)
	return chatReq, nil
}
