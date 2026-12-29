package acp

import (
	"context"
	"encoding/json"
	"log"
	"slices"
	"strings"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/media"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/openai"
)

// Tool argument values are arbitrary data, such as source files that define
// this protocol themselves. Transcript markers inside them are content, not a
// simulated turn.
func simulatedTurnMarker(text string) bool {
	return strings.Contains(text, "--- message") || strings.Contains(text, "<USER_REQUEST>")
}

func parameterOpenIndex(frame string) int {
	for start := 0; ; {
		i := strings.Index(frame[start:], "<parameter")
		if i < 0 {
			return -1
		}
		at := start + i
		after := at + len("<parameter")
		if after == len(frame) || strings.ContainsRune(" \t\r\n>", rune(frame[after])) {
			return at
		}
		start = after
	}
}

// parameterValueEnd mirrors ParseInvokeBatch: a parameter value ends at the
// first closing tag or at the next structural parameter opening. Do not mask
// across an explicit close, so transcript markers after it remain visible.
func parameterValueEnd(body string) int {
	closeAt := strings.Index(body, "</parameter>")
	openAt := parameterOpenIndex(body)
	switch {
	case openAt >= 0 && (closeAt < 0 || openAt < closeAt):
		return openAt
	case closeAt >= 0:
		return closeAt + len("</parameter>")
	default:
		return -1
	}
}

func hasSimulatedTurnMarker(frame string) bool {
	for {
		open := parameterOpenIndex(frame)
		if open < 0 {
			return simulatedTurnMarker(frame)
		}
		if simulatedTurnMarker(frame[:open]) {
			return true
		}
		body := frame[open+len("<parameter"):]
		end := parameterValueEnd(body)
		if end < 0 {
			return simulatedTurnMarker(frame[open:])
		}
		frame = body[end:]
	}
}

// Recognition is deliberately weaker than validation: an unknown inner tag
// can trigger a new inspection, but the discarded frame is never dispatched.
func isReplanCandidate(frame string) bool {
	body, ok := strings.CutPrefix(strings.TrimSpace(frame), "<function_calls>")
	if !ok || hasSimulatedTurnMarker(body) {
		return false
	}
	const closeTag = "</function_calls>"
	if end := strings.LastIndex(body, closeTag); end >= 0 {
		tail := strings.TrimSpace(body[end+len(closeTag):])
		if tail != "" && !strings.HasPrefix(tail, "<") {
			return false
		}
	}
	body = strings.TrimSpace(body)
	return strings.HasPrefix(body, "<") && !strings.HasPrefix(body, "</")
}

// Recognize a failed correction without accepting its contents. In particular,
// stripping progress or a fence here must never make a call executable.
func retryableInspectionFrame(frame string) bool {
	if hasSimulatedTurnMarker(frame) {
		return false
	}
	i := openai.ToolBoundary(frame)
	if i < 0 {
		return false
	}
	candidate := frame[i:]
	if isReplanCandidate(candidate) {
		return true
	}
	wrappers := openai.ToolCallWrappers()
	for _, wrapper := range wrappers[1:] {
		body, ok := strings.CutPrefix(candidate, wrapper.Open)
		if !ok {
			continue
		}
		if end := strings.Index(body, wrapper.Close); end >= 0 {
			if strings.TrimSpace(body[end+len(wrapper.Close):]) != "" {
				return false
			}
			body = body[:end]
		}
		return isReplanCandidate("<function_calls>" + body)
	}
	return false
}

// Large malformed batches are brittle to regenerate byte-for-byte. Discard
// rather than repeatedly asking the model to reconstruct every action.
func malformedBatchNeedsReplan(frame string) bool {
	return isReplanCandidate(frame) && strings.Count(frame, "<invoke ") > 8
}

func replanTools(tools []json.RawMessage) []string {
	var allowed []string
	for _, name := range openai.ToolNamesFromSpecs(tools) {
		switch name {
		case "read_file", "search_files", "web_search", "web_extract", "skills_list", "skill_view", "find_path", "grep", "list_directory", "diagnostics":
			allowed = append(allowed, name)
		}
	}
	return allowed
}

func replanMixedACP(ctx context.Context, cfg config.Config, rc *xmlRecoveryContext, result agytypes.Result, conv *Conv, prefix string, allowed []string, run repairRunner) (agytypes.Result, *Conv, error) {
	const instruction = `No tool was executed from the discarded batch. This is a formatting failure, not a permission denial. Continue the original assignment under all its restrictions. Choose one next action independently from the original task and prior results. Use only the allowed read-only tools to inspect authorized workspace, reference, or web state; never write, execute commands, delegate, or repeat a completed or denied action. Do not use local tools or ask for approval. Return only one complete <function_calls> block with one <invoke> and explicit <parameter name="key">value</parameter> elements. No prose, examples, or simulated results. If no safe read-only action remains, reply STOP. Allowed client tools: `
	ctx = rc.recovery.begin(ctx)
	base := instruction + strings.Join(allowed, ", ")
	note := base
	for attempt := 1; ; attempt++ {
		if round := attempt - cfg.ToolCallRepairAttempts; round > 0 {
			if err := rc.recovery.waitForRepair(round); err != nil {
				if err == ErrClientGone {
					closeConvSession(conv)
					return result, nil, err
				}
				break
			}
		}
		if ctx.Err() != nil {
			break
		}
		next, session, err := run(ctx, []media.PromptBlock{{"type": "text", "text": note}}, conv)
		usage := result.Usage
		usage.AddTurn(next.Usage)
		next.Usage = usage
		if err != nil {
			return next, session, err
		}
		result, conv = next, session
		if !next.Completion.CanContinue() {
			break
		}
		frame := strings.TrimSpace(next.Response)
		calls := checkedInvokeBatch(frame, rc.tools, false)
		retry := false
		hint := "Return only the XML wrapper, without progress text or Markdown fences. Check every name and closing tag."
		if len(calls) == 0 {
			retry = retryableInspectionFrame(frame)
		} else {
			// Inspect the entire batch before deciding to retry its shape. Never
			// select a subset of a batch, or retry a prohibited or repeated action.
			unsafe := duplicateRepairCalls(calls)
			for _, call := range calls {
				if !slices.Contains(allowed, call.Function.Name) || alreadyRequested(rc.messages, call) {
					unsafe = true
					break
				}
			}
			if unsafe {
				break
			}
			switch {
			case len(calls) > 1:
				hint = "The last batch contained multiple inspections. Choose only one and wait for its result."
			case openai.SchemaRejection(calls, rc.tools) != "":
				hint = "Include all required arguments with their declared types. Never guess missing values."
			default:
				if rc.setMixedCalls != nil {
					rc.setMixedCalls(calls)
				}
				result.Response = prefix
				log.Printf("cliproxy-antigravity: ACP replanned one inspection attempt=%d", attempt)
				return result, conv, nil
			}
			retry = true
		}
		if !rc.recovery.permitCorrection(next, "", retry, attempt+1, cfg.ToolCallRepairAttempts, false) {
			break
		}
		note = base + ". " + hint
	}
	releaseRejected(rc.parkConv, conv)
	log.Print("cliproxy-antigravity: ACP inspection replan stopped without dispatch")
	return agytypes.Result{Usage: result.Usage}, nil, openai.InvalidToolCallError()
}

func alreadyRequested(history []openai.Message, call openai.ToolCall) bool {
	key := call.Function.Name + "(" + openai.CompactJSON(call.Function.Arguments) + ")"
	for _, msg := range history {
		if openai.CanonRole(msg.Role) == "assistant" && slices.Contains(canonToolCalls(msg.ToolCalls), key) {
			return true
		}
	}
	return false
}
