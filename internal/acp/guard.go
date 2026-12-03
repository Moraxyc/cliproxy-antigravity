package acp

import (
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agy"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

const acpWarningGuardMaxBytes = 1024

// StreamGuard holds the start of an ACP turn only while it could be agy's
// "⚠ <error>" step banner so quota/auth failures close the stream with an error
// before emitting any SSE chunk.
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
	trimmed := strings.TrimLeftFunc(full, unicode.IsSpace)
	if trimmed == "" {
		if len(full) > acpWarningGuardMaxBytes {
			g.decided = true
			return full
		}
		return ""
	}
	if !strings.HasPrefix(trimmed, "⚠") {
		if len(trimmed) < len("⚠") && strings.HasPrefix("⚠", trimmed) {
			return ""
		}
		g.decided = true
		return full
	}
	if len(full) > acpWarningGuardMaxBytes {
		g.decided = true
		return full
	}
	return ""
}

func (g *StreamGuard) Flush() string {
	if g.decided {
		return ""
	}
	g.decided = true
	return g.buf.String()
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
	return strings.TrimSpace(strings.TrimPrefix(trimmed[idx:], "⚠"))
}

func classifyACPBanner(banner string, strict bool) error {
	if banner == "" {
		return nil
	}
	lower := strings.ToLower(banner)
	if strings.Contains(lower, "agent execution terminated due to error") {
		return pluginabi.NewRetryableError("agy_execution_error", banner, http.StatusBadGateway)
	}
	if agy.IsTOSViolationMessage(banner) ||
		agy.IsServerCapacityMessage(banner) ||
		strings.Contains(lower, "permission_denied") ||
		strings.Contains(lower, "individual quota reached") ||
		strings.Contains(lower, "exhausted your capacity") ||
		strings.Contains(lower, "credits balance is too low") ||
		strings.Contains(lower, "authentication expired") ||
		strings.Contains(lower, " log back in") ||
		strings.Contains(lower, "resource_exhausted") {
		return agy.ClassifyError(errors.New(banner), "")
	}
	if strict {
		return nil
	}
	if agy.IsQuotaExhaustionMessage(banner) ||
		agy.IsPermissionDeniedMessage(banner) ||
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
		banner := strings.TrimSpace(strings.TrimPrefix(trimmed, "⚠"))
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
