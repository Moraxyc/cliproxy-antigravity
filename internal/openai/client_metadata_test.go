package openai

import (
	"strings"
	"testing"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

func TestStripClientMetadata(t *testing.T) {
	payload := []byte(`{
		"model": "agy/default",
		"messages": [
			{"role": "system", "content": "You are a Claude agent.\nx-anthropic-billing-header: cc_version=1\nAnthropic-Version: 2023-06-01\nBe accurate."},
			{"role": "developer", "content": [{"type": "text", "text": "anthropic-beta: prompt-caching-2024-07-31\nFollow repo conventions."}, {"type": "input_text", "text": "anthropic-version: 2099-01-01\nInput part."}, {"text": "x-anthropic-billing-header: untyped\nUntyped part."}]},
			{"role": "user", "content": "x-anthropic-billing-header: keep me\nExplain anthropic-beta: bar."}
		]
	}`)
	req := pluginabi.ExecutorRequest{Model: "agy/default", Payload: payload}

	plain, err := DecodeExecutorRequestWithOptions(req, false)
	if err != nil {
		t.Fatal(err)
	}
	plainPrompt, err := BuildChatPromptWithAttachments(plain, "", "", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plainPrompt, "cc_version=1") || !strings.Contains(plainPrompt, "prompt-caching") {
		t.Fatal("default behavior must leave system/developer lines untouched")
	}

	stripped, err := DecodeExecutorRequestWithOptions(req, true)
	if err != nil {
		t.Fatal(err)
	}
	strippedPrompt, err := BuildChatPromptWithAttachments(stripped, "", "", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, removed := range []string{"cc_version=1", "2023-06-01", "prompt-caching", "2099-01-01", "untyped"} {
		if strings.Contains(strippedPrompt, removed) {
			t.Fatalf("stripped prompt kept %q: %q", removed, strippedPrompt)
		}
	}
	for _, kept := range []string{
		"You are a Claude agent.",
		"Be accurate.",
		"Follow repo conventions.",
		"Input part.",
		"Untyped part.",
		"x-anthropic-billing-header: keep me",
		"Explain anthropic-beta: bar.",
	} {
		if !strings.Contains(strippedPrompt, kept) {
			t.Fatalf("stripped prompt lost %q: %q", kept, strippedPrompt)
		}
	}
}
