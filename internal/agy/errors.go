package agy

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net"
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
	resetDurationTriggerRe = regexp.MustCompile(`(?i)\b(?:resets?\s+in|reset\s+after|retry\s+(?:after|in)|try\s+again\s+in|available\s+in)\s+`)
	resetAtPhraseRe        = regexp.MustCompile(`(?i)(?:resets?\s+at|reset[_ ]?time[:= ]+)\s*([0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9:.]+(?:Z|[+-][0-9]{2}:[0-9]{2}))`)
	jsonDelayStringRe      = regexp.MustCompile(`(?i)\\?"(?:retry_?delay|quota_?reset_?delay)\\?"\s*:\s*\\?"([^"\\]+)(\\?")?`)
	jsonDelayNumberRe      = regexp.MustCompile(`(?i)\\?"(?:retry_?delay|quota_?reset_?delay)\\?"\s*:\s*(\d+(?:\.\d+)?)`)
)

func durationUnitMultiplier(unit string) (time.Duration, bool) {
	switch strings.ToLower(unit) {
	case "d", "day", "days":
		return 24 * time.Hour, true
	case "h", "hr", "hrs", "hour", "hours":
		return time.Hour, true
	case "m", "min", "mins", "minute", "minutes":
		return time.Minute, true
	case "s", "sec", "secs", "second", "seconds":
		return time.Second, true
	case "ms":
		return time.Millisecond, true
	default:
		return 0, false
	}
}

// scanDurationPrefix parses one or more "<number><unit>" segments from the start
// of s, stopping at trailing punctuation or prose while rejecting non-unit words
// such as "2steps".
func scanDurationPrefix(s string) (time.Duration, int, bool) {
	i := 0
	for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
		i++
	}
	var total time.Duration
	consumed := 0
	tokens := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		numStart := i
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
		}
		if i+1 < len(s) && s[i] == '.' && s[i+1] >= '0' && s[i+1] <= '9' {
			i++
			for i < len(s) && s[i] >= '0' && s[i] <= '9' {
				i++
			}
		}
		val, err := strconv.ParseFloat(s[numStart:i], 64)
		if err != nil || val < 0 {
			break
		}
		for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		unitStart := i
		for i < len(s) && ((s[i] >= 'a' && s[i] <= 'z') || (s[i] >= 'A' && s[i] <= 'Z')) {
			i++
		}
		if i == unitStart {
			break
		}
		mult, ok := durationUnitMultiplier(s[unitStart:i])
		if !ok {
			if tokens == 0 {
				return 0, 0, false
			}
			break
		}
		total += time.Duration(val * float64(mult))
		tokens++
		consumed = i

		sep := i
		for sep < len(s) && (s[sep] == ' ' || s[sep] == '\t' || s[sep] == ',') {
			sep++
		}
		if sep+3 <= len(s) && strings.EqualFold(s[sep:sep+3], "and") {
			afterAnd := sep + 3
			if afterAnd < len(s) && (s[afterAnd] == ' ' || s[afterAnd] == '\t') {
				for afterAnd < len(s) && (s[afterAnd] == ' ' || s[afterAnd] == '\t') {
					afterAnd++
				}
				sep = afterAnd
			}
		}
		if sep >= len(s) || s[sep] < '0' || s[sep] > '9' {
			break
		}
		i = sep
	}
	if tokens == 0 || total <= 0 {
		return 0, 0, false
	}
	return total, consumed, true
}

func ParseDurationFlexible(raw string) (time.Duration, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, false
	}
	if d, err := time.ParseDuration(strings.ToLower(s)); err == nil && d > 0 {
		return d, true
	}
	d, consumed, ok := scanDurationPrefix(s)
	if !ok || strings.TrimSpace(s[consumed:]) != "" {
		return 0, false
	}
	return d, true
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

// ExtractRetryAfterSeconds evaluates every retry-delay and quota-reset hint in
// msg (timestamps, "resets in"/"retry in" phrases across error.message and
// LocalizedMessage details, and JSON retryDelay/quotaResetDelay fields),
// returning the largest positive delay in whole seconds.
func ExtractRetryAfterSeconds(msg string, now time.Time) int {
	best := 0
	observe := func(secs int) {
		if secs > best {
			best = secs
		}
	}
	for _, m := range resetAtPhraseRe.FindAllStringSubmatch(msg, -1) {
		if len(m) == 2 {
			observe(SecondsFromResetTimestamp(m[1], now))
		}
	}
	for _, loc := range resetDurationTriggerRe.FindAllStringIndex(msg, -1) {
		if d, _, ok := scanDurationPrefix(msg[loc[1]:]); ok {
			observe(int(math.Ceil(d.Seconds())))
		}
	}
	for _, m := range jsonDelayStringRe.FindAllStringSubmatch(msg, -1) {
		if len(m) < 2 {
			continue
		}
		if secs := SecondsFromResetTimestamp(m[1], now); secs > 0 {
			observe(secs)
			continue
		}
		if d, ok := ParseDurationFlexible(m[1]); ok {
			observe(int(math.Ceil(d.Seconds())))
			continue
		}
		if len(m) >= 3 && m[2] != "" {
			if val, err := strconv.ParseFloat(strings.TrimSpace(m[1]), 64); err == nil && val > 0 {
				observe(int(math.Ceil(val)))
			}
		}
	}
	for _, m := range jsonDelayNumberRe.FindAllStringSubmatch(msg, -1) {
		if len(m) == 2 {
			if val, err := strconv.ParseFloat(strings.TrimSpace(m[1]), 64); err == nil && val > 0 {
				observe(int(math.Ceil(val)))
			}
		}
	}
	return best
}

// IsCreditExhaustionReason reports whether a structured Google RPC / agy
// ErrorInfo reason indicates account-level credits or prepaid balance exhaustion.
func IsCreditExhaustionReason(reason string) bool {
	switch strings.ToUpper(strings.TrimSpace(reason)) {
	case "INSUFFICIENT_G1_CREDITS_BALANCE",
		"PREPAID_BALANCE_EXHAUSTED",
		"PREPAID_BALANCE_EXCEEDED",
		"INSUFFICIENT_CREDITS",
		"CREDITS_EXHAUSTED":
		return true
	default:
		return false
	}
}

// IsAccountCreditExhaustion reports whether an agy error message or embedded
// RPC detail describes account-level credits or prepaid balance exhaustion.
func IsAccountCreditExhaustion(msg string) bool {
	lower := strings.ToLower(msg)
	if strings.Contains(lower, "context") || strings.Contains(lower, "token") {
		return false
	}
	for _, marker := range []string{
		"insufficient_g1_credits_balance",
		"prepaid_balance_exhausted",
		"prepaid_balance_exceeded",
		"insufficient_credits",
		"credits_exhausted",
		"credits balance",
		"credit balance",
		"spend cap",
		"prepaid balance",
		"prepaid wallet",
		"insufficient credits",
		"credits exhausted",
		"credits depleted",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func isAccountCreditExhaustion(msg string) bool {
	return IsAccountCreditExhaustion(msg)
}

// IsTOSViolationReason reports whether a structured Google RPC / agy ErrorInfo
// reason indicates an account-level Terms-of-Service suspension.
func IsTOSViolationReason(reason string) bool {
	switch strings.ToUpper(strings.TrimSpace(reason)) {
	case "TOS_VIOLATION", "TOS_VIOLATION_CONTACT_SUPPORT", "WORKSPACE_TOS_VIOLATION_CONTACT_SUPPORT":
		return true
	default:
		return false
	}
}

// IsTOSViolationMessage reports whether an agy error describes an account-level
// Terms-of-Service suspension returned by Antigravity.
func IsTOSViolationMessage(msg string) bool {
	norm := strings.Join(strings.Fields(strings.ToLower(msg)), " ")
	if strings.Contains(norm, "tos_violation") {
		return true
	}
	if strings.Contains(norm, "this service has been disabled in this account") {
		return true
	}
	return strings.Contains(norm, "violation of terms of service") &&
		(strings.Contains(norm, "disabled") || strings.Contains(norm, "submit an appeal"))
}

// IsLicenseUnavailableMessage reports whether an agy error or warning banner
// indicates an invalid/missing product license entitlement check. Because agy
// can emit this intermittently on healthy credentials, it is classified as a
// retryable 503 with a short cooldown rather than disabling the account.
func IsLicenseUnavailableMessage(msg string) bool {
	norm := strings.Join(strings.Fields(strings.ToLower(msg)), " ")
	return strings.Contains(norm, "valid license of this product") ||
		(strings.Contains(norm, "valid license") && strings.Contains(norm, "request a license"))
}

// IsPermissionDeniedMessage reports whether an agy error indicates HTTP 403 /
// PERMISSION_DENIED or a Terms-of-Service suspension.
func IsPermissionDeniedMessage(msg string) bool {
	if IsTOSViolationMessage(msg) {
		return true
	}
	lower := strings.ToLower(msg)
	return strings.Contains(lower, "permission_denied") || strings.Contains(lower, "permission denied")
}

// IsServerCapacityMessage reports whether an agy error describes transient
// server-side capacity exhaustion or HTTP 503 unavailability rather than
// personal account quota exhaustion.
func IsServerCapacityMessage(msg string) bool {
	lower := strings.ToLower(msg)
	if strings.Contains(lower, "your capacity") || strings.Contains(lower, "quota") {
		return false
	}
	return strings.Contains(lower, "model_capacity_exhausted") ||
		strings.Contains(lower, "no capacity available") ||
		strings.Contains(lower, "503 service unavailable") ||
		strings.Contains(lower, "service unavailable")
}

func isTransientTransportError(err error, lower string) bool {
	if err != nil {
		var opErr *net.OpError
		if errors.As(err, &opErr) && opErr != nil {
			return true
		}
		var dnsErr *net.DNSError
		if errors.As(err, &dnsErr) && dnsErr != nil {
			return true
		}
	}
	return strings.Contains(lower, "connection refused") ||
		strings.Contains(lower, "connection reset by peer") ||
		strings.Contains(lower, "broken pipe") ||
		strings.Contains(lower, "no such host") ||
		strings.Contains(lower, "temporary failure in name resolution") ||
		strings.Contains(lower, "network is unreachable") ||
		strings.Contains(lower, "host is unreachable") ||
		strings.Contains(lower, "tls handshake timeout") ||
		strings.Contains(lower, "tls: handshake") ||
		strings.Contains(lower, "dial tcp") ||
		strings.Contains(lower, "wsarecv") ||
		strings.Contains(lower, "wsasend") ||
		strings.Contains(lower, "i/o timeout")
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
		case IsLicenseUnavailableMessage(msg) || IsLicenseUnavailableMessage(structured.ShortError):
			detail := msg
			if !IsLicenseUnavailableMessage(detail) {
				detail = structured.ShortError
			}
			return classifyLicenseUnavailable(detail)
		case structured.Status == "RESOURCE_EXHAUSTED" || structured.ErrorCode == http.StatusTooManyRequests || IsCreditExhaustionReason(structured.Reason):
			return classify429(msg, lower, structured.Status == "RESOURCE_EXHAUSTED", structured.Retryable, retryAfter, IsCreditExhaustionReason(structured.Reason) || IsAccountCreditExhaustion(structured.ShortError))
		case structured.Status == "UNAUTHENTICATED" || structured.ErrorCode == http.StatusUnauthorized:
			return pluginabi.NewError("agy_authentication_error", agytypes.NonEmpty(msg, "Antigravity CLI is not authenticated"), http.StatusUnauthorized)
		case structured.Status == "PERMISSION_DENIED" || structured.ErrorCode == http.StatusForbidden:
			return classify403(msg, IsTOSViolationReason(structured.Reason), strings.EqualFold(strings.TrimSpace(structured.Reason), "VALIDATION_REQUIRED"))
		case structured.Status == "DEADLINE_EXCEEDED" || structured.Reason == "print_timeout":
			return &pluginabi.Error{Code: "agy_timeout", Message: agytypes.NonEmpty(msg, "Antigravity CLI print timeout reached"), HTTPStatus: http.StatusGatewayTimeout, Retryable: structured.Retryable}
		case structured.ErrorCode == http.StatusServiceUnavailable || strings.EqualFold(strings.TrimSpace(structured.Status), "UNAVAILABLE"):
			return classify503(msg, retryAfter)
		case structured.ErrorCode >= 500 && structured.ErrorCode <= 599:
			return &pluginabi.Error{Code: "agy_upstream_error", Message: agytypes.NonEmpty(msg, "Antigravity upstream error"), HTTPStatus: http.StatusBadGateway, Retryable: structured.Retryable}
		}
	}

	switch {
	case IsTOSViolationMessage(msg):
		return classify403(msg, false, false)
	case IsVerificationRequiredMessage(msg):
		return classify403(msg, false, true)
	case IsLicenseUnavailableMessage(msg):
		return classifyLicenseUnavailable(msg)
	case IsServerCapacityMessage(msg):
		return classify503(msg, retryAfter)
	case strings.Contains(lower, "quota"), strings.Contains(lower, "rate limit"), strings.Contains(lower, "rate_limit"), strings.Contains(lower, "too many requests"), strings.Contains(lower, "resource_exhausted"), IsQuotaExhaustionMessage(msg), (strings.Contains(lower, "exhausted") && retryAfter > 0):
		return classify429(msg, lower, false, true, retryAfter, false)
	case strings.Contains(lower, "invalid --effort"), (strings.Contains(lower, "has no ") && strings.Contains(lower, " effort")), strings.Contains(lower, "--effort is not supported"):
		return pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, agytypes.NonEmpty(msg, "Antigravity model does not support the requested reasoning effort"), http.StatusBadRequest)
	case strings.Contains(lower, "invalid model selection"), strings.Contains(lower, "model") && (strings.Contains(lower, "not found") || strings.Contains(lower, "unknown") || strings.Contains(lower, "not recognized")):
		return pluginabi.NewError(pluginabi.ErrorCodeModelNotFound, agytypes.NonEmpty(msg, "Antigravity model not found"), http.StatusNotFound)
	case strings.Contains(lower, "sign in"), strings.Contains(lower, "login"), strings.Contains(lower, "log back in"), strings.Contains(lower, "authenticate"), strings.Contains(lower, "authentication"), strings.Contains(lower, "credential"):
		return pluginabi.NewError("agy_authentication_error", agytypes.NonEmpty(msg, "Antigravity CLI is not authenticated"), http.StatusUnauthorized)
	case IsPermissionDeniedMessage(msg):
		return classify403(msg, false, false)
	case !hasStructured && isTransientTransportError(err, lower):
		return &pluginabi.Error{Code: pluginabi.ErrorCodeTransientTransport, Message: agytypes.NonEmpty(msg, "Antigravity CLI transport error"), HTTPStatus: http.StatusBadGateway, Retryable: true}
	default:
		return &pluginabi.Error{Code: "agy_execution_error", Message: agytypes.NonEmpty(msg, "Antigravity CLI execution failed"), HTTPStatus: http.StatusBadGateway, Retryable: hasStructured && structured.Retryable}
	}
}

func classify403(msg string, structuredTOS, structuredValidation bool) *pluginabi.Error {
	if structuredTOS || IsTOSViolationMessage(msg) {
		return &pluginabi.Error{
			Code:             "tos_violation",
			Message:          agytypes.NonEmpty(msg, "Antigravity service has been disabled for violation of Terms of Service"),
			HTTPStatus:       http.StatusForbidden,
			Retryable:        true,
			CredentialScoped: true,
		}
	}
	if structuredValidation || IsVerificationRequiredMessage(msg) {
		return NewVerificationRequiredError(msg, ExtractVerificationURL(msg))
	}
	return &pluginabi.Error{
		Code:       "agy_permission_denied",
		Message:    agytypes.NonEmpty(msg, "Antigravity denied the request"),
		HTTPStatus: http.StatusForbidden,
	}
}

const licenseUnavailableCooldownSeconds = 30

func classifyLicenseUnavailable(msg string) *pluginabi.Error {
	return &pluginabi.Error{
		Code:              "agy_license_unavailable",
		Message:           agytypes.NonEmpty(msg, "Antigravity account does not have a valid license"),
		HTTPStatus:        http.StatusServiceUnavailable,
		Retryable:         true,
		RetryAfterSeconds: licenseUnavailableCooldownSeconds,
	}
}

func classify503(msg string, retryAfter int) *pluginabi.Error {
	return &pluginabi.Error{
		Code:              "agy_service_unavailable",
		Message:           agytypes.NonEmpty(msg, "Antigravity service is temporarily unavailable"),
		HTTPStatus:        http.StatusServiceUnavailable,
		Retryable:         true,
		RetryAfterSeconds: retryAfter,
	}
}

func classify429(msg, lower string, resourceExhausted, retryable bool, retryAfter int, structuredCredit bool) *pluginabi.Error {
	credScoped := structuredCredit || IsAccountCreditExhaustion(msg)
	quotaLike := resourceExhausted || credScoped || IsQuotaExhaustionMessage(msg) || strings.Contains(lower, "exhausted")
	code := "agy_rate_limit"
	if !quotaLike {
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
