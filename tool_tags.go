package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode"
)

const (
	toolCallFormatTag  = "tag"
	toolCallFormatJSON = "json"
	toolCallOpenTag    = "<tool_call"
	toolCallCloseTag   = "</tool_call>"
	argOpenTag         = "<arg"
	argCloseTag        = "</arg>"
)

func effectiveToolCallFormat(cfg pluginConfig) string {
	if strings.EqualFold(strings.TrimSpace(cfg.ToolCallFormat), toolCallFormatJSON) {
		return toolCallFormatJSON
	}
	return toolCallFormatTag
}

// toolSchemaMap maps tool name -> parameter name -> primary JSON Schema type.
type toolSchemaMap map[string]map[string]string

func declaredToolSchemas(payload []byte) toolSchemaMap {
	var req struct {
		Tools []json.RawMessage `json:"tools"`
	}
	if err := json.Unmarshal(payload, &req); err != nil {
		return nil
	}
	return toolSchemasFromSpecs(req.Tools)
}

func toolSchemasFromSpecs(tools []json.RawMessage) toolSchemaMap {
	if len(tools) == 0 {
		return nil
	}
	out := make(toolSchemaMap, len(tools))
	for _, raw := range tools {
		var spec struct {
			Function struct {
				Name       string `json:"name"`
				Parameters struct {
					Properties map[string]struct {
						Type json.RawMessage `json:"type"`
					} `json:"properties"`
				} `json:"parameters"`
			} `json:"function"`
		}
		if err := json.Unmarshal(raw, &spec); err != nil || strings.TrimSpace(spec.Function.Name) == "" {
			continue
		}
		params := make(map[string]string, len(spec.Function.Parameters.Properties))
		for pname, prop := range spec.Function.Parameters.Properties {
			if typ := primarySchemaType(prop.Type); typ != "" {
				params[pname] = typ
			}
		}
		out[spec.Function.Name] = params
	}
	return out
}

func primarySchemaType(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return strings.ToLower(strings.TrimSpace(s))
	}
	var list []string
	if json.Unmarshal(raw, &list) == nil {
		for _, item := range list {
			t := strings.ToLower(strings.TrimSpace(item))
			if t != "" && t != "null" {
				return t
			}
		}
	}
	return ""
}

func writeTagToolInstruction(b *strings.Builder, tools []json.RawMessage) {
	b.WriteString("[SYSTEM INSTRUCTION: CLIENT-SIDE TOOL CALLING]\n")
	b.WriteString("The client application has provided the following tools:\n")
	for _, tool := range tools {
		b.WriteString(compactJSON(string(tool)))
		b.WriteByte(10)
	}
	if names := toolNamesFromSpecs(tools); len(names) > 0 {
		b.WriteString("\nCall tools by these exact names (case-sensitive), never a paraphrase such as \"Agent\" for \"subagent\": ")
		b.WriteString(strings.Join(names, ", "))
		b.WriteByte(10)
	}
	b.WriteString("\nIf a client tool call is needed, reply ONLY with one or more <tool_call> blocks in this exact format (no markdown code fence, no preamble, no status line):\n")
	b.WriteString("<tool_call name=\"tool_name\">\n")
	b.WriteString("<arg name=\"param_name\">raw value</arg>\n")
	b.WriteString("</tool_call>\n")
	b.WriteString("Write string arguments directly inside <arg>...</arg> with NO JSON escaping (keep raw newlines, quotes, backslashes, and backticks verbatim). Write numbers, booleans, arrays, and objects as raw JSON inside <arg>...</arg>.\n")
	b.WriteString("If no tool call is needed, provide your regular assistant response without any <tool_call> block.\n")
	b.WriteString("Do not execute local commands for client tools; the client application will run them and return the result.\n\n")
}

func matchesDeclaredTool(name string, declared []string) (string, bool) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return "", false
	}
	if len(declared) == 0 {
		return trimmed, true
	}
	resolved := resolveToolName(trimmed, declared)
	for _, d := range declared {
		if d == resolved {
			return resolved, true
		}
	}
	return "", false
}

func tagToolPrefixState(trimmed string) toolPrefixState {
	if trimmed == "" {
		return toolPrefixPending
	}
	if trimmed[0] != 60 {
		return toolPrefixNone
	}
	lower := strings.ToLower(trimmed)
	if len(lower) < len(toolCallOpenTag) {
		if strings.HasPrefix(toolCallOpenTag, lower) {
			return toolPrefixPending
		}
		return toolPrefixNone
	}
	if !strings.HasPrefix(lower, toolCallOpenTag) {
		return toolPrefixNone
	}
	if len(lower) == len(toolCallOpenTag) {
		return toolPrefixPending
	}
	next := lower[len(toolCallOpenTag)]
	if next == 32 || next == 9 || next == 10 || next == 13 || next == 62 || next == 47 {
		return toolPrefixMatch
	}
	return toolPrefixNone
}

func xmlFenceTagPrefixState(line string) toolPrefixState {
	lower := strings.ToLower(strings.TrimLeft(line, " \t\r"))
	if lower == "" {
		return toolPrefixPending
	}
	if lower == "xml" || (strings.HasPrefix(lower, "xml") && (lower[3] == 32 || lower[3] == 9 || lower[3] == 13)) {
		return toolPrefixMatch
	}
	if strings.HasPrefix("xml", lower) {
		return toolPrefixPending
	}
	return toolPrefixNone
}

func unwrapLeadingTagFence(trimmed string) (string, bool) {
	if len(trimmed) < 3 || (trimmed[0] != 96 && trimmed[0] != 126) {
		return "", false
	}
	ch := trimmed[0]
	fenceLen := 0
	for fenceLen < len(trimmed) && trimmed[fenceLen] == ch {
		fenceLen++
	}
	if fenceLen < 3 {
		return "", false
	}
	nl := strings.IndexByte(trimmed[fenceLen:], 10)
	if nl < 0 {
		return "", false
	}
	info := strings.ToLower(strings.TrimSpace(trimmed[fenceLen : fenceLen+nl]))
	switch info {
	case "", "xml", "tool_call", "tool_calls", "toolcall", "tool-call", "tool-calls":
	default:
		return "", false
	}
	body := trimmed[fenceLen+nl+1:]
	if tagToolPrefixState(strings.TrimLeftFunc(body, unicode.IsSpace)) != toolPrefixMatch {
		return "", false
	}
	trimmedBody := strings.TrimRight(body, " \t\r\n")
	lastNL := strings.LastIndexByte(trimmedBody, 10)
	lastLine := trimmedBody
	if lastNL >= 0 {
		lastLine = trimmedBody[lastNL+1:]
	}
	closing := strings.TrimSpace(lastLine)
	if len(closing) >= fenceLen && strings.Trim(closing, string(ch)) == "" {
		if lastNL < 0 {
			return "", false
		}
		return trimmedBody[:lastNL], true
	}
	return body, true
}

type tagOpenMatch struct {
	start       int
	end         int
	name        string
	selfClosing bool
}

func parseOpenTagAt(s string, pos int, tagPrefix string) (tagOpenMatch, bool) {
	if pos < 0 || pos+len(tagPrefix) >= len(s) {
		return tagOpenMatch{}, false
	}
	if !strings.EqualFold(s[pos:pos+len(tagPrefix)], tagPrefix) {
		return tagOpenMatch{}, false
	}
	after := s[pos+len(tagPrefix)]
	if after != 32 && after != 9 && after != 10 && after != 13 && after != 62 && after != 47 {
		return tagOpenMatch{}, false
	}
	var quote byte
	i := pos + len(tagPrefix)
	for i < len(s) {
		c := s[i]
		if quote != 0 {
			if c == quote {
				quote = 0
			}
			i++
			continue
		}
		if c == 34 || c == 39 {
			quote = c
			i++
			continue
		}
		if c == 10 || c == 13 {
			return tagOpenMatch{}, false
		}
		if c == 62 {
			attrs := s[pos+len(tagPrefix) : i]
			selfClosing := strings.HasSuffix(strings.TrimSpace(attrs), "/")
			if selfClosing {
				attrs = strings.TrimSuffix(strings.TrimSpace(attrs), "/")
			}
			return tagOpenMatch{
				start:       pos,
				end:         i + 1,
				name:        extractTagAttr(attrs, "name"),
				selfClosing: selfClosing,
			}, true
		}
		i++
	}
	return tagOpenMatch{}, false
}

func extractTagAttr(attrs, attrName string) string {
	i := 0
	for i < len(attrs) {
		for i < len(attrs) && (attrs[i] == 32 || attrs[i] == 9) {
			i++
		}
		keyStart := i
		for i < len(attrs) && attrs[i] != 61 && attrs[i] != 32 && attrs[i] != 9 {
			i++
		}
		key := attrs[keyStart:i]
		for i < len(attrs) && (attrs[i] == 32 || attrs[i] == 9) {
			i++
		}
		if i >= len(attrs) || attrs[i] != 61 {
			continue
		}
		i++
		for i < len(attrs) && (attrs[i] == 32 || attrs[i] == 9) {
			i++
		}
		if i >= len(attrs) {
			break
		}
		var val string
		if attrs[i] == 34 || attrs[i] == 39 {
			q := attrs[i]
			i++
			valStart := i
			for i < len(attrs) && attrs[i] != q {
				i++
			}
			val = attrs[valStart:i]
			if i < len(attrs) {
				i++
			}
		} else {
			valStart := i
			for i < len(attrs) && attrs[i] != 32 && attrs[i] != 9 {
				i++
			}
			val = attrs[valStart:i]
		}
		if strings.EqualFold(key, attrName) {
			return val
		}
	}
	return ""
}

func isLineBoundaryCloseTag(s string, idx int, closeTag string) bool {
	for i := idx - 1; i >= 0 && s[i] != 10; i-- {
		if s[i] != 32 && s[i] != 9 && s[i] != 13 {
			return false
		}
	}
	for i := idx + len(closeTag); i < len(s) && s[i] != 10; i++ {
		if s[i] != 32 && s[i] != 9 && s[i] != 13 {
			return false
		}
	}
	return true
}

func isValidNextToolCallAt(s string, pos int, declared []string) bool {
	for pos < len(s) && (s[pos] == 32 || s[pos] == 9 || s[pos] == 10 || s[pos] == 13) {
		pos++
	}
	if pos >= len(s) {
		return true
	}
	m, ok := parseOpenTagAt(s, pos, toolCallOpenTag)
	if !ok {
		return false
	}
	if m.name == "" {
		return true
	}
	_, valid := matchesDeclaredTool(m.name, declared)
	return valid
}

func findMatchingToolCallClose(s string, bodyStart int, declared []string) (closeStart, closeEnd int, ok bool) {
	depth := 1
	fallbackStart, fallbackEnd := -1, -1
	pos := bodyStart
	for pos < len(s) {
		lineStart := pos
		nl := strings.IndexByte(s[pos:], 10)
		lineEnd := len(s)
		nextPos := len(s)
		if nl >= 0 {
			lineEnd = pos + nl
			nextPos = lineEnd + 1
		}
		p := lineStart
		for p < lineEnd && (s[p] == 32 || s[p] == 9) {
			p++
		}
		if m, isOpen := parseOpenTagAt(s, p, toolCallOpenTag); isOpen && !m.selfClosing {
			depth++
			pos = nextPos
			continue
		}
		if p+len(toolCallCloseTag) <= lineEnd && strings.EqualFold(s[p:p+len(toolCallCloseTag)], toolCallCloseTag) && isLineBoundaryCloseTag(s, p, toolCallCloseTag) {
			depth--
			if depth <= 0 {
				closeEndCand := p + len(toolCallCloseTag)
				fallbackStart, fallbackEnd = p, closeEndCand
				if isValidNextToolCallAt(s, closeEndCand, declared) {
					return p, closeEndCand, true
				}
				depth = 1
			}
		}
		pos = nextPos
	}
	if fallbackStart >= 0 {
		return fallbackStart, fallbackEnd, true
	}
	lowerRest := strings.ToLower(s[bodyStart:])
	if idx := strings.LastIndex(lowerRest, toolCallCloseTag); idx >= 0 {
		return bodyStart + idx, bodyStart + idx + len(toolCallCloseTag), true
	}
	return 0, 0, false
}

func trimSingleEdgeNewlines(s string) string {
	if strings.HasPrefix(s, "\r\n") {
		s = s[2:]
	} else if strings.HasPrefix(s, "\n") {
		s = s[1:]
	}
	if strings.HasSuffix(s, "\r\n") {
		s = s[:len(s)-2]
	} else if strings.HasSuffix(s, "\n") {
		s = s[:len(s)-1]
	}
	return s
}

func coerceTagArg(rawVal, schemaType string) any {
	switch schemaType {
	case "string":
		return rawVal
	case "integer", "number", "boolean", "array", "object":
		trimmed := strings.TrimSpace(rawVal)
		if trimmed == "" {
			return rawVal
		}
		var v any
		if json.Unmarshal([]byte(trimmed), &v) == nil {
			return v
		}
		if schemaType == "array" || schemaType == "object" {
			if repaired := repairToolCallJSON(trimmed, false); repaired != trimmed {
				if json.Unmarshal([]byte(repaired), &v) == nil {
					return v
				}
			}
		}
		return rawVal
	default:
		trimmed := strings.TrimSpace(rawVal)
		if trimmed == "" {
			return rawVal
		}
		c := trimmed[0]
		if c == 123 || c == 91 || c == 45 || (c >= 48 && c <= 57) || trimmed == "true" || trimmed == "false" || trimmed == "null" {
			var v any
			if json.Unmarshal([]byte(trimmed), &v) == nil {
				return v
			}
		}
		return rawVal
	}
}

func parseTagArgs(body string, paramTypes map[string]string) (json.RawMessage, bool) {
	trimmed := strings.TrimSpace(body)
	if trimmed == "" {
		return json.RawMessage("{}"), true
	}
	if strings.HasPrefix(trimmed, "{") {
		var obj map[string]any
		if json.Unmarshal([]byte(trimmed), &obj) == nil {
			raw, _ := json.Marshal(obj)
			return raw, true
		}
		if repaired := repairToolCallJSON(trimmed, false); repaired != trimmed {
			if json.Unmarshal([]byte(repaired), &obj) == nil {
				raw, _ := json.Marshal(obj)
				return raw, true
			}
		}
		return nil, false
	}
	lowerTrimmed := strings.ToLower(trimmed)
	if strings.HasPrefix(lowerTrimmed, "<arguments>") && strings.HasSuffix(lowerTrimmed, "</arguments>") {
		inner := strings.TrimSpace(trimmed[len("<arguments>") : len(trimmed)-len("</arguments>")])
		return parseTagArgs(inner, paramTypes)
	}
	args := map[string]any{}
	pos := 0
	foundAny := false
	for pos < len(trimmed) {
		for pos < len(trimmed) && (trimmed[pos] == 32 || trimmed[pos] == 9 || trimmed[pos] == 10 || trimmed[pos] == 13) {
			pos++
		}
		if pos >= len(trimmed) {
			break
		}
		m, ok := parseOpenTagAt(trimmed, pos, argOpenTag)
		if !ok || strings.TrimSpace(m.name) == "" {
			return nil, false
		}
		if m.selfClosing {
			args[m.name] = ""
			foundAny = true
			pos = m.end
			continue
		}
		closeIdx := findMatchingArgClose(trimmed, m.end)
		if closeIdx < 0 {
			return nil, false
		}
		rawVal := trimSingleEdgeNewlines(trimmed[m.end:closeIdx])
		schemaType := ""
		if paramTypes != nil {
			schemaType = paramTypes[m.name]
		}
		args[m.name] = coerceTagArg(rawVal, schemaType)
		foundAny = true
		pos = closeIdx + len(argCloseTag)
	}
	if !foundAny {
		return nil, false
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return nil, false
	}
	return raw, true
}

func findMatchingArgClose(s string, valStart int) int {
	lower := strings.ToLower(s)
	search := valStart
	lastCandidate := -1
	for search < len(lower) {
		rel := strings.Index(lower[search:], argCloseTag)
		if rel < 0 {
			break
		}
		idx := search + rel
		after := idx + len(argCloseTag)
		for after < len(s) && (s[after] == 32 || s[after] == 9 || s[after] == 10 || s[after] == 13) {
			after++
		}
		if after == len(s) {
			return idx
		}
		if nextArg, ok := parseOpenTagAt(s, after, argOpenTag); ok && strings.TrimSpace(nextArg.name) != "" {
			if nestedArgBalance(s[valStart:idx]) == 0 {
				return idx
			}
			lastCandidate = idx
		}
		search = idx + len(argCloseTag)
	}
	return lastCandidate
}

func nestedArgBalance(s string) int {
	balance := 0
	lower := strings.ToLower(s)
	for i := 0; i < len(lower); {
		if strings.HasPrefix(lower[i:], argCloseTag) {
			if balance > 0 {
				balance--
			}
			i += len(argCloseTag)
			continue
		}
		if m, ok := parseOpenTagAt(s, i, argOpenTag); ok && !m.selfClosing && strings.TrimSpace(m.name) != "" {
			balance++
			i = m.end
			continue
		}
		i++
	}
	return balance
}

func parseTagToolCalls(response string, declared []string, schemas toolSchemaMap) []toolCallCandidate {
	trimmed := strings.TrimSpace(response)
	if trimmed == "" {
		return nil
	}
	src := trimmed
	if unwrapped, ok := unwrapLeadingTagFence(trimmed); ok {
		src = strings.TrimSpace(unwrapped)
	}
	var candidates []toolCallCandidate
	pos := 0
	inFence := false
	var fenceChar byte
	fenceLen := 0
	for pos < len(src) {
		lineStart := pos
		nl := strings.IndexByte(src[pos:], 10)
		lineEnd := len(src)
		nextPos := len(src)
		if nl >= 0 {
			lineEnd = pos + nl
			nextPos = lineEnd + 1
		}
		p := lineStart
		for p < lineEnd && (src[p] == 32 || src[p] == 9) {
			p++
		}
		if p < lineEnd && (src[p] == 96 || src[p] == 126) {
			ch := src[p]
			n := 0
			for p+n < lineEnd && src[p+n] == ch {
				n++
			}
			if n >= 3 {
				info := strings.TrimSpace(src[p+n : lineEnd])
				if !inFence {
					if !isToolCallFenceInfo(info) {
						inFence = true
						fenceChar = ch
						fenceLen = n
					}
				} else if ch == fenceChar && n >= fenceLen && info == "" {
					inFence = false
				}
				pos = nextPos
				continue
			}
		}
		if inFence {
			pos = nextPos
			continue
		}
		m, ok := parseOpenTagAt(src, p, toolCallOpenTag)
		if !ok {
			pos = nextPos
			continue
		}
		if m.selfClosing {
			if resolved, valid := matchesDeclaredTool(m.name, declared); valid {
				candidates = append(candidates, toolCallCandidate{Name: resolved, Arguments: json.RawMessage("{}")})
			}
			pos = nextPos
			continue
		}
		closeStart, closeEnd, hasClose := findMatchingToolCallClose(src, m.end, declared)
		if !hasClose {
			pos = nextPos
			continue
		}
		body := src[m.end:closeStart]
		if strings.TrimSpace(m.name) == "" {
			if parsed := parseToolCallCandidates(body, false); len(parsed) > 0 {
				for _, c := range parsed {
					if resolved, valid := matchesDeclaredTool(c.Name, declared); valid {
						c.Name = resolved
						candidates = append(candidates, c)
					}
				}
			}
			pos = closeEnd
			continue
		}
		resolved, valid := matchesDeclaredTool(m.name, declared)
		if !valid {
			pos = closeEnd
			continue
		}
		var paramTypes map[string]string
		if schemas != nil {
			paramTypes = schemas[resolved]
		}
		argsRaw, okArgs := parseTagArgs(body, paramTypes)
		if !okArgs {
			pos = closeEnd
			continue
		}
		candidates = append(candidates, toolCallCandidate{
			Name:      resolved,
			Arguments: argsRaw,
		})
		pos = closeEnd
	}
	return candidates
}

func buildOpenAIToolCalls(candidates []toolCallCandidate) ([]openAIToolCall, bool) {
	if len(candidates) == 0 {
		return nil, false
	}
	var calls []openAIToolCall
	for i, c := range candidates {
		if strings.TrimSpace(c.Name) == "" {
			continue
		}
		args := normalizeArguments(c.Arguments)
		calls = append(calls, openAIToolCall{
			Index: i,
			ID:    fmt.Sprintf("call_%s_%d", newCallID(), i),
			Type:  "function",
			Function: openAIFunctionCallDesc{
				Name:      c.Name,
				Arguments: args,
			},
		})
	}
	if len(calls) == 0 {
		return nil, false
	}
	return calls, true
}

func extractToolCallsWithSchemas(response string, allowBare bool, declared []string, schemas toolSchemaMap) ([]openAIToolCall, bool) {
	if allowBare {
		if cands := parseTagToolCalls(response, declared, schemas); len(cands) > 0 {
			return buildOpenAIToolCalls(cands)
		}
	}
	return extractJSONToolCalls(response, allowBare)
}
