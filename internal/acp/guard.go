package acp

import (
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agy"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

const acpWarningGuardMaxBytes = 1024

// StreamGuard holds the start of a streaming turn only while it could be an
// unresolved prefix of agy's "⚠ <error>" step banner so upstream failures close
// the stream with a structured error before emitting any SSE chunk. Ordinary
// warning-led assistant output starts streaming as soon as its wording diverges.
type StreamGuard struct {
	buf     strings.Builder
	decided bool
}

func (g *StreamGuard) Feed(delta string) string {
	if delta == "" {
		return ""
	}
	if g.decided {
		return delta
	}
	g.buf.WriteString(delta)
	full := g.buf.String()
	if streamHeldForLeadingBanner(full) && len(full) <= acpWarningGuardMaxBytes {
		return ""
	}
	g.decided = true
	return full
}

func (g *StreamGuard) Flush() string {
	if g.decided {
		return ""
	}
	g.decided = true
	return g.buf.String()
}

// Text returns the raw text buffered by StreamGuard so far.
func (g *StreamGuard) Text() string {
	return g.buf.String()
}

// streamHeldForLeadingBanner reports whether streamed text at byte 0 is still
// compatible with leading whitespace, an incomplete UTF-8 rune, or a known
// upstream "⚠ <error>" banner starter.
func streamHeldForLeadingBanner(streamed string) bool {
	trimmed := strings.TrimLeftFunc(streamed, unicode.IsSpace)
	if trimmed == "" || !utf8.FullRuneInString(trimmed) {
		return true
	}
	if !strings.HasPrefix(trimmed, "⚠") {
		return len(trimmed) < len("⚠") && strings.HasPrefix("⚠", trimmed)
	}
	rest := strings.TrimPrefix(trimmed, "⚠")
	if rest == "" {
		return true
	}
	if !utf8.FullRuneInString(rest) {
		return true
	}
	rest = strings.TrimLeftFunc(strings.TrimPrefix(rest, "\ufe0f"), unicode.IsSpace)
	if rest == "" || !utf8.FullRuneInString(rest) {
		return true
	}
	return streamCouldBeErrorBanner(strings.Join(strings.Fields(strings.ToLower(rest)), " "))
}

// streamCouldBeErrorBanner reports whether the normalized text after a leading ⚠
// is still compatible with any known upstream error banner starter.
func streamCouldBeErrorBanner(lower string) bool {
	if strings.HasPrefix(lower, agy.IdleBannerPrefix) {
		return agy.IdleBanner(lower, true)
	}
	// NOT_FOUND is classified only as an exact standalone banner, so release
	// the hold as soon as non-space text follows it.
	if strings.HasPrefix(agy.AgyNotFoundBanner, lower) {
		return true
	}
	if after, ok := strings.CutPrefix(lower, agy.AgyNotFoundBanner); ok {
		return strings.TrimSpace(after) == ""
	}
	for _, prefix := range [...]string{
		"no capacity available for model ",
		"our servers are experiencing high traffic",
		"unavailable (code 503)",
		"model_capacity_exhausted",
		agy.AgyLicensePrefix,
		agy.AgyEligibilityPrefix,
		agy.AgyTOSBannerPrefix,
		agy.AgyWeeklyLimitPrefix,
		"verification required",
		"verify your account",
		"agent execution terminated due to error",
		"agent executor error:",
		"unknown model key",
		"exhausted your capacity",
		"authentication expired",
		"resource_exhausted",
		"permission_denied",
		"invalid model selection",
		"insufficient_g1_credits_balance",
		"prepaid_balance_exhausted",
		"prepaid_balance_exceeded",
		"insufficient_credits",
		"credits_exhausted",
	} {
		if strings.HasPrefix(prefix, lower) || strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	const quotaAnchor = "individual quota reached"
	if strings.HasPrefix(quotaAnchor, lower) {
		return true
	}
	if after, ok := strings.CutPrefix(lower, quotaAnchor); ok {
		// Only the structured "reached. Please upgrade…" / "reached: … Resets in…"
		// banner qualifies; prose like "reached is a dashboard metric" streams immediately.
		after = strings.TrimLeft(after, " \t")
		return after == "" || strings.ContainsAny(after[:1], ".-:,")
	}
	return false
}

func trailingWarningBanner(trimmed string) string {
	idx := strings.LastIndex(trimmed, "⚠")
	if idx < 0 || len(trimmed)-idx > acpWarningGuardMaxBytes {
		return ""
	}
	lineStart := strings.LastIndexByte(trimmed[:idx], '\n') + 1
	if strings.TrimSpace(trimmed[lineStart:idx]) != "" {
		return ""
	}
	return strings.TrimSpace(strings.TrimLeft(strings.TrimPrefix(trimmed[idx:], "⚠"), "\ufe0f "))
}

func classifyACPBanner(banner string, strict bool) error {
	if banner == "" {
		return nil
	}
	lower := strings.ToLower(banner)
	if body := agy.WarningBody(banner); strings.HasPrefix(body, agy.IdleBannerPrefix) {
		if strict || !agy.IdleBanner(body, false) {
			return nil
		}
		return agy.ClassifyError(errors.New("⚠ "+body), "")
	}
	// NOT_FOUND is classified only as the exact standalone leading banner; a
	// trailing or multi-line explanation is ordinary reply text.
	if agy.WarningBody(banner) == agy.AgyNotFoundBanner {
		if strict {
			return nil
		}
		return pluginabi.NewRetryableError("agy_upstream_not_found", "Antigravity reported that the requested entity was not found.", http.StatusBadGateway)
	}
	if strings.Contains(lower, "agent execution terminated due to error") {
		return pluginabi.NewRetryableError("agy_execution_error", banner, http.StatusBadGateway)
	}
	if agy.IsTOSViolationMessage(banner) ||
		agy.IsVerificationRequiredMessage(banner) ||
		agy.IsAccountNotEligibleMessage(banner) ||
		agy.IsLicenseUnavailableMessage(banner) ||
		agy.IsCapacityBanner(banner) ||
		strings.Contains(lower, "model_capacity_exhausted") ||
		strings.Contains(lower, "permission_denied") ||
		strings.Contains(lower, "individual quota reached") ||
		strings.Contains(lower, "exhausted your capacity") ||
		strings.HasPrefix(agy.WarningBody(banner), agy.AgyWeeklyLimitPrefix) ||
		agy.IsAccountCreditExhaustion(banner) ||
		strings.Contains(lower, "authentication expired") ||
		strings.Contains(lower, " log back in") ||
		strings.Contains(lower, "resource_exhausted") ||
		strings.Contains(lower, "unknown model key") ||
		strings.Contains(lower, "agent executor error:") {
		return agy.ClassifyError(errors.New(banner), "")
	}
	if strict {
		return nil
	}
	if agy.IsQuotaExhaustionMessage(banner) ||
		agy.IsPermissionDeniedMessage(banner) ||
		strings.Contains(lower, "invalid model selection") ||
		strings.Contains(lower, "rate limit") ||
		strings.Contains(lower, "rate_limit") ||
		strings.Contains(lower, "too many requests") ||
		strings.Contains(lower, "not authenticated") ||
		strings.Contains(lower, "unauthenticated") {
		return agy.ClassifyError(errors.New(banner), "")
	}
	if agy.ExtractRetryAfterSeconds(banner, time.Now()) > 0 &&
		(strings.Contains(lower, "exhausted") || strings.Contains(lower, "reached") || strings.Contains(lower, "limit") || strings.Contains(lower, "unavailable") || strings.Contains(lower, "try again")) {
		return agy.ClassifyError(errors.New(banner), "")
	}
	return nil
}

// ClassifyWarningReply detects agy acp's inline "⚠ <error>" step banners that
// arrive as normal agent_message_chunk text followed by stopReason="end_turn".
func ClassifyWarningReply(text string) error {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return nil
	}
	if strings.HasPrefix(trimmed, "⚠") {
		banner := strings.TrimSpace(strings.TrimLeft(strings.TrimPrefix(trimmed, "⚠"), "\ufe0f "))
		if banner == "" {
			return nil
		}
		if strings.ContainsAny(banner, "\r\n") {
			if len(banner) > acpWarningGuardMaxBytes {
				return nil
			}
			return classifyACPBanner(banner, true)
		}
		return classifyACPBanner(banner, false)
	}
	if banner := trailingWarningBanner(trimmed); banner != "" {
		return classifyACPBanner(banner, true)
	}
	return nil
}

// ClassifyWarningReplyForTurn classifies inline ACP warning banners and enriches
// verification-required failures with any continuation URL recorded in agy logs.
func ClassifyWarningReplyForTurn(cfg config.Config, conv *Conv, text string) error {
	err := ClassifyWarningReply(text)
	if err == nil {
		return nil
	}
	var sessionID, stderr string
	if conv != nil {
		sessionID = conv.sessionID
		if conv.client != nil && conv.client.stderr != nil {
			stderr = conv.client.stderr.String()
		}
	}
	return agy.EnrichVerificationError(cfg, sessionID, stderr, err)
}
