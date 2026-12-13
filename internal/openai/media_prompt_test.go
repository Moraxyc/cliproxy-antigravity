package openai

import (
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
	var refs []string
	t.Cleanup(func() { media.ReleaseRefs(refs) })
	prompt, err := BuildChatPromptWithAttachmentsTracked(req, "", workdir, false, nil, &refs)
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
	acpPrompt, err := BuildChatPromptWithAttachments(req, "", workdir, false, &attachments)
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
	sysPrompt, _, err := BuildChatPromptSplit(req, workdir, &splitAttachments)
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
	var refs []string
	t.Cleanup(func() { media.ReleaseRefs(refs) })
	prompt, err := BuildChatPromptWithAttachmentsTracked(singleReq, "conv-123", t.TempDir(), false, nil, &refs)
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
	prompt, err = BuildChatPromptWithAttachmentsTracked(multiReq, "conv-123", t.TempDir(), false, nil, &refs)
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
	prompt, err = BuildChatPromptWithAttachments(textReq, "conv-123", t.TempDir(), false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(prompt, BridgeReadPolicy) || strings.Contains(prompt, BridgeReadPolicyMedia) {
		t.Fatalf("resumed text-only prompt should not carry a read policy: %q", prompt)
	}

	// ACP follow-up introducing media overrides turn 1's no-read rule.
	var followAttach []media.PromptBlock
	follow, err := BuildFollowUpPrompt(singleReq.Messages, false, t.TempDir(), &followAttach)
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
	prompt, err := BuildChatPromptWithAttachmentsTracked(req, "", workdir, false, nil, &refs)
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
	if _, err := BuildChatPromptWithAttachments(req, "", workdir, false, nil); err != nil {
		t.Fatal(err)
	}
	if got := media.ActiveMediaRefCount(); got != before {
		t.Fatalf("untracked build leaked refs: got %d, want %d", got, before)
	}
}

type mediaRoundTripper func(*http.Request) (*http.Response, error)

func (f mediaRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestPrintMediaPreviewAndSoftFailures(t *testing.T) {
	workdir := t.TempDir()
	local := filepath.Join(workdir, "private.png")
	if err := os.WriteFile(local, []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	beforeRefs := media.ActiveMediaRefCount()
	var fetches []string
	previous := media.RemoteFetchClientOverride
	media.RemoteFetchClientOverride = &http.Client{Transport: mediaRoundTripper(func(r *http.Request) (*http.Response, error) {
		fetches = append(fetches, r.URL.Path)
		if r.URL.Path != "/ok.png" {
			return nil, fmt.Errorf("sensitive test error")
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("\x89PNG\r\n\x1a\nimage"))}, nil
	})}
	t.Cleanup(func() { media.RemoteFetchClientOverride = previous })

	req, err := DecodeRequest([]byte(fmt.Sprintf(`{"messages":[{"role":"user","content":[
		{"type":"text","text":"keep this"},
		{"type":"image_url","url":%q}, {"type":"image_url","url":%q},
		{"type":"image_url","url":"http://example.com/plain.png"},
		{"type":"image_url","url":"https://example.com/ok.png"},
		{"type":"image_url","url":"https://example.com/bad.png?token=private"},
		{"type":"image_url","url":"data:image/png;base64,AA=="},
		{"type":"video_url","url":"https://example.com/bad.mp4?token=private"},
		{"type":"input_video"}, {"type":"input_audio"},
		{"type":"file","file_id":"f1"}, {"type":"input_file","file_id":"f2"}
	]}]}`, filepath.ToSlash(local), "file://"+filepath.ToSlash(local))))
	if err != nil {
		t.Fatal(err)
	}
	preview, err := BuildChatPromptWithAttachments(req, "", workdir, false, nil)
	if err != nil || strings.Count(preview, "[Attached image]") != 6 || len(fetches) != 0 || media.ActiveMediaRefCount() != beforeRefs {
		t.Fatalf("preview=%q fetches=%v refs=%d err=%v", preview, fetches, media.ActiveMediaRefCount(), err)
	}
	if _, err := os.Stat(filepath.Join(workdir, media.MediaDirName)); !os.IsNotExist(err) {
		t.Fatalf("preview touched media cache: %v", err)
	}
	var refs []string
	defer func() { media.ReleaseRefs(refs) }()
	prompt, err := BuildChatPromptWithAttachmentsTracked(req, "", workdir, false, nil, &refs)
	if err != nil || len(refs) != 2 || strings.Join(fetches, ",") != "/ok.png,/bad.png,/bad.mp4" {
		t.Fatalf("prompt=%q refs=%v fetches=%v err=%v", prompt, refs, fetches, err)
	}
	if !strings.Contains(prompt, "keep this") || !strings.Contains(prompt, "Staged attachments:\n") || strings.Count(prompt, "[Attachment unavailable]") != 7 || media.ActiveMediaRefCount() != beforeRefs+2 {
		t.Fatalf("unexpected print prompt or cache state: %q", prompt)
	}
	for _, ref := range refs {
		if filepath.Dir(ref) != filepath.Join(workdir, media.MediaDirName) || filepath.Ext(ref) != ".png" || !strings.Contains(prompt, fmt.Sprintf("- %q\n", ref)) {
			t.Errorf("image not listed under the private cache: %q", ref)
		}
		if _, err := os.Stat(ref); err != nil {
			t.Error(err)
		}
	}
	for _, secret := range []string{"private.png", "example.com", "sensitive test error", "token=private", "file_id"} {
		if strings.Contains(prompt, secret) {
			t.Errorf("print prompt leaked %q", secret)
		}
	}
}

func TestPrintMediaHistoryAndNativeToolContinuation(t *testing.T) {
	workdir := t.TempDir()
	previous := media.RemoteFetchClientOverride
	media.RemoteFetchClientOverride = &http.Client{Transport: mediaRoundTripper(func(r *http.Request) (*http.Response, error) {
		t.Errorf("unexpected fetch: %s", r.URL)
		return nil, fmt.Errorf("unexpected fetch")
	})}
	t.Cleanup(func() { media.RemoteFetchClientOverride = previous })
	req, err := DecodeRequest([]byte(`{"messages":[
		{"role":"user","content":[
			{"type":"input_audio","input_audio":{"data":"AA==","format":"pcm16"}},
			{"type":"file","file":{"file_url":"https://example.com/old.pdf"}},
			{"type":"input_video","url":"https://example.com/old.mp4"},
			{"type":"image_url","url":"https://example.com/old.png"},
			{"type":"image_url","url":"data:image/png;base64,AA=="}]},
		{"role":" Assistant ","tool_calls":[ ],"content":"noted"},
		{"role":"user","content":[{"type":"input_video","input_video":{"data":"AA=="}}]},
		{"role":"assistant","tool_calls":[{"id":"call1","type":"function","function":{"name":"look","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"call1","content":"tool result"}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	var refs []string
	defer func() { media.ReleaseRefs(refs) }()
	prompt, err := BuildChatPromptWithAttachmentsTracked(req, "", workdir, false, nil, &refs)
	if err != nil || len(refs) != 2 {
		t.Fatalf("refs=%v prompt=%q err=%v", refs, prompt, err)
	}
	for _, want := range []string{"[Earlier image not reloaded]", "[Earlier audio attachment not reloaded]", "[Earlier video attachment not reloaded]", "[Earlier file attachment not reloaded]", "[Attached image:", "[Attached video]\n@", "tool result"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt missing %q: %s", want, prompt)
		}
	}
	var resumedRefs []string
	defer func() { media.ReleaseRefs(resumedRefs) }()
	resumed, err := BuildChatPromptWithAttachmentsTracked(req, "native-id", workdir, false, nil, &resumedRefs)
	if err != nil || len(resumedRefs) != 0 || resumed != "--- message 1 role=tool tool_call_id=call1 ---\ntool result\n" {
		t.Fatalf("resumed=%q refs=%v err=%v", resumed, resumedRefs, err)
	}
}
