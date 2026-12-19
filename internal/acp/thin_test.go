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
	cfgFat := config.Default()
	cfgFat.Mode = config.ModeACPFat

	if ConvScope(cfgAlias, opts) != ConvScope(cfgThin, opts) {
		t.Fatalf("acp and acp-thin scopes should match regardless of fat-only options: %q vs %q", ConvScope(cfgAlias, opts), ConvScope(cfgThin, opts))
	}
	if ConvScope(cfgThin, opts) == ConvScope(cfgFat, opts) {
		t.Fatalf("acp-thin and acp-fat scopes must be isolated: %q", ConvScope(cfgThin, opts))
	}
}

func TestBuildThinBlocksForwardsAllToolsAndUsesFunctionCalls(t *testing.T) {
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
	if !strings.Contains(text, "<function_calls>") || strings.Contains(text, "tool_calls JSON") {
		t.Fatalf("acp-thin must emit <function_calls> tool instructions, got: %.400s", text)
	}
}

func useTempOpenAIStagingDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "cliproxy-prompts")
	prev := openai.SetStagingDirOverride(dir)
	t.Cleanup(func() { openai.SetStagingDirOverride(prev) })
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
	stageFollowReq := pluginabi.ExecutorRequest{
		Model:   "agy/gemini-4-hydrogen",
		Payload: []byte(`{"model":"agy/gemini-4-hydrogen","tools":[{"type":"function","function":{"name":"sample"}}],"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"hello"},{"role":"user","content":"` + blob + ` FOLLOW-END"}]}`),
	}
	optsWithTools := agytypes.Options{NativeModel: "gemini-4-hydrogen", HasTools: true}
	binding, err := prepareBinding(stageCfg, stageFollowReq.Payload, &openai.CompletionRequest{})
	if err != nil {
		t.Fatal(err)
	}
	stageKey := ThinConvKey(thinConvScope(stageCfg, optsWithTools)+binding.scope(), openai.DeclaredTools(stageFollowReq.Payload), prior)
	PutConv(stageKey, &Conv{client: stageClient, sessionID: "sess-thin-stage"})
	followPlan, err := planThinRequest(stageFollowReq, optsWithTools, stageCfg)
	if err != nil {
		t.Fatalf("oversized thin follow-up should stage, got err: %v", err)
	}
	if followPlan.reuse == nil || followPlan.reuse.sessionID != "sess-thin-stage" {
		t.Fatalf("expected reused thin session, got %+v", followPlan.reuse)
	}
	followHandoff, _ := followPlan.follow[0]["text"].(string)
	if !strings.Contains(followHandoff, "client MCP tools") || strings.Contains(followHandoff, "tool_calls JSON") {
		t.Fatalf("staged follow-up must advertise <function_calls>, got %q", followHandoff)
	}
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

func TestThinEmptyReplyKeepsSessionForExactRetryAndClosesStagedFull(t *testing.T) {
	useTempOpenAIStagingDir(t)
	DropAllConvs()
	t.Cleanup(DropAllConvs)
	cfg := config.Default()
	cfg.Mode = config.ModeACPThin
	cfg.Workdir = t.TempDir()
	cfg.MaxPromptBytes = 20000
	opts := agytypes.Options{NativeModel: "gemini-4-hydrogen"}

	buf := &syncBuf{}
	client := &acpClient{dead: make(chan struct{}), in: buf, pending: map[int64]chan acpReply{}}
	t.Cleanup(func() { close(client.dead) })
	conv := &Conv{client: client, sessionID: "sess-thin-empty"}

	turn1, err := openai.DecodeRequest([]byte(`{"model":"agy/gemini-4-hydrogen","messages":[{"role":"user","content":"start"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	(&thinPlan{scope: thinConvScope(cfg, opts), messages: turn1.Messages, chatReq: turn1, opts: opts, cfg: cfg}).retainConv(conv, "first", "", nil, false)

	reqFor := func(next string) pluginabi.ExecutorRequest {
		return pluginabi.ExecutorRequest{Model: "agy/gemini-4-hydrogen", Payload: []byte(`{"model":"agy/gemini-4-hydrogen","messages":[
			{"role":"user","content":"start"},
			{"role":"assistant","content":"first"},
			{"role":"user","content":"` + next + `"}
		]}`)}
	}
	p2, err := planThinRequest(reqFor("try-1"), opts, cfg)
	if err != nil || p2.reuse != conv {
		t.Fatalf("turn 2 expected reuse, got %+v err=%v", p2, err)
	}
	p2.retainConv(p2.reuse, "", "", nil, false)

	other, err := planThinRequest(reqFor("other"), opts, cfg)
	if err != nil || other.reuse != nil {
		t.Fatalf("different follow-up should not reuse kept empty-retry session, got %+v err=%v", other, err)
	}
	retry, err := planThinRequest(reqFor("try-1"), opts, cfg)
	if err != nil || retry.reuse != conv {
		t.Fatalf("exact retry expected reuse, got %+v err=%v", retry, err)
	}
	if text := fmt.Sprint(retry.follow[0]["text"]); !strings.HasPrefix(text, emptyRetryNote) {
		t.Fatalf("expected emptyRetryNote prefix, got %q", text)
	}
	if strings.Contains(buf.String(), "sess-thin-empty") {
		t.Fatalf("kept thin session was closed: %q", buf.String())
	}

	// Staged fresh full prompt with empty reply still closes the session.
	big := strings.Repeat("x", 30000)
	stagedPlan, err := planThinRequest(pluginabi.ExecutorRequest{Model: "agy/gemini-4-hydrogen", Payload: []byte(`{"model":"agy/gemini-4-hydrogen","messages":[
		{"role":"user","content":"start"},
		{"role":"assistant","content":"` + big + `"},
		{"role":"user","content":"next"}
	]}`)}, opts, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer stagedPlan.Release()
	buf2 := &syncBuf{}
	client2 := &acpClient{dead: make(chan struct{}), in: buf2, pending: map[int64]chan acpReply{}}
	t.Cleanup(func() { close(client2.dead) })
	stagedPlan.retainConv(&Conv{client: client2, sessionID: "sess-thin-staged-empty"}, "", "", nil, false)
	waitForClose(t, buf2, "sess-thin-staged-empty")
}

func TestThinTrimDropsMiddleFallsBackToStageAndNoOrphanTools(t *testing.T) {
	useTempOpenAIStagingDir(t)
	cfg := config.Default()
	cfg.Mode = config.ModeACPThin
	cfg.Workdir = t.TempDir()
	cfg.MaxPromptBytes = 100000
	cfg.MaxPromptAction = config.PromptActionTrim
	opts := agytypes.Options{NativeModel: "gemini-4-neon", ReasoningEffort: "high"}

	big := strings.Repeat("x", 20000)
	msgs := `{"role":"system","content":"rules"},{"role":"user","content":"the task"}`
	for i := 0; i < 20; i++ {
		msgs += fmt.Sprintf(`,{"role":"assistant","content":"step %d %s"},{"role":"user","content":"result %d"}`, i, big, i)
	}
	msgs += `,{"role":"user","content":"NEWEST REQUEST"}`
	plan, err := planThinRequest(pluginabi.ExecutorRequest{Model: "agy/gemini-4-neon:high", Payload: []byte(`{"model":"agy/gemini-4-neon:high","messages":[` + msgs + `]}`)}, opts, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer plan.Release()
	text := fmt.Sprint(plan.full[0]["text"])
	if len(text) > cfg.MaxPromptBytes || len(plan.staged) != 0 {
		t.Fatalf("prompt is %d bytes (limit %d), staged=%v", len(text), cfg.MaxPromptBytes, plan.staged)
	}
	for _, want := range []string{"rules", "the task", "NEWEST REQUEST", "result 19", "omitted"} {
		if !strings.Contains(text, want) {
			t.Fatalf("trimmed prompt lost %q", want)
		}
	}
	if strings.Contains(text, "step 0 ") {
		t.Fatal("the oldest middle message should have been dropped")
	}

	// Under the limit nothing changes.
	cfgUnder := cfg
	cfgUnder.MaxPromptBytes = len(text) * 10
	pUnder, err := planThinRequest(pluginabi.ExecutorRequest{Model: "agy/gemini-4-neon:high", Payload: []byte(`{"model":"agy/gemini-4-neon:high","messages":[` + msgs + `]}`)}, opts, cfgUnder)
	if err != nil {
		t.Fatal(err)
	}
	defer pUnder.Release()
	if strings.Contains(fmt.Sprint(pUnder.full[0]["text"]), "omitted") {
		t.Fatal("trimmed a prompt that fits")
	}

	// Head + newest over limit falls back to private temp staging of the full untrimmed prompt.
	cfgHead := cfg
	cfgHead.MaxPromptBytes = 50000
	task := strings.Repeat("t", 60000)
	pHead, err := planThinRequest(pluginabi.ExecutorRequest{Model: "agy/gemini-4-neon:high", Payload: []byte(`{"model":"agy/gemini-4-neon:high","messages":[{"role":"system","content":"rules"},{"role":"user","content":"` + task + `"},{"role":"assistant","content":"middle"},{"role":"user","content":"NEWEST REQUEST"}]}`)}, opts, cfgHead)
	if err != nil {
		t.Fatal(err)
	}
	defer pHead.Release()
	if len(pHead.staged) != 1 || !strings.Contains(fmt.Sprint(pHead.full[0]["text"]), "READ THIS FIRST") {
		t.Fatalf("expected staged handoff, got staged=%v", pHead.staged)
	}
	staged, err := os.ReadFile(pHead.staged[0])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(staged), "middle") || strings.Contains(string(staged), "omitted") {
		t.Fatal("staged fallback should keep full untrimmed history")
	}

	// Kept tail must not start on an orphaned tool result.
	cfgTools := cfg
	cfgTools.MaxPromptBytes = 60000
	toolMsgs := `{"role":"user","content":"the task"}`
	for i := 0; i < 6; i++ {
		toolMsgs += fmt.Sprintf(`,{"role":"assistant","content":"thinking %d %s","tool_calls":[{"id":"c%d","type":"function","function":{"name":"read","arguments":"{}"}}]},{"role":"tool","tool_call_id":"c%d","content":"RESULT-%d"}`, i, big, i, i, i)
	}
	toolMsgs += `,{"role":"user","content":"NEWEST REQUEST"}`
	pTools, err := planThinRequest(pluginabi.ExecutorRequest{Model: "agy/gemini-4-neon:high", Payload: []byte(`{"model":"agy/gemini-4-neon:high","messages":[` + toolMsgs + `],"tools":[{"type":"function","function":{"name":"read","parameters":{"type":"object"}}}]}`)}, opts, cfgTools)
	if err != nil {
		t.Fatal(err)
	}
	defer pTools.Release()
	toolText := fmt.Sprint(pTools.full[0]["text"])
	if len(pTools.staged) != 0 || !strings.Contains(toolText, "omitted") || !strings.Contains(toolText, "NEWEST REQUEST") {
		t.Fatalf("expected inline trimmed prompt, staged=%v", pTools.staged)
	}
	after := toolText[strings.Index(toolText, "omitted"):]
	next := strings.Index(after, " role=")
	if next < 0 || strings.HasPrefix(after[next:], " role=tool") {
		t.Fatalf("kept history starts with an orphaned tool result:\n%.400s", after)
	}
}
