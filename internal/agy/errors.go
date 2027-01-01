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
	"unicode"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

const (
	ErrorCodeTOSViolation       = "tos_violation"
	ErrorCodeLicenseUnavailable = "agy_license_unavailable"
	ErrorCodeAccountNotEligible = "agy_account_not_eligible"

	AgyLicensePrefix     = "you do not have a valid license of this product"
	AgyEligibilityPrefix = "eligibility check failed"
	AgyTOSBannerPrefix   = "this service has been disabled in this account"
	AgyWeeklyLimitPrefix = "antigravity weekly limit for "
	// AgyNotFoundBanner matches only the complete CLI warning, not prose that mentions a 404.
	AgyNotFoundBanner = "not_found (code 404): requested entity was not found."

	defaultCapacityCooldownSeconds    = 120
	licenseUnavailableCooldownSeconds = 30
	accountNotEligibleCooldownSeconds = 30
)

// StructuredError is the machine-readable "AGY_ERROR: {...}" line agy writes to stderr.
type StructuredError struct {
	ShortError string `json:"short_error"`
	Status     string `json:"status"`
	ErrorCode  int    `json:"error_code"`
	Retryable  bool   `json:"retryable"`
	Reason     string `json:"reason"`
}

var nonValidationStrictPolicyReasonRe = regexp.MustCompile(`(?i)\b(?:ACCOUNT_SUSPENDED|USER_SUSPENDED|ACCOUNT_DISABLED|USER_DISABLED|AI_POLICY_REQUIRED|AI_POLICY_SOFT_BLOCK_BANNER|AI_POLICY_SOFT_BLOCK_CLI|UNSUPPORTED_CLIENT|SECURITY_POLICY_VIOLATED|BILLING_DISABLED|SERVICE_DISABLED|PROJECT_DISABLED|CONSUMER_INVALID|ACCOUNT_STATE_INVALID|USER_PROJECT_DENIED|INELIGIBLE_ACCOUNT|INELIGIBLE_BYOM_DOWNGRADE|ACCOUNT_NOT_ELIGIBLE_FOR_FREE_TIER|GEMINI_ENTERPRISE_LICENSE_NOT_VALID|GEMINI_ENTERPRISE_LICENSE_REQUIRED)\b`)

var (
	resetDurationTriggerRe = regexp.MustCompile(`(?i)\b(?:resets?\s+in|resets?\s+after|retry\s+(?:after|in)|try\s+again\s+in|available\s+in)\s+`)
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
// ErrorInfo reason indicates account-level credits, prepaid balance, or spend-cap exhaustion.
func IsCreditExhaustionReason(reason string) bool {
	switch strings.ToUpper(strings.TrimSpace(reason)) {
	case "MONETIZATION_DENIED", "INSUFFICIENT_G1_CREDITS_BALANCE",
		"PREPAID_BALANCE_EXHAUSTED",
		"PREPAID_BALANCE_EXCEEDED",
		"INSUFFICIENT_CREDITS",
		"CREDITS_EXHAUSTED",
		"USER_SPEND_CAP_EXCEEDED",
		"USER_SPEND_CAP_EXHAUSTED",
		"PROJECT_SPEND_CAP_EXCEEDED",
		"PROJECT_SPEND_CAP_EXHAUSTED",
		"BILLING_ACCOUNT_SPEND_CAP_EXCEEDED",
		"BILLING_ACCOUNT_SPEND_CAP_EXHAUSTED",
		"BILLING_ACCOUNT_SPEND_LIMIT_EXCEEDED",
		"BILLING_ACCOUNT_SPEND_LIMIT_EXHAUSTED",
		"FREE_TIER_LIMIT_EXCEEDED",
		"FREE_TIER_LIMIT_EXHAUSTED",
		"GEMINI_ENTERPRISE_USER_QUOTA_EXCEEDED",
		"GEMINI_ENTERPRISE_USER_QUOTA_EXHAUSTED":
		return true
	default:
		return false
	}
}

// IsAccountCreditExhaustion reports whether an agy error message or embedded
// RPC detail describes account-level credits, prepaid balance, or spend-cap exhaustion.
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
		"user_spend_cap_exceeded",
		"user_spend_cap_exhausted",
		"project_spend_cap_exceeded",
		"project_spend_cap_exhausted",
		"billing_account_spend_cap_exceeded",
		"billing_account_spend_cap_exhausted",
		"billing_account_spend_limit_exceeded",
		"billing_account_spend_limit_exhausted",
		"free_tier_limit_exceeded",
		"free_tier_limit_exhausted",
		"gemini_enterprise_user_quota_exceeded",
		"gemini_enterprise_user_quota_exhausted",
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

// WarningBody strips a leading warning symbol (⚠ / ⚠️), normalizes whitespace,
// and lowercases msg so banner prefix checks work across single- and multi-line text.
func WarningBody(msg string) string {
	msg = strings.TrimSpace(msg)
	if strings.HasPrefix(msg, "⚠") {
		msg = strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(msg, "⚠"), "\ufe0f"))
	}
	return strings.Join(strings.Fields(strings.ToLower(msg)), " ")
}

// IsTOSViolationReason reports whether a structured Google RPC / agy ErrorInfo
// reason indicates an account-level Terms-of-Service suspension.
func IsTOSViolationReason(reason string) bool {
	switch strings.ToUpper(strings.TrimSpace(reason)) {
	case "TOS_VIOLATION",
		"SERVICE_SUSPENDED",
		"TOS_VIOLATION_CONTACT_SUPPORT",
		"WORKSPACE_TOS_VIOLATION_CONTACT_SUPPORT":
		// TOS_VIOLATION_CONTACT_SUPPORT and WORKSPACE_TOS_VIOLATION_CONTACT_SUPPORT
		// are the reason codes the agy CLI itself recognizes (#91).
		return true
	default:
		return false
	}
}

// IsNonValidationStrictPolicyReason reports whether a reason denotes a terminal policy denial.
func IsNonValidationStrictPolicyReason(reason string) bool {
	reason = strings.ToUpper(strings.TrimSpace(reason))
	match := nonValidationStrictPolicyReasonRe.FindStringIndex(reason)
	return match != nil && match[0] == 0 && match[1] == len(reason)
}

type googleRPCDetail struct {
	Type     string         `json:"@type"`
	Reason   string         `json:"reason"`
	Metadata map[string]any `json:"metadata"`
}

func visitEmbeddedGoogleRPCErrorDetails(msg string, visit func(googleRPCDetail)) {
	type rpcError struct {
		Details []googleRPCDetail
	}
	for {
		start := strings.IndexByte(msg, '{')
		if start < 0 {
			return
		}
		var payload struct {
			rpcError
			Error    rpcError
			Response struct {
				Error rpcError
			}
		}
		decoder := json.NewDecoder(strings.NewReader(msg[start:]))
		if decoder.Decode(&payload) != nil {
			msg = msg[start+1:]
			continue
		}
		for _, rpc := range []rpcError{payload.rpcError, payload.Error, payload.Response.Error} {
			for _, detail := range rpc.Details {
				visit(detail)
			}
		}
		msg = msg[start+int(decoder.InputOffset()):]
	}
}

const googleRPCErrorInfoType = "type.googleapis.com/google.rpc.ErrorInfo"

// IsStrictDenialReason mirrors CLIProxyAPI's IsStrictAICodeDenialReason: every
// reason that must terminate immediately, including hard-billing reasons.
func IsStrictDenialReason(reason string) bool {
	reason = strings.ToUpper(strings.TrimSpace(reason))
	if reason == "" {
		return false
	}
	if IsTOSViolationReason(reason) || IsNonValidationStrictPolicyReason(reason) || IsCreditExhaustionReason(reason) {
		return true
	}
	switch reason {
	case "VALIDATION_REQUIRED",
		"API_KEY_INVALID",
		"INVALID_API_KEY",
		"ACCESS_TOKEN_EXPIRED",
		"AUTH_FAILED",
		"UNAUTHENTICATED":
		return true
	default:
		return false
	}
}

// denialPriority mirrors CLIProxyAPI's GoogleRPCErrorInfo.DenialPriority so the
// most important strict denial wins when several details are present.
func denialPriority(reason string) int {
	reason = strings.ToUpper(strings.TrimSpace(reason))
	if IsTOSViolationReason(reason) {
		return 30
	}
	switch reason {
	case "AI_POLICY_REQUIRED", "AI_POLICY_SOFT_BLOCK_BANNER", "AI_POLICY_SOFT_BLOCK_CLI", "VALIDATION_REQUIRED", "SECURITY_POLICY_VIOLATED",
		"ACCOUNT_SUSPENDED", "SERVICE_SUSPENDED", "USER_SUSPENDED", "USER_DISABLED", "ACCOUNT_DISABLED":
		return 20
	case "PROJECT_DISABLED":
		return 15
	case "CONSUMER_INVALID", "AUTH_FAILED", "UNAUTHENTICATED":
		return 5
	case "ACCESS_TOKEN_EXPIRED":
		return 0
	default:
		return 10
	}
}

// UntypedDenialReason returns the highest-priority strict denial reason carried
// by an embedded Google RPC detail that omits "@type". CLIProxyAPI treats those
// as untyped denials instead of ignoring them.
func UntypedDenialReason(msg string) (string, bool) {
	best, bestPriority := "", -1
	visitEmbeddedGoogleRPCErrorDetails(msg, func(detail googleRPCDetail) {
		if strings.TrimSpace(detail.Type) != "" {
			return
		}
		reason := strings.ToUpper(strings.TrimSpace(detail.Reason))
		if reason == "" || !IsStrictDenialReason(reason) {
			return
		}
		if priority := denialPriority(reason); priority > bestPriority {
			best, bestPriority = reason, priority
		}
	})
	return best, best != ""
}

// PolicyApprovalID extracts the AI_POLICY_REQUIRED pa_id/paId metadata value
// from embedded Google RPC ErrorInfo details.
func PolicyApprovalID(msg string) string {
	found := ""
	visitEmbeddedGoogleRPCErrorDetails(msg, func(detail googleRPCDetail) {
		if found != "" || detail.Type != googleRPCErrorInfoType {
			return
		}
		if !strings.EqualFold(strings.TrimSpace(detail.Reason), "AI_POLICY_REQUIRED") {
			return
		}
		for _, key := range []string{"pa_id", "paId"} {
			if value, _ := detail.Metadata[key].(string); strings.TrimSpace(value) != "" {
				found = strings.TrimSpace(value)
				return
			}
		}
	})
	return found
}

func hasEmbeddedServiceSuspendedEnforcementID(msg string) bool {
	found := false
	visitEmbeddedGoogleRPCErrorDetails(msg, func(detail googleRPCDetail) {
		if detail.Type != googleRPCErrorInfoType || len(detail.Metadata) == 0 {
			return
		}
		if id, _ := detail.Metadata["service_suspended_enforcement_id"].(string); strings.TrimSpace(id) != "" {
			found = true
		}
	})
	return found
}

func hasStructuredCreditExhaustionDetail(msg string) bool {
	found := false
	visitEmbeddedGoogleRPCErrorDetails(msg, func(detail googleRPCDetail) {
		if IsCreditExhaustionReason(detail.Reason) {
			found = true
		}
	})
	return found
}

func hasMixedNonValidationStrictPolicyDenial(msg string) bool {
	if nonValidationStrictPolicyReasonRe.MatchString(msg) {
		return true
	}
	found := false
	visitEmbeddedGoogleRPCErrorDetails(msg, func(detail googleRPCDetail) {
		if IsNonValidationStrictPolicyReason(detail.Reason) {
			found = true
		}
	})
	return found
}

// IsTOSViolationMessage reports whether an agy error describes an account-level
// Terms-of-Service suspension returned by Antigravity.
func IsTOSViolationMessage(msg string) bool {
	if IsTOSViolationReason(msg) {
		return true
	}
	norm := WarningBody(msg)
	if strings.Contains(norm, "tos_violation") {
		return true
	}
	if strings.HasPrefix(norm, AgyTOSBannerPrefix) && strings.Contains(norm, "terms of service") {
		return true
	}
	return strings.Contains(norm, "terms of service") &&
		(strings.Contains(norm, "this service has been disabled in this account") ||
			(strings.Contains(norm, "violation of terms of service") && (strings.Contains(norm, "disabled") || strings.Contains(norm, "submit an appeal"))))
}

// TOSBannerLine returns the first line of msg that is a ToS banner. Error text
// and stderr are joined, so the banner need not start the message.
func TOSBannerLine(msg string) string {
	for _, line := range strings.Split(msg, "\n") {
		if IsTOSViolationMessage(line) {
			return strings.TrimSpace(line)
		}
	}
	return ""
}

// UnconfirmedTOSError marks a ToS banner that carried no structured reason. It
// never authorizes a disable; it only lets callers flag manual review.
type UnconfirmedTOSError struct{ Err error }

func (e *UnconfirmedTOSError) Error() string {
	if e == nil || e.Err == nil {
		return ""
	}
	return e.Err.Error()
}

func (e *UnconfirmedTOSError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

const UnconfirmedTOSManualReviewNote = " (auto_disable_tos: no structured suspension reason was returned, so this account was left enabled; review and disable it manually)"

// UnconfirmedTOSErrorFromBanner reports a text-only ToS banner. Banner text is
// not evidence for a permanent disable, so with auto_disable_tos on, the message
// says that the operator must act instead.
func UnconfirmedTOSErrorFromBanner(msg string) *UnconfirmedTOSError {
	msg = agytypes.NonEmpty(msg, "Antigravity account has been deactivated for a Terms of Service violation")
	if config.Current().AutoDisableTOS {
		msg += UnconfirmedTOSManualReviewNote
	}
	return &UnconfirmedTOSError{Err: classifyTOSViolation(msg, false)}
}

// IsLicenseUnavailableMessage reports whether an agy error or warning banner
// indicates an invalid/missing product license entitlement check. Anchored to
// the upstream wording so ordinary prose discussing licenses is never rejected.
func IsLicenseUnavailableMessage(msg string) bool {
	return strings.HasPrefix(WarningBody(msg), AgyLicensePrefix)
}

// IsAccountNotEligibleMessage recognizes the explicit Antigravity eligibility
// banner. Browser verification can restore access, so eligibility is retryable
// and never feeds the permanent ToS disable policy.
func IsAccountNotEligibleMessage(msg string) bool {
	norm := WarningBody(msg)
	return strings.HasPrefix(norm, AgyEligibilityPrefix+":") && strings.Contains(norm, "not eligible for antigravity")
}

// AccountNotEligibleError returns a retryable HTTP 403 error for eligibility
// rejections so the host rotates away without permanently disabling the credential.
func AccountNotEligibleError(msg string) *pluginabi.Error {
	const fallback = "Antigravity account is not eligible; verify the account in the browser"
	return &pluginabi.Error{
		Code:              ErrorCodeAccountNotEligible,
		Message:           agytypes.NonEmpty(strings.TrimSpace(msg), fallback),
		HTTPStatus:        http.StatusForbidden,
		Retryable:         true,
		RetryAfterSeconds: accountNotEligibleCooldownSeconds,
		CredentialScoped:  true,
	}
}

// EntitlementError classifies a license or eligibility rejection message.
func EntitlementError(msg string) error {
	if IsLicenseUnavailableMessage(msg) {
		return classifyLicenseUnavailable(msg, config.Current().AutoDisableInvalidLicense)
	}
	if IsAccountNotEligibleMessage(msg) {
		if IsVerificationRequiredMessage(msg) {
			return classify403(msg, false, true)
		}
		return AccountNotEligibleError(msg)
	}
	return nil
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

// IsCapacityBanner matches the upstream no-capacity 503 banner by its leading
// wording so an assistant reply that merely discusses server capacity is not
// discarded as a 503.
func IsCapacityBanner(body string) bool {
	lower := WarningBody(body)
	if strings.HasPrefix(lower, "no capacity available for model ") {
		return true
	}
	if strings.HasPrefix(lower, "our servers are experiencing high traffic") &&
		strings.Contains(lower, "try again") {
		return true
	}
	return strings.HasPrefix(lower, "unavailable (code 503)") &&
		strings.Contains(lower, "no capacity available")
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
		strings.Contains(lower, "unavailable (code 503)") ||
		strings.Contains(lower, "503 service unavailable") ||
		strings.Contains(lower, "service unavailable") ||
		(strings.Contains(lower, "experiencing high traffic") && strings.Contains(lower, "try again"))
}

// Recognize only the complete executor warning. While streaming, hold its
// prefixes too, but never buffer an unbounded duration or trailing prose.
const IdleBannerPrefix = "agent executor error: generating and executing: request failed: stream idle timeout ("

func IdleBanner(body string, partial bool) bool {
	const prefix = IdleBannerPrefix
	const suffix = ": context deadline exceeded"
	rest, ok := strings.CutPrefix(body, prefix)
	if !ok {
		return partial && strings.HasPrefix(prefix, body)
	}
	raw, tail, closed := strings.Cut(rest, ")")
	if len(raw) > 32 {
		return false
	}
	if !closed {
		return partial
	}
	d, err := time.ParseDuration(raw)
	return err == nil && d > 0 && (strings.TrimSpace(tail) == suffix || (partial && strings.HasPrefix(suffix, strings.TrimLeftFunc(tail, unicode.IsSpace))))
}

func StreamIdleError(text string) error {
	msg := strings.TrimSpace(text)
	if strings.HasPrefix(msg, "⚠") && !strings.ContainsAny(msg, "\r\n") && IdleBanner(WarningBody(msg), false) {
		return pluginabi.NewRetryableError("agy_upstream_stream_timeout", "Antigravity upstream stream idle timeout", http.StatusGatewayTimeout)
	}
	return nil
}

// IsErrorBanner reports whether msg is a leading ⚠ upstream error banner
// emitted by agy as assistant content instead of a hard RPC/process failure.
func IsErrorBanner(msg string) bool {
	t := strings.TrimSpace(msg)
	if !strings.HasPrefix(t, "⚠") {
		return false
	}
	body := WarningBody(t)
	quotaBanner := (strings.HasPrefix(body, "individual quota reached") &&
		(strings.Contains(body, "upgrade your subscription") || strings.Contains(body, "resets in"))) ||
		(strings.HasPrefix(body, AgyWeeklyLimitPrefix) && strings.Contains(body, "exhausted"))
	return body == AgyNotFoundBanner || IdleBanner(body, false) || IsCapacityBanner(body) || quotaBanner || IsAccountNotEligibleMessage(body) ||
		IsVerificationRequiredMessage(body) || IsTOSViolationMessage(body) || IsLicenseUnavailableMessage(body)
}

// hasNotFoundBannerLine reports whether msg contains the exact standalone
// NOT_FOUND warning as its own line.
func hasNotFoundBannerLine(msg string) bool {
	for _, line := range strings.Split(msg, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || !strings.HasPrefix(trimmed, "⚠") {
			continue
		}
		if WarningBody(trimmed) == AgyNotFoundBanner {
			return true
		}
	}
	return false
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

// splitAgyStderr keeps the last AGY_ERROR record for quota inspection.
func splitAgyStderr(stderr string) (StructuredError, bool, string) {
	structured, found, text, _ := parseAgyStderr(stderr, false)
	return structured, found, text
}

func readAgyStderr(stderr string) (StructuredError, bool, string, string) {
	return parseAgyStderr(stderr, true)
}

func strictDenialPriority(reason string) int {
	switch {
	case IsTOSViolationReason(reason):
		return 2
	case IsNonValidationStrictPolicyReason(reason):
		return 1
	default:
		return 0
	}
}

func parseAgyStderr(stderr string, preferStrictDenial bool) (structured StructuredError, found bool, text, entitlement string) {
	var lines []string
	remember := func(message string) {
		if entitlement == "" && (IsLicenseUnavailableMessage(message) || IsAccountNotEligibleMessage(message)) {
			entitlement = message
		}
	}
	for _, line := range strings.Split(stderr, "\n") {
		trimmed := strings.TrimSpace(line)
		if rest, ok := strings.CutPrefix(trimmed, agyErrorPrefix); ok {
			var parsed StructuredError
			if json.Unmarshal([]byte(strings.TrimSpace(rest)), &parsed) == nil {
				if !preferStrictDenial || strictDenialPriority(parsed.Reason) >= strictDenialPriority(structured.Reason) {
					structured = parsed
				}
				found = true
				remember(parsed.ShortError)
			}
			continue
		}
		trimmed = strings.TrimSpace(strings.TrimPrefix(trimmed, "error:"))
		if trimmed != "" {
			lines = append(lines, trimmed)
			if strings.HasPrefix(trimmed, "⚠") {
				remember(trimmed)
			}
		}
	}
	return structured, found, strings.Join(lines, "\n"), entitlement
}

// PrintResultError inspects turn-local print stderr and response text even when
// agy exited 0 or returned a SUCCESS result carrying an inline ⚠ error banner.
func PrintResultError(response, stderr string, errorFields ...string) error {
	structured, found, text, entitlement := readAgyStderr(stderr)
	if entitlement != "" && found && IsTOSViolationReason(structured.Reason) {
		return EntitlementError(entitlement)
	}
	// A generic stream error must not hide an entitlement or eligibility rejection.
	for _, message := range errorFields {
		if err := EntitlementError(message); err != nil {
			return err
		}
	}
	if found && (strictDenialPriority(structured.Reason) > 0 || IsLicenseUnavailableMessage(structured.ShortError) || IsAccountNotEligibleMessage(structured.ShortError) ||
		hasEmbeddedServiceSuspendedEnforcementID(structured.ShortError) || hasEmbeddedServiceSuspendedEnforcementID(text) ||
		(strings.EqualFold(strings.TrimSpace(structured.Reason), "VALIDATION_REQUIRED") &&
			(hasMixedNonValidationStrictPolicyDenial(structured.ShortError) || hasMixedNonValidationStrictPolicyDenial(text)))) {
		return ClassifyFailure(errors.New(strings.TrimSpace(response)), structured, true, text)
	}
	if trimmed := strings.TrimSpace(response); strings.HasPrefix(trimmed, "⚠") && IsErrorBanner(trimmed) {
		return ClassifyError(errors.New(trimmed), "")
	}
	return nil
}

func ClassifyError(err error, stderr string) error {
	structured, hasStructured, stderrText, entitlement := readAgyStderr(stderr)
	if entitlement != "" && hasStructured && IsTOSViolationReason(structured.Reason) && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
		return EntitlementError(entitlement)
	}
	return ClassifyFailure(err, structured, hasStructured, stderrText)
}

func ClassifyFailure(err error, structured StructuredError, hasStructured bool, stderrText string) error {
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
	if idle := StreamIdleError(msg); idle != nil {
		return idle
	}
	if hasNotFoundBannerLine(msg) {
		return pluginabi.NewRetryableError("agy_upstream_not_found", "Antigravity reported that the requested entity was not found.", http.StatusBadGateway)
	}

	retryAfter := ExtractRetryAfterSeconds(msg, time.Now())

	untypedReason, hasUntyped := UntypedDenialReason(msg)
	if reason, ok := UntypedDenialReason(structured.ShortError); ok && (!hasUntyped || denialPriority(reason) > denialPriority(untypedReason)) {
		untypedReason, hasUntyped = reason, true
	}
	untypedAuth := hasUntyped && (untypedReason == "UNAUTHENTICATED" || untypedReason == "API_KEY_INVALID" ||
		untypedReason == "INVALID_API_KEY" || untypedReason == "AUTH_FAILED" || untypedReason == "ACCESS_TOKEN_EXPIRED")

	if hasStructured {
		switch {
		case IsLicenseUnavailableMessage(structured.ShortError) || IsLicenseUnavailableMessage(msg):
			detail := agytypes.NonEmpty(structured.ShortError, msg)
			if !IsLicenseUnavailableMessage(detail) {
				detail = msg
			}
			return classifyLicenseUnavailable(detail, config.Current().AutoDisableInvalidLicense)
		case IsTOSViolationReason(structured.Reason) || hasEmbeddedServiceSuspendedEnforcementID(msg) || (hasUntyped && IsTOSViolationReason(untypedReason)):
			enabled := config.Current().AutoDisableTOS
			classified := classifyTOSViolation(agytypes.NonEmpty(structured.ShortError, msg), enabled)
			if enabled {
				return &StructuredTOSError{Err: classified}
			}
			return classified
		case IsTOSViolationMessage(structured.ShortError):
			return UnconfirmedTOSErrorFromBanner(structured.ShortError)
		case config.Current().AutoDisableTOS && TOSBannerLine(msg) != "":
			return UnconfirmedTOSErrorFromBanner(TOSBannerLine(msg))
		case IsNonValidationStrictPolicyReason(structured.Reason) || hasMixedNonValidationStrictPolicyDenial(msg) || hasMixedNonValidationStrictPolicyDenial(structured.ShortError) || (hasUntyped && IsNonValidationStrictPolicyReason(untypedReason)):
			if IsTOSViolationMessage(msg) {
				return UnconfirmedTOSErrorFromBanner(msg)
			}
			return classifyPermissionDenied(msg)
		case strings.EqualFold(strings.TrimSpace(structured.Reason), "VALIDATION_REQUIRED") || (hasUntyped && untypedReason == "VALIDATION_REQUIRED"):
			return classify403(agytypes.NonEmpty(msg, structured.ShortError), false, true)
		case untypedAuth:
			return pluginabi.NewError("agy_authentication_error", agytypes.NonEmpty(msg, "Antigravity CLI is not authenticated"), http.StatusUnauthorized)
		case IsAccountNotEligibleMessage(structured.ShortError) || IsAccountNotEligibleMessage(msg):
			detail := agytypes.NonEmpty(structured.ShortError, msg)
			if IsVerificationRequiredMessage(detail) || IsVerificationRequiredMessage(msg) {
				return classify403(agytypes.NonEmpty(msg, structured.ShortError), false, true)
			}
			return AccountNotEligibleError(detail)
		case structured.Status == "RESOURCE_EXHAUSTED" || structured.ErrorCode == http.StatusTooManyRequests || IsCreditExhaustionReason(structured.Reason) || hasStructuredCreditExhaustionDetail(msg) || (hasUntyped && IsCreditExhaustionReason(untypedReason)):
			detail := strings.Join([]string{msg, structured.ShortError, structured.Reason}, "\n")
			if r := ExtractRetryAfterSeconds(detail, time.Now()); r > retryAfter {
				retryAfter = r
			}
			credScoped := IsCreditExhaustionReason(structured.Reason) || IsAccountCreditExhaustion(structured.ShortError) || hasStructuredCreditExhaustionDetail(msg) || (hasUntyped && IsCreditExhaustionReason(untypedReason))
			return classify429(msg, lower, structured.Status == "RESOURCE_EXHAUSTED", structured.Retryable || retryAfter > 0 || credScoped, retryAfter, credScoped)
		case structured.Status == "UNAUTHENTICATED" || structured.ErrorCode == http.StatusUnauthorized:
			return pluginabi.NewError("agy_authentication_error", agytypes.NonEmpty(msg, "Antigravity CLI is not authenticated"), http.StatusUnauthorized)
		case structured.Status == "PERMISSION_DENIED" || structured.ErrorCode == http.StatusForbidden:
			return classify403(msg, false, false)
		case structured.Status == "DEADLINE_EXCEEDED" || structured.Reason == "print_timeout":
			return &pluginabi.Error{Code: "agy_timeout", Message: agytypes.NonEmpty(msg, "Antigravity CLI print timeout reached"), HTTPStatus: http.StatusGatewayTimeout, Retryable: structured.Retryable}
		case structured.ErrorCode == http.StatusServiceUnavailable || strings.EqualFold(strings.TrimSpace(structured.Status), "UNAVAILABLE"):
			detail := strings.Join([]string{msg, structured.ShortError, structured.Reason}, "\n")
			if structured.Retryable || IsServerCapacityMessage(detail) {
				return classify503(msg, retryAfter, true)
			}
			return classify503(msg, 0, false)
		case structured.ErrorCode >= 500 && structured.ErrorCode <= 599:
			return &pluginabi.Error{Code: "agy_upstream_error", Message: agytypes.NonEmpty(msg, "Antigravity upstream error"), HTTPStatus: http.StatusBadGateway, Retryable: structured.Retryable}
		}
	}

	switch {
	case !hasStructured && IsLicenseUnavailableMessage(msg):
		return classifyLicenseUnavailable(msg, config.Current().AutoDisableInvalidLicense)
	case !hasStructured && IsVerificationRequiredMessage(msg):
		return classify403(msg, false, true)
	case !hasStructured && IsAccountNotEligibleMessage(msg):
		return AccountNotEligibleError(msg)
	case !hasStructured && (hasEmbeddedServiceSuspendedEnforcementID(msg) || (hasUntyped && IsTOSViolationReason(untypedReason))):
		enabled := config.Current().AutoDisableTOS
		classified := classifyTOSViolation(msg, enabled)
		if enabled {
			return &StructuredTOSError{Err: classified}
		}
		return classified
	case !hasStructured && IsTOSViolationMessage(msg):
		return UnconfirmedTOSErrorFromBanner(msg)
	case !hasStructured && (hasMixedNonValidationStrictPolicyDenial(msg) || (hasUntyped && IsNonValidationStrictPolicyReason(untypedReason))):
		return classifyPermissionDenied(msg)
	case !hasStructured && hasUntyped && untypedReason == "VALIDATION_REQUIRED":
		return classify403(msg, false, true)
	case !hasStructured && untypedAuth:
		return pluginabi.NewError("agy_authentication_error", agytypes.NonEmpty(msg, "Antigravity CLI is not authenticated"), http.StatusUnauthorized)
	case strings.Contains(lower, "quota"), strings.Contains(lower, "rate limit"), strings.Contains(lower, "rate_limit"), strings.Contains(lower, "too many requests"), strings.Contains(lower, "resource_exhausted"), strings.Contains(lower, "weekly limit"), hasStructuredCreditExhaustionDetail(msg), (hasUntyped && IsCreditExhaustionReason(untypedReason)), (IsQuotaExhaustionMessage(msg) && !IsServerCapacityMessage(msg)), (strings.Contains(lower, "exhausted") && retryAfter > 0 && !IsServerCapacityMessage(msg)):
		return classify429(msg, lower, false, true, retryAfter, hasStructuredCreditExhaustionDetail(msg) || (hasUntyped && IsCreditExhaustionReason(untypedReason)))
	case strings.Contains(lower, "invalid --effort"), (strings.Contains(lower, "has no ") && strings.Contains(lower, " effort")), strings.Contains(lower, "--effort is not supported"):
		return pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, agytypes.NonEmpty(msg, "Antigravity model does not support the requested reasoning effort"), http.StatusBadRequest)
	case strings.Contains(lower, "invalid model selection"), strings.Contains(lower, "model") && (strings.Contains(lower, "not found") || strings.Contains(lower, "unknown") || strings.Contains(lower, "not recognized")):
		return pluginabi.NewError(pluginabi.ErrorCodeModelNotFound, agytypes.NonEmpty(msg, "Antigravity model not found"), http.StatusNotFound)
	case strings.Contains(lower, "sign in"), strings.Contains(lower, "login"), strings.Contains(lower, "log back in"), strings.Contains(lower, "authenticate"), strings.Contains(lower, "authentication"), strings.Contains(lower, "credential"):
		return pluginabi.NewError("agy_authentication_error", agytypes.NonEmpty(msg, "Antigravity CLI is not authenticated"), http.StatusUnauthorized)
	case IsServerCapacityMessage(msg):
		// Check capacity after the more specific quota, request, and credential
		// classes so an unrelated error quoting capacity wording is not misclassified.
		return classify503(msg, retryAfter, true)
	case IsPermissionDeniedMessage(msg):
		return classify403(msg, false, false)
	case !hasStructured && isTransientTransportError(err, lower):
		return &pluginabi.Error{Code: pluginabi.ErrorCodeTransientTransport, Message: agytypes.NonEmpty(msg, "Antigravity CLI transport error"), HTTPStatus: http.StatusBadGateway, Retryable: true}
	default:
		return &pluginabi.Error{Code: "agy_execution_error", Message: agytypes.NonEmpty(msg, "Antigravity CLI execution failed"), HTTPStatus: http.StatusBadGateway, Retryable: hasStructured && structured.Retryable}
	}
}

func classifyTOSViolation(msg string, autoDisable bool) *pluginabi.Error {
	msg = agytypes.NonEmpty(msg, "Antigravity account has been deactivated for a Terms of Service violation")
	if autoDisable {
		return &pluginabi.Error{
			Code:             ErrorCodeTOSViolation,
			Message:          msg,
			HTTPStatus:       http.StatusForbidden,
			Retryable:        true,
			CredentialScoped: true,
		}
	}
	return &pluginabi.Error{
		Code:       "agy_permission_denied",
		Message:    msg,
		HTTPStatus: http.StatusForbidden,
	}
}

func classify403(msg string, structuredTOS, structuredValidation bool) *pluginabi.Error {
	if structuredTOS || IsTOSViolationMessage(msg) {
		return classifyTOSViolation(msg, structuredTOS && config.Current().AutoDisableTOS)
	}
	if hasMixedNonValidationStrictPolicyDenial(msg) {
		return classifyPermissionDenied(msg)
	}
	if structuredValidation || IsVerificationRequiredMessage(msg) {
		return NewVerificationRequiredError(msg, ExtractVerificationURL(msg))
	}
	return classifyPermissionDenied(msg)
}

func classifyPermissionDenied(msg string) *pluginabi.Error {
	if id := PolicyApprovalID(msg); id != "" {
		msg = strings.TrimSpace(msg) + " (policy approval id: " + id + ")"
	}
	return &pluginabi.Error{
		Code:       "agy_permission_denied",
		Message:    agytypes.NonEmpty(msg, "Antigravity denied the request"),
		HTTPStatus: http.StatusForbidden,
	}
}

func classifyLicenseUnavailable(msg string, terminal bool) *pluginabi.Error {
	msg = agytypes.NonEmpty(msg, "Antigravity account does not have a valid license")
	if terminal {
		// Never emit tos_violation: the host persists a permanent disable for that code.
		return &pluginabi.Error{
			Code:       ErrorCodeLicenseUnavailable,
			Message:    msg,
			HTTPStatus: http.StatusForbidden,
		}
	}
	return &pluginabi.Error{
		Code:              ErrorCodeLicenseUnavailable,
		Message:           msg,
		HTTPStatus:        http.StatusServiceUnavailable,
		Retryable:         true,
		RetryAfterSeconds: licenseUnavailableCooldownSeconds,
	}
}

func classify503(msg string, retryAfter int, retryable bool) *pluginabi.Error {
	if retryable && retryAfter <= 0 {
		retryAfter = defaultCapacityCooldownSeconds
	}
	return &pluginabi.Error{
		Code:              "agy_service_unavailable",
		Message:           agytypes.NonEmpty(msg, "Antigravity service is temporarily unavailable"),
		HTTPStatus:        http.StatusServiceUnavailable,
		Retryable:         retryable,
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
