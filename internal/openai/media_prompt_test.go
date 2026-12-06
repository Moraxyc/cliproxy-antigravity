package openai

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/media"
)

func TestMediaPromptUsesAttachmentReadPolicy(t *testing.T) {
	workdir := t.TempDir()
	audio := base64.StdEncoding.EncodeToString([]byte("RIFF\x00\x00\x00\x00WAVEfmt "))
	payload := []byte(`{"model":"agy/default","messages":[{"role":"user","content":[{"type":"text","text":"transcribe this"},{"type":"input_audio","input_audio":{"data":"` + audio + `","format":"wav"}}]}]}`)
	req, err := DecodeRequest(payload)
	if err != nil {
		t.Fatal(err)
	}

	// Print mode stages the attachment with @path and uses the media read policy.
	prompt, err := BuildChatPromptWithAttachments(req, "", workdir, false, nil, config.ToolCallFormatJSON)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prompt, BridgeReadPolicyMedia) {
		t.Fatalf("print media prompt missing media read policy:\n%s", prompt)
	}
	if strings.Contains(prompt, BridgeReadPolicy) {
		t.Fatal("print media prompt must not carry no-read policy")
	}
	if !strings.Contains(prompt, "[Attached audio]\n@") {
		t.Fatalf("print media prompt missing @path mention:\n%s", prompt)
	}

	// ACP mode (non-split) also uses the media read policy alongside resource_link.
	var attachments []media.PromptBlock
	acpPrompt, err := BuildChatPromptWithAttachments(req, "", workdir, false, &attachments, config.ToolCallFormatJSON)
	t.Cleanup(func() { media.ReleaseAndClearAttachments(&attachments) })
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(acpPrompt, BridgeReadPolicyMedia) {
		t.Fatalf("ACP media prompt missing media read policy:\n%s", acpPrompt)
	}
	if len(attachments) != 1 || attachments[0]["type"] != "resource_link" {
		t.Fatalf("expected 1 resource_link attachment, got %#v", attachments)
	}

	// ACP split system prompt uses the hybrid media policy.
	var splitAttachments []media.PromptBlock
	sysPrompt, _, err := BuildChatPromptSplit(req, workdir, &splitAttachments, config.ToolCallFormatTag)
	t.Cleanup(func() { media.ReleaseAndClearAttachments(&splitAttachments) })
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sysPrompt, strings.TrimSpace(BridgeReadPolicyHybridMedia)) {
		t.Fatalf("ACP split media system prompt missing hybrid media policy:\n%s", sysPrompt)
	}
}

func TestResumedMediaPromptUsesAttachmentReadPolicy(t *testing.T) {
	audio := base64.StdEncoding.EncodeToString([]byte("RIFF\x00\x00\x00\x00WAVEfmt "))
	audioBlock := `{"type":"input_audio","input_audio":{"data":"` + audio + `","format":"wav"}}`

	singleReq, err := DecodeRequest([]byte(`{"model":"agy/default","messages":[{"role":"user","content":[{"type":"text","text":"transcribe"},` + audioBlock + `]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	prompt, err := BuildChatPromptWithAttachments(singleReq, "conv-123", t.TempDir(), false, nil, config.ToolCallFormatJSON)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prompt, BridgeReadPolicyMedia) || !strings.Contains(prompt, "[Attached audio]\n@") {
		t.Fatalf("resumed single-message media prompt = %q", prompt)
	}

	multiReq, err := DecodeRequest([]byte(`{"model":"agy/default","messages":[{"role":"user","content":"first"},{"role":"user","content":[{"type":"text","text":"transcribe"},` + audioBlock + `]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	prompt, err = BuildChatPromptWithAttachments(multiReq, "conv-123", t.TempDir(), false, nil, config.ToolCallFormatJSON)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prompt, BridgeReadPolicyMedia) {
		t.Fatalf("resumed multi-message media prompt missing media policy: %q", prompt)
	}

	textReq, err := DecodeRequest([]byte(`{"model":"agy/default","messages":[{"role":"user","content":"hello"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	prompt, err = BuildChatPromptWithAttachments(textReq, "conv-123", t.TempDir(), false, nil, config.ToolCallFormatJSON)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(prompt, BridgeReadPolicy) || strings.Contains(prompt, BridgeReadPolicyMedia) {
		t.Fatalf("resumed text-only prompt should not carry a read policy: %q", prompt)
	}

	// ACP follow-up introducing media overrides turn 1's no-read rule.
	var followAttach []media.PromptBlock
	follow, err := BuildFollowUpPrompt(singleReq.Messages, false, t.TempDir(), &followAttach, config.ToolCallFormatJSON)
	t.Cleanup(func() { media.ReleaseAndClearAttachments(&followAttach) })
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(follow, BridgeReadPolicyMedia) {
		t.Fatalf("ACP follow-up with media missing media read policy: %q", follow)
	}
}

func TestPrintMediaRefsHeldUntilExecution(t *testing.T) {
	workdir := t.TempDir()
	audio := base64.StdEncoding.EncodeToString([]byte("RIFF\x00\x00\x00\x00WAVEfmt "))
	req, err := DecodeRequest([]byte(`{"model":"agy/default","messages":[{"role":"user","content":[{"type":"text","text":"transcribe"},{"type":"input_audio","input_audio":{"data":"` + audio + `","format":"wav"}}]}]}`))
	if err != nil {
		t.Fatal(err)
	}

	before := media.ActiveMediaRefCount()
	var refs []string
	prompt, err := BuildChatPromptWithAttachmentsTracked(req, "", workdir, false, nil, &refs, config.ToolCallFormatJSON)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prompt, "[Attached audio]\n@") || len(refs) != 1 {
		t.Fatalf("prompt=%q refs=%v", prompt, refs)
	}
	if got := media.ActiveMediaRefCount(); got != before+1 {
		t.Fatalf("ActiveMediaRefCount = %d, want %d", got, before+1)
	}

	media.ReleaseRefs(refs)
	if got := media.ActiveMediaRefCount(); got != before {
		t.Fatalf("ActiveMediaRefCount after release = %d, want %d", got, before)
	}

	// Untracked build must not leak refs.
	if _, err := BuildChatPromptWithAttachments(req, "", workdir, false, nil, config.ToolCallFormatJSON); err != nil {
		t.Fatal(err)
	}
	if got := media.ActiveMediaRefCount(); got != before {
		t.Fatalf("untracked build leaked refs: got %d, want %d", got, before)
	}
}
