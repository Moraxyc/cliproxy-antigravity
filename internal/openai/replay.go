package openai

import (
	"encoding/json"
	"strings"
)

// ReplayLayout records renderer-computed offsets for hybrid staging and
// repeated-result references. Callers must not derive offsets from transcript text.
type ReplayLayout struct {
	Head       int
	Boundaries []int
	Results    []ResultSpan
}

// ResultSpan locates one large plain-text tool result inside the rendered prompt.
type ResultSpan struct{ Start, Size, Message int }

// ParameterFix replaces one malformed parameter value span before re-parsing.
type ParameterFix struct {
	Start, End int
	Value      string
}

// RepairJSXReply escapes literal JSX space expressions inside malformed JSON
// string values of explicitly closed object/array parameters. It reparses the
// whole batch and never guesses delimiters or changes scalar types.
func RepairJSXReply(response string, tools []json.RawMessage) (string, int) {
	text := strings.TrimSpace(response)
	for _, wrapper := range toolCallWrappers {
		body, ok := strings.CutPrefix(text, wrapper.open)
		if !ok {
			continue
		}
		body, ok = strings.CutSuffix(body, wrapper.close)
		if !ok {
			break
		}
		body = strings.TrimSpace(body)
		var fixes []ParameterFix
		if calls, _ := parseInvokes(body, tools, ToolNamesFromSpecs(tools), &fixes, nil); len(calls) == 0 || len(fixes) == 0 {
			break
		}
		var b strings.Builder
		b.WriteString(wrapper.open)
		pos := 0
		for _, fix := range fixes {
			b.WriteString(body[pos:fix.Start])
			b.WriteString(fix.Value)
			pos = fix.End
		}
		b.WriteString(body[pos:])
		b.WriteString(wrapper.close)
		if _, valid := ParseToolCalls(b.String(), tools); valid {
			return b.String(), len(fixes)
		}
	}
	return "", 0
}

// escapeJSXSpace only escapes an exact JSX space expression inside an existing
// JSON string. It never touches valid JSON or guesses missing delimiters.
func escapeJSXSpace(value string) (string, bool) {
	const raw = `{" "}`
	if !strings.Contains(value, raw) {
		return "", false
	}
	var b strings.Builder
	inside := false
	last := 0
	for i := 0; i < len(value); i++ {
		switch value[i] {
		case '\\':
			if inside {
				i++
			}
		case '"':
			inside = !inside
		case '{':
			if inside && strings.HasPrefix(value[i:], raw) {
				b.WriteString(value[last:i])
				b.WriteString(`{\" \"}`)
				i += len(raw) - 1
				last = i + 1
			}
		}
	}
	if last == 0 {
		return "", false
	}
	b.WriteString(value[last:])
	fixed := b.String()
	return fixed, json.Valid([]byte(fixed))
}
