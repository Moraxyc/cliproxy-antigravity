package acp

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"regexp"
	"strings"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agy"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/media"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/openai"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

type repairRunner func(ctx context.Context, blocks []media.PromptBlock, conv *Conv) (agytypes.Result, *Conv, error)

type xmlRecoveryContext struct {
	callbackID    string
	tools         []json.RawMessage
	messages      []openai.Message
	webSearch     bool
	hasTools      bool
	isStream      bool
	recovery      *acpRecovery
	prepareRepair func() bool
	parkConv      func(*Conv) bool
	setMixedCalls func([]openai.ToolCall)
}

func addUsage(usage *agytypes.Usage, next agytypes.Usage) {
	usage.InputTokens += next.InputTokens
	usage.OutputTokens += next.OutputTokens
	usage.ThinkingTokens += next.ThinkingTokens
	usage.CacheReadTokens += next.CacheReadTokens
	usage.TotalTokens += next.TotalTokens
}

func repairTurn(ctx context.Context, callbackID string, cfg config.Config, tools []json.RawMessage, allowEmpty bool, result agytypes.Result, conv *Conv, prepare func() bool, parkConv func(*Conv) bool, run repairRunner) (agytypes.Result, *Conv, error) {
	rc := &xmlRecoveryContext{
		callbackID:    callbackID,
		tools:         tools,
		hasTools:      len(tools) > 0,
		prepareRepair: prepare,
		parkConv:      parkConv,
	}
	return repairTurnWithRecovery(ctx, cfg, rc, allowEmpty, result, conv, run)
}

func repairTurnWithRecovery(ctx context.Context, cfg config.Config, rc *xmlRecoveryContext, allowEmpty bool, result agytypes.Result, conv *Conv, run repairRunner) (agytypes.Result, *Conv, error) {
	const note = "The previous turn ended without a reply to the client. Continue from the current state and provide the requested answer using the original response format. Do not repeat completed actions."
	uncommitted := rc.prepareRepair == nil || rc.prepareRepair()
	if uncommitted && allowEmpty && cfg.EmptyResponseRepairAttempts > 0 {
		for attempt := 1; attempt <= cfg.EmptyResponseRepairAttempts; attempt++ {
			canRetryEmpty := result.CanContinueEmpty || (rc.recovery != nil && strings.TrimSpace(result.Response) == "" && result.Completion.CanContinue() && !result.NativeTools)
			if !canRetryEmpty || strings.TrimSpace(result.Response) != "" {
				break
			}
			ctx = rc.recovery.begin(ctx)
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
			log.Printf("cliproxy-antigravity: ACP empty response continuation attempt=%d failed=%t empty=%t", attempt, err != nil, strings.TrimSpace(next.Response) == "")
			if err != nil {
				return next, session, err
			}
			result, conv = next, session
		}
	}
	if conv == nil || !rc.hasTools {
		return result, conv, nil
	}
	if result.NativeTools {
		if cfg.ToolCallRepairAttempts > 0 {
			return repairNativeToolCall(ctx, rc.callbackID, cfg, rc.tools, result, conv, uncommitted, rc.parkConv, run)
		}
		return result, conv, nil
	}
	if rc.isStream && needsMixedClassification(result.Response, rc.recovery != nil) {
		return confirmMixedACP(ctx, cfg, rc, result, conv, run)
	}
	if (uncommitted || lateInspectionEligible(result, rc.recovery != nil)) && cfg.ToolCallRepairAttempts > 0 {
		return recoverACPBatch(ctx, cfg, rc, result, conv, nil, run)
	}
	return result, conv, nil
}

// repairToolCall keeps rejected output inside its ACP session. Correction turns
// are buffered entirely: neither malformed markup nor a prose apology can
// replace a client tool call.
func repairToolCall(ctx context.Context, callbackID string, cfg config.Config, tools []json.RawMessage, result agytypes.Result, conv *Conv, prepareRepair func() bool, parkConv func(*Conv) bool, run repairRunner) (agytypes.Result, *Conv, error) {
	uncommitted := prepareRepair == nil || prepareRepair()
	if result.NativeTools {
		return repairNativeToolCall(ctx, callbackID, cfg, tools, result, conv, uncommitted, parkConv, run)
	}
	if !uncommitted {
		return result, conv, nil
	}
	rc := &xmlRecoveryContext{
		callbackID: callbackID,
		tools:      tools,
		hasTools:   len(tools) > 0,
		parkConv:   parkConv,
	}
	return recoverACPBatch(ctx, cfg, rc, result, conv, nil, run)
}

func repairNativeToolCall(ctx context.Context, callbackID string, cfg config.Config, tools []json.RawMessage, result agytypes.Result, conv *Conv, uncommitted bool, parkConv func(*Conv) bool, run repairRunner) (agytypes.Result, *Conv, error) {
	reason := result.ClientCallError
	_, _, rejected := openai.ResultCalls(result, tools)
	if rejected == nil {
		return result, conv, nil
	}
	report := func(attempt int, before, after string) {
		pluginabi.HostLog(callbackID, "warn", fmt.Sprintf("ACP same-session tool repair attempt=%d before=%s after=%s", attempt, before, after), nil)
	}
	if !uncommitted {
		report(0, reason, "skipped_text_emitted")
		return result, conv, nil
	}
	usage := result.Usage
	for attempt := 1; attempt <= cfg.ToolCallRepairAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			report(attempt-1, reason, "context_done")
			closeConvSession(conv)
			return result, nil, agy.ClassifyError(err, "")
		}
		note := fmt.Sprintf("Your previous MCP call was rejected (%s). No tool was executed. Retry the intended client MCP call with the exact declared fields and types. Do not simulate calls in text.", reason)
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
		valid := next.NativeTools && next.ClientCallError == "" && len(next.ClientCalls) > 0
		if next.ClientCallError != "" {
			reason = next.ClientCallError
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
	releaseRejected(parkConv, conv)
	return agytypes.Result{ConversationID: result.ConversationID, Usage: usage}, nil, rejected
}

func releaseRejected(parkConv func(*Conv) bool, conv *Conv) {
	if conv == nil {
		return
	}
	if parkConv != nil && parkConv(conv) {
		return
	}
	closeConvSession(conv)
}

func toolFailureSignature(reason string, position int, schema bool) string {
	if reason == "" {
		return ""
	}
	if schema {
		return fmt.Sprintf("schema:%s:%d", reason, position)
	}
	return fmt.Sprintf("%s:%d", reason, position)
}

// Without a trustworthy reference batch, a regenerated action cannot be
// verified. Allow one buffered answer from existing evidence, never tools.
func continueRejectedACP(ctx context.Context, cfg config.Config, rc *xmlRecoveryContext, result agytypes.Result, conv *Conv, prefix string, run repairRunner) (agytypes.Result, *Conv, error) {
	const note = `No tool was executed from the malformed batch. This was a formatting failure, not a permission denial. Preserve all actual permissions and restrictions. This is a non-interactive handoff. Return only JSON: {"status":"blocked","findings":["verified fact","work remaining"]}. Use status "complete" only if the original assignment is already complete from existing evidence. Write one declarative finding per item in the original language, keeping quoted examples intact. Do not address the user, ask questions, seek permission, execute actions, include tool markup or claim unperformed work. If there are no verified findings, use an empty array and status "blocked".`
	ctx = rc.recovery.begin(ctx)
	next, session, err := run(ctx, []media.PromptBlock{{"type": "text", "text": note}}, conv)
	usage := result.Usage
	usage.AddTurn(next.Usage)
	next.Usage = usage
	if err != nil {
		return next, session, err
	}
	answer := strings.TrimSpace(next.Response)
	if !next.Completion.CanContinue() || strings.TrimSpace(prefix) == answer || !isContinuationAnswer(answer) {
		releaseRejected(rc.parkConv, session)
		return agytypes.Result{Usage: next.Usage}, nil, openai.InvalidToolCallError()
	}
	answer = renderHandoff(answer)
	if answer == "" || answer == strings.TrimSpace(prefix) {
		releaseRejected(rc.parkConv, session)
		return agytypes.Result{Usage: next.Usage}, nil, openai.InvalidToolCallError()
	}
	if strings.TrimSpace(prefix) != "" && !strings.HasSuffix(prefix, "\n") {
		prefix += "\n"
	}
	next.Response = prefix + answer
	if rc.recovery != nil {
		rc.recovery.continued = true
	}
	log.Printf("cliproxy-antigravity: ACP text-only continuation blocked=%t", strings.HasPrefix(strings.ToLower(answer), "blocked:"))
	return next, session, nil
}

// Render only declared findings, never free-form fallback prose or extra
// fields such as requests for approval. Normal assistant output bypasses this.
func renderHandoff(raw string) string {
	const blocked = "Blocked: the rejected batch was not sent. The caller must reassess the unfinished work under the original permissions."
	var report struct {
		Status   string   `json:"status"`
		Findings []string `json:"findings"`
	}
	if json.Unmarshal([]byte(raw), &report) != nil || (report.Status != "complete" && report.Status != "blocked") {
		return blocked
	}
	var retained []string
	for _, fact := range report.Findings {
		fact = strings.TrimSpace(fact)
		if fact == "" {
			continue
		}
		if !isContinuationAnswer(fact) {
			return ""
		}
		if cut := handoffRequestStart(fact); cut >= 0 {
			report.Status = "blocked"
			fact = strings.TrimSpace(fact[:cut])
		}
		if fact != "" {
			retained = append(retained, fact)
		}
	}
	if len(retained) == 0 {
		return blocked
	}
	answer := strings.Join(retained, "\n")
	if report.Status == "blocked" {
		return "Blocked: " + answer
	}
	return answer
}

// Defense in depth for requests incorrectly put in a findings item. Mask
// quoted literals without moving byte offsets, then retain preceding facts.
var handoffLiteral = regexp.MustCompile("`[^`\\n]*`|\"[^\"\\n]*\"|“[^”\\n]*”|‘[^’\\n]*’|«[^»\\n]*»")
var handoffURL = regexp.MustCompile(`(?i)\b(?:https?://|www\.)[^\s"'<>]*[A-Za-z0-9/_#=&%+~-]`)
var handoffOptionalChain = regexp.MustCompile(`\b[A-Za-z_$][A-Za-z0-9_$]*\?\.[A-Za-z0-9_$]+`)
var handoffRequestPattern = regexp.MustCompile(`(?i)[?？؟]|\b(?:please\s+(?:allow|approve|authori[sz]e|confirm|permit|reply|let me|grant|retry|provide|send)|(?:need|require|await|waiting for)\s+(?:your|user)\s+(?:permission|approval|authori[sz]ation|confirmation|reply|input)|(?:once|when|if) you (?:give|approve|confirm|allow|send|provide)|(?:can|could|would|will) you (?:send|provide|approve|confirm|allow|let|grant)|(?:can|may|should) I (?:continue|proceed|retry|run)|(?:mohon|tolong) (?:izin|konfirmasi|kirim|setujui)|boleh saya)\b|请(?:确认|允许|批准)`)

func maskHandoffSpans(s string, re *regexp.Regexp) string {
	return re.ReplaceAllStringFunc(s, func(m string) string { return strings.Repeat(" ", len(m)) })
}

func handoffRequestStart(fact string) int {
	plain := handoffLiteral.ReplaceAllStringFunc(fact, func(s string) string { return strings.Repeat(" ", len(s)) })
	plain = maskHandoffSpans(plain, handoffURL)
	plain = maskHandoffSpans(plain, handoffOptionalChain)
	loc := handoffRequestPattern.FindStringIndex(plain)
	if loc == nil {
		return -1
	}
	start := 0
	for i, r := range plain[:loc[0]] {
		switch r {
		case '\n', '。', '！', '；', ';':
			start = i + len(string(r))
		case '.', '!':
			if i+1 < len(plain) && strings.ContainsRune(" \t\r\n", rune(plain[i+1])) {
				start = i + 1
			}
		}
	}
	return start
}

func isContinuationAnswer(answer string) bool {
	lower := strings.ToLower(answer)
	switch lower {
	case "", "stop", "text":
		return false
	}
	for _, marker := range []string{"invalid client tool call", "invalid_tool_call", "<function_calls", "</function_calls", "```tool_calls", "<invoke", "<parameter", "</invoke", "</parameter", "--- message", "<user_request>"} {
		if strings.Contains(lower, marker) {
			return false
		}
	}
	return !openai.SimulatedToolTurn(answer)
}

// With an expected batch, corrections must match the original mixed reply
// exactly. Without one, only a rejected leading tool attempt enters recovery.
func recoverACPBatch(ctx context.Context, cfg config.Config, rc *xmlRecoveryContext, result agytypes.Result, conv *Conv, expected []openai.ToolCall, run repairRunner) (agytypes.Result, *Conv, error) {
	tools := rc.tools
	var reason string
	var position int
	calls, valid, rejected := openai.DecodeToolFrame(result.Response, tools, &reason, &position)
	schemaRejected := false
	if expected != nil {
		reason, rejected = "confirmation", openai.InvalidToolCallError()
	} else if valid && rc.recovery != nil {
		if schemaReason, pos := openai.SchemaRejectionAt(calls, tools); schemaReason != "" {
			reason, position = schemaReason, pos
			rejected = openai.InvalidToolCallError()
			schemaRejected = true
		}
	}
	if rejected == nil {
		return result, conv, nil
	}
	// Native activity means earlier client actions may already be visible. Never
	// regenerate or locally repair this batch; only one fresh inspection is safe.
	if expected == nil && lateInspectionEligible(result, rc.recovery != nil) {
		if !rc.webSearch && isReplanCandidate(result.Response) {
			if allowed := replanTools(tools); len(allowed) > 0 {
				return replanMixedACP(ctx, cfg, rc, result, conv, "", allowed, run)
			}
		}
		releaseRejected(rc.parkConv, conv)
		return agytypes.Result{ConversationID: result.ConversationID, Usage: result.Usage}, nil, rejected
	}
	localRepair := result.Completion.CanContinue()
	if localRepair && cfg.ACPRepairJSXSpaces && reason == "invalid_parameter_value" && ctx.Err() == nil {
		start := time.Now()
		if fixed, count := openai.RepairJSXReply(result.Response, tools); count > 0 {
			fixedCalls, _ := openai.ParseToolCalls(fixed, tools)
			if rc.recovery == nil || openai.SchemaRejection(fixedCalls, tools) == "" {
				result.Response = fixed
				log.Printf("cliproxy-antigravity: local JSX repair parameters=%d elapsed_us=%d", count, time.Since(start).Microseconds())
				return result, conv, nil
			}
		}
	}
	if localRepair && cfg.ACPRepairParameterTags && expected == nil && ctx.Err() == nil {
		start := time.Now()
		if fixed, count := openai.RepairParameterTags(result.Response, tools); count > 0 {
			fixedCalls, ok := openai.ParseToolCalls(fixed, tools)
			if ok && len(fixedCalls) == strings.Count(fixed, "<invoke ") && (rc.recovery == nil || openai.SchemaRejection(fixedCalls, tools) == "") {
				result.Response = fixed
				log.Printf("cliproxy-antigravity: local parameter tag repair fixes=%d reason=%s elapsed_us=%d", count, reason, time.Since(start).Microseconds())
				return result, conv, nil
			}
		}
	}
	if expected == nil && rc.recovery != nil && !rc.webSearch && (localRepair || lateInspectionEligible(result, rc.recovery != nil)) && malformedBatchNeedsReplan(result.Response) {
		if allowed := replanTools(tools); len(allowed) > 0 {
			return replanMixedACP(ctx, cfg, rc, result, conv, "", allowed, run)
		}
	}
	usage := result.Usage
	previous := result
	retryable := true
	immediate := cfg.ToolCallRepairAttempts
	if expected != nil && rc.recovery == nil {
		immediate = 1
	}
	attempts := 0
	confirmMismatch := false
	stalled := false
	lastFailure := ""
	markFailure := func(reason string, position int, schema bool) {
		signature := toolFailureSignature(reason, position, schema)
		if signature == "" {
			stalled, lastFailure = false, ""
			return
		}
		if signature == lastFailure {
			if !stalled && attempts >= immediate {
				log.Printf("cliproxy-antigravity: ACP tool repair stalled reason=%s", reason)
			}
			stalled = true
		} else {
			stalled = false
		}
		lastFailure = signature
	}
	if rejected != nil {
		markFailure(reason, position, schemaRejected)
	}
	for {
		attempt := attempts + 1
		if !rc.recovery.permitCorrection(previous, reason, retryable, attempt, immediate, rc.webSearch) {
			break
		}
		if attempt > immediate && expected == nil && rc.recovery != nil && !rc.webSearch && isReplanCandidate(result.Response) && isReplanCandidate(previous.Response) {
			if allowed := replanTools(tools); len(allowed) > 0 {
				return replanMixedACP(ctx, cfg, rc, previous, conv, "", allowed, run)
			}
		}
		extended := attempt - immediate
		if extended > 0 {
			if err := rc.recovery.waitForRepair(extended); err != nil {
				if err == ErrClientGone {
					closeConvSession(conv)
					return agytypes.Result{Usage: usage}, nil, err
				}
				break
			}
		}
		ctx = rc.recovery.begin(ctx)
		if err := ctx.Err(); err != nil {
			closeConvSession(conv)
			if err == context.Canceled && rc.recovery != nil {
				return result, nil, ErrClientGone
			}
			return result, nil, agy.ClassifyError(err, "")
		}
		note := fmt.Sprintf("Your previous client tool call was rejected (%s). No tool was executed. Return only the corrected call(s) for the same intended action, using the original function_calls wrapper and complete invoke and parameter tags. Use only declared tools and parameters, each parameter once, with values matching the declared types. Close each </parameter> before </invoke>. Stop immediately after </function_calls>. Do not simulate tool results, user turns, or add actions or explanations.", reason)
		if reason == "invalid_parameter_tag" {
			note += ` Inside each invoke use only <parameter name="declared_name">value</parameter> elements. Replace declared_name with the exact argument name. No commas, extra attributes, Markdown, or text between tags. Close each invoke with </invoke>.`
			if attempt > 1 {
				note += ` Rebuild the whole batch from scratch with one tag per line, preserving every action, argument value and call order. Check all closing tags before responding.`
			}
		}
		if rc.recovery != nil && attempt > 1 {
			switch reason {
			case "invalid_parameter_value", "invalid_unclosed_parameter_value":
				note += ` Re-encode object and array arguments as strict JSON. Inside JSON strings escape quotes, backslashes and line breaks. Keep plain string parameters literal.`
			case "unclosed_wrapper", "invalid_invoke", "expected_tool_call":
				note += ` Reconstruct the complete original batch: one <function_calls> wrapper, each <invoke name="tool_name"> closed with </invoke>, then </function_calls>. Stop immediately after the closing wrapper.`
			}
		}
		if extended > 0 {
			note = `No tool was executed. Reconstruct the complete batch from the original request, not the rejected markup. Preserve the exact actions, order, argument names and values. Do not execute anything locally. Return only the corrected batch. If unsure, reply STOP.`
			if extended%2 == 1 {
				note += ` Use this structure with actual declared names and values: <function_calls><invoke name="tool_name"><parameter name="argument_name">value</parameter></invoke></function_calls>. Repeat parameter elements for arguments and invoke elements for calls. No punctuation between elements.`
			} else {
				note += ` Check the nesting from inside out: close each parameter before the next, each invoke before the next, and the single function_calls wrapper last. Use double-quoted name attributes only. Use literal strings and strict JSON for arrays and objects.`
			}
			log.Printf("cliproxy-antigravity: ACP extended tool repair round=%d reason=%s", extended, reason)
		}
		if rc.recovery != nil {
			switch reason {
			case "unknown_tool", "undeclared_parameter", "missing_required_parameter", "invalid_parameter_type", "duplicate_parameter":
				note += ` Check every call against the original tool declarations. Include all required arguments, use exact declared names and types, and provide each key once. Do not guess missing values. If unsure reply STOP.`
			}
		}
		if expected != nil {
			if confirmMismatch {
				note = `No tool was executed. Your previous reply changed an argument value compared with the trailing block in your original response. Reply only TEXT if that trailing block was an example, quotation, or transcript, if you are unsure, or if you now want different actions. Only if you still request the exact original trailing block to execute now, unchanged, reply with only YES. Do not return tool markup in this reply.`
			} else {
				note = `No tool was executed. Was the trailing block in your original response a request to the client to perform actions now? For examples, quotations, transcripts, or any uncertainty, reply only TEXT. Only if requesting execution now, return one <function_calls> wrapper containing every original invoke exactly once, followed by one </function_calls>. No repeated wrappers or prose. Use complete parameter tags and preserve every name, value and the original order.`
			}
		}
		if rc.recovery != nil {
			note += ` This is a format check, not a permission denial. Do not ask the user to reply or approve a retry. Respect all actual restrictions and leave authorization to the client.`
		}
		attempts = attempt
		blocks := []media.PromptBlock{{"type": "text", "text": note}}
		start := time.Now()
		next, session, err := run(ctx, blocks, conv)
		if cfg.ACPCacheMetricsFile != "" {
			log.Printf("cliproxy-antigravity: ACP model repair attempt=%d elapsed_ms=%d failed=%t prompt_tokens=%d cached_tokens=%d output_tokens=%d", attempt, time.Since(start).Milliseconds(), err != nil, next.Usage.InputTokens, next.Usage.CacheReadTokens, next.Usage.OutputTokens)
		}
		if err != nil {
			if rc.recovery != nil {
				usage.AddTurn(next.Usage)
				next.Usage = usage
			}
			return next, session, err
		}
		conv = session
		usage.AddTurn(next.Usage)
		next.Usage = usage
		previous = next
		if confirmMismatch {
			if !next.Completion.CanContinue() {
				break
			}
			if strings.EqualFold(strings.TrimSpace(next.Response), "YES") {
				if duplicateRepairCalls(expected) || openai.SchemaRejection(expected, tools) != "" {
					break
				}
				next.ConfirmedReference = true
				log.Printf("cliproxy-antigravity: ACP confirmation accepted original batch after value mismatch calls=%d", len(expected))
				return next, conv, nil
			}
			if len(confirmedInvokeBatch(strings.TrimSpace(next.Response), tools, expected)) > 0 {
				log.Printf("cliproxy-antigravity: ACP confirmation reproduced original batch after value mismatch calls=%d", len(expected))
				return next, conv, nil
			}
			log.Print("cliproxy-antigravity: ACP confirmation value mismatch not affirmed")
			break
		}
		if expected != nil && strings.TrimSpace(next.Response) == "TEXT" && next.Completion.CanContinue() {
			break
		}
		reason = "expected_tool_call"
		position = 0
		calls, valid, err = openai.DecodeToolFrame(next.Response, tools, &reason, &position)
		if err == nil {
			position = 0
		}
		if !valid && expected != nil && next.Completion.CanContinue() && rc.recovery != nil && cfg.ACPRepairParameterTags && !rc.webSearch {
			if fixed, echoed := normalizedMixedTags(next.Response, tools); len(echoed) > 0 {
				if !sameMixedBatch(expected, echoed) {
					break
				}
				next.Response = fixed
				calls, valid, err = echoed, true, nil
			}
		}
		if !valid && expected != nil && next.Completion.CanContinue() {
			if echoed := checkedBatch(strings.TrimSpace(next.Response), tools, true, false); len(echoed) > 0 {
				log.Printf("cliproxy-antigravity: confirmation repeated reference parameter tags calls=%d", len(echoed))
				calls, valid, err = echoed, true, nil
			}
		}
		retryable = err != nil
		if err != nil {
			markFailure(reason, position, false)
		}
		if valid && rc.recovery != nil {
			if schemaReason, pos := openai.SchemaRejectionAt(calls, tools); schemaReason != "" {
				reason, position = schemaReason, pos
				markFailure(reason, position, true)
				retryable = true
				continue
			}
		}
		if valid {
			if expected != nil {
				if !next.Completion.CanContinue() {
					break
				}
				if !sameMixedBatch(expected, calls) {
					if rc.recovery == nil || rc.recovery.timeout <= 0 || rc.webSearch {
						break
					}
					confirmMismatch = true
					retryable = true
					reason = "confirmation"
					continue
				}
			}
			if rc.recovery != nil && (!next.Completion.CanContinue() || duplicateRepairCalls(calls)) {
				log.Print("cliproxy-antigravity: rejected ambiguous extended tool correction")
				break
			}
			log.Printf("cliproxy-antigravity: repaired client tool call after %d attempt(s)", attempt)
			next.Usage = usage
			return next, conv, nil
		}
	}
	log.Printf("cliproxy-antigravity: client tool repair exhausted after %d attempt(s)", attempts)
	releaseRejected(rc.parkConv, conv)
	return agytypes.Result{ConversationID: result.ConversationID, Usage: usage}, nil, rejected
}

// Fresh call IDs cannot distinguish an accidental repeated action. Reject
// the entire extended correction rather than silently dropping one call.
func duplicateRepairCalls(calls []openai.ToolCall) bool {
	seen := make(map[openai.FunctionCallDesc]bool, len(calls))
	for _, call := range calls {
		key := call.Function
		key.Arguments = openai.CompactJSON(key.Arguments)
		if seen[key] {
			return true
		}
		seen[key] = true
	}
	return false
}
