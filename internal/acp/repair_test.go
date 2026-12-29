package acp

import (
	"context"
	"encoding/json"
	"log"
	"strings"
	"testing"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/media"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

const repairTestTool = `{"type":"function","function":{"name":"edit","parameters":{"properties":{"change":{"type":"object"}}}}}`
const repairTestMalformed = "<function_calls><invoke name=\"edit\"><parameter name=\"change\">{\"text\":\"line one\nline two\"}</parameter></invoke></function_calls>"
const repairTestGood = `<function_calls><invoke name="edit"><parameter name="change">{"text":"fixed"}</parameter></invoke></function_calls>`

func TestNativeRepairDiagnostics(t *testing.T) {
	var logs strings.Builder
	old := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(old)
	cfg := config.Default()
	cfg.ToolCallRepairAttempts = 2
	original := repairTestConv()
	attempts := 0
	_, _, err := repairToolCall(t.Context(), "", cfg, nil, agytypes.Result{NativeTools: true, ClientCallError: "unknown_client_tool"}, original, nil, nil, func(_ context.Context, _ []media.PromptBlock, c *Conv) (agytypes.Result, *Conv, error) {
		if c != original {
			t.Fatal("session changed")
		}
		attempts++
		if attempts == 1 {
			return agytypes.Result{NativeTools: true, ClientCallError: "missing_tool_call_id"}, c, nil
		}
		return agytypes.Result{NativeTools: true, ClientCalls: []agytypes.ClientCall{{ID: "private-id"}}}, c, nil
	})
	if err != nil || attempts != 2 || !strings.Contains(logs.String(), "attempt=1 before=unknown_client_tool after=missing_tool_call_id") || !strings.Contains(logs.String(), "attempt=2 before=missing_tool_call_id after=success") || strings.Contains(logs.String(), "private-id") {
		t.Fatal(err, logs.String())
	}
}
func repairTestConv() *Conv {
	dead := make(chan struct{})
	close(dead)
	return &Conv{client: &acpClient{dead: dead}, sessionID: "sess-initial"}
}

func TestRepairToolCall(t *testing.T) {
	tools := []json.RawMessage{json.RawMessage(repairTestTool)}
	cfg := config.Default()
	cfg.ToolCallRepairAttempts = 2
	usage := agytypes.Usage{InputTokens: 1, OutputTokens: 2, ThinkingTokens: 3, CacheReadTokens: 4, TotalTokens: 10}

	t.Run("same-session repair", func(t *testing.T) {
		var calls int
		var notes []string
		var convs []*Conv
		next := repairTestConv()
		next.sessionID = "sess-same"
		result, conv, err := repairToolCall(context.Background(), "", cfg, tools, agytypes.Result{Response: repairTestMalformed, Usage: usage, ConversationID: "c1"}, repairTestConv(), nil, nil, func(_ context.Context, blocks []media.PromptBlock, conv *Conv) (agytypes.Result, *Conv, error) {
			calls++
			convs = append(convs, conv)
			notes = append(notes, blocks[0]["text"].(string))
			return agytypes.Result{Response: repairTestGood, Usage: usage}, next, nil
		})
		if err != nil || result.Response != repairTestGood || calls != 1 {
			t.Fatalf("repair failed: calls=%d err=%v result=%q", calls, err, result.Response)
		}
		if conv != next || convs[0].sessionID != "sess-initial" {
			t.Fatal("repair did not continue the original session")
		}
		if result.Usage.InputTokens != 2 || result.Usage.OutputTokens != 4 || result.Usage.TotalTokens != 20 {
			t.Fatalf("usage not accumulated: %+v", result.Usage)
		}
		if reported := result.Usage.Reported(); reported.InputTokens != 1 || reported.OutputTokens != 2 || reported.TotalTokens != 10 {
			t.Fatalf("reported usage = %+v, want latest turn %+v", reported, usage)
		}
		if len(notes) != 1 || !strings.Contains(notes[0], "No tool was executed") || strings.Contains(notes[0], "line one") {
			t.Fatalf("unsafe repair note: %q", notes)
		}
	})

	t.Run("exhausted", func(t *testing.T) {
		var calls int
		result, conv, err := repairToolCall(context.Background(), "", cfg, tools, agytypes.Result{Response: repairTestMalformed, Usage: usage}, repairTestConv(), nil, nil, func(_ context.Context, _ []media.PromptBlock, conv *Conv) (agytypes.Result, *Conv, error) {
			calls++
			return agytypes.Result{Response: "not a correction", Usage: usage}, conv, nil
		})
		if calls != 2 || err == nil || pluginabi.AsError(err).Code != "invalid_tool_call" || pluginabi.AsError(err).HTTPStatus != 422 || conv != nil {
			t.Fatalf("expected exhausted 422 rejection: calls=%d conv=%v err=%v", calls, conv, err)
		}
		if result.Usage.TotalTokens != 30 {
			t.Fatalf("usage = %+v, want 30 total", result.Usage)
		}
	})

	t.Run("valid reply untouched", func(t *testing.T) {
		result, conv, err := repairToolCall(context.Background(), "", cfg, tools, agytypes.Result{Response: repairTestGood}, repairTestConv(), nil, nil, func(context.Context, []media.PromptBlock, *Conv) (agytypes.Result, *Conv, error) {
			t.Fatal("runner called for a valid reply")
			return agytypes.Result{}, nil, nil
		})
		if err != nil || result.Response != repairTestGood || conv == nil {
			t.Fatalf("valid reply changed: err=%v conv=%v", err, conv)
		}
	})

	t.Run("deadline", func(t *testing.T) {
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		_, conv, err := repairToolCall(ctx, "", cfg, tools, agytypes.Result{Response: repairTestMalformed}, repairTestConv(), nil, nil, func(context.Context, []media.PromptBlock, *Conv) (agytypes.Result, *Conv, error) {
			t.Fatal("runner called after deadline")
			return agytypes.Result{}, nil, nil
		})
		pe := pluginabi.AsError(err)
		if pe.Code != "agy_timeout" || pe.HTTPStatus != 504 || !pe.Retryable || conv != nil {
			t.Fatalf("unexpected timeout: %+v conv=%v", *pe, conv)
		}
	})
}
