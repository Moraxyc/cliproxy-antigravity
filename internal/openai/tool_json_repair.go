package openai

import (
	"fmt"
	"strings"
)

func isHexDigit(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

func writeJSONStringByte(b *strings.Builder, c byte) {
	switch c {
	case '\n':
		b.WriteString("\\n")
	case '\r':
		b.WriteString("\\r")
	case '\t':
		b.WriteString("\\t")
	default:
		if c < 0x20 {
			fmt.Fprintf(b, "\\u%04x", c)
		} else {
			b.WriteByte(c)
		}
	}
}

func skipJSONWS(s string, i int) int {
	for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\r' || s[i] == '\n') {
		i++
	}
	return i
}

func looksLikeJSONKeyAt(s string, pos int) bool {
	if pos >= len(s) || s[pos] != '"' {
		return false
	}
	escaped := false
	for i := pos + 1; i < len(s) && i-pos <= 129; i++ {
		c := s[i]
		if escaped {
			escaped = false
			continue
		}
		if c == '\\' {
			escaped = true
			continue
		}
		if c == '\n' || c == '\r' || c < 0x20 {
			return false
		}
		if c == '"' {
			if i == pos+1 {
				return false
			}
			next := skipJSONWS(s, i+1)
			if next >= len(s) || s[next] != ':' {
				return false
			}
			val := skipJSONWS(s, next+1)
			return val < len(s) && looksLikeJSONValueStart(s[val])
		}
	}
	return false
}

func looksLikeJSONValueStart(b byte) bool {
	return b == '"' || b == '{' || b == '[' || b == '-' || (b >= '0' && b <= '9') || b == 't' || b == 'f' || b == 'n'
}

func looksLikeCommaContinuation(s string, afterComma int, container byte) bool {
	next := skipJSONWS(s, afterComma)
	if next >= len(s) {
		return false
	}
	switch container {
	case '{':
		return s[next] == '}' || looksLikeJSONKeyAt(s, next)
	case '[':
		return s[next] == ']' || looksLikeJSONValueStart(s[next])
	default:
		return false
	}
}

func looksLikeClosingQuote(s string, quoteIdx int, stack []byte, inKey bool) bool {
	j := skipJSONWS(s, quoteIdx+1)
	if inKey {
		return j < len(s) && s[j] == ':'
	}
	if j >= len(s) {
		return len(stack) == 0
	}
	if len(stack) == 0 {
		return false
	}
	top := stack[len(stack)-1]
	if s[j] == ',' {
		return looksLikeCommaContinuation(s, j+1, top)
	}
	if s[j] != '}' && s[j] != ']' {
		return false
	}
	st := append([]byte(nil), stack...)
	k := j
	for k < len(s) {
		c := s[k]
		if c == '}' || c == ']' {
			want := byte('{')
			if c == ']' {
				want = '['
			}
			if len(st) > 0 && st[len(st)-1] == want {
				st = st[:len(st)-1]
				k = skipJSONWS(s, k+1)
				continue
			}
			if k > j && c == '}' && len(st) > 0 && st[len(st)-1] == '[' {
				k = skipJSONWS(s, k+1)
				continue
			}
			return false
		}
		if c == ',' {
			if len(st) == 0 {
				return false
			}
			return looksLikeCommaContinuation(s, k+1, st[len(st)-1])
		}
		if len(st) == 0 && c == '{' {
			return true
		}
		return false
	}
	return true
}

// repairToolCallJSON fixes common LLM JSON syntax mistakes inside fenced tool calls
// (invalid escapes such as \' or regex \d, raw control chars inside strings, trailing commas,
// stray closing braces, and optionally unescaped quotes inside string values) only after strict parsing fails.
func repairToolCallJSON(s string, fixQuotes bool) string {
	var b strings.Builder
	b.Grow(len(s) + 16)
	var stack []byte
	inString := false
	inKey := false
	expectKey := false
	escaped := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inString {
			if escaped {
				escaped = false
				switch c {
				case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
					b.WriteByte('\\')
					b.WriteByte(c)
				case 'u':
					if i+4 < len(s) && isHexDigit(s[i+1]) && isHexDigit(s[i+2]) && isHexDigit(s[i+3]) && isHexDigit(s[i+4]) {
						b.WriteString("\\u")
					} else {
						b.WriteString("\\\\u")
					}
				case '\'':
					// Models often escape single quotes in embedded Python/JS/SQL; JSON forbids \'.
					b.WriteByte('\'')
				default:
					b.WriteString("\\\\")
					writeJSONStringByte(&b, c)
				}
				continue
			}
			switch c {
			case '\\':
				escaped = true
			case '"':
				if fixQuotes && !looksLikeClosingQuote(s, i, stack, inKey) {
					b.WriteString("\\\"")
				} else {
					inString = false
					inKey = false
					b.WriteByte(c)
				}
			default:
				writeJSONStringByte(&b, c)
			}
			continue
		}
		switch c {
		case '"':
			inString = true
			inKey = expectKey
			expectKey = false
			b.WriteByte(c)
		case '{':
			stack = append(stack, '{')
			expectKey = true
			b.WriteByte(c)
		case '[':
			stack = append(stack, '[')
			expectKey = false
			b.WriteByte(c)
		case '}':
			if len(stack) > 0 && stack[len(stack)-1] == '{' {
				stack = stack[:len(stack)-1]
				expectKey = false
				b.WriteByte(c)
			}
		case ']':
			if len(stack) > 0 && stack[len(stack)-1] == '[' {
				stack = stack[:len(stack)-1]
				expectKey = false
				b.WriteByte(c)
			}
		case ':':
			expectKey = false
			b.WriteByte(c)
		case ',':
			j := skipJSONWS(s, i+1)
			if j < len(s) && (s[j] == ']' || s[j] == '}') {
				continue
			}
			expectKey = len(stack) > 0 && stack[len(stack)-1] == '{'
			b.WriteByte(c)
		default:
			b.WriteByte(c)
		}
	}
	if escaped {
		b.WriteString("\\\\")
	}
	return b.String()
}
