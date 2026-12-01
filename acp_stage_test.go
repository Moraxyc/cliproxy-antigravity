package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func acpTestTurn(t *testing.T, authMeta map[string]any, messages string) string {
	t.Helper()
	resp, err := executeNonStream(rpcExecutorRequest{
		Model:        "agy/gemini-4-hydrogen",
		AuthMetadata: authMeta,
		Payload:      []byte(`{"model":"agy/gemini-4-hydrogen","messages":` + messages + `}`),
	})
	if err != nil {
		t.Fatalf("turn failed: %v", err)
	}
	var body map[string]any
	if err := json.Unmarshal(resp.Payload, &body); err != nil {
		t.Fatal(err)
	}
	return body["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["content"].(string)
}

func lastPromptLine(t *testing.T, promptLog string) string {
	t.Helper()
	raw, err := os.ReadFile(promptLog)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	return lines[len(lines)-1]
}

func TestWriteACPStagedPromptPerAccount(t *testing.T) {
	cfg := pluginConfig{Workdir: t.TempDir(), AccountHome: "/run/agy/alice"}
	path, err := writeACPStagedPrompt(cfg, "hello")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(cfg.Workdir, acpStageDirName, "alice"); filepath.Dir(filepath.Dir(path)) != want {
		t.Fatalf("staged at %s, want under %s", path, want)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o640 {
		t.Fatalf("staged file mode = %v, err %v", info, err)
	}
	if got, _ := os.ReadFile(path); string(got) != "hello" {
		t.Fatalf("staged content = %q", got)
	}
	removeACPStagedPrompt(cfg, path)
	if _, err := os.Stat(filepath.Dir(path)); !os.IsNotExist(err) {
		t.Fatalf("turn directory not removed: %v", err)
	}
}

func TestACPOversizedPromptsAreStaged(t *testing.T) {
	useTempModelCache(t)
	cfg, _, _, promptLog := setupFakeACP(t)
	cfg.MaxPromptBytes = 4000
	setConfig(cfg)
	acctHome := t.TempDir()
	signInAccount(t, acctHome, "stage@example.com")
	authMeta := map[string]any{"type": providerID, "home": acctHome}
	blob := strings.Repeat("y", 6000)

	reply := acpTestTurn(t, authMeta, `[{"role":"user","content":"`+blob+`"}]`)
	first := lastPromptLine(t, promptLog)
	stageRoot := filepath.Join(cfg.Workdir, acpStageDirName, filepath.Base(acctHome))
	if !strings.Contains(first, "READ THIS FIRST") || !strings.Contains(first, stageRoot) || strings.Contains(first, blob) {
		t.Fatalf("full replay was not staged: %.300s", first)
	}

	acpTestTurn(t, authMeta, `[{"role":"user","content":"`+blob+`"},{"role":"assistant","content":"`+reply+`"},{"role":"user","content":"`+blob+`!"}]`)
	follow := lastPromptLine(t, promptLog)
	if !strings.Contains(follow, "For this turn only") || strings.Contains(follow, blob) {
		t.Fatalf("follow-up was not staged: %.300s", follow)
	}
	if entries, _ := os.ReadDir(stageRoot); len(entries) != 0 {
		t.Fatalf("staged turn directories left behind: %v", entries)
	}
}

func TestACPResumesSavedSessionAfterRestart(t *testing.T) {
	useTempModelCache(t)
	_, pidLog, _, promptLog := setupFakeACP(t)
	acctHome := t.TempDir()
	signInAccount(t, acctHome, "resume@example.com")
	authMeta := map[string]any{"type": providerID, "home": acctHome}

	reply := acpTestTurn(t, authMeta, `[{"role":"user","content":"hello"}]`)
	// A restarted plugin loses its live sessions and reloads the index from disk.
	closeAllACP()
	dropAllConvs()
	acpSessionIndex.Lock()
	acpSessionIndex.loaded = false
	acpSessionIndex.Unlock()

	acpTestTurn(t, authMeta, `[{"role":"user","content":"hello"},{"role":"assistant","content":"`+reply+`"},{"role":"user","content":"follow up"}]`)
	resumed, _ := os.ReadFile(pidLog + ".resume")
	wantSession := strings.TrimSuffix(strings.TrimPrefix(reply, "acp ok ("), ")")
	if strings.TrimSpace(string(resumed)) != wantSession {
		t.Fatalf("resumed %q, want %q", resumed, wantSession)
	}
	if last := lastPromptLine(t, promptLog); !strings.Contains(last, `"text":"follow up"`) || strings.Contains(last, "hello") {
		t.Fatalf("resumed turn replayed history: %s", last)
	}
}

func TestACPFailedResumeReplaysInFull(t *testing.T) {
	useTempModelCache(t)
	_, pidLog, _, promptLog := setupFakeACP(t)
	acctHome := t.TempDir()
	signInAccount(t, acctHome, "replay@example.com")
	authMeta := map[string]any{"type": providerID, "home": acctHome}

	reply := acpTestTurn(t, authMeta, `[{"role":"user","content":"hello"}]`)
	closeAllACP()
	dropAllConvs()
	acpSessionIndex.Lock()
	for k := range acpSessionIndex.m {
		acpSessionIndex.m[k] = savedACPSession{SessionID: "sess-missing", Saved: acpSessionIndex.m[k].Saved}
	}
	acpSessionIndex.Unlock()

	acpTestTurn(t, authMeta, `[{"role":"user","content":"hello"},{"role":"assistant","content":"`+reply+`"},{"role":"user","content":"follow up"}]`)
	if resumed, _ := os.ReadFile(pidLog + ".resume"); strings.TrimSpace(string(resumed)) != "sess-missing" {
		t.Fatalf("saved session was not tried: %q", resumed)
	}
	if last := lastPromptLine(t, promptLog); !strings.Contains(last, reply) || !strings.Contains(last, "follow up") {
		t.Fatalf("failed resume did not replay the transcript: %s", last)
	}
}

func TestACPSessionIndexPersistsAndIsTakenOnce(t *testing.T) {
	dir := t.TempDir()
	resetACPSessionIndexForTest(dir)
	t.Cleanup(func() { resetACPSessionIndexForTest("") })
	saveACPSession("k", "sess-9")
	resetACPSessionIndexForTest(dir)
	if got := takeSavedACPSession("k"); got != "sess-9" {
		t.Fatalf("after reload got %q", got)
	}
	resetACPSessionIndexForTest(dir)
	if got := takeSavedACPSession("k"); got != "" {
		t.Fatalf("taken session still saved: %q", got)
	}
}

func TestACPStagedPromptSanitizesControlBytesAndMatchesSize(t *testing.T) {
	cfg := pluginConfig{Workdir: t.TempDir(), AccountHome: "/run/agy/alice", MaxPromptBytes: 512, MaxPromptAction: promptActionStage}
	dirty := "prefix\x00\x02\x1b[31m" + string([]byte{0xff}) + "\n"
	path, err := writeACPStagedPrompt(cfg, dirty)
	if err != nil {
		t.Fatal(err)
	}
	defer removeACPStagedPrompt(cfg, path)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.IndexByte(raw, 0) >= 0 || !utf8.Valid(raw) {
		t.Fatalf("ACP staged file contains NUL or invalid UTF-8: %q", raw)
	}
	want := "prefix\\x00\\x02\\x1b[31m\ufffd\n"
	if string(raw) != want {
		t.Fatalf("ACP staged content = %q, want %q", string(raw), want)
	}

	// Verify both buildACPBlocks (full replay) and planACP (follow-up) report the sanitized byte size.
	msgPayload, err := json.Marshal([]map[string]any{
		{"role": "user", "content": strings.Repeat("a\x00", 350)},
	})
	if err != nil {
		t.Fatal(err)
	}
	chatReq, err := decodeChatRequest([]byte(`{"model":"agy/gemini-4-hydrogen","messages":` + string(msgPayload) + `}`))
	if err != nil {
		t.Fatal(err)
	}
	blocks, mediaPaths, stagedPath, err := buildACPBlocks(chatReq, agyOptions{NativeModel: "gemini-4-hydrogen"}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	releaseMediaRefs(mediaPaths)
	defer removeACPStagedPrompt(cfg, stagedPath)
	stagedRaw, err := os.ReadFile(stagedPath)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.IndexByte(stagedRaw, 0) >= 0 {
		t.Fatalf("buildACPBlocks staged file still contains NUL bytes")
	}
	handoffText := blocks[0]["text"].(string)
	wantSizeTag := fmt.Sprintf("(%d bytes)", len(stagedRaw))
	if !strings.Contains(handoffText, wantSizeTag) {
		t.Fatalf("handoff prompt %q missing exact byte size %s", handoffText, wantSizeTag)
	}

	// Follow-up staging via planACP using a saved session.
	resetACPSessionIndexForTest(t.TempDir())
	t.Cleanup(func() { resetACPSessionIndexForTest("") })
	followCfg := pluginConfig{BinaryPath: "agy", Mode: modeACP, Workdir: t.TempDir(), AccountHome: "/run/agy/alice", MaxPromptBytes: 512, MaxPromptAction: promptActionStage}
	opts := agyOptions{NativeModel: "gemini-4-hydrogen"}
	prior := []chatMessage{
		{Role: "user", Content: json.RawMessage(`"hi"`)},
		{Role: "assistant", Content: json.RawMessage(`"ok"`)},
	}
	saveACPSession(convKey(convScope(followCfg, opts), nil, prior), "sess-follow")

	followBlob := strings.Repeat("b\x00", 350)
	followMsgs, err := json.Marshal([]map[string]any{
		{"role": "user", "content": "hi"},
		{"role": "assistant", "content": "ok"},
		{"role": "user", "content": followBlob},
	})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := planACP(rpcExecutorRequest{Model: "agy/gemini-4-hydrogen", Payload: []byte(`{"model":"agy/gemini-4-hydrogen","messages":` + string(followMsgs) + `}`)}, opts, followCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer plan.release()
	if len(plan.stagedPaths) != 1 {
		t.Fatalf("expected 1 staged follow-up path, got %v", plan.stagedPaths)
	}
	followRaw, err := os.ReadFile(plan.stagedPaths[0])
	if err != nil {
		t.Fatal(err)
	}
	if bytes.IndexByte(followRaw, 0) >= 0 {
		t.Fatalf("follow-up staged file still contains NUL bytes")
	}
	followText := plan.follow[0]["text"].(string)
	wantFollowTag := fmt.Sprintf("(%d bytes)", len(followRaw))
	if !strings.Contains(followText, wantFollowTag) {
		t.Fatalf("follow-up handoff %q missing exact byte size %s", followText, wantFollowTag)
	}
}
