package acp

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/media"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/openai"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

func TestUseACPAcceptsAllACPModes(t *testing.T) {
	for _, mode := range []string{config.ModeACP, config.ModeACPThin, config.ModeACPFat} {
		cfg := config.Default()
		cfg.Mode = mode
		if !UseACP(cfg, agytypes.Options{}) {
			t.Fatalf("mode %q should use ACP", mode)
		}
		if UseACP(cfg, agytypes.Options{ConversationID: "agy.v1.abc"}) {
			t.Fatalf("mode %q with conversation_id must stay on print", mode)
		}
	}
	cfg := config.Default()
	cfg.Mode = config.ModePrint
	if UseACP(cfg, agytypes.Options{}) {
		t.Fatal("mode print must not use ACP")
	}
}

func TestThinConvKeyAndScopeIsolation(t *testing.T) {
	plain := []openai.Message{
		{Role: "user", Content: json.RawMessage(`"hi"`)},
		{Role: "assistant", Content: json.RawMessage(`"hello"`)},
	}
	tagged := []openai.Message{
		{Role: "user", Content: json.RawMessage(`"§3§ hi"`)},
		{Role: "assistant", Content: json.RawMessage(`"§4§ hello"`)},
	}
	if ThinConvKey("s", nil, plain) == ThinConvKey("s", nil, tagged) {
		t.Fatal("ThinConvKey must not strip Magic Context tags")
	}
	if ConvKey("s", nil, plain) != ConvKey("s", nil, tagged) {
		t.Fatal("fat ConvKey must ignore Magic Context tags")
	}

	opts := agytypes.Options{NativeModel: "gemini-4-hydrogen", ReasoningEffort: "high"}
	cfgAlias := config.Default()
	cfgAlias.Mode = config.ModeACP
	cfgThin := config.Default()
	cfgThin.Mode = config.ModeACPThin
	cfgThin.DisableSystemPromptAppend = true
	cfgThin.SensitiveWords = []string{"secret"}
	cfgThin.ToolCallFormat = config.ToolCallFormatTag
	cfgFat := config.Default()
	cfgFat.Mode = config.ModeACPFat

	if ConvScope(cfgAlias, opts) != ConvScope(cfgThin, opts) {
		t.Fatalf("acp and acp-thin scopes should match regardless of fat-only options: %q vs %q", ConvScope(cfgAlias, opts), ConvScope(cfgThin, opts))
	}
	if ConvScope(cfgThin, opts) == ConvScope(cfgFat, opts) {
		t.Fatalf("acp-thin and acp-fat scopes must be isolated: %q", ConvScope(cfgThin, opts))
	}
}

func TestBuildThinBlocksForwardsAllToolsAndLocksJSON(t *testing.T) {
	tools := make([]json.RawMessage, 25)
	for i := range tools {
		tools[i] = json.RawMessage(fmt.Sprintf(`{"type":"function","function":{"name":"tool_%02d","parameters":{"type":"object"}}}`, i+1))
	}
	chatReq := openai.CompletionRequest{
		Messages: []openai.Message{{Role: "user", Content: json.RawMessage(`"hi"`)}},
		Tools:    tools,
	}
	cfg := config.Default()
	cfg.Mode = config.ModeACPThin
	cfg.ToolCallFormat = config.ToolCallFormatTag
	plan := &thinPlan{chatReq: chatReq, tools: chatReq.Tools, opts: agytypes.Options{NativeModel: "gemini-4-hydrogen"}, cfg: cfg}
	blocks, paths, _, err := buildThinBlocks(plan)
	if err != nil {
		t.Fatal(err)
	}
	media.ReleaseRefs(paths)
	text, _ := blocks[0]["text"].(string)
	if !strings.Contains(text, "tool_25") {
		t.Fatalf("acp-thin truncated tools; tool_25 missing")
	}
	if !strings.Contains(text, "```tool_calls") || strings.Contains(text, "<tool_call name=") {
		t.Fatalf("acp-thin must lock JSON tool instructions, got: %.400s", text)
	}
}

func useTempOpenAIStagingDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "cliproxy-prompts")
	prev := openai.StagingDirOverride
	openai.StagingDirOverride = dir
	t.Cleanup(func() { openai.StagingDirOverride = prev })
	return dir
}

func stagedPathFromThinHandoff(t *testing.T, handoff string) string {
	t.Helper()
	const marker = "in the file "
	start := strings.Index(handoff, marker)
	if start < 0 {
		t.Fatalf("handoff does not name a file: %q", handoff)
	}
	rest := handoff[start+len(marker):]
	end := strings.Index(rest, " .")
	if end <= 0 {
		t.Fatalf("handoff path delimiter missing: %q", handoff)
	}
	return rest[:end]
}

func TestThinPlanOversizedStageVsError(t *testing.T) {
	stagingRoot := useTempOpenAIStagingDir(t)
	workdir := t.TempDir()
	opts := agytypes.Options{NativeModel: "gemini-4-hydrogen"}
	blob := strings.Repeat("x", 30000)
	fullReq := pluginabi.ExecutorRequest{
		Model:   "agy/gemini-4-hydrogen",
		Payload: []byte(`{"model":"agy/gemini-4-hydrogen","messages":[{"role":"user","content":"` + blob + ` END-OF-REQUEST"}]}`),
	}

	// Under max_prompt_action: stage, acp-thin stages to the private temp dir (never cpa-stage).
	stageCfg := config.Config{BinaryPath: "agy", Mode: config.ModeACPThin, Workdir: workdir, MaxPromptBytes: 20000, MaxPromptAction: config.PromptActionStage}
	plan, err := planThinRequest(fullReq, opts, stageCfg)
	if err != nil {
		t.Fatalf("acp-thin with stage action should stage oversized prompt, got err: %v", err)
	}
	handoff, _ := plan.full[0]["text"].(string)
	if len(plan.full) != 1 || len(handoff) > 4096 || strings.Contains(handoff, blob) || !strings.Contains(handoff, "READ THIS FIRST") {
		t.Fatalf("expected short handoff block, got %d blocks and %d bytes", len(plan.full), len(handoff))
	}
	stagedPath := stagedPathFromThinHandoff(t, handoff)
	staged, err := os.ReadFile(stagedPath)
	if err != nil {
		t.Fatalf("staged file missing: %v", err)
	}
	if !strings.Contains(string(staged), openai.ReadPolicy(true, false)) || !strings.HasSuffix(strings.TrimSpace(string(staged)), "END-OF-REQUEST") {
		t.Fatalf("staged file missing staged read policy or request tail (%d bytes)", len(staged))
	}
	if plan.activeStagedBytes != len(staged) {
		t.Fatalf("activeStagedBytes = %d, want %d", plan.activeStagedBytes, len(staged))
	}
	if _, statErr := os.Stat(filepath.Join(workdir, StageDirName)); !os.IsNotExist(statErr) {
		t.Fatalf("acp-thin must not create cpa-stage dir, stat err=%v", statErr)
	}
	plan.Release()
	if entries, _ := os.ReadDir(stagingRoot); len(entries) != 0 {
		t.Fatalf("staging root not empty after Release: %v", entries)
	}

	// max_prompt_bytes=0 keeps the prompt inline.
	inlineCfg := stageCfg
	inlineCfg.MaxPromptBytes = 0
	inlinePlan, err := planThinRequest(fullReq, opts, inlineCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer inlinePlan.Release()
	if text, _ := inlinePlan.full[0]["text"].(string); !strings.Contains(text, blob) || inlinePlan.activeStagedBytes != 0 {
		t.Fatalf("max_prompt_bytes=0 must keep prompt inline, activeStagedBytes=%d", inlinePlan.activeStagedBytes)
	}

	// Reused session with oversized follow-up stages only the new messages and stays reused.
	DropAllConvs()
	t.Cleanup(DropAllConvs)
	prior := []openai.Message{
		{Role: "user", Content: json.RawMessage(`"hi"`)},
		{Role: "assistant", Content: json.RawMessage(`"hello"`)},
	}
	stageClient := &acpClient{dead: make(chan struct{}), in: nopWriteCloser{}, cmd: &exec.Cmd{}}
	stageKey := ThinConvKey(thinConvScope(stageCfg, opts), nil, prior)
	PutConv(stageKey, &Conv{client: stageClient, sessionID: "sess-thin-stage"})
	stageFollowReq := pluginabi.ExecutorRequest{
		Model:   "agy/gemini-4-hydrogen",
		Payload: []byte(`{"model":"agy/gemini-4-hydrogen","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"hello"},{"role":"user","content":"` + blob + ` FOLLOW-END"}]}`),
	}
	followPlan, err := planThinRequest(stageFollowReq, opts, stageCfg)
	if err != nil {
		t.Fatalf("oversized thin follow-up should stage, got err: %v", err)
	}
	if followPlan.reuse == nil || followPlan.reuse.sessionID != "sess-thin-stage" {
		t.Fatalf("expected reused thin session, got %+v", followPlan.reuse)
	}
	followHandoff, _ := followPlan.follow[0]["text"].(string)
	followStaged, err := os.ReadFile(stagedPathFromThinHandoff(t, followHandoff))
	if err != nil {
		t.Fatalf("staged follow-up file missing: %v", err)
	}
	if strings.Contains(string(followStaged), "hello") || !strings.Contains(string(followStaged), "FOLLOW-END") {
		t.Fatalf("staged follow-up should hold only new messages, got %d bytes", len(followStaged))
	}
	if followPlan.activeStagedBytes != len(followStaged) {
		t.Fatalf("follow activeStagedBytes = %d, want %d", followPlan.activeStagedBytes, len(followStaged))
	}
	followPlan.Release()
	if entries, _ := os.ReadDir(stagingRoot); len(entries) != 0 {
		t.Fatalf("staging root not empty after follow-up Release: %v", entries)
	}

	// Under max_prompt_action: error, acp-thin rejects oversized full and follow-up prompts with 413 and restores cached session.
	errCfg := config.Config{BinaryPath: "agy", Mode: config.ModeACPThin, Workdir: workdir, MaxPromptBytes: 20000, MaxPromptAction: config.PromptActionError}
	_, err = planThinRequest(fullReq, opts, errCfg)
	var pe *pluginabi.Error
	if !errors.As(err, &pe) || pe.HTTPStatus != http.StatusRequestEntityTooLarge || pe.Code != pluginabi.ErrorCodeRequestScoped {
		t.Fatalf("expected 413 %s for oversized thin full prompt, got %v", pluginabi.ErrorCodeRequestScoped, err)
	}

	DropAllConvs()
	t.Cleanup(DropAllConvs)
	priorMsgs := []openai.Message{
		{Role: "user", Content: json.RawMessage(`"hi"`)},
		{Role: "assistant", Content: json.RawMessage(`"hello"`)},
	}
	client := &acpClient{dead: make(chan struct{}), in: nopWriteCloser{}, cmd: &exec.Cmd{}}
	key := ThinConvKey(thinConvScope(errCfg, opts), nil, priorMsgs)
	PutConv(key, &Conv{client: client, sessionID: "sess-thin-1"})

	followReq := pluginabi.ExecutorRequest{
		Model:   "agy/gemini-4-hydrogen",
		Payload: []byte(`{"model":"agy/gemini-4-hydrogen","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"hello"},{"role":"user","content":"` + blob + `"}]}`),
	}
	_, err = planThinRequest(followReq, opts, errCfg)
	if !errors.As(err, &pe) || pe.HTTPStatus != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for oversized thin follow-up, got %v", err)
	}
	if restored := TakeConv(key); restored == nil || restored.sessionID != "sess-thin-1" {
		t.Fatalf("expected cached thin session restored after 413, got %+v", restored)
	}
}
