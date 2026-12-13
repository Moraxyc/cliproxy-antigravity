package openai

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/media"
)

func testChatPrompt(t *testing.T, payload []byte, nativeID, workdir string) (string, error) {
	t.Helper()
	req, err := DecodeRequest(payload)
	if err != nil {
		return "", err
	}
	return BuildChatPromptWithAttachments(req, nativeID, workdir, false, nil)
}

func TestBuildPromptPreservesConversationRoles(t *testing.T) {
	payload := []byte(`{
      "model":"agy/default",
      "messages":[
        {"role":"system","content":"Be concise."},
        {"role":"user","content":"Hello"},
        {"role":"assistant","content":"Hi"},
        {"role":"user","content":[{"type":"text","text":"Explain Go."}]}
      ]
    }`)
	prompt, err := testChatPrompt(t, payload, "", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"role=system", "Be concise.", "role=user", "Explain Go."} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("prompt missing %q:\n%s", want, prompt)
		}
	}
}

func TestBuildPromptResumedConversation(t *testing.T) {
	payload := []byte(`{
      "model":"agy/default",
      "conversation_id":"conv-abc",
      "messages":[
        {"role":"user","content":"First turn"},
        {"role":"assistant","content":"First answer"},
        {"role":"user","content":"Second turn"}
      ]
    }`)
	prompt, err := testChatPrompt(t, payload, "conv-abc", "")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(prompt, "First turn") {
		t.Fatalf("resumed prompt should not duplicate prior user message:\n%s", prompt)
	}
	if strings.Contains(prompt, "First answer") {
		t.Fatalf("resumed prompt should not duplicate prior assistant message:\n%s", prompt)
	}
	if !strings.Contains(prompt, "Second turn") {
		t.Fatalf("resumed prompt missing latest user turn:\n%s", prompt)
	}
}

func TestBuildPromptStagesBase64Image(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "cliproxy-img-test-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tmpDir)

	fakePNG := "ZmFrZS1wbmctY29udGVudC1kYXRh"
	payload := []byte(`{
      "model":"agy/default",
      "messages":[
        {
          "role":"user",
          "content":[
            {"type":"text","text":"Look at this image"},
            {"type":"image_url","image_url":{"url":"data:image/png;base64,` + fakePNG + `"}}
          ]
        }
      ]
    }`)

	req, err := DecodeRequest(payload)
	if err != nil {
		t.Fatal(err)
	}
	var refs []string
	defer func() { media.ReleaseRefs(refs) }()
	prompt, err := BuildChatPromptWithAttachmentsTracked(req, "", tmpDir, false, nil, &refs)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prompt, "[Attached image:") || !strings.Contains(prompt, ".png") {
		t.Fatalf("expected staged image tag in prompt, got:\n%s", prompt)
	}
}

func TestBuildPromptInjectsClientToolsInstruction(t *testing.T) {
	payload := []byte(`{
      "model":"agy/default",
      "messages":[{"role":"user","content":"What is the weather?"}],
      "tools":[
        {
          "type":"function",
          "function":{"name":"get_weather","description":"Get current weather"}
        }
      ]
    }`)

	prompt, err := testChatPrompt(t, payload, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prompt, "[SYSTEM INSTRUCTION: CLIENT-SIDE TOOL CALLING]") {
		t.Fatalf("expected tool calling instructions in prompt:\n%s", prompt)
	}
	if !strings.Contains(prompt, "get_weather") {
		t.Fatalf("expected tool schema in prompt:\n%s", prompt)
	}
}

func TestBuildPromptPutsToolInstructionBeforeMessages(t *testing.T) {
	payload := []byte(`{
      "model":"agy/default",
      "messages":[{"role":"user","content":"Hello"}],
      "tools":[{"type":"function","function":{"name":"bash","description":"Run commands"}}]
    }`)

	prompt, err := testChatPrompt(t, payload, "", "")
	if err != nil {
		t.Fatal(err)
	}
	toolIdx := strings.Index(prompt, "[SYSTEM INSTRUCTION: CLIENT-SIDE TOOL CALLING]")
	msgIdx := strings.Index(prompt, "--- message 1")
	if toolIdx < 0 || msgIdx < 0 {
		t.Fatalf("prompt is missing the tool instruction or the first message:\n%s", prompt[:200])
	}
	if toolIdx > msgIdx {
		t.Fatalf("tool instruction must precede the conversation so tail truncation cannot drop it")
	}
}

func TestToolInstructionPinsExactNames(t *testing.T) {
	payload := []byte(`{"model":"agy/default","messages":[{"role":"user","content":"hi"}],
      "tools":[{"type":"function","function":{"name":"subagent","description":"delegate"}},
               {"type":"function","function":{"name":"bash","description":"run"}}]}`)
	prompt, err := testChatPrompt(t, payload, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prompt, "never a paraphrase") || !strings.Contains(prompt, "subagent, bash") {
		t.Fatalf("tool instruction does not pin exact names:\n%s", prompt[:400])
	}
}

func useTempStagingDir(t *testing.T) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "cliproxy-prompts")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	previous := SetStagingDirOverride(dir)
	t.Cleanup(func() { SetStagingDirOverride(previous) })
}

func TestBuildChatPromptCompactsToolsAndToolCalls(t *testing.T) {
	payload := []byte(`{
		"model": "agy/default",
		"messages": [
			{"role": "system", "content": "sys"},
			{"role": "user", "content": "hi"},
			{"role": "assistant", "content": null, "tool_calls": [
				{
					"id": "call_1",
					"type": "function",
					"function": {
						"name": "bash",
						"arguments": "{\"cmd\":\"ls\",\"note\":\"\\r\\nline\\r\\n\"}"
					}
				}
			]}
		],
		"tools": [
			{
				"type": "function",
				"function": {
					"name": "bash",
					"description": "run command",
					"parameters": {
						"type": "object",
						"properties": {
							"cmd": {"type": "string"},
							"note": {"type": "string"}
						}
					}
				}
			}
		]
	}`)
	req, err := DecodeRequest(payload)
	if err != nil {
		t.Fatal(err)
	}
	prompt, err := BuildChatPromptWithAttachments(req, "", "", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(prompt, "\n\t") || strings.Contains(prompt, "\n\t\t") {
		t.Fatalf("expected tools/tool_calls JSON to be compacted, got:\n%s", prompt)
	}
	wantReplay := "<invoke name=\"bash\" id=\"call_1\">\n<parameter name=\"cmd\">ls</parameter>\n<parameter name=\"note\">\n\r\nline\r\n\n</parameter>\n</invoke>"
	if !strings.Contains(prompt, `"name":"bash"`) || !strings.Contains(prompt, wantReplay) {
		t.Fatalf("expected compacted tool schema and replayed tool call in prompt:\n%s", prompt)
	}
	_, splitUser, err := BuildChatPromptSplit(req, "", nil)
	if err != nil || !strings.Contains(splitUser, wantReplay) {
		t.Fatalf("expected split user prompt to replay tool call:\n%s (err=%v)", splitUser, err)
	}
}

func TestFileHandoffPromptOmitsToolFenceWhenNoTools(t *testing.T) {
	withoutTools := FileHandoffPromptWithSearch("/tmp/cliproxy-prompts/turn-1/prompt.txt", "hi\n", false, false)
	if strings.Contains(withoutTools, "function_calls") {
		t.Fatalf("did not expect function_calls instructions when hasTools=false: %s", withoutTools)
	}
	withTools := FileHandoffPromptWithSearch("/tmp/cliproxy-prompts/turn-1/prompt.txt", "hi\n", true, false)
	if !strings.Contains(withTools, "<function_calls>") {
		t.Fatalf("expected <function_calls> instructions when hasTools=true: %s", withTools)
	}
}

func TestStagedPromptKeepsContractAndReadPolicy(t *testing.T) {
	payload := []byte(`{"model":"agy/default","messages":[{"role":"user","content":"hi"}],
      "tools":[{"type":"function","function":{"name":"bash","description":"run"}}]}`)
	req, err := DecodeRequest(payload)
	if err != nil {
		t.Fatal(err)
	}
	staged, err := BuildChatPromptWithAttachments(req, "", "", true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(staged, BridgeReadPolicyStagedWithTools) {
		t.Fatal("staged prompt does not use the tool-aware staged read policy")
	}
	if strings.Contains(staged, BridgeReadPolicy) || strings.Contains(staged, BridgeReadPolicyWithTools) || strings.Contains(staged, BridgeReadPolicyStaged) {
		t.Fatal("staged prompt still carries an inline or tool-unaware read policy")
	}
	toolIdx := strings.Index(staged, "[SYSTEM INSTRUCTION: CLIENT-SIDE TOOL CALLING]")
	msgIdx := strings.Index(staged, "--- message 1")
	if toolIdx < 0 || msgIdx < 0 || toolIdx > msgIdx {
		t.Fatalf("tool contract must lead the staged file (%d vs %d)", toolIdx, msgIdx)
	}
	handoff := FileHandoffPromptWithSearch(filepath.Join(PromptStagingDir(), "prompt_x.txt"), "hi\n", true, false)
	if !strings.Contains(handoff, "Do not read any other file") {
		t.Fatal("handoff does not forbid reading other files")
	}
}

func TestReadPolicyScopesByToolsAndMode(t *testing.T) {
	noToolsReq, err := DecodeRequest([]byte(`{"model":"agy/default","messages":[{"role":"system","content":"sys"},{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	withToolsReq, err := DecodeRequest([]byte(`{"model":"agy/default","messages":[{"role":"system","content":"sys"},{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"codemode","description":"Run JS"}}]}`))
	if err != nil {
		t.Fatal(err)
	}

	inlineNoTools, err := BuildChatPromptWithAttachments(noToolsReq, "", "", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(inlineNoTools, BridgeReadPolicy) || strings.Contains(inlineNoTools, BridgeReadPolicyWithTools) {
		t.Fatalf("inline no-tools prompt used wrong read policy:\n%s", inlineNoTools)
	}

	inlineWithTools, err := BuildChatPromptWithAttachments(withToolsReq, "", "", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(inlineWithTools, BridgeReadPolicyWithTools) || strings.Contains(inlineWithTools, BridgeReadPolicy) {
		t.Fatalf("inline with-tools prompt used wrong read policy:\n%s", inlineWithTools)
	}

	swappedNoTools := ApplyStagedReadPolicy(inlineNoTools, false)
	if !strings.Contains(swappedNoTools, BridgeReadPolicyStaged) || strings.Contains(swappedNoTools, BridgeReadPolicy) {
		t.Fatalf("ApplyStagedReadPolicy(false) failed:\n%s", swappedNoTools)
	}
	swappedWithTools := ApplyStagedReadPolicy(inlineWithTools, true)
	if !strings.Contains(swappedWithTools, BridgeReadPolicyStagedWithTools) || strings.Contains(swappedWithTools, BridgeReadPolicyWithTools) {
		t.Fatalf("ApplyStagedReadPolicy(true) failed:\n%s", swappedWithTools)
	}

	splitNoTools, _, err := BuildChatPromptSplit(noToolsReq, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(splitNoTools, BridgeReadPolicyHybrid) || strings.Contains(splitNoTools, BridgeReadPolicyHybridWithTools) {
		t.Fatalf("split no-tools prompt used wrong read policy:\n%s", splitNoTools)
	}

	splitWithTools, _, err := BuildChatPromptSplit(withToolsReq, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(splitWithTools, BridgeReadPolicyHybridWithTools) || strings.Contains(splitWithTools, BridgeReadPolicyHybrid) {
		t.Fatalf("split with-tools prompt used wrong read policy:\n%s", splitWithTools)
	}

	for _, fn := range []func(string, string, bool, bool, ...string) string{FileHandoffPromptWithSearch, FileHandoffPromptSystemSplitWithSearch} {
		noToolsHandoff := fn("/tmp/turn-1/prompt.txt", strings.Repeat("a", 100), false, false)
		if !strings.Contains(noToolsHandoff, HandoffHostBoundary(false)) {
			t.Fatalf("no-tools handoff missing strict boundary:\n%s", noToolsHandoff)
		}
		withToolsHandoff := fn("/tmp/turn-1/prompt.txt", strings.Repeat("a", 100), true, false)
		if !strings.Contains(withToolsHandoff, HandoffHostBoundary(true)) || strings.Contains(withToolsHandoff, HandoffHostBoundary(false)) {
			t.Fatalf("with-tools handoff has conflicting boundary:\n%s", withToolsHandoff)
		}
	}
}

func TestEnsurePrivateStagingDirRejectsLoosePermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows reports 0777 for every writable directory")
	}
	base := t.TempDir()
	dir := filepath.Join(base, "cliproxy-prompts")
	if err := os.MkdirAll(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	previous := SetStagingDirOverride(dir)
	t.Cleanup(func() { SetStagingDirOverride(previous) })

	if _, err := EnsurePrivateStagingDir(); err == nil {
		t.Fatal("expected a 0777 staging directory to be rejected")
	}
	if _, err := WritePromptFile("payload"); err == nil {
		t.Fatal("expected staging into a world-writable directory to fail")
	}
}

func TestWritePromptFileIsolatesEachTurn(t *testing.T) {
	useTempStagingDir(t)
	first, err := WritePromptFile("same payload")
	if err != nil {
		t.Fatal(err)
	}
	second, err := WritePromptFile("same payload")
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(first) == filepath.Dir(second) {
		t.Fatalf("two turns share a staging directory: %s", filepath.Dir(first))
	}
	if !strings.HasPrefix(filepath.Base(filepath.Dir(first)), "turn-") {
		t.Fatalf("staging directory is not per-turn: %s", filepath.Dir(first))
	}
	RemoveStagedPrompt(first)
	RemoveStagedPrompt(second)
	if entries, _ := os.ReadDir(PromptStagingDir()); len(entries) != 0 {
		t.Fatalf("staging root not empty: %v", entries)
	}
}

func TestSanitizeStagedPromptAndWritePromptFile(t *testing.T) {
	clean := "line1\tcol2\r\n中文🚀"
	if got := SanitizeStagedPrompt(clean); got != clean {
		t.Fatalf("clean text changed: got %q, want %q", got, clean)
	}

	dirty := "rodata:\x00\x01\x1b[31mred\x7f" + string([]byte{0xff, 0xfe}) + "\nend"
	got := SanitizeStagedPrompt(dirty)
	want := "rodata:\\x00\\x01\\x1b[31mred\\x7f\ufffd\ufffd\nend"
	if got != want {
		t.Fatalf("SanitizeStagedPrompt = %q, want %q", got, want)
	}
	if !utf8.ValidString(got) {
		t.Fatalf("sanitized prompt is not valid UTF-8: %q", got)
	}
	if SanitizeStagedPrompt(got) != got {
		t.Fatalf("SanitizeStagedPrompt is not idempotent")
	}

	useTempStagingDir(t)
	path, err := WritePromptFile(dirty)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	RemoveStagedPrompt(path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.IndexByte(raw, 0) >= 0 || !utf8.Valid(raw) {
		t.Fatalf("staged prompt file contains NUL or invalid UTF-8: %q", raw)
	}
	if string(raw) != want {
		t.Fatalf("staged file content = %q, want %q", string(raw), want)
	}
}

// The sweep removes abandoned directories but never one a running turn still reads.
func TestWritePromptFileSweepSkipsActiveTurns(t *testing.T) {
	useTempStagingDir(t)
	active, err := WritePromptFile("long turn")
	if err != nil {
		t.Fatal(err)
	}
	abandoned := filepath.Join(PromptStagingDir(), "turn-abandoned")
	if err := os.Mkdir(abandoned, 0o700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Hour)
	for _, dir := range []string{filepath.Dir(active), abandoned} {
		if err := os.Chtimes(dir, old, old); err != nil {
			t.Fatal(err)
		}
	}

	next, err := WritePromptFile("another request")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(active); err != nil {
		t.Fatalf("sweep removed the staged prompt of a running turn: %v", err)
	}
	if _, err := os.Stat(abandoned); !os.IsNotExist(err) {
		t.Fatalf("abandoned staging directory was not swept: %v", err)
	}

	RemoveStagedPrompt(active)
	RemoveStagedPrompt(next)
	if entries, _ := os.ReadDir(PromptStagingDir()); len(entries) != 0 {
		t.Fatalf("staging root not empty: %v", entries)
	}
}

func TestRemoveStagedPromptCleansActiveDirAfterOverrideChange(t *testing.T) {
	useTempStagingDir(t)
	origRoot := PromptStagingDir()

	path, err := WritePromptFile("payload")
	if err != nil {
		t.Fatal(err)
	}

	otherRoot := filepath.Join(t.TempDir(), "other-prompts")
	prev := SetStagingDirOverride(otherRoot)
	t.Cleanup(func() { SetStagingDirOverride(prev) })

	RemoveStagedPrompt(path)
	if entries, err := os.ReadDir(origRoot); err != nil || len(entries) != 0 {
		t.Fatalf("original staging root not empty after override change: entries=%v err=%v", entries, err)
	}
}

// The handoff lists read_file ranges that cover every line once, each within agy's per-call limits.
func TestFollowUpPromptReplaysPriorToolCallsAndSynthesizesIDs(t *testing.T) {
	msgs := []Message{
		{Role: "user", Content: json.RawMessage(`"look"`)},
		{Role: "assistant", Content: json.RawMessage(`""`), ToolCalls: json.RawMessage(`[{"type":"function","function":{"name":"read","arguments":"{}"}}]`)},
		{Role: "tool", Content: json.RawMessage(`"file body"`)},
		{Role: "user", Content: json.RawMessage(`"and now?"`)},
	}
	out, err := BuildFollowUpPrompt(msgs, true, t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, `<invoke name="read" id="call_1">`) {
		t.Fatalf("follow-up must replay prior tool calls with a synthesized id: %q", out)
	}
	if !strings.Contains(out, "tool_call_id=call_1") {
		t.Fatalf("id-less tool result must carry the synthesized id: %q", out)
	}
}

func TestStagedReadChunksCoverFileWithinReadLimits(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 3000; i++ {
		fmt.Fprintf(&b, "line %d %s\n", i, strings.Repeat("x", i%300))
	}
	long := strings.Repeat("y", 100000)
	text := b.String() + long + "\n" + "tail\n"
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")

	next, longParts := 1, 0
	for _, c := range stagedReadChunks(text) {
		if c.start == 3001 {
			if c.end != 3001 || c.offset != longParts*agyReadMaxBytes {
				t.Fatalf("unexpected split chunk %+v", c)
			}
			longParts++
			if c.offset+agyReadMaxBytes >= len("3001: ")+len(long)+1 {
				next = c.start + 1
			}
			continue
		}
		if c.start != next || c.end < c.start || c.end-c.start+1 > agyReadMaxLines {
			t.Fatalf("chunk %+v does not continue at line %d within %d lines", c, next, agyReadMaxLines)
		}
		size := 0
		for n := c.start; n <= c.end; n++ {
			size += len(fmt.Sprint(n)) + 2 + len(lines[n-1]) + 1
		}
		if size > agyReadMaxBytes {
			t.Fatalf("chunk %+v renders %d bytes, over %d", c, size, agyReadMaxBytes)
		}
		next = c.end + 1
	}
	if next != len(lines)+1 || longParts != 3 {
		t.Fatalf("chunks end at line %d of %d with %d long-line parts", next-1, len(lines), longParts)
	}
	handoff := FileHandoffPromptWithSearch("/tmp/p.txt", text, true, false)
	if !strings.Contains(handoff, "StartLine=3001 EndLine=3001 ByteOffset=92160") || !strings.Contains(handoff, "in parallel") {
		t.Fatalf("handoff misses the explicit read plan:\n%s", handoff)
	}
	splitHandoff := FileHandoffPromptSystemSplitWithSearch("/tmp/p.txt", text, true, false, "/tmp/media.pdf")
	if !strings.Contains(splitHandoff, "StartLine=3001 EndLine=3001 ByteOffset=92160") || !strings.Contains(splitHandoff, "Allowed attachment paths (and no others):\n- \"/tmp/media.pdf\"") {
		t.Fatalf("split media handoff misses explicit read plan or media allowance:\n%s", splitHandoff)
	}
	huge := strings.Repeat("\n", (maxReadPlanCalls+1)*agyReadMaxLines)
	if handoff := FileHandoffPromptWithSearch("/tmp/p.txt", huge, true, false); strings.Contains(handoff, "StartLine=") || !strings.Contains(handoff, "keep reading") || len(handoff) > 4096 {
		t.Fatalf("oversized read plan was not replaced by the short instruction (%d bytes)", len(handoff))
	}
}
