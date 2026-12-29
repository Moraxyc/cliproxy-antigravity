package openai

import (
	"encoding/json"
	"fmt"
	"log"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

// DeclaredTools lists the tool specs the client advertised.
func DeclaredTools(payload []byte) []json.RawMessage {
	var req struct {
		Tools []json.RawMessage `json:"tools"`
	}
	if err := json.Unmarshal(payload, &req); err != nil {
		return nil
	}
	return req.Tools
}

// ToolNamesFromSpecs extracts the advertised function names from tools[].
func ToolNamesFromSpecs(tools []json.RawMessage) []string {
	names := make([]string, 0, len(tools))
	for _, raw := range tools {
		var tool struct {
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		}
		if err := json.Unmarshal(raw, &tool); err == nil && strings.TrimSpace(tool.Function.Name) != "" {
			names = append(names, tool.Function.Name)
		}
	}
	return names
}

// WriteToolInstruction renders the client-side tool calling contract.
func WriteToolInstruction(b *strings.Builder, tools []json.RawMessage) {
	b.WriteString("[SYSTEM INSTRUCTION: CLIENT-SIDE TOOL CALLING]\n")
	b.WriteString("The client application has provided the following tools:\n")
	for _, tool := range tools {
		b.WriteString(CompactJSON(string(tool)))
		b.WriteByte('\n')
	}
	if names := ToolNamesFromSpecs(tools); len(names) > 0 {
		b.WriteString("\nCall tools by these exact names (case-sensitive), never a paraphrase such as \"Agent\" for \"subagent\": ")
		b.WriteString(strings.Join(names, ", "))
		b.WriteString("\n")
	}
	b.WriteString("\nIf a client tool call is needed, reply ONLY with this block, one <invoke> per call:\n")
	b.WriteString("<function_calls>\n<invoke name=\"tool_name\">\n<parameter name=\"param_name\">value</parameter>\n</invoke>\n</function_calls>\n")
	b.WriteString("Write strings without quoting or escaping. Use JSON for lists and objects, and for scalars only if the schema rules out strings. One line break next to each parameter tag is removed.\n")
	b.WriteString("For example, a string parameter can contain a literal newline, but a JSON object containing a string must encode that newline as \\n inside the JSON string.\n")
	b.WriteString("Use only declared parameter names, once per call. Parameter tags are reserved; do not include them in values.\n")
	b.WriteString("If no tool call is needed, provide your regular assistant response without a <function_calls> block.\n")
	b.WriteString("Stop at </function_calls>. Never simulate tool results, subsequent user turns, or client messages.\n")
	b.WriteString("Do not execute local commands for client tools; the client application will run them and return the result.\n\n")
}

// priorToolCallID returns the replay id for call i of a prior assistant turn:
// the client's own id when present, otherwise a deterministic synthetic id
// that the following tool message is matched against.
func priorToolCallID(call ToolCall, i int) string {
	if id := strings.TrimSpace(call.ID); id != "" {
		return id
	}
	return fmt.Sprintf("call_%d", i+1)
}

func writePriorToolCalls(b *strings.Builder, raw json.RawMessage) {
	if !HasToolCalls(raw) {
		return
	}
	b.WriteString("Prior assistant tool calls:\n")
	// Replayed in the format the model is asked to answer in.
	var calls []ToolCall
	decoded := json.Unmarshal(raw, &calls) == nil
	argsByCall := make([]map[string]json.RawMessage, len(calls))
	for i, call := range calls {
		if strings.TrimSpace(call.Function.Arguments) != "" && json.Unmarshal([]byte(call.Function.Arguments), &argsByCall[i]) != nil {
			decoded = false
		}
	}
	// Keep undecodable arguments verbatim rather than replaying an empty call.
	if !decoded {
		b.WriteString(CompactJSON(string(raw)) + "\n")
		return
	}
	b.WriteString("<function_calls>\n")
	for i, call := range calls {
		args := argsByCall[i]
		b.WriteString("<invoke name=\"" + call.Function.Name + "\" id=\"" + priorToolCallID(call, i) + "\">\n")
		for _, key := range slices.Sorted(maps.Keys(args)) {
			text := string(args[key])
			_ = json.Unmarshal(args[key], &text)
			// Add a formatting newline where replay would otherwise lose one.
			if strings.HasPrefix(text, "\n") || strings.HasPrefix(text, "\r\n") {
				text = "\n" + text
			}
			if strings.HasSuffix(text, "\n") {
				text += "\n"
			}
			b.WriteString("<parameter name=\"" + key + "\">" + text + "</parameter>\n")
		}
		b.WriteString("</invoke>\n")
	}
	b.WriteString("</function_calls>\n")
}

// toolNameAliases maps the human names models reach for onto the tool names
// clients advertise. Keep this list explicit: guessing from substrings silently
// rewrites calls the model meant as something else.
var toolNameAliases = map[string]string{
	"agent":     "subagent",
	"task":      "subagent",
	"subagent":  "subagent",
	"delegate":  "subagent",
	"command":   "bash",
	"shell":     "bash",
	"terminal":  "bash",
	"readfile":  "read",
	"writefile": "write",
}

func lastToolNameSegment(name string) string {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return ""
	}
	return strings.ToLower(trimmed[strings.LastIndexAny(trimmed, ":/.")+1:])
}

// ResolveToolName snaps a model-emitted name onto one of the advertised tools.
// Clients drop calls whose name they cannot resolve, so an unmatched "Agent" for
// an advertised "subagent" silently loses the turn. Matching is deliberately
// strict: exact, then case-insensitive, then an explicit alias, then an equal
// trailing namespace segment ("tools:subagent" -> "subagent").
func ResolveToolName(name string, declared []string) string {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" || len(declared) == 0 {
		return trimmed
	}
	for _, candidate := range declared {
		if candidate == trimmed {
			return candidate
		}
	}
	lowered := strings.ToLower(trimmed)
	for _, candidate := range declared {
		if strings.ToLower(candidate) == lowered {
			return candidate
		}
	}
	if alias, ok := toolNameAliases[lowered]; ok {
		for _, candidate := range declared {
			if strings.ToLower(candidate) == alias {
				return candidate
			}
		}
	}
	segment := lastToolNameSegment(trimmed)
	if segment != "" {
		matched := ""
		for _, candidate := range declared {
			if lastToolNameSegment(candidate) == segment {
				if matched != "" {
					matched = "" // ambiguous, do not guess
					break
				}
				matched = candidate
			}
		}
		if matched != "" {
			return matched
		}
	}
	return trimmed
}

// Both streaming and final parsing use these exact opening markers.
var toolCallWrappers = [...]struct{ open, close string }{
	{"<function_calls>", "</function_calls>"},
	{"```tool_calls\n", "\n```"},
	{"```tool_calls\r\n", "\n```"},
}

var (
	invokePattern         = regexp.MustCompile(`^<invoke\s+name\s*=\s*"([^"<>]+)"(?:\s+id\s*=\s*"[^"<>]*")?\s*>`)
	parameterPattern      = regexp.MustCompile(`^<parameter[ \t\r\n]+name[ \t\r\n]*=[ \t\r\n]*(?:"([^"<>]+)"|'([^'<>]+)')[ \t\r\n]*>`)
	mixedParameterPattern = regexp.MustCompile(`^<([a-zA-Z_][a-zA-Z_0-9]*)">`)
)

// Exported accessors for ACP XML recovery.
var (
	InvokePattern    = invokePattern
	ParameterPattern = parameterPattern
)

type ToolWrapper struct{ Open, Close string }

func ToolCallWrappers() []ToolWrapper {
	out := make([]ToolWrapper, len(toolCallWrappers))
	for i, w := range toolCallWrappers {
		out[i] = ToolWrapper{Open: w.open, Close: w.close}
	}
	return out
}

// ParseToolCalls accepts only a complete leading wrapper, and validates the whole
// block before returning any calls.
func ParseToolCalls(response string, tools []json.RawMessage) ([]ToolCall, bool) {
	calls, _ := parseToolCallsWithReason(response, tools, ToolNamesFromSpecs(tools), nil)
	return calls, len(calls) > 0
}

// Only structural positions and fixed labels may reach logs, never model text.
type toolPosition struct {
	offset int
	token  string
}

func (p *toolPosition) mark(text, rest string) {
	if p == nil {
		return
	}
	p.offset = len(text) - len(rest)
	p.token = "text"
	if rest == "" {
		p.token = "end"
		return
	}
	for _, tag := range []string{"<invoke", "</invoke", "<parameter", "</parameter", "</function_calls", "<"} {
		if strings.HasPrefix(rest, tag) {
			p.token = tag
			return
		}
	}
}

func ParseToolFrame(response string, tools []json.RawMessage, names []string, position *int) ([]ToolCall, string) {
	return parseToolFrame(response, tools, names, nil, position)
}

func parseToolCallsWithReason(response string, tools []json.RawMessage, names []string, pos *toolPosition) ([]ToolCall, string) {
	return parseToolFrame(response, tools, names, pos, nil)
}

func parseToolFrame(response string, tools []json.RawMessage, names []string, pos *toolPosition, position *int) ([]ToolCall, string) {
	if len(names) == 0 {
		return nil, ""
	}
	text := strings.TrimSpace(response)
	for _, wrapper := range toolCallWrappers {
		if rest, leading := strings.CutPrefix(text, wrapper.open); leading {
			if body, complete := strings.CutSuffix(rest, wrapper.close); complete {
				return parseInvokeBatch(body, tools, names, nil, pos, false, position)
			}
			return nil, "unclosed_wrapper"
		}
	}
	return nil, ""
}

// A model can continue a valid call with a simulated bridge transcript. Match
// only the start of the suffix, never markers in arguments or explanatory prose.
var simulatedTurnHeader = regexp.MustCompile(`^--- message(?: [0-9]+)? role=(?:tool|user)(?:[ \t]+(?:name|tool_call_id)=[^\s]+)* ---`)

// SimulatedToolTurn reports whether suffix begins a simulated bridge transcript.
func SimulatedToolTurn(suffix string) bool {
	return simulatedToolTurn(suffix)
}

// InvalidToolCallError returns the 422 error for malformed client tool markup.
// A malformed completion is not an account outage; CLIProxyAPI cools credentials on 502.
func InvalidToolCallError() error {
	return pluginabi.NewError("invalid_tool_call", "The model returned an invalid client tool call. No tool call was sent. Try the request again.", http.StatusUnprocessableEntity)
}

func simulatedToolTurn(suffix string) bool {
	suffix = strings.TrimSpace(suffix)
	// Some models emit a localized speaker label before the request envelope.
	if label, rest, ok := strings.Cut(suffix, "\n"); ok && (strings.TrimSpace(label) == "ユーザー" || strings.EqualFold(strings.TrimSpace(label), "user")) && strings.HasPrefix(strings.TrimSpace(rest), "<USER_REQUEST>") {
		suffix = strings.TrimSpace(rest)
	}
	if rest, ok := strings.CutPrefix(suffix, "<USER_REQUEST>"); ok {
		suffix = strings.TrimSpace(rest)
	}
	return simulatedTurnHeader.MatchString(suffix) || strings.HasPrefix(suffix, "[The client-side tools listed earlier in this conversation are still available.")
}

// DecodeToolReply separates rejected tool attempts from ordinary text without
// exposing arguments in either logs or the client error.
func DecodeToolReply(response string, tools []json.RawMessage) ([]ToolCall, bool, error) {
	var reason string
	calls, ok, err := decodeToolReplyReason(response, tools, &reason)
	return calls, ok, err
}

// DecodeToolReplyReason mirrors DecodeToolReply and stores the rejection reason
// in rejection when non-nil, for ACP repair prompts and logs.
func DecodeToolReplyReason(response string, tools []json.RawMessage, rejection *string) ([]ToolCall, bool, error) {
	return DecodeToolFrame(response, tools, rejection, nil)
}

// DecodeToolFrame mirrors DecodeToolReplyReason and also stores the 1-based
// call position of the failure when position is non-nil.
func DecodeToolFrame(response string, tools []json.RawMessage, rejection *string, position *int) ([]ToolCall, bool, error) {
	return decodeToolFrame(response, tools, rejection, position)
}

func decodeToolReplyReason(response string, tools []json.RawMessage, rejection *string) ([]ToolCall, bool, error) {
	return decodeToolFrame(response, tools, rejection, nil)
}

func malformedInvokeRest(rest string) bool {
	return rest == "" || strings.HasPrefix(rest, ">") || strings.TrimLeftFunc(rest, unicode.IsSpace) != rest || strings.HasPrefix(rest, "_name")
}

func decodeToolFrame(response string, tools []json.RawMessage, rejection *string, position *int) ([]ToolCall, bool, error) {
	names := ToolNamesFromSpecs(tools)
	pos := toolPosition{offset: -1, token: "wrapper"}
	calls, reason := parseToolFrame(response, tools, names, &pos, position)
	setReason := func() {
		if rejection != nil {
			*rejection = reason
		}
	}
	if len(calls) > 0 || len(names) == 0 {
		setReason()
		return calls, len(calls) > 0, nil
	}
	text := strings.TrimSpace(response)
	for _, wrapper := range toolCallWrappers {
		if body, leading := strings.CutPrefix(text, wrapper.open); leading {
			// A closed example followed by prose still belongs in the text channel,
			// but trailing protocol markup is a malformed call, never literal text.
			if end := strings.LastIndex(body, wrapper.close); end >= 0 && end+len(wrapper.close) < len(body) {
				if _, example := ParseToolCalls(text[:len(wrapper.open)+end+len(wrapper.close)], tools); example {
					suffix := body[end+len(wrapper.close):]
					if simulatedToolTurn(suffix) {
						reason = "simulated_tool_turn"
						pos.mark(body, suffix)
					} else if ToolBoundary(suffix) < 0 {
						setReason()
						return nil, false, nil
					}
				}
			}
			body = strings.TrimSpace(body)
			if rest, invoke := strings.CutPrefix(body, "<invoke"); invoke && (malformedInvokeRest(rest) || !strings.Contains(body, "<function_calls>")) {
				setReason()
				log.Printf("cliproxy-antigravity: rejected malformed client tool call (reason=%s body_offset=%d token=%s tags=%s)", reason, pos.offset, pos.token, ProtocolTagShape(text))
				return nil, false, InvalidToolCallError()
			}
			break
		}
	}
	if rest, invoke := strings.CutPrefix(text, "<invoke"); invoke && malformedInvokeRest(rest) {
		reason = "unclosed_wrapper"
		setReason()
		log.Printf("cliproxy-antigravity: rejected malformed client tool call (reason=%s body_offset=%d token=%s tags=%s)", reason, pos.offset, pos.token, ProtocolTagShape(text))
		return nil, false, InvalidToolCallError()
	}
	setReason()
	return nil, false, nil
}

// nextToolDelimiter caches one absolute match (or EOF) per delimiter. Value
// offsets only advance, so each delimiter searches disjoint spans of text even
// when a recovered parameter leaves a cached match for a later call.
func nextToolDelimiter(text, delimiter string, start int, cursor *int) int {
	if *cursor < start {
		if i := strings.Index(text[start:], delimiter); i >= 0 {
			*cursor = start + i
		} else {
			*cursor = len(text)
		}
	}
	return *cursor
}

func parseInvokes(body string, tools []json.RawMessage, names []string, fixes *[]ParameterFix, pos *toolPosition) ([]ToolCall, string) {
	return parseInvokeBatch(body, tools, names, fixes, pos, false, nil)
}

// ParseInvokeBatch parses an invocation body; mixedCandidate enables repeated
// wrappers and shorthand tags strictly for reference matching before confirmation.
func ParseInvokeBatch(body string, tools []json.RawMessage, names []string, mixedCandidate bool, position *int) ([]ToolCall, string) {
	return parseInvokeBatch(body, tools, names, nil, nil, mixedCandidate, position)
}

func isInvocationOpening(s string) bool {
	const tag = "<invoke"
	if !strings.HasPrefix(s, tag) || len(s) == len(tag) {
		return false
	}
	switch s[len(tag)] {
	case ' ', '\t', '\r', '\n', '>', '/':
		return true
	}
	return false
}

func hasInvocationTransition(value string) bool {
	const invokeClose = "</invoke>"
	for {
		i := strings.Index(value, invokeClose)
		if i < 0 {
			return false
		}
		rest := strings.TrimLeftFunc(value[i+len(invokeClose):], unicode.IsSpace)
		for {
			if strings.HasPrefix(rest, "</function_calls>") {
				rest = strings.TrimLeftFunc(rest[len("</function_calls>"):], unicode.IsSpace)
				continue
			}
			if strings.HasPrefix(rest, "<function_calls>") {
				rest = strings.TrimLeftFunc(rest[len("<function_calls>"):], unicode.IsSpace)
				continue
			}
			break
		}
		if isInvocationOpening(rest) {
			return true
		}
		value = value[i+len(invokeClose):]
	}
}

// JSONContainerEnd returns the end of the first complete JSON container at valueStart.
func JSONContainerEnd(text string, valueStart, limit int) int {
	if valueStart < 0 || valueStart >= limit || limit > len(text) {
		return -1
	}
	dec := json.NewDecoder(strings.NewReader(text[valueStart:limit]))
	var raw json.RawMessage
	if err := dec.Decode(&raw); err != nil {
		return -1
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || (trimmed[0] != '{' && trimmed[0] != '[') {
		return -1
	}
	end := valueStart + int(dec.InputOffset())
	if end < valueStart || end > limit {
		return -1
	}
	return end
}

// HasStructuralParameterOpening reports a structural <parameter opening in s.
func HasStructuralParameterOpening(s string) bool {
	for pos := 0; ; {
		i := strings.Index(s[pos:], "<parameter")
		if i < 0 {
			return false
		}
		i += pos
		after := i + len("<parameter")
		if after < len(s) && strings.ContainsRune(" \t\r\n", rune(s[after])) {
			return true
		}
		pos = after
	}
}

// IsPureContainerSchema reports whether schema allows only JSON object/array values.
func IsPureContainerSchema(raw json.RawMessage) bool {
	kinds := parameterSchemaKinds(raw)
	return kinds&parameterContainer != 0 && kinds&^parameterContainer == 0
}

// nextStructuralParameterOpen reports a recovered next-parameter boundary.
// Only pure container-valued parameters use missing-close recovery, and only
// after a complete JSON container; literal "<parameter" text inside a value
// stays data.
func nextStructuralParameterOpen(text string, valueStart, limit int, kinds parameterKinds, cursor *int) int {
	if kinds&parameterContainer == 0 || kinds&^parameterContainer != 0 {
		return len(text)
	}
	valueEnd := JSONContainerEnd(text, valueStart, limit)
	if valueEnd < 0 {
		return len(text)
	}
	paramOpen := nextToolDelimiter(text, "<parameter", valueEnd, cursor)
	for paramOpen < len(text) && paramOpen < limit {
		after := paramOpen + len("<parameter")
		if after < len(text) && strings.ContainsRune(" \t\r\n", rune(text[after])) {
			return paramOpen
		}
		paramOpen = nextToolDelimiter(text, "<parameter", after, cursor)
	}
	return len(text)
}

func parseInvokeBatch(body string, tools []json.RawMessage, names []string, fixes *[]ParameterFix, pos *toolPosition, mixedCandidate bool, position *int) ([]ToolCall, string) {
	propertiesByTool := map[string]map[string]json.RawMessage{}
	for _, raw := range tools {
		var tool struct {
			Function struct {
				Name       string `json:"name"`
				Parameters struct {
					Properties map[string]json.RawMessage `json:"properties"`
				} `json:"parameters"`
			} `json:"function"`
		}
		_ = json.Unmarshal(raw, &tool)
		propertiesByTool[tool.Function.Name] = tool.Function.Parameters.Properties
	}
	// Keep body a suffix of text so its length gives its absolute offset.
	body = strings.TrimSpace(body)
	text := body
	nextParamClose, nextParamOpen, nextInvokeClose := -1, -1, -1
	var calls []ToolCall
	// Mixed replies sometimes restart the outer wrapper between calls. Only
	// consume wrappers at invocation boundaries, never inside argument data.
	depth, lastOpen := 0, false
	wrapped := mixedCandidate && strings.HasPrefix(body, "<function_calls>")
	for ; body != ""; body = strings.TrimLeftFunc(body, unicode.IsSpace) {
		if wrapped {
			if rest, ok := strings.CutPrefix(body, "<function_calls>"); ok {
				depth++
				lastOpen = true
				body = rest
				continue
			}
			if rest, ok := strings.CutPrefix(body, "</function_calls>"); ok {
				if depth == 0 || lastOpen {
					return nil, "invalid_wrapper"
				}
				depth--
				body = rest
				continue
			}
			if depth == 0 {
				return nil, "outside_wrapper"
			}
			lastOpen = false
		}
		if position != nil {
			*position = len(calls) + 1
		}
		pos.mark(text, body)
		m := invokePattern.FindStringSubmatch(body)
		if m == nil {
			return nil, "invalid_invoke"
		}
		body = strings.TrimLeftFunc(body[len(m[0]):], unicode.IsSpace)
		name := ResolveToolName(m[1], names)
		if !slices.Contains(names, name) {
			return nil, "unknown_tool"
		}
		args := map[string]any{}
		for !strings.HasPrefix(body, "</invoke>") {
			pos.mark(text, body)
			param := parameterPattern.FindStringSubmatch(body)
			if param == nil && mixedCandidate {
				param = mixedParameterPattern.FindStringSubmatch(body)
			}
			if param == nil {
				// Log only structural categories, never model-generated names or values.
				shape := "text"
				switch {
				case body == "":
					shape = "end"
				case strings.HasPrefix(body, "<parameter"):
					shape = "parameter_open"
				case strings.HasPrefix(body, "</parameter"):
					shape = "parameter_close"
				case strings.HasPrefix(body, "<invoke"):
					shape = "invoke_open"
				case strings.HasPrefix(body, "</invoke"):
					shape = "invoke_close"
				case strings.HasPrefix(body, "<"):
					shape = "other_tag"
				}
				log.Printf("cliproxy-antigravity: invalid parameter boundary shape=%s call=%d parsed_args=%d", shape, len(calls)+1, len(args))
				return nil, "invalid_parameter_tag"
			}
			key := param[1]
			if key == "" && len(param) > 2 {
				key = param[2]
			}
			schema, declared := propertiesByTool[name][key]
			if !declared {
				return nil, "undeclared_parameter"
			}
			if _, duplicate := args[key]; duplicate {
				return nil, "duplicate_parameter"
			}
			kinds := parameterSchemaKinds(schema)
			valueStart := len(text) - len(body) + len(param[0])
			paramClose := nextToolDelimiter(text, "</parameter>", valueStart, &nextParamClose)
			paramOpen := nextStructuralParameterOpen(text, valueStart, paramClose, kinds, &nextParamOpen)
			recovered := paramClose == len(text) || paramOpen < paramClose
			valueEnd, restStart := paramClose, paramClose
			if recovered && mixedCandidate {
				return nil, "missing_parameter_close"
			}
			if recovered {
				// Use only the first boundary before the explicit close (or EOF).
				// Do not look for a later boundary if validation fails.
				invokeClose := nextToolDelimiter(text, "</invoke>", valueStart, &nextInvokeClose)
				valueEnd = min(paramOpen, invokeClose)
				if valueEnd >= paramClose {
					return nil, "missing_parameter_close"
				}
				restStart = valueEnd
			} else {
				restStart += len("</parameter>")
			}
			body = strings.TrimLeftFunc(text[restStart:], unicode.IsSpace)
			valueText := trimParameterLineBreaks(text[valueStart:valueEnd])
			if !recovered && kinds&^parameterContainer != 0 && hasInvocationTransition(valueText) {
				return nil, "invalid_unclosed_parameter_value"
			}
			args[key] = valueText
			value := strings.TrimSpace(valueText)
			var kind parameterKinds
			if value != "" {
				kind = parameterJSONKind(value[0])
			}
			valid := json.Valid([]byte(value))
			if fixes != nil && !valid && !recovered && kinds == kind && (kind == parameterArray || kind == parameterObject) {
				if fixed, ok := escapeJSXSpace(value); ok {
					start := valueStart + strings.Index(text[valueStart:valueEnd], value)
					*fixes = append(*fixes, ParameterFix{Start: start, End: start + len(value), Value: fixed})
					value, valid = fixed, true
				}
			}
			// Infer a missing delimiter only for a complete JSON container
			// matching a declared container shape. Do not repair free text,
			// ambiguous schemas, or truncated JSON.
			if recovered && (!valid || kinds&^parameterContainer != 0 || kinds&kind == 0) {
				return nil, "invalid_unclosed_parameter_value"
			}
			// When the schema rules out strings, the value must be JSON of
			// an allowed kind; otherwise the whole batch stays text.
			if kinds&(parameterString|parameterUnspecified) == 0 && (!valid || kinds&kind == 0) {
				return nil, "invalid_parameter_value"
			}
			if valid && kind != parameterString && kinds&parameterUnspecified == 0 && kinds&kind != 0 && (kinds&parameterString == 0 || kind&parameterContainer != 0) {
				args[key] = json.RawMessage(value)
			}
		}
		body = body[len("</invoke>"):]
		raw, _ := json.Marshal(args)
		i := len(calls)
		calls = append(calls, ToolCall{
			Index:    i,
			ID:       fmt.Sprintf("call_%s_%d", newCallID(), i),
			Type:     "function",
			Function: FunctionCallDesc{Name: name, Arguments: string(raw)},
		})
	}
	if lastOpen {
		return nil, "empty_block"
	}
	if len(calls) == 0 {
		return nil, "empty_block"
	}
	return calls, ""
}

// Trim a single formatting line break at each edge, leaving other whitespace intact.
func trimParameterLineBreaks(text string) string {
	if rest, ok := strings.CutPrefix(text, "\r\n"); ok {
		text = rest
	} else {
		text = strings.TrimPrefix(text, "\n")
	}
	if rest, ok := strings.CutSuffix(text, "\r\n"); ok {
		return rest
	}
	return strings.TrimSuffix(text, "\n")
}

type parameterKinds uint8

const (
	parameterString parameterKinds = 1 << iota
	parameterObject
	parameterArray
	parameterOther // non-string scalar
	parameterUnspecified
	parameterContainer = parameterObject | parameterArray
)

func parameterJSONKind(first byte) parameterKinds {
	switch first {
	case '"':
		return parameterString
	case '{':
		return parameterObject
	case '[':
		return parameterArray
	default:
		return parameterOther
	}
}

// parameterSchemaKinds looks only at top-level shape hints for decoding. It
// doesn't resolve references or validate required fields, literals, or nested values.
func parameterSchemaKinds(raw json.RawMessage) parameterKinds {
	var s struct {
		Type                any
		Enum                []json.RawMessage
		Const               json.RawMessage
		AnyOf, OneOf, AllOf []json.RawMessage
	}
	if json.Unmarshal(raw, &s) != nil {
		return parameterUnspecified
	}
	var kinds parameterKinds
	addType := func(name any) {
		switch name {
		case "string":
			kinds |= parameterString
		case "object":
			kinds |= parameterObject
		case "array":
			kinds |= parameterArray
		case "number", "integer", "boolean", "null":
			kinds |= parameterOther
		default:
			kinds |= parameterUnspecified
		}
	}
	switch types := s.Type.(type) {
	case []any:
		for _, name := range types {
			addType(name)
		}
	case nil:
	default:
		addType(types)
	}
	// An explicit type remains a constraint even when a subschema
	// doesn't declare its own type.
	if kinds == 0 {
		for _, literal := range append(s.Enum, s.Const) {
			if len(literal) > 0 {
				kinds |= parameterJSONKind(literal[0])
			}
		}
		for _, branch := range append(s.AnyOf, s.OneOf...) {
			kinds |= parameterSchemaKinds(branch)
		}
	}
	if kinds == 0 {
		kinds = parameterUnspecified
	}
	// Unlike a union, every allOf branch applies. A branch without a
	// known kind doesn't narrow the other branches' type constraints.
	for _, branch := range s.AllOf {
		required := parameterSchemaKinds(branch)
		if required&parameterUnspecified != 0 {
			continue
		}
		if kinds&parameterUnspecified != 0 {
			kinds = required
		} else {
			kinds &= required
		}
	}
	if kinds == 0 {
		return parameterUnspecified
	}
	return kinds
}
