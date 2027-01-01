package acp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/media"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/openai"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

func TestACPReasoningGuardHoldsToolMarkers(t *testing.T) {
	var g acpReasoningGuard
	if got := g.visible("Let me check "); got != "Let me check " {
		t.Fatalf("got %q", got)
	}
	if got := g.visible("<function_"); got != "" {
		t.Fatalf("expected partial marker held, got %q", got)
	}
	if got := g.visible("calls><invoke name=\"read\"></invoke>"); got != "" {
		t.Fatalf("expected held marker suppressed, got %q", got)
	}
	if got := g.visible("more text"); got != "" {
		t.Fatalf("expected remaining channel suppressed, got %q", got)
	}
	if got := g.drain(); got != "" {
		t.Fatalf("expected empty drain after held marker, got %q", got)
	}

	var g2 acpReasoningGuard
	if got := g2.visible("Compare a < b"); got != "Compare a < b" {
		t.Fatalf("ordinary angle bracket should pass: %q", got)
	}
	if got := g2.visible("<fun"); got != "" {
		t.Fatalf("short prefix held: %q", got)
	}
	if got := g2.drain(); got != "<fun" {
		t.Fatalf("non-tool partial should drain on finish: %q", got)
	}
}

func TestACPStagedReadsFullCoverageAndSafety(t *testing.T) {
	layout := newACPStagedLayout("line1\nline2\nline3\n")
	r := &acpStagedReads{path: "/tmp/staged.txt", layout: layout}
	r.observe(acpUpdate{
		Kind: "tool_call",
		tool: readEvent(json.RawMessage(`{"update":{"toolCallId":"r1","kind":"read","name":"read_file","status":"in_progress","rawInput":{"path":"/tmp/staged.txt","startLine":1,"endLine":2}}}`)),
	})
	r.observe(acpUpdate{
		Kind: "tool_call_update",
		tool: readEvent(json.RawMessage(`{"update":{"toolCallId":"r1","status":"completed"}}`)),
	})
	if r.complete() {
		t.Fatal("partial staged read should not be complete")
	}
	r.observe(acpUpdate{
		Kind: "tool_call",
		tool: readEvent(json.RawMessage(`{"update":{"toolCallId":"r2","kind":"read","name":"read_file","status":"completed","rawInput":{"path":"/tmp/staged.txt","startLine":3,"endLine":3}}}`)),
	})
	if !r.complete() || r.unsafe {
		t.Fatalf("expected complete safe staged read, complete=%t unsafe=%t", r.complete(), r.unsafe)
	}

	// Reading another path marks staged reads unsafe.
	r.observe(acpUpdate{
		Kind: "tool_call",
		tool: readEvent(json.RawMessage(`{"update":{"toolCallId":"r3","kind":"read","name":"read_file","status":"completed","rawInput":{"path":"/etc/hosts"}}}`)),
	})
	if !r.unsafe || r.complete() {
		t.Fatalf("expected foreign read to invalidate stagedReads, unsafe=%t complete=%t", r.unsafe, r.complete())
	}
}

func TestRenderHandoffFiltersRequestsAndPreservesFacts(t *testing.T) {
	for _, req := range []string{
		"I need your permission to continue.",
		"Please approve this action.",
		"Can you send me the missing file?",
		"请确认。",
		"Can I continue? Waiting.",
	} {
		raw, _ := json.Marshal(map[string]any{"status": "complete", "findings": []string{"Verified three mismatches. " + req, "No edits made."}})
		if got := renderHandoff(string(raw)); got != "Blocked: Verified three mismatches.\nNo edits made." {
			t.Errorf("request %q => %q", req, got)
		}
	}
	for _, fact := range []string{
		"The flag is `Please approve this action.`",
		"Verified the endpoint https://example.com/items?id=7 returns 404.",
		"The code uses user?.name in app.ts.",
	} {
		raw, _ := json.Marshal(map[string]any{"status": "complete", "findings": []string{fact}})
		if got := renderHandoff(string(raw)); got != fact {
			t.Errorf("lost fact %q => %q", fact, got)
		}
	}
}

func TestACPLocalParameterTagRepairStopsBeforeModel(t *testing.T) {
	tools := []json.RawMessage{json.RawMessage(`{"type":"function","function":{"name":"read_file","parameters":{"properties":{"path":{"type":"string"},"start_line":{"type":"integer"}},"required":["path"]}}}`)}
	cfg := config.Default()
	cfg.ACPRepairParameterTags = true
	cfg.ToolCallRepairAttempts = 2
	bad := `<function_calls><invoke name="read_file"><parameter name="path">README.md</parameter><start_line>1</start_line></invoke></function_calls>`
	runs := 0
	rc := &xmlRecoveryContext{tools: tools, hasTools: true}
	got, conv, err := recoverACPBatch(context.Background(), cfg, rc, agytypes.Result{Response: bad, Completion: agytypes.TurnCompletion{Stop: "end_turn"}}, repairTestConv(), nil, func(context.Context, []media.PromptBlock, *Conv) (agytypes.Result, *Conv, error) {
		runs++
		return agytypes.Result{}, nil, nil
	})
	if err != nil || runs != 0 || conv == nil {
		t.Fatalf("expected local tag repair without model calls, err=%v runs=%d", err, runs)
	}
	calls, ok := openai.ParseToolCalls(got.Response, tools)
	if !ok || len(calls) != 1 || calls[0].Function.Name != "read_file" {
		t.Fatalf("repaired response did not parse: %q", got.Response)
	}
}

func TestConfirmMixedACPExactAndMismatchYesAndReplan(t *testing.T) {
	readTool := json.RawMessage(`{"type":"function","function":{"name":"read_file","parameters":{"properties":{"path":{"type":"string"}},"required":["path"]}}}`)
	tools := []json.RawMessage{readTool}

	t.Run("exact_mixed_confirmation", func(t *testing.T) {
		cfg := config.Default()
		cfg.ToolCallRepairAttempts = 2
		var mixed []openai.ToolCall
		rc := &xmlRecoveryContext{
			tools:         tools,
			hasTools:      true,
			isStream:      true,
			recovery:      &acpRecovery{timeout: 30 * time.Second},
			setMixedCalls: func(c []openai.ToolCall) { mixed = c },
		}
		defer rc.recovery.close()
		block := `<function_calls><invoke name="read_file"><parameter name="path">go.mod</parameter></invoke></function_calls>`
		res := agytypes.Result{Response: "Checking go.mod.\n" + block, Completion: agytypes.TurnCompletion{Stop: "end_turn"}}
		got, conv, err := confirmMixedACP(context.Background(), cfg, rc, res, repairTestConv(), func(_ context.Context, _ []media.PromptBlock, c *Conv) (agytypes.Result, *Conv, error) {
			return agytypes.Result{Response: block, Completion: agytypes.TurnCompletion{Stop: "end_turn"}}, c, nil
		})
		if err != nil || conv == nil || len(mixed) != 1 || got.Response != "Checking go.mod.\n" {
			t.Fatalf("err=%v conv=%v mixed=%v resp=%q", err, conv, mixed, got.Response)
		}
	})

	t.Run("value_mismatch_affirmed_with_YES", func(t *testing.T) {
		cfg := config.Default()
		cfg.ToolCallRepairAttempts = 3
		var mixed []openai.ToolCall
		rc := &xmlRecoveryContext{
			tools:         tools,
			hasTools:      true,
			isStream:      true,
			recovery:      &acpRecovery{timeout: 30 * time.Second},
			setMixedCalls: func(c []openai.ToolCall) { mixed = c },
		}
		defer rc.recovery.close()
		orig := `<function_calls><invoke name="read_file"><parameter name="path">a.go</parameter></invoke></function_calls>`
		changed := `<function_calls><invoke name="read_file"><parameter name="path">b.go</parameter></invoke></function_calls>`
		step := 0
		got, conv, err := confirmMixedACP(context.Background(), cfg, rc, agytypes.Result{Response: "Inspecting\n" + orig, Completion: agytypes.TurnCompletion{Stop: "end_turn"}}, repairTestConv(), func(_ context.Context, _ []media.PromptBlock, c *Conv) (agytypes.Result, *Conv, error) {
			step++
			if step == 1 {
				return agytypes.Result{Response: changed, Completion: agytypes.TurnCompletion{Stop: "end_turn"}}, c, nil
			}
			return agytypes.Result{Response: "YES", Completion: agytypes.TurnCompletion{Stop: "end_turn"}}, c, nil
		})
		if err != nil || conv == nil || len(mixed) != 1 || !strings.Contains(mixed[0].Function.Arguments, "a.go") || got.Response != "Inspecting\n" {
			t.Fatalf("err=%v step=%d mixed=%+v resp=%q", err, step, mixed, got.Response)
		}
	})

	t.Run("replan_read_only_after_malformed_mixed", func(t *testing.T) {
		cfg := config.Default()
		cfg.ToolCallRepairAttempts = 2
		var mixed []openai.ToolCall
		rc := &xmlRecoveryContext{
			tools:         tools,
			hasTools:      true,
			isStream:      true,
			recovery:      &acpRecovery{timeout: 30 * time.Second},
			setMixedCalls: func(c []openai.ToolCall) { mixed = c },
		}
		defer rc.recovery.close()
		bad := "Let me check\n<function_calls><invoke name=\"read_file\"><badtag>x</badtag></invoke></function_calls>"
		good := `<function_calls><invoke name="read_file"><parameter name="path">README.md</parameter></invoke></function_calls>`
		got, conv, err := confirmMixedACP(context.Background(), cfg, rc, agytypes.Result{Response: bad, Completion: agytypes.TurnCompletion{Stop: "end_turn"}}, repairTestConv(), func(_ context.Context, _ []media.PromptBlock, c *Conv) (agytypes.Result, *Conv, error) {
			return agytypes.Result{Response: good, Completion: agytypes.TurnCompletion{Stop: "end_turn"}}, c, nil
		})
		if err != nil || conv == nil || len(mixed) != 1 || got.Response != "Let me check\n" {
			t.Fatalf("replan failed: err=%v conv=%v mixed=%+v resp=%q", err, conv, mixed, got.Response)
		}
	})
}

func TestRecoveryRetryIdleAndBoundedReplay(t *testing.T) {
	if !boundedReplayMessages(false, []openai.Message{{Role: "user", Content: json.RawMessage(`"hello"`)}}) {
		t.Fatal("plain string messages should allow bounded replay")
	}
	if boundedReplayMessages(false, []openai.Message{{Role: "user", Content: json.RawMessage(`[{"type":"image_url"}]`)}}) {
		t.Fatal("multipart content should not allow unbounded replay when full prompt not built")
	}
	resetCalled := false
	r := &acpRecovery{timeout: 2 * time.Second, reset: func() bool { resetCalled = true; return true }}
	defer r.close()
	result := agytypes.Result{Completion: agytypes.TurnCompletion{Stop: "end_turn"}}
	if r.retryIdle(t.Context(), result, pluginabi.NewRetryableError("agy_timeout", "local stall", 504)) || resetCalled {
		t.Fatal("local timeout must not replay an unfinished prompt")
	}
	ready := r.retryIdle(t.Context(), result, ClassifyWarningReply(idleBanner))
	if !ready || !resetCalled {
		t.Fatalf("expected retryIdle to trigger reset, ready=%t resetCalled=%t", ready, resetCalled)
	}
}
