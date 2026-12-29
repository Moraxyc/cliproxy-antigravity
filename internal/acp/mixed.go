package acp

import (
	"context"
	"encoding/json"
	"log"
	"regexp"
	"strings"
	"unicode"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/openai"
)

// Leading single wrappers still use the normal validator and repair path.
// Repeated wrappers need an ordered reference batch, even without prose.
func needsACPClassification(text string) bool {
	if openai.ToolCallPrefixState(text) != openai.ToolPrefixMatch {
		return true
	}
	trimmed := strings.TrimSpace(text)
	if !strings.HasPrefix(trimmed, "<function_calls>") {
		return !strings.HasPrefix(strings.TrimSpace(strings.TrimPrefix(trimmed, "```tool_calls")), "<invoke ")
	}
	body := strings.TrimSpace(strings.TrimPrefix(trimmed, "<function_calls>"))
	if end := strings.LastIndex(body, "</function_calls>"); end >= 0 && openai.SimulatedToolTurn(body[end+len("</function_calls>"):]) {
		return false
	}
	if !strings.HasPrefix(body, "<invoke ") {
		return true
	}
	// Ignore wrapper strings inside parameter values, including documentation
	// a client tool is being asked to write.
	for {
		i := strings.Index(body, "<function_calls>")
		if i < 0 {
			return false
		}
		before := body[:i]
		if strings.LastIndex(before, "<parameter") <= strings.LastIndex(before, "</parameter>") {
			return true
		}
		_, rest, ok := strings.Cut(body[i:], "</parameter>")
		if !ok {
			return false
		}
		body = rest
	}
}

// Mixed prose/tool classification is opt-in with stream recovery. Without it,
// only direct leading tool markup keeps the prior rejection path; prose and
// quoted examples remain ordinary text.
func needsMixedClassification(text string, recoveryEnabled bool) bool {
	if !needsACPClassification(text) {
		return false
	}
	if recoveryEnabled {
		return true
	}
	trimmed := strings.TrimSpace(text)
	return strings.HasPrefix(trimmed, "<function_calls>") ||
		startsInvocationTag(trimmed) ||
		startsToolFence(trimmed)
}

func startsInvocationTag(trimmed string) bool {
	const tag = "<invoke"
	if !strings.HasPrefix(trimmed, tag) {
		return false
	}
	rest := trimmed[len(tag):]
	return rest == "" || strings.ContainsRune(" \t\r\n>/_", rune(rest[0]))
}

func startsToolFence(trimmed string) bool {
	const tag = "```tool_calls"
	if !strings.HasPrefix(trimmed, tag) {
		return false
	}
	rest := trimmed[len(tag):]
	return rest == "" || strings.HasPrefix(rest, "\n") || strings.HasPrefix(rest, "\r")
}

// Reasoning is not a tool transport. Hold at most a partial marker, then
// suppress the rest of that channel if the model starts a tool frame there.
type acpReasoningGuard struct {
	pending string
	held    bool
}

func (g *acpReasoningGuard) visible(chunk string) string {
	if g.held {
		return ""
	}
	text := g.pending + chunk
	end := openai.MixedTextEnd(text, 0)
	g.pending = ""
	if end < len(text) {
		for _, marker := range openai.ACPMarkers {
			if strings.HasPrefix(marker, text[end:]) {
				g.pending = strings.Clone(text[end:])
				return text[:end]
			}
		}
		g.held = true
	}
	return text[:end]
}

// drain releases ordinary pending reasoning when the thought channel ends.
// A held frame start is deliberately suppressed.
func (g *acpReasoningGuard) drain() string {
	if g.held {
		return ""
	}
	text := g.pending
	g.pending = ""
	return text
}

func canRepairLeadingFrame(prefix, block string, result agytypes.Result, rc *xmlRecoveryContext, lateInspection, stagedOnly bool) bool {
	return !lateInspection && !stagedOnly && result.Completion.CanContinue() &&
		strings.TrimSpace(prefix) == "" && !hasSimulatedTurnMarker(block) && rc.recovery != nil && !rc.webSearch
}

// Only complete invocations bounded by protocol elements can be compared
// with a fresh, strictly parsed confirmation. Never edit parameter values.
func confirmMixedACP(ctx context.Context, cfg config.Config, rc *xmlRecoveryContext, result agytypes.Result, conv *Conv, run repairRunner) (agytypes.Result, *Conv, error) {
	if rc.recovery == nil {
		releaseRejected(rc.parkConv, conv)
		return agytypes.Result{Usage: result.Usage}, nil, openai.InvalidToolCallError()
	}
	i := openai.ToolBoundary(result.Response)
	if i == openai.AmbiguousToolBoundary {
		releaseRejected(rc.parkConv, conv)
		return agytypes.Result{Usage: result.Usage}, nil, openai.InvalidToolCallError()
	}
	if i < 0 {
		return result, conv, nil
	}
	prefix, block := result.Response[:i], strings.TrimSpace(result.Response[i:])
	reject := func(session *Conv) (agytypes.Result, *Conv, error) {
		releaseRejected(rc.parkConv, session)
		return agytypes.Result{Usage: result.Usage}, nil, openai.InvalidToolCallError()
	}
	// Completed reads of this turn's staged prompt are not previous client
	// actions. Allow only exact confirmation, never replay or regeneration.
	stagedOnly := result.Completion.StagedReadOnly
	lateInspection := lateInspectionEligible(result, rc.recovery != nil) && !stagedOnly
	if cfg.ToolCallRepairAttempts == 0 || (!result.Completion.CanContinue() && !stagedOnly && !lateInspection) || strings.Contains(prefix, "--- message") || strings.Contains(prefix, "<USER_REQUEST>") {
		log.Printf("cliproxy-antigravity: mixed confirmation blocked calls=%d updates=%d permissions=%d", result.Completion.Calls, result.Completion.Updates, result.Completion.Permissions)
		return reject(conv)
	}
	var body string
	switch {
	case strings.HasPrefix(block, "<function_calls>"): 
		body = block
	case strings.HasPrefix(block, "```tool_calls\n"), strings.HasPrefix(block, "```tool_calls\r\n"):
		if !strings.HasSuffix(block, "\n```") {
			return reject(conv)
		}
		body = strings.TrimSuffix(block[strings.IndexByte(block, '\n')+1:], "```")
	default:
		trimmed := strings.TrimSpace(result.Response)
		if strings.HasPrefix(trimmed, "<invoke") && canRepairLeadingFrame("", trimmed, result, rc, lateInspection, stagedOnly) {
			return recoverACPBatch(ctx, cfg, rc, result, conv, nil, run)
		}
		return reject(conv)
	}
	calls, reason := openai.ParseInvokeBatch(body, rc.tools, openai.ToolNamesFromSpecs(rc.tools), true, nil)
	if reason == "invalid_parameter_tag" && rc.recovery != nil && !rc.webSearch {
		if reference := checkedInvokeBatch(body, rc.tools, true); len(reference) > 0 {
			calls, reason = reference, ""
			log.Printf("cliproxy-antigravity: requesting mixed boundary confirmation calls=%d", len(calls))
		}
	}
	if reason != "" && rc.recovery != nil && !rc.webSearch && cfg.ACPRepairParameterTags {
		if _, reference := normalizedMixedTags(block, rc.tools); len(reference) > 0 {
			calls, reason = reference, ""
			log.Printf("cliproxy-antigravity: confirming normalized mixed batch calls=%d", len(calls))
		}
	}
	if reason != "" && rc.recovery != nil && !rc.webSearch {
		if corrected := selfCorrectedBatch(block, rc.tools); len(corrected) > 0 {
			log.Printf("cliproxy-antigravity: requesting confirmation of self-corrected batch calls=%d reason=%s tags=%s", len(corrected), reason, openai.ProtocolTagShape(block))
			calls, reason = corrected, ""
		} else if cfg.ACPRepairParameterTags {
			if corrected := normalizedSelfCorrectedBatch(block, rc.tools); len(corrected) > 0 {
				log.Printf("cliproxy-antigravity: requesting confirmation of normalized self-corrected batch calls=%d reason=%s tags=%s", len(corrected), reason, openai.ProtocolTagShape(block))
				calls, reason = corrected, ""
			}
		}
	}
	if reason == "" && duplicateRepairCalls(calls) {
		return reject(conv)
	}
	if reason == "" {
		reason = openai.SchemaRejection(calls, rc.tools)
	}
	if reason != "" {
		log.Printf("cliproxy-antigravity: rejected mixed tool candidate reason=%s tags=%s", reason, openai.ProtocolTagShape(block))
		if canRepairLeadingFrame(prefix, block, result, rc, lateInspection, stagedOnly) &&
			strings.HasPrefix(block, "<function_calls>") && strings.Count(block, "<function_calls>") == 1 {
			return recoverACPBatch(ctx, cfg, rc, result, conv, nil, run)
		}
		if lateInspection {
			if inspections := replanTools(rc.tools); len(inspections) > 0 && isReplanCandidate(block) {
				return replanMixedACP(ctx, cfg, rc, result, conv, prefix, inspections, run)
			}
			return reject(conv)
		}
		if rc.recovery != nil && !rc.webSearch && isReplanCandidate(block) && rc.recovery.permitCorrection(result, reason, true, 1, cfg.ToolCallRepairAttempts, false) {
			if inspections := replanTools(rc.tools); len(inspections) > 0 {
				return replanMixedACP(ctx, cfg, rc, result, conv, prefix, inspections, run)
			}
			if strings.HasSuffix(block, "</function_calls>") {
				return continueRejectedACP(ctx, cfg, rc, result, conv, prefix, run)
			}
		}
		return reject(conv)
	}
	if stagedOnly {
		log.Print("cliproxy-antigravity: confirming mixed batch after staged prompt read")
	}
	next, session, err := recoverACPBatch(ctx, cfg, rc, result, conv, calls, run)
	if err != nil {
		return next, session, err
	}
	result.Usage = next.Usage
	confirmed := confirmedInvokeBatch(strings.TrimSpace(next.Response), rc.tools, calls)
	if next.ConfirmedReference {
		confirmed = calls
	}
	if len(confirmed) == 0 {
		return reject(session)
	}
	log.Printf("cliproxy-antigravity: ACP confirmed mixed tool batch calls=%d", len(confirmed))
	if rc.setMixedCalls != nil {
		rc.setMixedCalls(confirmed)
	}
	result.Response = prefix
	return result, session, nil
}

// A damaged opening tag can still carry an explicit key. Match only at a
// parameter boundary; never infer a key by position or rewrite its value.
var referenceParameter = regexp.MustCompile(`^<(?:parameter\s+name\s*=\s*([a-zA-Z_][a-zA-Z_0-9.-]*)|name\s*=\s*"([a-zA-Z_][a-zA-Z_0-9.-]*)"|([a-zA-Z_][a-zA-Z_0-9.-]*)"?)\s*>`)

func normalizedMixedTags(frame string, tools []json.RawMessage) (string, []openai.ToolCall) {
	if strings.Count(frame, "<function_calls>") != 1 || strings.Count(frame, "</function_calls>") != 1 {
		return "", nil
	}
	fixed, n := openai.RepairParameterTags(frame, tools)
	if n == 0 {
		return "", nil
	}
	calls := checkedInvokeBatch(fixed, tools, false)
	if len(calls) == 0 || len(calls) != strings.Count(frame, "<invoke ") {
		return "", nil
	}
	return fixed, calls
}

func confirmedInvokeBatch(frame string, tools []json.RawMessage, expected []openai.ToolCall) []openai.ToolCall {
	calls := checkedInvokeBatch(frame, tools, false)
	if len(calls) == 0 {
		calls = checkedBatch(frame, tools, true, false)
	}
	if len(calls) == 0 || !sameMixedBatch(expected, calls) {
		return nil
	}
	return calls
}

func checkedInvokeBatch(frame string, tools []json.RawMessage, reference bool) []openai.ToolCall {
	return checkedBatch(frame, tools, reference, reference)
}

func checkedBatch(frame string, tools []json.RawMessage, reference, boundary bool) []openai.ToolCall {
	body, ok := strings.CutPrefix(frame, "<function_calls>")
	if !ok {
		return nil
	}
	body, ok = strings.CutSuffix(body, "</function_calls>")
	if !ok {
		return nil
	}
	propertiesByTool := map[string]map[string]json.RawMessage{}
	for _, raw := range tools {
		var def struct {
			Function struct {
				Name       string
				Parameters struct{ Properties map[string]json.RawMessage }
			}
		}
		_ = json.Unmarshal(raw, &def)
		propertiesByTool[def.Function.Name] = def.Function.Parameters.Properties
	}
	declaredNames := openai.ToolNamesFromSpecs(tools)
	var normalized strings.Builder
	cursor := 0
	missingClose := false
	var names []string
	for body = strings.TrimLeftFunc(body, unicode.IsSpace); body != ""; body = strings.TrimLeftFunc(body, unicode.IsSpace) {
		invoke := openai.InvokePattern.FindStringSubmatch(body)
		if invoke == nil {
			return nil
		}
		toolName := openai.ResolveToolName(invoke[1], declaredNames)
		names = append(names, invoke[1])
		body = strings.TrimLeftFunc(body[len(invoke[0]):], unicode.IsSpace)
		hasParam := false
		for {
			var tag, key string
			if m := openai.ParameterPattern.FindStringSubmatch(body); m != nil {
				tag = m[0]
				key = m[1]
				if key == "" {
					key = m[2]
				}
			}
			if tag == "" && reference && !missingClose {
				if m := referenceParameter.FindStringSubmatch(body); m != nil {
					key = m[1] + m[2] + m[3]
					if key == "parameter" || key == "invoke" || key == "function_calls" {
						return nil
					}
					tag = m[0]
					start := len(frame) - len("</function_calls>") - len(body)
					normalized.WriteString(frame[cursor:start])
					normalized.WriteString(`<parameter name="` + key + `">`)
					cursor = start + len(tag)
				}
			}
			if tag == "" {
				break
			}
			value, rest, closed := strings.Cut(body[len(tag):], "</parameter>")
			if !closed {
				return nil
			}
			if strings.Contains(value, "<parameter") && openai.IsPureContainerSchema(propertiesByTool[toolName][key]) {
				if valueEnd := openai.JSONContainerEnd(value, 0, len(value)); valueEnd >= 0 && openai.HasStructuralParameterOpening(value[valueEnd:]) {
					return nil
				}
			}
			hasParam = true
			body = strings.TrimLeftFunc(rest, unicode.IsSpace)
		}
		if rest, closed := strings.CutPrefix(body, "</invoke>"); closed {
			body = rest
			continue
		}
		if !boundary || cursor != 0 || !hasParam || !openai.InvokePattern.MatchString(body) {
			return nil
		}
		missingClose = true
		cursor = len(frame) - len("</function_calls>") - len(body)
		normalized.WriteString(frame[:cursor])
		normalized.WriteString("</invoke>")
	}
	if reference {
		if cursor == 0 {
			return nil
		}
		normalized.WriteString(frame[cursor:])
		frame = normalized.String()
	}
	calls, valid := openai.ParseToolCalls(frame, tools)
	if !valid || len(calls) != len(names) {
		return nil
	}
	for i, c := range calls {
		if c.Function.Name != openai.ResolveToolName(names[i], declaredNames) {
			return nil
		}
	}
	return calls
}

func selfCorrectedBatch(block string, tools []json.RawMessage) []openai.ToolCall {
	return selfCorrectedBatchMode(block, tools, false)
}

func normalizedSelfCorrectedBatch(block string, tools []json.RawMessage) []openai.ToolCall {
	return selfCorrectedBatchMode(block, tools, true)
}

func selfCorrectedBatchMode(block string, tools []json.RawMessage, repairTags bool) []openai.ToolCall {
	if !strings.HasSuffix(block, "</function_calls>") {
		return nil
	}
	start := strings.LastIndex(block, "<function_calls>")
	if start <= 0 {
		return nil
	}
	head := block[:start]
	structure := openai.MaskCodeSpans(head)
	if hasSimulatedTurnMarker(head) || strings.LastIndex(structure, "<parameter") > strings.LastIndex(structure, "</parameter>") {
		return nil
	}
	for pos := 0; pos < len(structure); {
		open := strings.Index(structure[pos:], "<function_calls>")
		if open < 0 {
			break
		}
		open += pos
		end := strings.Index(structure[open:], "</function_calls>")
		if end < 0 {
			break
		}
		end += open
		if len(checkedInvokeBatch(head[open:end+len("</function_calls>")], tools, false)) > 0 {
			return nil
		}
		pos = end + len("</function_calls>")
	}
	tail := block[start:]
	if repairTags {
		fixed, fixes := openai.RepairParameterTags(tail, tools)
		if fixes == 0 {
			return nil
		}
		tail = fixed
	}
	calls := checkedInvokeBatch(tail, tools, false)
	if len(calls) == 0 || duplicateRepairCalls(calls) || openai.SchemaRejection(calls, tools) != "" {
		return nil
	}
	return calls
}

func sameMixedBatch(expected, got []openai.ToolCall) bool {
	if len(expected) != len(got) {
		return false
	}
	for i := range expected {
		if expected[i].Function != got[i].Function {
			return false
		}
	}
	return true
}
