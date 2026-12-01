package openai

import (
	"strings"
	"unicode"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
)

type ToolPrefixState int

const (
	toolPrefixPending ToolPrefixState = iota
	toolPrefixMatch
	toolPrefixNone
)

var toolCallFenceTags = []string{"tool_calls", "tool_call", "toolcalls", "tool-calls", "json"}

func fenceTagPrefixState(line string) ToolPrefixState {
	lower := strings.ToLower(strings.TrimLeft(line, " \t\r"))
	if lower == "" {
		return toolPrefixPending
	}
	if lower[0] == '[' || lower[0] == '{' {
		return toolPrefixMatch
	}
	pending := false
	for _, tag := range toolCallFenceTags {
		if lower == tag || (strings.HasPrefix(lower, tag) && (lower[len(tag)] == ' ' || lower[len(tag)] == '\t' || lower[len(tag)] == '\r' || lower[len(tag)] == '[' || lower[len(tag)] == '{')) {
			return toolPrefixMatch
		}
		if strings.HasPrefix(tag, lower) {
			pending = true
		}
	}
	if pending {
		return toolPrefixPending
	}
	return toolPrefixNone
}

// toolCallPrefixState reports whether streamed text starts a tool-call block, cannot start one,
// or is still too short to tell (e.g. a lone "`" or "```\n").
func toolCallPrefixState(text string) ToolPrefixState {
	return toolCallPrefixStateFor(text, true)
}

func toolCallPrefixStateFor(text string, allowTags bool) ToolPrefixState {
	trimmed := strings.TrimLeftFunc(text, unicode.IsSpace)
	if trimmed == "" {
		return toolPrefixPending
	}
	if trimmed[0] == '[' || trimmed[0] == '{' {
		return toolPrefixMatch
	}
	if allowTags && trimmed[0] == '<' {
		return tagToolPrefixState(trimmed)
	}
	if trimmed[0] != '`' && trimmed[0] != '~' {
		return toolPrefixNone
	}
	ch := trimmed[0]
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n < 3 {
		if n == len(trimmed) {
			return toolPrefixPending
		}
		return toolPrefixNone
	}
	rest := trimmed[n:]
	nl := strings.IndexByte(rest, '\n')
	if nl < 0 {
		if st := fenceTagPrefixState(rest); st != toolPrefixNone {
			return st
		}
		if allowTags && xmlFenceTagPrefixState(rest) != toolPrefixNone {
			return toolPrefixPending
		}
		return toolPrefixNone
	}
	header := rest[:nl]
	if strings.TrimSpace(header) == "" {
		inner := strings.TrimLeftFunc(rest[nl+1:], unicode.IsSpace)
		if inner == "" {
			return toolPrefixPending
		}
		if inner[0] == '[' || inner[0] == '{' {
			return toolPrefixMatch
		}
		if allowTags && inner[0] == '<' {
			return tagToolPrefixState(inner)
		}
		if inner[0] == '`' || inner[0] == '~' {
			return toolCallPrefixStateFor(inner, allowTags)
		}
		return toolPrefixNone
	}
	if allowTags && xmlFenceTagPrefixState(header) == toolPrefixMatch {
		inner := strings.TrimLeftFunc(rest[nl+1:], unicode.IsSpace)
		if inner == "" {
			return toolPrefixPending
		}
		return tagToolPrefixState(inner)
	}
	return fenceTagPrefixState(header)
}

type midFenceState int

const (
	midFencePending midFenceState = iota
	midFenceToolCall
	midFenceNotToolCall
)

func midStreamFenceState(cand string, fenceChar byte, fenceLen int) midFenceState {
	rest := cand[fenceLen:]
	nl := strings.IndexByte(rest, '\n')
	if nl < 0 {
		switch fenceTagPrefixState(rest) {
		case toolPrefixNone:
			return midFenceNotToolCall
		case toolPrefixMatch:
			info, _ := parseFenceHeader(rest)
			if isToolCallFenceInfo(info) {
				return midFenceToolCall
			}
			return midFencePending
		default:
			return midFencePending
		}
	}
	header := rest[:nl]
	info, inlineOffset := parseFenceHeader(header)
	if isToolCallFenceInfo(info) {
		return midFenceToolCall
	}
	if info != "" && !isJSONFenceInfo(info) {
		return midFenceNotToolCall
	}
	bodyStart := nl + 1
	if inlineOffset >= 0 {
		bodyStart = inlineOffset
	}
	inner := strings.TrimLeftFunc(rest[bodyStart:], unicode.IsSpace)
	if inner == "" {
		return midFencePending
	}
	if inner[0] != '[' && inner[0] != '{' {
		if inner[0] == '`' || inner[0] == '~' {
			innerCh := inner[0]
			innerN := 0
			for innerN < len(inner) && inner[innerN] == innerCh {
				innerN++
			}
			if innerN < 3 {
				if innerN == len(inner) {
					return midFencePending
				}
				return midFenceNotToolCall
			}
			return midStreamFenceState(inner, innerCh, innerN)
		}
		return midFenceNotToolCall
	}
	end := jsonValueEnd(inner, 0)
	if end <= 0 {
		return midFencePending
	}
	lastEnd := end
	if inner[0] == '{' {
		for {
			ws := lastEnd
			for ws < len(inner) && unicode.IsSpace(rune(inner[ws])) {
				ws++
			}
			if ws >= len(inner) || inner[ws] != '{' {
				break
			}
			nextEnd := jsonValueEnd(inner, ws)
			if nextEnd <= 0 {
				return midFencePending
			}
			lastEnd = nextEnd
		}
	}
	payload := strings.TrimSpace(inner[:lastEnd])
	if len(parseToolCallCandidates(payload, true)) == 0 {
		return midFenceNotToolCall
	}
	after := strings.TrimSpace(inner[lastEnd:])
	if after == "" {
		return midFencePending
	}
	if isStreamingClosingFences(after, fenceChar, fenceLen) {
		return midFencePending
	}
	return midFenceNotToolCall
}

func isStreamingClosingFences(after string, fenceChar byte, fenceLen int) bool {
	fullFence := strings.Repeat(string(fenceChar), fenceLen)
	lines := strings.Split(after, "\n")
	for idx, line := range lines {
		t := strings.TrimSpace(line)
		if t == "" {
			continue
		}
		if idx == len(lines)-1 && (strings.HasPrefix(fullFence, t) || strings.HasPrefix("```", t) || strings.HasPrefix("~~~", t)) {
			return true
		}
		if !isClosingFenceLine(t) {
			return false
		}
	}
	return true
}

// ToolStreamFilter buffers potential tool-call blocks during streaming so fenced
// tool_calls payloads are not leaked as delta.content while preserving live text streaming.
type ToolStreamFilter struct {
	hasTools     bool
	allowTags    bool
	buf          strings.Builder
	emitted      int
	suppressRest bool
	fenceChar    byte
	fenceLen     int
}

func NewToolStreamFilter(hasTools bool) *ToolStreamFilter {
	return NewToolStreamFilterForFormat(hasTools, config.ToolCallFormatTag)
}

func NewToolStreamFilterForFormat(hasTools bool, toolFormat string) *ToolStreamFilter {
	return &ToolStreamFilter{
		hasTools:  hasTools,
		allowTags: toolFormat != config.ToolCallFormatJSON,
	}
}

func (f *ToolStreamFilter) Text() string {
	return f.buf.String()
}

func (f *ToolStreamFilter) Len() int {
	return f.buf.Len()
}

func (f *ToolStreamFilter) EmittedText() string {
	return f.buf.String()[:f.emitted]
}

func (f *ToolStreamFilter) Tail() string {
	if f.emitted >= f.buf.Len() {
		return ""
	}
	return f.buf.String()[f.emitted:]
}

func (f *ToolStreamFilter) Feed(delta string) string {
	if delta == "" {
		return ""
	}
	f.buf.WriteString(delta)
	if !f.hasTools {
		f.emitted = f.buf.Len()
		return delta
	}
	if f.suppressRest {
		return ""
	}
	full := f.buf.String()
	if f.emitted == 0 {
		switch toolCallPrefixStateFor(full, f.allowTags) {
		case toolPrefixPending:
			return ""
		case toolPrefixMatch:
			f.suppressRest = true
			return ""
		case toolPrefixNone:
		}
	}
	safeEnd := f.scanSafeEnd(full, f.emitted)
	if safeEnd <= f.emitted {
		return ""
	}
	out := full[f.emitted:safeEnd]
	f.emitted = safeEnd
	return out
}

func (f *ToolStreamFilter) scanSafeEnd(full string, pos int) int {
	for pos < len(full) {
		isLineStart := pos == 0 || full[pos-1] == '\n'
		nl := strings.IndexByte(full[pos:], '\n')
		if !isLineStart {
			if nl < 0 {
				return len(full)
			}
			pos = pos + nl + 1
			continue
		}

		if f.fenceLen > 0 {
			p := pos
			for p < len(full) && (full[p] == ' ' || full[p] == '\t') {
				p++
			}
			if p < len(full) && full[p] == f.fenceChar {
				n := 0
				for p+n < len(full) && full[p+n] == f.fenceChar {
					n++
				}
				if nl < 0 {
					if p+n == len(full) || (n >= f.fenceLen && strings.TrimSpace(full[p+n:]) == "") {
						return pos
					}
					return len(full)
				}
				lineEnd := pos + nl + 1
				if n >= f.fenceLen && strings.TrimSpace(full[p+n:pos+nl]) == "" {
					f.fenceChar = 0
					f.fenceLen = 0
				}
				pos = lineEnd
				continue
			}
			if nl < 0 {
				return len(full)
			}
			pos = pos + nl + 1
			continue
		}

		p := pos
		for p < len(full) && (full[p] == ' ' || full[p] == '\t') {
			p++
		}
		if p == len(full) {
			return pos
		}
		if f.allowTags && full[p] == '<' {
			switch tagToolPrefixState(full[p:]) {
			case toolPrefixPending:
				return pos
			case toolPrefixMatch:
				f.suppressRest = true
				return pos
			case toolPrefixNone:
			}
		}
		if full[p] != '`' && full[p] != '~' {
			if nl < 0 {
				return len(full)
			}
			pos = pos + nl + 1
			continue
		}
		ch := full[p]
		n := 0
		for p+n < len(full) && full[p+n] == ch {
			n++
		}
		if n < 3 {
			if p+n == len(full) {
				return pos
			}
			if nl < 0 {
				return len(full)
			}
			pos = pos + nl + 1
			continue
		}
		switch midStreamFenceState(full[p:], ch, n) {
		case midFencePending:
			return pos
		case midFenceToolCall:
			f.suppressRest = true
			return pos
		case midFenceNotToolCall:
			f.fenceChar = ch
			f.fenceLen = n
			if nl < 0 {
				return len(full)
			}
			pos = pos + nl + 1
		}
	}
	return pos
}
