package openai

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"unicode"
)

// jsonValueEnd returns the index just past the JSON object or array that starts
// at start, honouring strings and escapes. Tool arguments often embed markdown
// fences or braces, so the first "```" after the opening fence is not a safe
// terminator.
func jsonValueEnd(s string, start int) int {
	if start < 0 || start >= len(s) {
		return -1
	}
	var open, close byte
	switch s[start] {
	case '{':
		open, close = '{', '}'
	case '[':
		open, close = '[', ']'
	default:
		return -1
	}
	depth := 0
	inString := false
	escaped := false
	for i := start; i < len(s); i++ {
		c := s[i]
		if inString {
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case open:
			depth++
		case close:
			depth--
			if depth == 0 {
				return i + 1
			}
		}
	}
	return -1
}

type markdownFence struct {
	start     int
	fenceChar byte
	fenceLen  int
	info      string
	bodyStart int
}

type fenceCandidate struct {
	payload     string
	requireArgs bool
}

func isToolCallFenceInfo(info string) bool {
	switch strings.ToLower(strings.TrimSpace(info)) {
	case "tool_calls", "tool_call", "toolcalls", "tool-calls":
		return true
	default:
		return false
	}
}

func isJSONFenceInfo(info string) bool {
	return strings.EqualFold(strings.TrimSpace(info), "json")
}

func parseFenceHeader(line string) (info string, inlineOffset int) {
	i := 0
	for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
		i++
	}
	if i >= len(line) || line[i] == '\r' {
		return "", -1
	}
	if line[i] == '[' || line[i] == '{' {
		return "", i
	}
	start := i
	for i < len(line) && line[i] != ' ' && line[i] != '\t' && line[i] != '\r' && line[i] != '[' && line[i] != '{' {
		i++
	}
	info = strings.ToLower(line[start:i])
	for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
		i++
	}
	if i < len(line) && line[i] != '\r' {
		return info, i
	}
	return info, -1
}

func scanMarkdownFences(text string) []markdownFence {
	var fences []markdownFence
	lineStart := 0
	for lineStart < len(text) {
		eol := strings.IndexByte(text[lineStart:], '\n')
		lineEnd := len(text)
		nextLine := len(text)
		if eol >= 0 {
			lineEnd = lineStart + eol
			nextLine = lineEnd + 1
		}
		p := lineStart
		for p < lineEnd && (text[p] == ' ' || text[p] == '\t') {
			p++
		}
		if p < lineEnd && (text[p] == '`' || text[p] == '~') {
			ch := text[p]
			n := 0
			for p+n < lineEnd && text[p+n] == ch {
				n++
			}
			if n >= 3 {
				info, inlineOffset := parseFenceHeader(text[p+n : lineEnd])
				bodyStart := nextLine
				if inlineOffset >= 0 {
					bodyStart = p + n + inlineOffset
				}
				fences = append(fences, markdownFence{
					start:     p,
					fenceChar: ch,
					fenceLen:  n,
					info:      info,
					bodyStart: bodyStart,
				})
			}
		}
		lineStart = nextLine
	}
	return fences
}

type fencePayload struct {
	payload  string
	terminal bool
}

func isMatchingClosingFenceLine(line string, fenceChar byte, fenceLen int) bool {
	if len(line) < fenceLen {
		return false
	}
	for i := 0; i < len(line); i++ {
		if line[i] != fenceChar {
			return false
		}
	}
	return true
}

func rawFencePayload(body string, brace int, fenceChar byte, fenceLen int) (string, bool) {
	if brace < 0 || brace >= len(body) {
		return "", false
	}
	lastClose := -1
	terminalClose := -1
	pos := brace
	for pos < len(body) {
		eol := strings.IndexByte(body[pos:], '\n')
		lineEnd := len(body)
		nextLine := len(body)
		if eol >= 0 {
			lineEnd = pos + eol
			nextLine = lineEnd + 1
		}
		if isMatchingClosingFenceLine(strings.TrimSpace(body[pos:lineEnd]), fenceChar, fenceLen) {
			lastClose = pos
			after := strings.TrimSpace(body[nextLine:])
			if after == "" || isOnlyClosingFences(after) {
				terminalClose = pos
				break
			}
		}
		pos = nextLine
	}
	if terminalClose >= 0 {
		return strings.TrimSpace(body[brace:terminalClose]), true
	}
	if lastClose >= 0 {
		return strings.TrimSpace(body[brace:lastClose]), false
	}
	return strings.TrimSpace(body[brace:]), true
}

func payloadsAfterFence(text string, start int, fenceChar byte, fenceLen int, allowLeadingProse bool) []fencePayload {
	if start < 0 || start >= len(text) {
		return nil
	}
	body := text[start:]
	brace := strings.IndexAny(body, "[{")
	if fenceChar == 0 {
		fenceChar = '`'
	}
	if fenceLen < 3 {
		fenceLen = 3
	}
	minFence := strings.Repeat(string(fenceChar), 3)
	fence := strings.Index(body, minFence)
	if fence >= 0 && (brace < 0 || fence < brace) {
		return nil
	}
	if brace < 0 {
		return nil
	}
	if !allowLeadingProse && strings.TrimSpace(body[:brace]) != "" {
		return nil
	}
	var out []fencePayload
	add := func(p string, terminal bool) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		for _, existing := range out {
			if existing.payload == p && existing.terminal == terminal {
				return
			}
		}
		out = append(out, fencePayload{payload: p, terminal: terminal})
	}
	end := jsonValueEnd(body, brace)
	terminalBalanced := false
	if end > 0 {
		lastEnd := end
		if body[brace] == '{' {
			for {
				ws := lastEnd
				for ws < len(body) && unicode.IsSpace(rune(body[ws])) {
					ws++
				}
				if ws >= len(body) || body[ws] != '{' {
					break
				}
				nextEnd := jsonValueEnd(body, ws)
				if nextEnd <= 0 {
					break
				}
				lastEnd = nextEnd
			}
		}
		after := strings.TrimSpace(body[lastEnd:])
		terminalBalanced = after == "" || isOnlyClosingFences(after)
		add(body[brace:lastEnd], terminalBalanced)
	}
	if !terminalBalanced {
		if raw, rawTerminal := rawFencePayload(body, brace, fenceChar, fenceLen); raw != "" {
			add(raw, rawTerminal)
		}
	}
	return out
}

func payloadAndTerminalAfterFence(text string, start int, fenceChar byte, fenceLen int, allowLeadingProse bool) (string, bool) {
	cands := payloadsAfterFence(text, start, fenceChar, fenceLen, allowLeadingProse)
	if len(cands) == 0 {
		return "", false
	}
	return cands[0].payload, cands[0].terminal
}

func isClosingFenceLine(line string) bool {
	if len(line) < 3 || (line[0] != '`' && line[0] != '~') {
		return false
	}
	ch := line[0]
	for i := 0; i < len(line); i++ {
		if line[i] != ch {
			return false
		}
	}
	return true
}

func isOnlyClosingFences(s string) bool {
	for _, line := range strings.Split(s, "\n") {
		t := strings.TrimSpace(line)
		if t == "" {
			continue
		}
		if !isClosingFenceLine(t) {
			return false
		}
	}
	return true
}

// fencedToolCallCandidates returns fenced candidates in priority order:
// 1. A leading ```json / ```tool_calls / (when allowBare) bare ``` fence.
// 2. All explicit ```tool_calls / ```tool_call fences anywhere in text.
// 3. Any terminal ```json / bare ``` fence after prose when allowBare is true.
func fencedToolCallCandidates(text string, allowBare bool) []fenceCandidate {
	var out []fenceCandidate
	add := func(payload string, requireArgs bool) {
		payload = strings.TrimSpace(payload)
		if payload == "" {
			return
		}
		for _, existing := range out {
			if existing.payload == payload && existing.requireArgs == requireArgs {
				return
			}
		}
		out = append(out, fenceCandidate{payload: payload, requireArgs: requireArgs})
	}

	fences := scanMarkdownFences(text)
	if len(fences) > 0 && fences[0].start == 0 {
		f0 := fences[0]
		switch {
		case isJSONFenceInfo(f0.info), isToolCallFenceInfo(f0.info), allowBare && f0.info == "":
			for _, fp := range payloadsAfterFence(text, f0.bodyStart, f0.fenceChar, f0.fenceLen, isToolCallFenceInfo(f0.info)) {
				add(fp.payload, false)
			}
		}
	}
	for _, f := range fences {
		if isToolCallFenceInfo(f.info) {
			for _, fp := range payloadsAfterFence(text, f.bodyStart, f.fenceChar, f.fenceLen, true) {
				add(fp.payload, false)
			}
		}
	}
	for _, marker := range []string{"```tool_calls", "```tool_call"} {
		pos := 0
		for pos < len(text) {
			idx := strings.Index(text[pos:], marker)
			if idx < 0 {
				break
			}
			absIdx := pos + idx
			// Avoid splitting ```tool_calls when searching for ```tool_call.
			if marker == "```tool_call" && strings.HasPrefix(text[absIdx:], "```tool_calls") {
				pos = absIdx + len("```tool_calls")
				continue
			}
			for _, fp := range payloadsAfterFence(text, absIdx+len(marker), '`', 3, true) {
				add(fp.payload, false)
			}
			pos = absIdx + len(marker)
		}
	}
	if allowBare {
		for _, f := range fences {
			if f.start > 0 && (isJSONFenceInfo(f.info) || f.info == "") {
				for _, fp := range payloadsAfterFence(text, f.bodyStart, f.fenceChar, f.fenceLen, false) {
					if fp.payload != "" && fp.terminal {
						add(fp.payload, true)
					}
				}
			}
		}
	}
	return out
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

func NormalizeToolCalls(calls []ToolCall, declared []string) []ToolCall {
	if len(declared) == 0 {
		return calls
	}
	for i := range calls {
		calls[i].Function.Name = ResolveToolName(calls[i].Function.Name, declared)
	}
	return calls
}

func firstRawArg(raws ...json.RawMessage) (json.RawMessage, bool) {
	for _, r := range raws {
		if len(bytes.TrimSpace(r)) > 0 {
			return r, true
		}
	}
	return nil, false
}

func normalizeRawCandidate(r rawToolCallCandidate, requireArgs bool) (toolCallCandidate, bool) {
	if strings.TrimSpace(r.Name) != "" {
		arg, ok := firstRawArg(r.Arguments, r.Args, r.Parameters, r.Input)
		if requireArgs && !ok {
			return toolCallCandidate{}, false
		}
		return toolCallCandidate{Name: r.Name, Arguments: arg}, true
	}
	if r.Function != nil && strings.TrimSpace(r.Function.Name) != "" {
		arg, ok := firstRawArg(r.Function.Arguments, r.Function.Args, r.Function.Parameters, r.Function.Input)
		if requireArgs && !ok {
			return toolCallCandidate{}, false
		}
		return toolCallCandidate{Name: r.Function.Name, Arguments: arg}, true
	}
	return toolCallCandidate{}, false
}

func collectNormalizedCandidates(raws []rawToolCallCandidate, requireArgs bool) []toolCallCandidate {
	var out []toolCallCandidate
	for _, r := range raws {
		if c, ok := normalizeRawCandidate(r, requireArgs); ok {
			out = append(out, c)
		}
	}
	return out
}

func parseToolCallCandidatesStrict(trimmed string, requireArgs bool) []toolCallCandidate {
	var arr []rawToolCallCandidate
	if err := json.Unmarshal([]byte(trimmed), &arr); err == nil {
		if cands := collectNormalizedCandidates(arr, requireArgs); len(cands) > 0 {
			return cands
		}
	}
	var wrapper struct {
		ToolCalls []rawToolCallCandidate `json:"tool_calls"`
	}
	if err := json.Unmarshal([]byte(trimmed), &wrapper); err == nil && len(wrapper.ToolCalls) > 0 {
		if cands := collectNormalizedCandidates(wrapper.ToolCalls, requireArgs); len(cands) > 0 {
			return cands
		}
	}
	var single rawToolCallCandidate
	if err := json.Unmarshal([]byte(trimmed), &single); err == nil {
		if c, ok := normalizeRawCandidate(single, requireArgs); ok {
			return []toolCallCandidate{c}
		}
	}
	if strings.HasPrefix(trimmed, "{") {
		dec := json.NewDecoder(strings.NewReader(trimmed))
		var multi []toolCallCandidate
		valid := true
		for {
			var item rawToolCallCandidate
			err := dec.Decode(&item)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				valid = false
				break
			}
			if c, ok := normalizeRawCandidate(item, requireArgs); ok {
				multi = append(multi, c)
			}
		}
		if valid && len(multi) > 0 {
			return multi
		}
	}
	return nil
}

func parseToolCallCandidates(block string, requireArgs bool) []toolCallCandidate {
	trimmed := strings.TrimSpace(block)
	if trimmed == "" {
		return nil
	}
	if cands := parseToolCallCandidatesStrict(trimmed, requireArgs); len(cands) > 0 {
		return cands
	}
	if repaired := repairToolCallJSON(trimmed, false); repaired != trimmed {
		if cands := parseToolCallCandidatesStrict(repaired, requireArgs); len(cands) > 0 {
			return cands
		}
	}
	if repaired := repairToolCallJSON(trimmed, true); repaired != trimmed {
		return parseToolCallCandidatesStrict(repaired, requireArgs)
	}
	return nil
}

func ExtractToolCalls(response string, allowBare bool) ([]ToolCall, bool) {
	return ExtractToolCallsWithSchemas(response, allowBare, nil, nil)
}

func extractJSONToolCalls(response string, allowBare bool) ([]ToolCall, bool) {
	trimmed := strings.TrimSpace(response)

	// Candidates are tried in order. A bare payload leads when tools were declared
	// and the response opens with a JSON container: its arguments may contain a
	// fence marker ("echo ```json"), which would otherwise be mistaken for the
	// payload terminator. The fenced form stays as fallback so a fenced block after
	// prose is still recovered.
	var blocks []fenceCandidate
	if allowBare && (strings.HasPrefix(trimmed, "[") || strings.HasPrefix(trimmed, "{")) {
		if end := jsonValueEnd(trimmed, 0); end > 0 {
			blocks = append(blocks, fenceCandidate{payload: strings.TrimSpace(trimmed[:end])})
			if end < len(trimmed) {
				blocks = append(blocks, fenceCandidate{payload: trimmed})
			}
		} else {
			blocks = append(blocks, fenceCandidate{payload: trimmed})
		}
	}
	blocks = append(blocks, fencedToolCallCandidates(trimmed, allowBare)...)

	var candidates []toolCallCandidate
	for _, block := range blocks {
		if parsed := parseToolCallCandidates(block.payload, block.requireArgs); len(parsed) > 0 {
			candidates = parsed
			break
		}
	}

	return buildToolCalls(candidates)
}
