package acp

import (
	"context"
	"encoding/json"
	"fmt"
	"log"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agy"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/media"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/openai"
)

type repairRunner func(ctx context.Context, blocks []media.PromptBlock, conv *Conv) (agytypes.Result, *Conv, error)

// repairToolCall keeps rejected output inside its ACP session. Correction turns
// are buffered entirely: neither malformed markup nor a prose apology can
// replace a client tool call.
func repairToolCall(ctx context.Context, cfg config.Config, tools []json.RawMessage, result agytypes.Result, conv *Conv, run repairRunner) (agytypes.Result, *Conv, error) {
	var reason string
	_, _, rejected := openai.DecodeToolReplyReason(result.Response, tools, &reason)
	if rejected == nil {
		return result, conv, nil
	}
	usage := result.Usage
	for attempt := 1; attempt <= cfg.ToolCallRepairAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			closeConvSession(conv)
			return result, nil, agy.ClassifyError(err, "")
		}
		note := fmt.Sprintf("Your previous client tool call was rejected (%s). No tool was executed. Return only the corrected call(s) for the same intended action, using the original function_calls wrapper and complete invoke and parameter tags. Use only declared tools and parameters, each parameter once, with values matching the declared types. Do not add actions or explanations.", reason)
		blocks := []media.PromptBlock{{"type": "text", "text": note}}
		next, session, err := run(ctx, blocks, conv)
		if err != nil {
			return next, session, err
		}
		conv = session
		usage.InputTokens += next.Usage.InputTokens
		usage.OutputTokens += next.Usage.OutputTokens
		usage.ThinkingTokens += next.Usage.ThinkingTokens
		usage.CacheReadTokens += next.Usage.CacheReadTokens
		usage.TotalTokens += next.Usage.TotalTokens
		reason = "expected_tool_call"
		if _, valid, _ := openai.DecodeToolReplyReason(next.Response, tools, &reason); valid {
			log.Printf("cliproxy-antigravity: repaired client tool call after %d attempt(s)", attempt)
			next.Usage = usage
			return next, conv, nil
		}
	}
	log.Printf("cliproxy-antigravity: client tool repair exhausted after %d attempt(s)", cfg.ToolCallRepairAttempts)
	closeConvSession(conv)
	return agytypes.Result{ConversationID: result.ConversationID, Usage: usage}, nil, rejected
}
