package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
