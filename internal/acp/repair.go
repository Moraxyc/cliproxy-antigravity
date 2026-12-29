package acp

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agy"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/media"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/openai"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

type repairRunner func(ctx context.Context, blocks []media.PromptBlock, conv *Conv) (agytypes.Result, *Conv, error)

func addUsage(usage *agytypes.Usage, next agytypes.Usage) {
	usage.InputTokens += next.InputTokens
	usage.OutputTokens += next.OutputTokens
	usage.ThinkingTokens += next.ThinkingTokens
	usage.CacheReadTokens += next.CacheReadTokens
	usage.TotalTokens += next.TotalTokens
}

func repairTurn(ctx context.Context, callbackID string, cfg config.Config, tools []json.RawMessage, allowEmpty bool, result agytypes.Result, conv *Conv, prepare func() bool, parkConv func(*Conv) bool, run repairRunner) (agytypes.Result, *Conv, error) {
	const note = "The previous turn ended without a reply to the client. Continue from the current state and provide the requested answer using the original response format. Do not repeat completed actions."
	for i := 0; allowEmpty && i < cfg.EmptyResponseRepairAttempts && result.CanContinueEmpty; i++ {
		if prepare != nil && !prepare() {
			break
		}
		if err := pluginabi.ContextErr(ctx); err != nil {
			closeConvSession(conv)
			if err == context.Canceled {
				return result, nil, ErrClientGone
			}
			return result, nil, agy.ClassifyError(err, "")
		}
		next, session, err := run(ctx, []media.PromptBlock{{"type": "text", "text": note}}, conv)
		usage := result.Usage
		usage.AddTurn(next.Usage)
		next.Usage = usage
		if err != nil {
			return next, session, err
		}
		result, conv = next, session
	}
	if len(tools) > 0 && cfg.ToolCallRepairAttempts > 0 {
		return repairToolCall(ctx, callbackID, cfg, tools, result, conv, prepare, parkConv, run)
	}
	return result, conv, nil
}

// repairToolCall keeps rejected output inside its ACP session. Correction turns
// are buffered entirely: neither malformed markup nor a prose apology can
// replace a client tool call.
func repairToolCall(ctx context.Context, callbackID string, cfg config.Config, tools []json.RawMessage, result agytypes.Result, conv *Conv, prepareRepair func() bool, parkConv func(*Conv) bool, run repairRunner) (agytypes.Result, *Conv, error) {
	var reason string
	var rejected error
	if result.NativeTools {
		reason = result.ClientCallError
		_, _, rejected = openai.ResultCalls(result, tools)
	} else {
		_, _, rejected = openai.DecodeToolReplyReason(result.Response, tools, &reason)
	}
	if rejected == nil {
		return result, conv, nil
	}
	report := func(attempt int, before, after string) {
		if result.NativeTools {
			pluginabi.HostLog(callbackID, "warn", fmt.Sprintf("ACP same-session tool repair attempt=%d before=%s after=%s", attempt, before, after), nil)
		}
	}
	if prepareRepair != nil && !prepareRepair() {
		report(0, reason, "skipped_text_emitted")
		return result, conv, nil
	}
	if !result.NativeTools && cfg.ACPRepairJSXSpaces && reason == "invalid_parameter_value" && ctx.Err() == nil {
		start := time.Now()
		if fixed, count := openai.RepairJSXReply(result.Response, tools); count > 0 {
			result.Response = fixed
			log.Printf("cliproxy-antigravity: local JSX repair parameters=%d elapsed_us=%d", count, time.Since(start).Microseconds())
			return result, conv, nil
		}
	}
	usage := result.Usage
	for attempt := 1; attempt <= cfg.ToolCallRepairAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			report(attempt-1, reason, "context_done")
			closeConvSession(conv)
			return result, nil, agy.ClassifyError(err, "")
		}
		note := fmt.Sprintf("Your previous client tool call was rejected (%s). No tool was executed. Return only the corrected call(s) for the same intended action, using the original function_calls wrapper and complete invoke and parameter tags. Use only declared tools and parameters, each parameter once, with values matching the declared types. Close each </parameter> before </invoke>. Stop immediately after </function_calls>. Do not simulate tool results, user turns, or add actions or explanations.", reason)
		if result.NativeTools {
			note = fmt.Sprintf("Your previous MCP call was rejected (%s). No tool was executed. Retry the intended client MCP call with the exact declared fields and types. Do not simulate calls in text.", reason)
		}
		blocks := []media.PromptBlock{{"type": "text", "text": note}}
		start := time.Now()
		before := reason
		report(attempt, before, "started")
		next, session, err := run(ctx, blocks, conv)
		if cfg.ACPCacheMetricsFile != "" {
			log.Printf("cliproxy-antigravity: ACP model repair attempt=%d elapsed_ms=%d failed=%t prompt_tokens=%d cached_tokens=%d output_tokens=%d", attempt, time.Since(start).Milliseconds(), err != nil, next.Usage.InputTokens, next.Usage.CacheReadTokens, next.Usage.OutputTokens)
		}
		if err != nil {
			report(attempt, before, "upstream_error")
			return next, session, err
		}
		conv = session
		usage.AddTurn(next.Usage)
		reason = "expected_tool_call"
		var valid bool
		if result.NativeTools {
			valid = next.NativeTools && next.ClientCallError == "" && len(next.ClientCalls) > 0
			if next.ClientCallError != "" {
				reason = next.ClientCallError
			}
		} else {
			_, valid, _ = openai.DecodeToolReplyReason(next.Response, tools, &reason)
		}
		if valid {
			report(attempt, before, "success")
			log.Printf("cliproxy-antigravity: repaired client tool call after %d attempt(s)", attempt)
			next.Usage = usage
			return next, conv, nil
		}
		report(attempt, before, reason)
	}
	log.Printf("cliproxy-antigravity: client tool repair exhausted after %d attempt(s)", cfg.ToolCallRepairAttempts)
	if parkConv == nil || !parkConv(conv) {
		closeConvSession(conv)
	}
	return agytypes.Result{ConversationID: result.ConversationID, Usage: usage}, nil, rejected
}
