package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

// combiningGraphemeJoiner (U+034F) breaks upstream systemInstruction substring filters
// where U+200B is stripped or rejected by Google's Antigravity endpoint.
const combiningGraphemeJoiner = "͏"

type sensitivePatternRule struct {
	Pattern     string
	Replacement string
}

type sensitiveWordRule struct {
	target        string
	lowerTarget   string
	replacement   string
	isReplacement bool
}

type compiledPatternRule struct {
	regex       *regexp.Regexp
	replacement string
}

type patternMatchSpan struct {
	start       int
	end         int
	replacement string
}

type sensitiveWordMatcher struct {
	regex             *regexp.Regexp
	replaceFn         func(string) string
	lookupReplacement func(string) (string, bool)
	patternRules      []compiledPatternRule
}

func (m *sensitiveWordMatcher) hasRules() bool {
	return m != nil && (m.regex != nil || len(m.patternRules) > 0)
}

func sensitiveConfigCacheKey(words []string, replacements map[string]string, patterns []sensitivePatternRule) string {
	if len(words) == 0 && len(replacements) == 0 && len(patterns) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("w:")
	b.WriteString(strconv.Itoa(len(words)))
	b.WriteByte(';')
	for _, w := range words {
		b.WriteString(strconv.Itoa(len(w)))
		b.WriteByte(':')
		b.WriteString(w)
		b.WriteByte(';')
	}
	b.WriteString("|r:")
	b.WriteString(strconv.Itoa(len(replacements)))
	b.WriteByte(';')
	if len(replacements) > 0 {
		keys := make([]string, 0, len(replacements))
		for k := range replacements {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			v := replacements[k]
			b.WriteString(strconv.Itoa(len(k)))
			b.WriteByte(':')
			b.WriteString(k)
			b.WriteByte('=')
			b.WriteString(strconv.Itoa(len(v)))
			b.WriteByte(':')
			b.WriteString(v)
			b.WriteByte(';')
		}
	}
	b.WriteString("|p:")
	b.WriteString(strconv.Itoa(len(patterns)))
	b.WriteByte(';')
	for _, p := range patterns {
		b.WriteString(strconv.Itoa(len(p.Pattern)))
		b.WriteByte(':')
		b.WriteString(p.Pattern)
		b.WriteByte('=')
		b.WriteString(strconv.Itoa(len(p.Replacement)))
		b.WriteByte(':')
		b.WriteString(p.Replacement)
		b.WriteByte(';')
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:12])
}

func (cfg pluginConfig) sensitiveConfigKey() string {
	return sensitiveConfigCacheKey(cfg.SensitiveWords, cfg.SensitiveWordsReplace, cfg.SensitivePatternsReplace)
}

var sensitiveMatcherCache = struct {
	sync.RWMutex
	lastKey string
	matcher *sensitiveWordMatcher
}{}

func (cfg pluginConfig) sanitizeSystemPrompt(text string) string {
	if text == "" {
		return text
	}
	key := cfg.sensitiveConfigKey()
	if key == "" {
		return text
	}
	sensitiveMatcherCache.RLock()
	if sensitiveMatcherCache.lastKey == key {
		m := sensitiveMatcherCache.matcher
		sensitiveMatcherCache.RUnlock()
		if m == nil {
			return text
		}
		return m.obfuscateText(text)
	}
	sensitiveMatcherCache.RUnlock()

	m, err := buildSensitiveWordMatcher(cfg.SensitiveWords, cfg.SensitiveWordsReplace, cfg.SensitivePatternsReplace)
	if err != nil || m == nil {
		return text
	}
	sensitiveMatcherCache.Lock()
	sensitiveMatcherCache.lastKey = key
	sensitiveMatcherCache.matcher = m
	sensitiveMatcherCache.Unlock()
	return m.obfuscateText(text)
}

// buildSensitiveWordMatcher compiles ordered RE2 pattern replacements, case-insensitive
// longest-first literal replacements, and per-subword U+034F obfuscation matching
// CLIProxyAPI's Antigravity systemInstruction sanitizer.
func buildSensitiveWordMatcher(
	words []string,
	replacements map[string]string,
	patterns []sensitivePatternRule,
) (*sensitiveWordMatcher, error) {
	if len(words) == 0 && len(replacements) == 0 && len(patterns) == 0 {
		return nil, nil
	}

	var compiledPatterns []compiledPatternRule
	for i, p := range patterns {
		if strings.TrimSpace(p.Pattern) == "" {
			continue
		}
		compiled, err := regexp.Compile(p.Pattern)
		if err != nil {
			return nil, fmt.Errorf("sensitive_patterns_replace[%d] invalid regex %q: %w", i, p.Pattern, err)
		}
		compiledPatterns = append(compiledPatterns, compiledPatternRule{
			regex:       compiled,
			replacement: p.Replacement,
		})
	}

	var rules []sensitiveWordRule
	var replacementRules []sensitiveWordRule
	var exactReplacements map[string]string
	var lowerReplacements map[string]string
	seenLower := make(map[string]struct{}, len(words)+len(replacements))

	if len(replacements) > 0 {
		rawKeys := make([]string, 0, len(replacements))
		for k := range replacements {
			rawKeys = append(rawKeys, k)
		}
		sort.Strings(rawKeys)
		for _, rawKey := range rawKeys {
			target := strings.TrimSpace(rawKey)
			if target == "" {
				continue
			}
			if exactReplacements == nil {
				exactReplacements = make(map[string]string, len(rawKeys))
				lowerReplacements = make(map[string]string, len(rawKeys))
			}
			if _, exists := exactReplacements[target]; !exists || rawKey == target {
				exactReplacements[target] = replacements[rawKey]
			}
			lower := strings.ToLower(target)
			if _, exists := lowerReplacements[lower]; !exists {
				lowerReplacements[lower] = replacements[rawKey]
			}
			if _, exists := seenLower[lower]; exists {
				continue
			}
			seenLower[lower] = struct{}{}
			rule := sensitiveWordRule{
				target:        target,
				lowerTarget:   lower,
				replacement:   replacements[rawKey],
				isReplacement: true,
			}
			rules = append(rules, rule)
			replacementRules = append(replacementRules, rule)
		}
	}

	for _, rawWord := range words {
		w := strings.TrimSpace(rawWord)
		if utf8.RuneCountInString(w) < 2 || strings.Contains(w, combiningGraphemeJoiner) {
			continue
		}
		if obfuscateAntigravityPhrase(w) == w {
			continue
		}
		lower := strings.ToLower(w)
		if _, exists := seenLower[lower]; exists {
			continue
		}
		seenLower[lower] = struct{}{}
		rules = append(rules, sensitiveWordRule{
			target:      w,
			lowerTarget: lower,
		})
	}

	if len(rules) == 0 && len(compiledPatterns) == 0 {
		return nil, nil
	}

	var re *regexp.Regexp
	var lookupReplacement func(string) (string, bool)
	var replaceFn func(string) string
	if len(rules) > 0 {
		sortSensitiveRulesLongestFirst(rules)
		sortSensitiveRulesLongestFirst(replacementRules)

		escaped := make([]string, len(rules))
		for i, r := range rules {
			escaped[i] = regexp.QuoteMeta(r.target)
		}
		compiledLiteral, err := regexp.Compile("(?i:" + strings.Join(escaped, "|") + ")")
		if err != nil {
			return nil, err
		}
		re = compiledLiteral
		replaceFn = obfuscateAntigravityPhrase
		if len(exactReplacements) > 0 {
			lookupReplacement = func(matched string) (string, bool) {
				if repl, ok := exactReplacements[matched]; ok {
					return repl, true
				}
				if repl, ok := lowerReplacements[strings.ToLower(matched)]; ok {
					return repl, true
				}
				for _, r := range replacementRules {
					if strings.EqualFold(matched, r.target) {
						return r.replacement, true
					}
				}
				return "", false
			}
			replaceFn = func(matched string) string {
				if repl, ok := lookupReplacement(matched); ok {
					return repl
				}
				return obfuscateAntigravityPhrase(matched)
			}
		}
	}

	return &sensitiveWordMatcher{
		regex:             re,
		replaceFn:         replaceFn,
		lookupReplacement: lookupReplacement,
		patternRules:      compiledPatterns,
	}, nil
}

func sortSensitiveRulesLongestFirst(rules []sensitiveWordRule) {
	sort.SliceStable(rules, func(i, j int) bool {
		ri := utf8.RuneCountInString(rules[i].target)
		rj := utf8.RuneCountInString(rules[j].target)
		if ri != rj {
			return ri > rj
		}
		if len(rules[i].target) != len(rules[j].target) {
			return len(rules[i].target) > len(rules[j].target)
		}
		if rules[i].isReplacement != rules[j].isReplacement {
			return rules[i].isReplacement
		}
		return rules[i].lowerTarget < rules[j].lowerTarget
	})
}

func isAntigravitySubwordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '͏' || r == '​'
}

func obfuscateSingleSubwordCGJ(subword string) (string, bool) {
	if strings.Contains(subword, combiningGraphemeJoiner) {
		return subword, true
	}
	r, size := utf8.DecodeRuneInString(subword)
	if r == utf8.RuneError || size >= len(subword) {
		return subword, false
	}
	return string(r) + combiningGraphemeJoiner + subword[size:], true
}

// obfuscateAntigravityPhrase inserts U+034F after the first rune of every
// alphanumeric subword (>= 2 runes), preserving punctuation and whitespace.
func obfuscateAntigravityPhrase(phrase string) string {
	if phrase == "" || strings.Contains(phrase, combiningGraphemeJoiner) {
		return phrase
	}
	var b strings.Builder
	b.Grow(len(phrase) + len(combiningGraphemeJoiner)*2)
	subwordStart := -1
	inserted := false
	for i, r := range phrase {
		if isAntigravitySubwordRune(r) {
			if subwordStart < 0 {
				subwordStart = i
			}
			continue
		}
		if subwordStart >= 0 {
			obf, did := obfuscateSingleSubwordCGJ(phrase[subwordStart:i])
			b.WriteString(obf)
			if did {
				inserted = true
			}
			subwordStart = -1
		}
		b.WriteRune(r)
	}
	if subwordStart >= 0 {
		obf, did := obfuscateSingleSubwordCGJ(phrase[subwordStart:])
		b.WriteString(obf)
		if did {
			inserted = true
		}
	}
	if inserted {
		return b.String()
	}
	r, size := utf8.DecodeRuneInString(phrase)
	if r == utf8.RuneError || size >= len(phrase) {
		return phrase
	}
	return string(r) + combiningGraphemeJoiner + phrase[size:]
}

func (m *sensitiveWordMatcher) collectPatternSpans(text string) []patternMatchSpan {
	if m == nil || len(m.patternRules) == 0 || text == "" {
		return nil
	}
	var spans []patternMatchSpan
	spansOverlap := func(aStart, aEnd, bStart, bEnd int) bool {
		if aStart == aEnd {
			return bStart <= aStart && aStart <= bEnd
		}
		if bStart == bEnd {
			return aStart <= bStart && bStart <= aEnd
		}
		return aStart < bEnd && bStart < aEnd
	}

	for _, rule := range m.patternRules {
		if rule.regex == nil {
			continue
		}
		matches := rule.regex.FindAllStringSubmatchIndex(text, -1)
		if len(matches) == 0 {
			continue
		}
		if len(spans) == 0 {
			spans = make([]patternMatchSpan, 0, len(matches))
			for _, submatch := range matches {
				if len(submatch) < 2 {
					continue
				}
				start, end := submatch[0], submatch[1]
				repl := string(rule.regex.ExpandString(nil, rule.replacement, text, submatch))
				if start == end && repl == "" {
					continue
				}
				spans = append(spans, patternMatchSpan{start: start, end: end, replacement: repl})
			}
			continue
		}

		var accepted []patternMatchSpan
		var subsumed []bool
		ci := 0
		for _, submatch := range matches {
			if len(submatch) < 2 {
				continue
			}
			start, end := submatch[0], submatch[1]
			repl := string(rule.regex.ExpandString(nil, rule.replacement, text, submatch))
			if start == end && repl == "" {
				continue
			}
			for ci < len(spans) {
				c := spans[ci]
				if c.end < start || (c.end == start && c.start < c.end && start < end) {
					ci++
					continue
				}
				break
			}
			conflict := false
			var localSubsumed []int
			for j := ci; j < len(spans); j++ {
				if subsumed != nil && subsumed[j] {
					continue
				}
				c := spans[j]
				if c.start > end || (c.start == end && c.start < c.end && start < end) {
					break
				}
				if !spansOverlap(start, end, c.start, c.end) {
					continue
				}
				if repl == "" && c.replacement == "" && start <= c.start && c.end <= end {
					localSubsumed = append(localSubsumed, j)
					continue
				}
				conflict = true
				break
			}
			if conflict {
				continue
			}
			if len(localSubsumed) > 0 {
				if subsumed == nil {
					subsumed = make([]bool, len(spans))
				}
				for _, j := range localSubsumed {
					subsumed[j] = true
				}
			}
			accepted = append(accepted, patternMatchSpan{start: start, end: end, replacement: repl})
		}
		if len(accepted) == 0 {
			continue
		}
		merged := make([]patternMatchSpan, 0, len(spans)+len(accepted))
		si, ai := 0, 0
		for si < len(spans) && ai < len(accepted) {
			if subsumed != nil && subsumed[si] {
				si++
				continue
			}
			if spans[si].start < accepted[ai].start || (spans[si].start == accepted[ai].start && spans[si].end <= accepted[ai].end) {
				merged = append(merged, spans[si])
				si++
			} else {
				merged = append(merged, accepted[ai])
				ai++
			}
		}
		for ; si < len(spans); si++ {
			if subsumed != nil && subsumed[si] {
				continue
			}
			merged = append(merged, spans[si])
		}
		for ; ai < len(accepted); ai++ {
			merged = append(merged, accepted[ai])
		}
		spans = merged
	}
	return spans
}

func (m *sensitiveWordMatcher) obfuscateLiterals(text string) string {
	if m == nil || m.regex == nil || text == "" {
		return text
	}
	return m.regex.ReplaceAllStringFunc(text, m.replaceFn)
}

func (m *sensitiveWordMatcher) obfuscateText(text string) string {
	if !m.hasRules() || text == "" {
		return text
	}
	spans := m.collectPatternSpans(text)
	if len(spans) == 0 {
		return m.obfuscateLiterals(text)
	}
	var b strings.Builder
	b.Grow(len(text))
	last := 0
	for _, span := range spans {
		if span.start > last {
			b.WriteString(m.obfuscateLiterals(text[last:span.start]))
		}
		b.WriteString(span.replacement)
		last = span.end
	}
	if last < len(text) {
		b.WriteString(m.obfuscateLiterals(text[last:]))
	}
	return b.String()
}
