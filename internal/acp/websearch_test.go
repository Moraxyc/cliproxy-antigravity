package acp

import (
	"encoding/json"
	"os/exec"
	"strings"
	"testing"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agy"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/openai"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

func TestConvScopeSeparatesWebSearchInThinAndFat(t *testing.T) {
	payload := []byte(`{"model":"agy/gemini-4-hydrogen","messages":[{"role":"user","content":"hi"}]}`)
	for _, mode := range []string{config.ModeACPThin, config.ModeACPFat} {
		cfg := config.Default()
		cfg.Mode = mode
		cfg.AccountHome = "/home/a"
		cfg.Workdir = "/w"
		plain, _ := agy.ParseExecutionOptions(pluginabi.ExecutorRequest{Model: "agy/gemini-4-hydrogen", Payload: payload}, cfg)
		searching, _ := agy.ParseExecutionOptions(pluginabi.ExecutorRequest{
			Model:           "agy/gemini-4-hydrogen",
			Payload:         payload,
			OriginalRequest: []byte(`{"tools":[{"googleSearch":{}}]}`),
		}, cfg)
		if plain.WebSearch || !searching.WebSearch {
			t.Fatalf("%s: WebSearch must follow OriginalRequest tools, got plain=%v search=%v", mode, plain.WebSearch, searching.WebSearch)
		}
		if ConvScope(cfg, searching) == ConvScope(cfg, plain) {
			t.Fatalf("%s: a web search turn must never share an ACP session scope with a turn without it", mode)
		}
	}
}

func TestACPThinAndFatIsolateWebSearchSessions(t *testing.T) {
	ResetSessionIndexForTest(t.TempDir())
	t.Cleanup(func() {
		DropAllConvs()
		ResetSessionIndexForTest("")
	})

	prior := []openai.Message{
		{Role: "user", Content: json.RawMessage(`"earlier question"`)},
		{Role: "assistant", Content: json.RawMessage(`"earlier answer"`)},
	}
	payload := []byte(`{"model":"agy/gemini-4-hydrogen","messages":[{"role":"user","content":"earlier question"},{"role":"assistant","content":"earlier answer"},{"role":"user","content":"search the news"}]}`)

	// 1. acp-thin isolation
	DropAllConvs()
	thinCfg := config.Default()
	thinCfg.Mode = config.ModeACPThin
	thinCfg.Workdir = t.TempDir()
	opts := agytypes.Options{NativeModel: "gemini-4-hydrogen"}
	thinClient := &acpClient{dead: make(chan struct{}), in: nopWriteCloser{}, cmd: &exec.Cmd{}}
	PutConv(ThinConvKey(thinConvScope(thinCfg, opts), nil, prior), &Conv{client: thinClient, sessionID: "thin-no-search"})

	searchReq := pluginabi.ExecutorRequest{
		Model:           "agy/gemini-4-hydrogen",
		Payload:         payload,
		OriginalRequest: []byte(`{"tools":[{"google_search":{}}]}`),
	}
	searchOpts := opts
	searchOpts.WebSearch = true
	thinSearchPlan, err := planThinRequest(searchReq, searchOpts, thinCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer thinSearchPlan.Release()
	if thinSearchPlan.reuse != nil {
		t.Fatalf("acp-thin web search turn reused session %q opened without web search", thinSearchPlan.reuse.sessionID)
	}
	freshThin, _ := thinSearchPlan.full[0]["text"].(string)
	if !strings.Contains(freshThin, openai.BridgeSearchPolicy) {
		t.Fatalf("fresh acp-thin web search session must carry BridgeSearchPolicy:\n%s", freshThin)
	}
	thinPlainPlan, err := planThinRequest(pluginabi.ExecutorRequest{Model: "agy/gemini-4-hydrogen", Payload: payload}, opts, thinCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer thinPlainPlan.Release()
	if thinPlainPlan.reuse == nil || thinPlainPlan.reuse.sessionID != "thin-no-search" {
		t.Fatalf("acp-thin turn without web search must keep reusing its session, got %+v", thinPlainPlan.reuse)
	}

	// 2. acp-fat isolation across in-memory Conv cache, persisted disk index, and systemPrompt.append
	DropAllConvs()
	fatCfg := config.Default()
	fatCfg.Mode = config.ModeACPFat
	fatCfg.Workdir = t.TempDir()
	fatCfg.AccountHome = t.TempDir()
	SaveSession(ConvKey(fatConvScope(fatCfg, opts), nil, prior), "fat-disk-no-search")

	fatSearchPlan, err := PlanRequest(searchReq, searchOpts, fatCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer fatSearchPlan.Release()
	if fatSearchPlan.reuse != nil || fatSearchPlan.resumeID != "" {
		t.Fatalf("acp-fat web search turn must not reuse/resume non-search session: reuse=%v resumeID=%q", fatSearchPlan.reuse, fatSearchPlan.resumeID)
	}
	if !strings.Contains(fatSearchPlan.systemPrompt, "search_web") || strings.Contains(fatSearchPlan.systemPrompt, "network") {
		t.Fatalf("acp-fat split systemPrompt must allow search_web:\n%s", fatSearchPlan.systemPrompt)
	}

	// Retaining the web-search session lets the next web-search turn reuse it while non-search stays separate.
	fatSearchClient := &acpClient{dead: make(chan struct{}), in: nopWriteCloser{}, cmd: &exec.Cmd{}}
	fatSearchPlan.retainConv(&Conv{client: fatSearchClient, sessionID: "fat-with-search"}, "news answer", "", nil, false)
	followPayload := []byte(`{"model":"agy/gemini-4-hydrogen","messages":[{"role":"user","content":"earlier question"},{"role":"assistant","content":"earlier answer"},{"role":"user","content":"search the news"},{"role":"assistant","content":"news answer"},{"role":"user","content":"more details?"}]}`)
	nonSearchFollow, err := PlanRequest(pluginabi.ExecutorRequest{Model: "agy/gemini-4-hydrogen", Payload: followPayload}, opts, fatCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer nonSearchFollow.Release()
	if nonSearchFollow.reuse != nil || nonSearchFollow.resumeID != "" {
		t.Fatalf("non-search follow-up must not reuse web-search session: reuse=%v resumeID=%q", nonSearchFollow.reuse, nonSearchFollow.resumeID)
	}
	searchFollow, err := PlanRequest(pluginabi.ExecutorRequest{
		Model:           "agy/gemini-4-hydrogen",
		Payload:         followPayload,
		OriginalRequest: []byte(`{"request":{"tools":[{"googleSearch":{}}]}}`),
	}, searchOpts, fatCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer searchFollow.Release()
	if searchFollow.reuse == nil || searchFollow.reuse.sessionID != "fat-with-search" {
		t.Fatalf("subsequent web-search turn should reuse fat-with-search, got %+v", searchFollow.reuse)
	}
}
