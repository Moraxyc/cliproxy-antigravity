package acp

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/openai"
)

func diagMsg(role, text string) openai.Message {
	raw, _ := json.Marshal(text)
	return openai.Message{Role: role, Content: raw}
}

func TestClassifyReplayMissReasons(t *testing.T) {
	DropAllConvs()
	t.Cleanup(DropAllConvs)

	opts := agytypes.Options{NativeModel: "gemini-4-neon-high", ReasoningEffort: "high"}
	tools := []json.RawMessage{json.RawMessage(`{"type":"function","function":{"name":"read"}}`)}
	baseMsgs := []openai.Message{
		diagMsg("system", "be helpful"),
		diagMsg("user", "hi"),
		diagMsg("assistant", "hello"),
		diagMsg("user", "step 2"),
		diagMsg("assistant", "done 2"),
	}
	scopeA := "acp-thin\x00/home/acc1\x00/work\x00gemini-4-neon-high\x00high"
	fpStored := fingerprintTranscript(scopeA, "/home/acc1", "/work", opts, tools, baseMsgs, false)

	// No stored sessions -> no_session.
	if got := classifyReplayMiss(fpStored); got.Reason != "no_session" {
		t.Fatalf("empty cache reason = %+v, want no_session", got)
	}

	c := &acpClient{dead: make(chan struct{}), in: &syncBuf{}, pending: map[int64]chan acpReply{}, pooled: true, generation: PoolGeneration()}
	t.Cleanup(func() { close(c.dead) })
	conv := &Conv{client: c, sessionID: "sess-diag-1", fingerprint: fpStored}
	PutConv("k-diag-1", conv)

	// Account switched.
	scopeB := "acp-thin\x00/home/acc2\x00/work\x00gemini-4-neon-high\x00high"
	fpAccB := fingerprintTranscript(scopeB, "/home/acc2", "/work", opts, tools, baseMsgs, false)
	if got := classifyReplayMiss(fpAccB); got.Reason != "account_switched" {
		t.Fatalf("account switch = %+v, want account_switched", got)
	}

	// Scope/model changed on same account.
	optsLow := agytypes.Options{NativeModel: "gemini-4-neon-low", ReasoningEffort: "low"}
	scopeLow := "acp-thin\x00/home/acc1\x00/work\x00gemini-4-neon-low\x00low"
	fpScope := fingerprintTranscript(scopeLow, "/home/acc1", "/work", optsLow, tools, baseMsgs, false)
	if got := classifyReplayMiss(fpScope); got.Reason != "scope_changed" || got.Divergence != "scope" {
		t.Fatalf("scope change = %+v, want scope_changed/scope", got)
	}

	// System prompt divergence.
	sysMsgs := append([]openai.Message(nil), baseMsgs...)
	sysMsgs[0] = diagMsg("system", "different system prompt")
	fpSys := fingerprintTranscript(scopeA, "/home/acc1", "/work", opts, tools, sysMsgs, false)
	if got := classifyReplayMiss(fpSys); got.Reason != "prefix_mismatch" || got.Divergence != "system" {
		t.Fatalf("system mismatch = %+v, want prefix_mismatch/system", got)
	}

	// Tools divergence.
	otherTools := []json.RawMessage{json.RawMessage(`{"type":"function","function":{"name":"write"}}`)}
	fpTools := fingerprintTranscript(scopeA, "/home/acc1", "/work", opts, otherTools, baseMsgs, false)
	if got := classifyReplayMiss(fpTools); got.Reason != "prefix_mismatch" || got.Divergence != "tools" {
		t.Fatalf("tools mismatch = %+v, want prefix_mismatch/tools", got)
	}

	// Compaction detected (shorter history sharing suffix or prefix).
	compactMsgs := []openai.Message{
		diagMsg("system", "be helpful"),
		diagMsg("user", "hi"),
		diagMsg("assistant", "done 2"),
	}
	fpCompact := fingerprintTranscript(scopeA, "/home/acc1", "/work", opts, tools, compactMsgs, false)
	if got := classifyReplayMiss(fpCompact); got.Reason != "compaction_detected" || got.Divergence != "messages" {
		t.Fatalf("compaction = %+v, want compaction_detected/messages", got)
	}

	// Evicted session remembered in closedConvs.
	rememberClosedConv(conv, "session_evicted")
	if got := classifyReplayMiss(fpStored); got.Reason != "session_evicted" {
		t.Fatalf("closed conv = %+v, want session_evicted", got)
	}
}

func TestAppendACPCacheMetricIncludesReplayDiagnosticsAndEvictions(t *testing.T) {
	path := t.TempDir() + "/diag-metrics.jsonl"
	before := workerEvictions.Load()
	workerEvictions.Add(2)
	t.Cleanup(func() { workerEvictions.Store(before) })

	appendACPCacheMetric(path, "full_replay", nil, nil, replayDiagnostic{
		Reason:          "prefix_mismatch",
		Divergence:      "messages",
		DivergenceIndex: 3,
		DivergenceHash:  "abcdef012345",
	})
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(raw))), &got); err != nil {
		t.Fatal(err)
	}
	if got["replay_reason"] != "prefix_mismatch" || got["divergence"] != "messages" || got["divergence_index"] != float64(3) || got["divergence_hash"] != "abcdef012345" {
		t.Fatalf("unexpected diagnostic fields: %#v", got)
	}
	if got["worker_evictions"] != float64(before+2) {
		t.Fatalf("worker_evictions = %#v, want %d", got["worker_evictions"], before+2)
	}
}

func TestActiveSessionCheckpointSurvivesReloadAndClearsOnSaveOrClose(t *testing.T) {
	dir := t.TempDir()
	ResetSessionIndexForTest(dir)
	t.Cleanup(func() { ResetSessionIndexForTest("") })

	SaveActiveSession("k-active", "sess-active-1")
	ReloadSessionIndexForTest()

	// Verify active flag was written to disk.
	raw, err := os.ReadFile(dir + "/acp-sessions.json")
	if err != nil {
		t.Fatalf("read acp-sessions.json: %v", err)
	}
	var onDisk map[string]savedACPSession
	if err := json.Unmarshal(raw, &onDisk); err != nil {
		t.Fatalf("decode index: %v", err)
	}
	if !onDisk["k-active"].Active || onDisk["k-active"].SessionID != "sess-active-1" {
		t.Fatalf("unexpected active checkpoint on disk: %+v", onDisk["k-active"])
	}

	// Completing the turn clears Active.
	SaveSession("k-active", "sess-active-1")
	ReloadSessionIndexForTest()
	raw, err = os.ReadFile(dir + "/acp-sessions.json")
	if err != nil {
		t.Fatal(err)
	}
	onDisk = nil
	if err := json.Unmarshal(raw, &onDisk); err != nil {
		t.Fatal(err)
	}
	if onDisk["k-active"].Active {
		t.Fatalf("SaveSession must clear Active flag: %+v", onDisk["k-active"])
	}

	// ClearActiveSession removes only active checkpoints, never completed ones.
	SaveActiveSession("k-active-2", "sess-active-2")
	ClearActiveSession("sess-active-1")
	ClearActiveSession("sess-active-2")
	if got := TakeSavedSession("k-active"); got != "sess-active-1" {
		t.Fatalf("completed session was removed by ClearActiveSession: got %q", got)
	}
	if got := TakeSavedSession("k-active-2"); got != "" {
		t.Fatalf("active session was not cleared: got %q", got)
	}
}

func TestErrorReplayReasonClassification(t *testing.T) {
	if got := errorReplayReason(errACPWorkerExited); got != "worker_lost" {
		t.Fatalf("errACPWorkerExited -> %q, want worker_lost", got)
	}
	if got := errorReplayReason(ErrResumeFailed); got != "session_evicted" {
		t.Fatalf("ErrResumeFailed -> %q, want session_evicted", got)
	}
	if got := errorReplayReason(errors.New("some upstream failure")); got != "error_reset" {
		t.Fatalf("generic error -> %q, want error_reset", got)
	}
	_ = config.Default()
}
