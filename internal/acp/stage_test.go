package acp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/media"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/openai"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

func TestWriteACPStagedPromptPerAccount(t *testing.T) {
	cfg := config.Config{Workdir: t.TempDir(), AccountHome: "/run/agy/alice"}
	path, err := WriteStagedPrompt(cfg, "hello")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(cfg.Workdir, StageDirName, "alice"); filepath.Dir(filepath.Dir(path)) != want {
		t.Fatalf("staged at %s, want under %s", path, want)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o640 {
		t.Fatalf("staged file mode = %v, err %v", info, err)
	}
	if got, _ := os.ReadFile(path); string(got) != "hello" {
		t.Fatalf("staged content = %q", got)
	}
	RemoveStagedPrompt(cfg, path)
	if _, err := os.Stat(filepath.Dir(path)); !os.IsNotExist(err) {
		t.Fatalf("turn directory not removed: %v", err)
	}
}

func TestACPSessionIndexPersistsAndIsTakenOnce(t *testing.T) {
	dir := t.TempDir()
	ResetSessionIndexForTest(dir)
	t.Cleanup(func() { ResetSessionIndexForTest("") })
	SaveSession("k", "sess-9")
	ResetSessionIndexForTest(dir)
	if got := TakeSavedSession("k"); got != "sess-9" {
		t.Fatalf("after reload got %q", got)
	}
	ResetSessionIndexForTest(dir)
	if got := TakeSavedSession("k"); got != "" {
		t.Fatalf("taken session still saved: %q", got)
	}
}

func TestACPStagedPromptSanitizesControlBytesAndMatchesSize(t *testing.T) {
	cfg := config.Config{Workdir: t.TempDir(), AccountHome: "/run/agy/alice", MaxPromptBytes: 512, MaxPromptAction: config.PromptActionStage}
	dirty := "prefix\x00\x02\x1b[31m" + string([]byte{0xff}) + "\n"
	path, err := WriteStagedPrompt(cfg, dirty)
	if err != nil {
		t.Fatal(err)
	}
	defer RemoveStagedPrompt(cfg, path)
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

	msgPayload, err := json.Marshal([]map[string]any{
		{"role": "user", "content": strings.Repeat("a\x00", 350)},
	})
	if err != nil {
		t.Fatal(err)
	}
	chatReq, err := openai.DecodeRequest([]byte(`{"model":"agy/gemini-4-hydrogen","messages":` + string(msgPayload) + `}`))
	if err != nil {
		t.Fatal(err)
	}
	blocks, mediaPaths, stagedPath, err := BuildBlocks(chatReq, agytypes.Options{NativeModel: "gemini-4-hydrogen"}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	media.ReleaseRefs(mediaPaths)
	defer RemoveStagedPrompt(cfg, stagedPath)
	stagedRaw, err := os.ReadFile(stagedPath)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.IndexByte(stagedRaw, 0) >= 0 {
		t.Fatalf("BuildBlocks staged file still contains NUL bytes")
	}
	handoffText := blocks[0]["text"].(string)
	wantSizeTag := fmt.Sprintf("(%d bytes)", len(stagedRaw))
	if !strings.Contains(handoffText, wantSizeTag) {
		t.Fatalf("handoff prompt %q missing exact byte size %s", handoffText, wantSizeTag)
	}

	ResetSessionIndexForTest(t.TempDir())
	t.Cleanup(func() { ResetSessionIndexForTest("") })
	followCfg := config.Config{BinaryPath: "agy", Mode: config.ModeACPFat, Workdir: t.TempDir(), AccountHome: "/run/agy/alice", MaxPromptBytes: 512, MaxPromptAction: config.PromptActionStage}
	opts := agytypes.Options{NativeModel: "gemini-4-hydrogen"}
	prior := []openai.Message{
		{Role: "user", Content: json.RawMessage(`"hi"`)},
		{Role: "assistant", Content: json.RawMessage(`"ok"`)},
	}
	SaveSession(ConvKey(ConvScope(followCfg, opts), nil, prior), "sess-follow")

	followBlob := strings.Repeat("b\x00", 350)
	followMsgs, err := json.Marshal([]map[string]any{
		{"role": "user", "content": "hi"},
		{"role": "assistant", "content": "ok"},
		{"role": "user", "content": followBlob},
	})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := PlanRequest(pluginabi.ExecutorRequest{Model: "agy/gemini-4-hydrogen", Payload: []byte(`{"model":"agy/gemini-4-hydrogen","messages":` + string(followMsgs) + `}`)}, opts, followCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer plan.Release()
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

func TestACPStagedAndFollowUpHandoffScopeToolsBoundary(t *testing.T) {
	cfg := config.Config{
		Workdir:         t.TempDir(),
		AccountHome:     "/run/agy/alice",
		MaxPromptBytes:  256,
		MaxPromptAction: config.PromptActionStage,
	}
	req, err := openai.DecodeRequest([]byte(`{
		"model": "agy/gemini-4-hydrogen",
		"tools": [{"type":"function","function":{"name":"codemode","description":"Run JS"}}],
		"messages": [{"role":"user","content":"` + strings.Repeat("x", 400) + `"}]
	}`))
	if err != nil {
		t.Fatal(err)
	}
	blocks, _, mediaPaths, stagedPath, err := BuildBlocksFor(req, agytypes.Options{NativeModel: "gemini-4-hydrogen"}, cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	media.ReleaseRefs(mediaPaths)
	defer RemoveStagedPrompt(cfg, stagedPath)

	stagedRaw, err := os.ReadFile(stagedPath)
	if err != nil {
		t.Fatal(err)
	}
	staged := string(stagedRaw)
	if !strings.Contains(staged, openai.BridgeReadPolicyStagedWithTools) || strings.Contains(staged, openai.BridgeReadPolicyWithTools) {
		t.Fatalf("non-split staged file did not swap to tool-aware staged policy:\n%s", staged)
	}
	handoff := blocks[0]["text"].(string)
	if !strings.Contains(handoff, openai.HandoffHostBoundary(true)) {
		t.Fatalf("non-split handoff missing tool-aware boundary:\n%s", handoff)
	}

	followNoTools := FollowUpHandoffPromptWithSearch(stagedPath, staged, false, false)
	if !strings.Contains(followNoTools, openai.HandoffHostBoundary(false)) || strings.Contains(followNoTools, "client MCP tools") {
		t.Fatalf("follow-up no-tools handoff unexpected:\n%s", followNoTools)
	}
	followWithTools := FollowUpHandoffPromptWithSearch(stagedPath, staged, true, false)
	if !strings.Contains(followWithTools, openai.HandoffHostBoundary(true)) || strings.Contains(followWithTools, openai.HandoffHostBoundary(false)) || !strings.Contains(followWithTools, "client MCP tools") {
		t.Fatalf("follow-up with-tools handoff has conflicting boundary or missing client MCP tools:\n%s", followWithTools)
	}
}

func TestACPHandoffsListOnlyStagedResourcePaths(t *testing.T) {
	refuseHistoricalFetches(t)
	payload := []byte(`{"messages":[
		{"role":"user","content":[{"type":"input_video","url":"https://example.com/expired.mp4"}]},
		{"role":"assistant","content":"done"},
		{"role":"user","content":[{"type":"text","text":"` + strings.Repeat("x", 400) + `"},
			{"type":"input_file","file_id":"unresolved"},
			{"type":"image_url","url":"data:image/png;base64,AA=="},
			{"type":"file","file":{"filename":"a.pdf","file_data":"JVBERg=="}}]}
	]}`)
	for _, profile := range []string{"thin", "fat", "fat-split"} {
		t.Run(profile, func(t *testing.T) {
			cfg := config.Default()
			cfg.Workdir, cfg.AccountHome = t.TempDir(), t.TempDir()
			cfg.MaxPromptBytes, cfg.MaxPromptAction = 256, config.PromptActionStage
			chatReq, err := openai.DecodeRequest(payload)
			if err != nil {
				t.Fatal(err)
			}
			var blocks []media.PromptBlock
			var refs []string
			var stagedPath string
			if profile == "thin" {
				cfg.Mode = config.ModeACPThin
				prev := openai.SetStagingDirOverride(filepath.Join(t.TempDir(), "staging"))
				defer openai.SetStagingDirOverride(prev)
				plan := &thinPlan{cfg: cfg, chatReq: chatReq}
				defer plan.Release()
				blocks, err = plan.ensureFull()
				refs = plan.mediaRefs
				if len(plan.staged) == 1 {
					stagedPath = plan.staged[0]
				}
			} else {
				cfg.Mode = config.ModeACPFat
				blocks, _, refs, stagedPath, err = BuildBlocksFor(chatReq, agytypes.Options{}, cfg, profile == "fat-split")
				defer RemoveStagedPrompt(cfg, stagedPath)
				defer media.ReleaseRefs(refs)
			}
			if err != nil || stagedPath == "" || len(refs) != 1 || len(blocks) != 3 {
				t.Fatalf("staged=%q blocks=%v refs=%v err=%v", stagedPath, blocks, refs, err)
			}
			want := "Allowed attachment paths (and no others):\n- " + strconv.Quote(refs[0]) + "\n"
			follow := FollowUpHandoffPromptWithSearch(stagedPath, "continued", true, true, refs[0], refs[0])
			for _, handoff := range []string{blocks[0]["text"].(string), follow} {
				if !strings.Contains(handoff, want) || strings.Count(handoff, strconv.Quote(refs[0])) != 1 || strings.Contains(handoff, "expired.mp4") {
					t.Errorf("handoff does not list only the staged resource: %s", handoff)
				}
			}
			if !strings.Contains(follow, "search_web") || !strings.Contains(follow, "client MCP tools") {
				t.Errorf("follow-up lost tool or search guidance: %s", follow)
			}
		})
	}
}

func TestACPSessionIndexCoalescesWritesUntilFlush(t *testing.T) {
	dir := t.TempDir()
	ResetSessionIndexForTest(dir)
	t.Cleanup(func() { ResetSessionIndexForTest("") })

	SaveSession("k1", "sess-1")
	SaveAffinity("t1", "home-1")
	if _, err := os.Stat(filepath.Join(dir, "acp-sessions.json")); !os.IsNotExist(err) {
		t.Fatalf("expected deferred disk write before flush, got err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "acp-affinity.json")); !os.IsNotExist(err) {
		t.Fatalf("expected deferred affinity write before flush, got err=%v", err)
	}

	FlushSessionIndexes()
	if _, err := os.Stat(filepath.Join(dir, "acp-sessions.json")); err != nil {
		t.Fatalf("expected acp-sessions.json after FlushSessionIndexes: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "acp-affinity.json")); err != nil {
		t.Fatalf("expected acp-affinity.json after FlushSessionIndexes: %v", err)
	}

	// Switching to a fresh dir must not flush stale dirty entries from the old dir.
	SaveSession("k2", "sess-2")
	dir2 := t.TempDir()
	ResetSessionIndexForTest(dir2)
	FlushSessionIndexes()
	if _, err := os.Stat(filepath.Join(dir2, "acp-sessions.json")); !os.IsNotExist(err) {
		t.Fatalf("stale dirty entry leaked into new dir: err=%v", err)
	}
}

func TestACPSystemPromptAppendBudgetUnderErrorAndStage(t *testing.T) {
	bigDev := strings.Repeat("d", 600)
	req, err := openai.DecodeRequest([]byte(`{
		"model": "agy/gemini-4-hydrogen",
		"messages": [
			{"role": "developer", "content": "` + bigDev + `"},
			{"role": "user", "content": "hi"}
		]
	}`))
	if err != nil {
		t.Fatal(err)
	}
	opts := agytypes.Options{NativeModel: "gemini-4-hydrogen"}

	// max_prompt_action=error must reject when systemPrompt.append + user prompt exceeds max_prompt_bytes.
	errCfg := config.Config{
		Workdir:         t.TempDir(),
		AccountHome:     "/run/agy/alice",
		MaxPromptBytes:  512,
		MaxPromptAction: config.PromptActionError,
	}
	_, _, _, _, err = BuildBlocksFor(req, opts, errCfg, true)
	if pe := pluginabi.AsError(err); pe.HTTPStatus != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected HTTP 413 for oversized systemPrompt.append under error mode, got %#v (err=%v)", pe, err)
	}

	// max_prompt_action=stage keeps small user prompts inline when only systemPrompt.append exceeds max_prompt_bytes.
	stageCfg := errCfg
	stageCfg.MaxPromptAction = config.PromptActionStage
	blocks, sysPrompt, mediaPaths, stagedPath, err := BuildBlocksFor(req, opts, stageCfg, true)
	if err != nil {
		t.Fatalf("expected stage mode with small user prompt to succeed, got %v", err)
	}
	media.ReleaseRefs(mediaPaths)
	if stagedPath != "" {
		RemoveStagedPrompt(stageCfg, stagedPath)
		t.Fatalf("expected small user prompt not to stage, got %q", stagedPath)
	}
	if !strings.Contains(sysPrompt, bigDev) || blocks[0]["text"] != "hi" {
		t.Fatalf("unexpected split output: sysLen=%d user=%v", len(sysPrompt), blocks[0]["text"])
	}
}

func TestWriteACPStagedPromptSweepSkipsActiveTurns(t *testing.T) {
	cfg := config.Config{Workdir: t.TempDir(), AccountHome: "/run/agy/alice"}
	active, err := WriteStagedPrompt(cfg, "long turn")
	if err != nil {
		t.Fatal(err)
	}
	base := StageDir(cfg)
	abandoned := filepath.Join(base, "turn-abandoned")
	if err := os.Mkdir(abandoned, 0o750); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Hour)
	for _, dir := range []string{filepath.Dir(active), abandoned} {
		if err := os.Chtimes(dir, old, old); err != nil {
			t.Fatal(err)
		}
	}

	next, err := WriteStagedPrompt(cfg, "another request")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(active); err != nil {
		t.Fatalf("sweep removed the staged ACP prompt of a running turn: %v", err)
	}
	if _, err := os.Stat(abandoned); !os.IsNotExist(err) {
		t.Fatalf("abandoned ACP staging directory was not swept: %v", err)
	}

	RemoveStagedPrompt(cfg, active)
	RemoveStagedPrompt(cfg, next)
	if entries, _ := os.ReadDir(base); len(entries) != 0 {
		t.Fatalf("ACP staging root not empty: %v", entries)
	}
}
