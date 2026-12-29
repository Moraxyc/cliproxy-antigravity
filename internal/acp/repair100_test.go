package acp

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/media"
)

const badJSX = `<function_calls><invoke name="edit"><parameter name="change">{"text":"A{" "}B{" "}C"}</parameter></invoke></function_calls>`
const goodJSX = `<function_calls><invoke name="edit"><parameter name="change">{"text":"A{\" \"}B{\" \"}C"}</parameter></invoke></function_calls>`
const editToolSchema = `{"type":"function","function":{"name":"edit","parameters":{"type":"object","properties":{"change":{"type":"object","properties":{"text":{"type":"string"}}}}}}}`

func TestACPLocalRepairStopsBeforeModelAttempt(t *testing.T) {
	cfg := config.Default()
	cfg.ACPRepairJSXSpaces = true
	cfg.ToolCallRepairAttempts = 2
	tools := []json.RawMessage{json.RawMessage(editToolSchema)}
	runs := 0
	got, conv, err := repairToolCall(context.Background(), "", cfg, tools, agytypes.Result{Response: badJSX}, &Conv{}, nil, nil, func(ctx context.Context, blocks []media.PromptBlock, c *Conv) (agytypes.Result, *Conv, error) {
		runs++
		return agytypes.Result{}, c, nil
	})
	if err != nil || got.Response != goodJSX || runs != 0 || conv == nil {
		t.Fatalf("got response %q err %v runs %d", got.Response, err, runs)
	}
}

func TestJSXRepairOptIn(t *testing.T) {
	if config.Default().ACPRepairJSXSpaces {
		t.Fatal("local rewriting enabled by default")
	}
	if _, err := config.Parse([]byte("acp_repair_jsx_spaces: sometimes")); err == nil {
		t.Fatal("accepted invalid toggle")
	}
}
