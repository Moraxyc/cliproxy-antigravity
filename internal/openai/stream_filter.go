package openai

import (
	"encoding/json"
	"strings"
	"unicode"
)

type ToolPrefixState int

const (
	ToolPrefixPending ToolPrefixState = iota
	ToolPrefixMatch
	ToolPrefixNone
	toolPrefixPending = ToolPrefixPending
	toolPrefixMatch   = ToolPrefixMatch
	toolPrefixNone    = ToolPrefixNone
)

// ToolCallPrefixState reports whether streamed text starts a tool-call block,
// cannot start one, or is still too short to tell (e.g. a lone "`").
func ToolCallPrefixState(text string) ToolPrefixState {
	return toolCallPrefixState(text)
}

func toolCallPrefixState(text string) ToolPrefixState {
	trimmed := strings.TrimLeftFunc(text, unicode.IsSpace)
	if trimmed == "" {
		return toolPrefixPending
	}
	pending := false
	for _, wrapper := range toolCallWrappers {
		if strings.HasPrefix(trimmed, wrapper.open) {
			return toolPrefixMatch
		}
		if strings.HasPrefix(wrapper.open, trimmed) {
			pending = true
		}
	}
	if pending {
		return toolPrefixPending
	}
	return toolPrefixNone
}

// ToolStreamFilter holds leading text while it may start a <function_calls> (or
// legacy ```tool_calls) wrapper so tool invocations are not leaked as delta.content.
type ToolStreamFilter struct {
	buf          strings.Builder
	emitted      int
	decisionPend bool
	isToolStream bool
	holdMixed    bool
}

func NewToolStreamFilter(hasTools bool) *ToolStreamFilter {
	return &ToolStreamFilter{decisionPend: hasTools}
}

// NewToolStreamFilterWithMixed also holds back protocol frame markers that
// appear after leading prose in XML tool mode.
func NewToolStreamFilterWithMixed(hasTools, holdMixed bool) *ToolStreamFilter {
	return &ToolStreamFilter{decisionPend: hasTools, holdMixed: hasTools && holdMixed}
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
	if f.decisionPend {
		switch toolCallPrefixState(f.buf.String()) {
		case toolPrefixMatch:
			f.isToolStream = true
			f.decisionPend = false
		case toolPrefixNone:
			f.decisionPend = false
		}
	}
	if f.isToolStream || f.decisionPend {
		return ""
	}
	full := f.buf.String()
	end := len(full)
	if f.holdMixed {
		end = MixedTextEnd(full, f.emitted)
		if end == f.emitted {
			return ""
		}
	}
	out := full[f.emitted:end]
	f.emitted = end
	return out
}

// ReconcileTerminal resolves the final response at stream completion against any
// deltas already delivered or held back as a potential tool-call block.
// The final result may complete the held deltas or trim their outer whitespace,
// but cannot change their content or replace delivered text.
func (f *ToolStreamFilter) ReconcileTerminal(terminalResponse string, tools []json.RawMessage) (fullResponse string, toolCalls []ToolCall, isToolCall bool, pendingContent string, err error) {
	fullResponse = terminalResponse
	if strings.TrimSpace(fullResponse) == "" {
		fullResponse = f.Text()
	}
	if strings.TrimSpace(fullResponse) == "" {
		return fullResponse, nil, false, "", nil
	}
	if len(tools) > 0 && f.emitted == 0 {
		final := strings.TrimSpace(fullResponse)
		held := strings.TrimLeftFunc(f.Text(), unicode.IsSpace)
		calls, valid, toolErr := DecodeToolReply(final, tools)
		if toolErr != nil {
			return fullResponse, nil, false, "", toolErr
		}
		if strings.HasPrefix(final, held) || final == strings.TrimRightFunc(held, unicode.IsSpace) {
			toolCalls, isToolCall = calls, valid
		}
	}
	if isToolCall {
		return fullResponse, toolCalls, true, "", nil
	}
	if pending, extends := strings.CutPrefix(fullResponse, f.EmittedText()); extends && pending != "" {
		pendingContent = pending
	}
	return fullResponse, nil, false, pendingContent, nil
}
