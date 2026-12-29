package openai

import (
	"encoding/json"
	"regexp"
	"strings"
	"unicode"
)

// Damaged parameter openings seen from Gemini. Each still names the argument
// explicitly; none is accepted by position or for an undeclared key.
var (
	damagedParameterOpen   = regexp.MustCompile(`^<parameter[ \t]+name[ \t]*=[ \t]*(?:"([A-Za-z_][A-Za-z0-9_.-]*)"?|'([A-Za-z_][A-Za-z0-9_.-]*)'?|([A-Za-z_][A-Za-z0-9_.-]*))(?:[ \t]+type[ \t]*=[ \t]*(?:"[^"]*"|'[^']*'|[^\s>]+))*[ \t]*>`)
	shorthandParameterOpen = regexp.MustCompile(`^<([A-Za-z_][A-Za-z0-9_.-]*)">`)
	elementParameterOpen   = regexp.MustCompile(`^<([A-Za-z_][A-Za-z0-9_.-]*)>`)
)

// RepairParameterTags rewrites damaged parameter tags in a leading
// <function_calls> block into canonical ones, and collapses a repeated closing
// wrapper. It only touches tags at parameter boundaries, only for arguments the
// invoked tool declares, and only when an explicit closing tag ends the value.
// Values are copied byte for byte. It returns the number of repairs, or zero
// when the block needs anything else; the caller must still parse the result.
func RepairParameterTags(response string, tools []json.RawMessage) (string, int) {
	body, ok := strings.CutPrefix(strings.TrimSpace(response), "<function_calls>")
	if !ok {
		return "", 0
	}
	fixes := 0
	body, ok = strings.CutSuffix(body, "</function_calls>")
	if !ok {
		return "", 0
	}
	for {
		inner, again := strings.CutSuffix(strings.TrimRightFunc(body, unicode.IsSpace), "</function_calls>")
		if !again {
			break
		}
		body = inner
		fixes++
	}
	names := ToolNamesFromSpecs(tools)
	props := map[string]map[string]json.RawMessage{}
	for _, raw := range tools {
		var tool struct {
			Function struct {
				Name       string
				Parameters struct{ Properties map[string]json.RawMessage }
			}
		}
		if json.Unmarshal(raw, &tool) == nil {
			props[tool.Function.Name] = tool.Function.Parameters.Properties
		}
	}
	var b strings.Builder
	b.WriteString("<function_calls>")
	rest := body
	space := func() {
		trimmed := strings.TrimLeftFunc(rest, unicode.IsSpace)
		b.WriteString(rest[:len(rest)-len(trimmed)])
		rest = trimmed
	}
	for space(); rest != ""; space() {
		invoke := invokePattern.FindStringSubmatch(rest)
		if invoke == nil {
			return "", 0
		}
		declared := props[ResolveToolName(invoke[1], names)]
		b.WriteString(invoke[0])
		rest = rest[len(invoke[0]):]
		for space(); !strings.HasPrefix(rest, "</invoke>"); space() {
			if open := parameterPattern.FindString(rest); open != "" {
				value, after, closed := strings.Cut(rest[len(open):], "</parameter>")
				if !closed {
					return "", 0
				}
				b.WriteString(open + value + "</parameter>")
				rest = after
				continue
			}
			key, open, elementClose := "", "", ""
			if m := damagedParameterOpen.FindStringSubmatch(rest); m != nil {
				for _, candidate := range m[1:4] {
					if candidate != "" {
						key = candidate
						break
					}
				}
				open = m[0]
			} else if m := shorthandParameterOpen.FindStringSubmatch(rest); m != nil {
				key, open = m[1], m[0]
			} else if m := elementParameterOpen.FindStringSubmatch(rest); m != nil {
				key, open, elementClose = m[1], m[0], "</"+m[1]+">"
			}
			if _, ok := declared[key]; key == "" || !ok {
				return "", 0
			}
			after := rest[len(open):]
			end, closeLen := strings.Index(after, "</parameter>"), len("</parameter>")
			if elementClose != "" {
				if i := strings.Index(after, elementClose); i >= 0 && (end < 0 || i < end) {
					end, closeLen = i, len(elementClose)
				}
			}
			if end < 0 {
				return "", 0
			}
			value := after[:end]
			for _, marker := range []string{"<invoke", "</invoke", "<parameter", "<function_calls", "</function_calls"} {
				if strings.Contains(value, marker) {
					return "", 0
				}
			}
			b.WriteString(`<parameter name="` + key + `">` + value + "</parameter>")
			rest = after[end+closeLen:]
			fixes++
		}
		b.WriteString("</invoke>")
		rest = rest[len("</invoke>"):]
	}
	if fixes == 0 {
		return "", 0
	}
	b.WriteString("</function_calls>")
	return b.String(), fixes
}

// ACPMarkers are protocol frame openings held while streaming XML tool turns.
var ACPMarkers = [...]string{"<function_calls", "<invoke", "<parameter", "```tool_calls"}

// MixedTextEnd returns the byte offset up to which streamed text contains no
// complete or partial protocol marker.
func MixedTextEnd(text string, sent int) int {
	for pos := sent; pos < len(text); pos++ {
		if text[pos] != '<' && text[pos] != '`' {
			continue
		}
		for _, marker := range ACPMarkers {
			suffix := text[pos:]
			if strings.HasPrefix(marker, suffix) {
				return pos
			}
			if strings.HasPrefix(suffix, marker) && strings.ContainsRune(" \t\n\r>/'\"_", rune(suffix[len(marker)])) {
				return pos
			}
		}
	}
	return len(text)
}

const AmbiguousToolBoundary = -2

// ToolBoundary locates a non-quoted protocol frame boundary in text, returning
// -1 when none exists and AmbiguousToolBoundary for unclosed quoted spans.
func ToolBoundary(text string) int {
	for pos := 0; pos < len(text); {
		i := MixedTextEnd(text, pos)
		if i == len(text) || len(text)-i < 5 {
			return -1
		}
		literal := false
		for pos < i {
			if text[pos] != '`' && !strings.HasPrefix(text[pos:], "~~~") {
				pos++
				continue
			}
			end := pos + 1
			for end < len(text) && text[end] == text[pos] {
				end++
			}
			closeAt := strings.Index(text[end:], text[pos:end])
			if closeAt < 0 {
				return AmbiguousToolBoundary
			}
			pos = end + closeAt + (end - pos)
			if pos > i {
				literal = true
				break
			}
		}
		if literal {
			continue
		}
		prefix := text[:i]
		trimmed := strings.TrimSpace(prefix)
		line := prefix[strings.LastIndexByte(prefix, '\n')+1:]
		if end := strings.IndexByte(text[i:], '>'); end > 1 && strings.HasPrefix(text[i:], "<") && strings.HasPrefix(text[i+end:], "> ") && !strings.ContainsAny(text[i+1:i+end], " \t\r\n<\"") {
			rest := strings.TrimSpace(text[i+end+1:])
			if rest != "" && !strings.HasPrefix(rest, "<") && !strings.Contains(rest, "</") {
				pos = i + end + 1
				continue
			}
		}
		if strings.HasSuffix(trimmed, ":") || strings.HasSuffix(trimmed, "\"") || strings.HasSuffix(trimmed, "'") || strings.HasPrefix(strings.TrimSpace(line), ">") || strings.HasPrefix(line, "    ") || strings.HasPrefix(line, "\t") {
			end := strings.Index(text[i:], "</function_calls>")
			if end < 0 {
				return AmbiguousToolBoundary
			}
			if strings.Contains(text[i+1:i+end], "<function_calls>") {
				if strings.HasSuffix(trimmed, ":") && strings.TrimSpace(line) == "" {
					return i
				}
				return AmbiguousToolBoundary
			}
			pos = i + end + len("</function_calls>")
			continue
		}
		return i
	}
	return -1
}

// MaskCodeSpans blanks Markdown inline and fenced code spans while preserving offsets.
func MaskCodeSpans(text string) string {
	b := []byte(text)
	for pos := 0; pos < len(text); {
		if text[pos] != '`' && !strings.HasPrefix(text[pos:], "~~~") {
			pos++
			continue
		}
		end := pos + 1
		for end < len(text) && text[end] == text[pos] {
			end++
		}
		closeAt := strings.Index(text[end:], text[pos:end])
		if closeAt < 0 {
			break
		}
		stop := end + closeAt + (end - pos)
		for i := pos; i < stop; i++ {
			if b[i] != '\n' && b[i] != '\r' {
				b[i] = ' '
			}
		}
		pos = stop
	}
	return string(b)
}

// ProtocolValueEnd keeps a literal closing tag inside a value masked for the
// log-only protocol shape helper. It is not used for safety decisions.
func ProtocolValueEnd(body string) int {
	for search := 0; ; {
		i := strings.Index(body[search:], "</parameter>")
		if i < 0 {
			return -1
		}
		at := search + i
		rest := strings.TrimLeft(body[at+len("</parameter>"):], " \t\r\n")
		if rest == "" || strings.HasPrefix(rest, "</invoke") || strings.HasPrefix(rest, "<invoke") ||
			strings.HasPrefix(rest, "<parameter") || strings.HasPrefix(rest, "<function_calls") ||
			strings.HasPrefix(rest, "</function_calls") {
			return at + len("</parameter>")
		}
		search = at + len("</parameter>")
	}
}

var protocolTag = regexp.MustCompile(`</?([A-Za-z_][A-Za-z0-9_.-]{0,39})`)

var protocolShapeTagNames = map[string]bool{
	"function_calls": true,
	"invoke":         true,
	"parameter":      true,
	"invoke_calls":   true,
}

// ProtocolTagShape names the distinct elements of a rejected frame in order,
// skipping parameter values, so logs show its structure without its content.
func ProtocolTagShape(text string) string {
	var names []string
	seen := map[string]bool{}
	for text != "" && len(names) < 12 {
		loc := protocolTag.FindStringSubmatchIndex(text)
		if loc == nil {
			break
		}
		rawName, opening := text[loc[2]:loc[3]], text[loc[0]+1] != '/'
		name := rawName
		if !protocolShapeTagNames[name] {
			name = "other"
		}
		text = text[loc[1]:]
		if !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
		if rawName == "parameter" && opening {
			if end := ProtocolValueEnd(text); end >= 0 {
				text = text[end:]
			} else if _, rest, ok := strings.Cut(text, "</parameter>"); ok {
				text = rest
			} else {
				break
			}
		}
	}
	return strings.Join(names, ",")
}
