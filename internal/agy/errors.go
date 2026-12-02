package agy

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

// StructuredError is the machine-readable "AGY_ERROR: {...}" line agy writes to stderr.
type StructuredError struct {
	ShortError string `json:"short_error"`
	Status     string `json:"status"`
	ErrorCode  int    `json:"error_code"`
	Retryable  bool   `json:"retryable"`
	Reason     string `json:"reason"`
}

var (
	resetDurationPhraseRe = regexp.MustCompile(`(?i)(?:resets?\s+in|reset\s+after|retry\s+(?:after|in)|try\s+again\s+in|available\s+in)\s+([0-9][0-9a-zA-Z.\s,]*?)(?:\.|,|;|$|\n)`)
	resetAtPhraseRe       = regexp.MustCompile(`(?i)(?:resets?\s+at|reset[_ ]?time[:= ]+)\s*([0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9:.]+(?:Z|[+-][0-9]{2}:[0-9]{2}))`)
	durationTokenRe       = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)\s*(days?|d|hours?|hrs?|hr|h|minutes?|mins?|min|m|seconds?|secs?|sec|s|ms)\b`)
)

func ParseDurationFlexible(raw string) (time.Duration, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, false
	}
	if d, err := time.ParseDuration(s); err == nil && d > 0 {
		return d, true
	}
	matches := durationTokenRe.FindAllStringSubmatch(s, -1)
	if len(matches) == 0 {
		return 0, false
	}
	var total time.Duration
	for _, m := range matches {
		val, err := strconv.ParseFloat(m[1], 64)
		if err != nil || val < 0 {
			continue
		}
		switch strings.ToLower(m[2]) {
		case "d", "day", "days":
			total += time.Duration(val * float64(24*time.Hour))
		case "h", "hr", "hrs", "hour", "hours":
			total += time.Duration(val * float64(time.Hour))
		case "m", "min", "mins", "minute", "minutes":
			total += time.Duration(val * float64(time.Minute))
		case "s", "sec", "secs", "second", "seconds":
			total += time.Duration(val * float64(time.Second))
		case "ms":
			total += time.Duration(val * float64(time.Millisecond))
		}
	}
	if total <= 0 {
		return 0, false
	}
	return total, true
}

func SecondsFromResetTimestamp(raw string, now time.Time) int {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if ts, err := time.Parse(layout, s); err == nil && ts.After(now) {
			return int(math.Ceil(ts.Sub(now).Seconds()))
		}
	}
	return 0
}

func ExtractRetryAfterSeconds(msg string, now time.Time) int {
	if m := resetAtPhraseRe.FindStringSubmatch(msg); len(m) == 2 {
		if secs := SecondsFromResetTimestamp(m[1], now); secs > 0 {
			return secs
		}
	}
	for _, m := range resetDurationPhraseRe.FindAllStringSubmatch(msg, -1) {
		if len(m) != 2 {
			continue
		}
		if d, ok := ParseDurationFlexible(m[1]); ok && d > 0 {
			return int(math.Ceil(d.Seconds()))
		}
	}
	return 0
}

func isAccountCreditExhaustion(msg string) bool {
	lower := strings.ToLower(msg)
	if strings.Contains(lower, "context") || strings.Contains(lower, "token") {
		return false
	}
	return strings.Contains(lower, "credits balance") || strings.Contains(lower, "credit balance") || strings.Contains(lower, "spend cap") || strings.Contains(lower, "prepaid balance")
}

func IsQuotaExhaustionMessage(msg string) bool {
	lower := strings.ToLower(msg)
	if strings.Contains(lower, "quota") || strings.Contains(lower, "resource_exhausted") {
		return true
	}
	if strings.Contains(lower, "exhausted") && (strings.Contains(lower, "capacity") || (!strings.Contains(lower, "context") && !strings.Contains(lower, "token") && strings.Contains(lower, "limit"))) {
		return true
	}
	return isAccountCreditExhaustion(msg) || (!strings.Contains(lower, "context") && !strings.Contains(lower, "token") && (strings.Contains(lower, "usage limit") || strings.Contains(lower, "limit reached") || strings.Contains(lower, "limit exceeded")))
}

const agyErrorPrefix = "AGY_ERROR:"

// splitAgyStderr separates the last structured AGY_ERROR line from the human-readable stderr text.
func splitAgyStderr(stderr string) (StructuredError, bool, string) {
	var structured StructuredError
	found := false
	var text []string
	for _, line := range strings.Split(stderr, "\n") {
		trimmed := strings.TrimSpace(line)
		if rest, ok := strings.CutPrefix(trimmed, agyErrorPrefix); ok {
			var parsed StructuredError
			if json.Unmarshal([]byte(strings.TrimSpace(rest)), &parsed) == nil {
				structured = parsed
				found = true
			}
			continue
		}
		trimmed = strings.TrimSpace(strings.TrimPrefix(trimmed, "error:"))
		if trimmed != "" {
			text = append(text, trimmed)
		}
	}
	return structured, found, strings.Join(text, "\n")
}

func ClassifyError(err error, stderr string) error {
	structured, hasStructured, stderrText := splitAgyStderr(stderr)

	// "exit status N" says nothing useful when agy explained itself on stderr.
	var exitErr *exec.ExitError
	errText := errorString(err)
	if errors.As(err, &exitErr) && (stderrText != "" || hasStructured) {
		errText = ""
	}
	if errText != "" && strings.Contains(stderrText, strings.TrimSpace(errText)) {
		errText = ""
	}
	msg := strings.TrimSpace(strings.Join([]string{errText, stderrText}, "\n"))
	if msg == "" && hasStructured {
		msg = structured.ShortError
	}
	lower := strings.ToLower(msg)

	if errors.Is(err, exec.ErrNotFound) || strings.Contains(lower, "executable file not found") || strings.Contains(lower, "no such file or directory") && strings.Contains(lower, "agy") {
		return pluginabi.NewError("agy_not_found", "official Antigravity CLI executable was not found; install agy or set binary_path", http.StatusServiceUnavailable)
	}
	if errors.Is(err, context.Canceled) {
		return pluginabi.NewError(pluginabi.ErrorCodeConnectionLifecycle, "request canceled by client or host", pluginabi.StatusClientClosedRequest)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return pluginabi.NewRetryableError("agy_timeout", "Antigravity CLI did not finish before the command timeout", http.StatusGatewayTimeout)
	}

	retryAfter := ExtractRetryAfterSeconds(msg, time.Now())

	if hasStructured {
		switch {
		case structured.Status == "RESOURCE_EXHAUSTED" || structured.ErrorCode == http.StatusTooManyRequests:
			return classify429(msg, lower, structured.Status == "RESOURCE_EXHAUSTED", structured.Retryable, retryAfter)
		case structured.Status == "UNAUTHENTICATED" || structured.ErrorCode == http.StatusUnauthorized:
			return pluginabi.NewError("agy_authentication_error", agytypes.NonEmpty(msg, "Antigravity CLI is not authenticated"), http.StatusUnauthorized)
		case structured.Status == "PERMISSION_DENIED" || structured.ErrorCode == http.StatusForbidden:
			return pluginabi.NewError("agy_permission_denied", agytypes.NonEmpty(msg, "Antigravity denied the request"), http.StatusForbidden)
		case structured.Status == "DEADLINE_EXCEEDED" || structured.Reason == "print_timeout":
			return &pluginabi.Error{Code: "agy_timeout", Message: agytypes.NonEmpty(msg, "Antigravity CLI print timeout reached"), HTTPStatus: http.StatusGatewayTimeout, Retryable: structured.Retryable}
		case structured.ErrorCode >= 500 && structured.ErrorCode <= 599:
			return &pluginabi.Error{Code: "agy_upstream_error", Message: agytypes.NonEmpty(msg, "Antigravity upstream error"), HTTPStatus: http.StatusBadGateway, Retryable: structured.Retryable}
		}
	}

	switch {
	case strings.Contains(lower, "quota"), strings.Contains(lower, "rate limit"), strings.Contains(lower, "rate_limit"), strings.Contains(lower, "too many requests"), strings.Contains(lower, "resource_exhausted"), IsQuotaExhaustionMessage(msg), (strings.Contains(lower, "exhausted") && retryAfter > 0):
		return classify429(msg, lower, false, true, retryAfter)
	case strings.Contains(lower, "invalid --effort"), (strings.Contains(lower, "has no ") && strings.Contains(lower, " effort")), strings.Contains(lower, "--effort is not supported"):
		return pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, agytypes.NonEmpty(msg, "Antigravity model does not support the requested reasoning effort"), http.StatusBadRequest)
	case strings.Contains(lower, "invalid model selection"), strings.Contains(lower, "model") && (strings.Contains(lower, "not found") || strings.Contains(lower, "unknown") || strings.Contains(lower, "not recognized")):
		return pluginabi.NewError(pluginabi.ErrorCodeModelNotFound, agytypes.NonEmpty(msg, "Antigravity model not found"), http.StatusNotFound)
	case strings.Contains(lower, "sign in"), strings.Contains(lower, "login"), strings.Contains(lower, "log back in"), strings.Contains(lower, "authenticate"), strings.Contains(lower, "authentication"), strings.Contains(lower, "credential"):
		return pluginabi.NewError("agy_authentication_error", agytypes.NonEmpty(msg, "Antigravity CLI is not authenticated"), http.StatusUnauthorized)
	default:
		return &pluginabi.Error{Code: "agy_execution_error", Message: agytypes.NonEmpty(msg, "Antigravity CLI execution failed"), HTTPStatus: http.StatusBadGateway, Retryable: hasStructured && structured.Retryable}
	}
}

func classify429(msg, lower string, resourceExhausted, retryable bool, retryAfter int) *pluginabi.Error {
	credScoped := isAccountCreditExhaustion(msg)
	quotaLike := resourceExhausted || credScoped || IsQuotaExhaustionMessage(msg) || strings.Contains(lower, "exhausted")
	code := "agy_rate_limit"
	if quotaLike {
		MarkLimitsStale()
	} else {
		code = pluginabi.ErrorCodeTransientRateLimit
	}
	return &pluginabi.Error{
		Code:              code,
		Message:           agytypes.NonEmpty(msg, "Antigravity quota or rate limit reached"),
		HTTPStatus:        http.StatusTooManyRequests,
		Retryable:         retryable,
		RetryAfterSeconds: retryAfter,
		CredentialScoped:  credScoped,
	}
}

func errorString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
