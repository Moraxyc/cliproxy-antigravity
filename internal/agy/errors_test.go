package agy

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

func TestClassifyErrorTOSViolationPrecedesQuotaAndAuthKeywords(t *testing.T) {
	t.Cleanup(func() { config.Set(config.Default()) })

	// Plain-text ToS message containing quota/auth words classifies as 403 agy_permission_denied (not 429 or 401),
	// and never triggers tos_violation permanent disable without a structured upstream reason.
	msg := "This service has been disabled in this account for violation of Terms of Service. Sign in to review your quota and credential appeal status."
	pe := pluginabi.AsError(ClassifyError(errors.New(msg), ""))
	if pe.Code != "agy_permission_denied" || pe.HTTPStatus != http.StatusForbidden {
		t.Fatalf("unexpected ToS classification: %#v", pe)
	}

	plain := pluginabi.AsError(ClassifyError(errors.New("PERMISSION_DENIED: project access denied"), ""))
	if plain.Code != "agy_permission_denied" || plain.HTTPStatus != http.StatusForbidden || plain.CredentialScoped {
		t.Fatalf("unexpected plain permission_denied classification: %#v", plain)
	}

	cfg := config.Default()
	cfg.AutoDisableTOS = true
	config.Set(cfg)

	for _, reason := range []string{
		"TOS_VIOLATION",
		"SERVICE_SUSPENDED",
		"TOS_VIOLATION_CONTACT_SUPPORT",
		"WORKSPACE_TOS_VIOLATION_CONTACT_SUPPORT",
		" tos_violation_contact_support ",
	} {
		if !IsTOSViolationReason(reason) {
			t.Fatalf("IsTOSViolationReason(%q) = false, want true", reason)
		}
		stderr := "AGY_ERROR: " + `{"short_error":"Access denied. Contact support.","status":"PERMISSION_DENIED","error_code":403,"reason":"` + reason + `"}`
		raw := ClassifyError(errors.New("exit status 1"), stderr)
		var marker *StructuredTOSError
		if !errors.As(raw, &marker) {
			t.Fatalf("structured reason %q missing *StructuredTOSError wrapper", reason)
		}
		got := pluginabi.AsError(raw)
		if got.Code != ErrorCodeTOSViolation || got.HTTPStatus != http.StatusForbidden || !got.CredentialScoped || !got.Retryable {
			t.Fatalf("structured reason %q classified as %#v, want 403 tos_violation", reason, got)
		}
	}

	otherStderr := "AGY_ERROR: " + `{"short_error":"Access denied.","status":"PERMISSION_DENIED","error_code":403,"reason":"PROJECT_DISABLED"}`
	gotOther := pluginabi.AsError(ClassifyError(errors.New("exit status 1"), otherStderr))
	if gotOther.Code != "agy_permission_denied" || gotOther.HTTPStatus != http.StatusForbidden || gotOther.CredentialScoped {
		t.Fatalf("structured non-ToS 403 classified as %#v, want agy_permission_denied", gotOther)
	}
}

func TestClassifyValidationWithStrictPolicyDenial(t *testing.T) {
	const validation = `{"short_error":"Verify your account to continue.","status":"PERMISSION_DENIED","error_code":403,"reason":"VALIDATION_REQUIRED"}`
	const strict = `{"short_error":"Access denied.","status":"PERMISSION_DENIED","error_code":403,"reason":"ACCOUNT_SUSPENDED","retryable":true}`
	const mixedShort = `{"short_error":"Verify your account to continue. ai_policy_required","error_code":403,"reason":"VALIDATION_REQUIRED"}`
	for _, tc := range []struct {
		name, message, stderr string
		wantValidation        bool
	}{
		{"pure structured", "", "AGY_ERROR: " + validation, true},
		{"reason token", "Denied (AI_POLICY_REQUIRED)", "AGY_ERROR: " + validation, false},
		{"RPC details", `PERMISSION_DENIED: {"error":{"details":[{"reason":"VALIDATION_REQUIRED"},{"reason":"UNSUPPORTED_CLIENT"}]}}`, "AGY_ERROR: " + validation, false},
		{"escaped RPC reason", `PERMISSION_DENIED: {"details":[{"reason":"ACCOUNT\u005fSUSPENDED"}]}`, "AGY_ERROR: " + validation, false},
		{"structured short error", "CLI execution failed", "AGY_ERROR: " + mixedShort, false},
		{"strict record before validation", "", "AGY_ERROR: " + strict + "\nAGY_ERROR: " + validation, false},
		{"strict record after validation", "", "AGY_ERROR: " + validation + "\nAGY_ERROR: " + strict, false},
		{"ACCOUNT_STATE_INVALID paired with validation", `PERMISSION_DENIED: {"error":{"details":[{"reason":"VALIDATION_REQUIRED"},{"reason":"ACCOUNT_STATE_INVALID"}]}}`, "AGY_ERROR: " + validation, false},
		{"USER_PROJECT_DENIED paired with validation", `PERMISSION_DENIED: {"error":{"details":[{"reason":"VALIDATION_REQUIRED"},{"reason":"USER_PROJECT_DENIED"}]}}`, "AGY_ERROR: " + validation, false},
		{"CONSUMER_INVALID paired with validation", `PERMISSION_DENIED: {"response":{"error":{"details":[{"reason":"CONSUMER_INVALID"}]}}}`, "AGY_ERROR: " + validation, false},
		{"ACP policy banner", "⚠ Verify your account to continue: ai_policy_required", "", false},
		{"ACP account banner", "⚠ Verify your account to continue (ACCOUNT_SUSPENDED)", "", false},
		{"ACP prose and partial codes", "⚠ Verify your account to continue. Billing disabled? NOT_AI_POLICY_REQUIRED or ACCOUNT_SUSPENDED_EXTRA.", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var err error
			if tc.message != "" {
				err = errors.New(tc.message)
			}
			got := pluginabi.AsError(ClassifyError(err, tc.stderr))
			wantCode := "agy_permission_denied"
			if tc.wantValidation {
				wantCode = ErrorCodeVerificationRequired
			}
			if got.Code != wantCode || got.HTTPStatus != http.StatusForbidden || got.Retryable != tc.wantValidation || got.CredentialScoped != tc.wantValidation {
				t.Fatalf("got %#v, want 403 %s, retryable and credential scoped: %v", got, wantCode, tc.wantValidation)
			}
		})
	}
}

func TestPrintResultMixedValidationAndStrictPolicy(t *testing.T) {
	stderr := `AGY_ERROR: {"reason":"VALIDATION_REQUIRED","short_error":"Verify your account to continue (UNSUPPORTED_CLIENT)"}`
	err := PrintResultError("⚠ Verify your account to continue", stderr)
	if err == nil {
		t.Fatal("expected terminal policy denial")
	}
	got := pluginabi.AsError(err)
	if got.Code != "agy_permission_denied" || got.HTTPStatus != http.StatusForbidden || got.Retryable || got.CredentialScoped {
		t.Fatalf("got %#v, want terminal 403 agy_permission_denied", got)
	}
}

func TestClassifyStructuredTOSBeforeLaterValidation(t *testing.T) {
	previous := config.Current()
	t.Cleanup(func() { config.Set(previous) })
	stderr := `AGY_ERROR: {"short_error":"Access denied.","error_code":403,"reason":"TOS_VIOLATION"}
AGY_ERROR: {"short_error":"Access denied.","error_code":403,"reason":"AI_POLICY_REQUIRED"}
AGY_ERROR: {"short_error":"Verify your account to continue.","error_code":403,"reason":"VALIDATION_REQUIRED"}`
	for _, enable := range []bool{true, false} {
		cfg := config.Default()
		cfg.AutoDisableTOS = enable
		config.Set(cfg)
		for _, err := range []error{ClassifyError(nil, stderr), PrintResultError("", stderr)} {
			var marker *StructuredTOSError
			if errors.As(err, &marker) != enable {
				t.Fatalf("AutoDisableTOS=%v: unexpected structured ToS marker in %v", enable, err)
			}
			got := pluginabi.AsError(err)
			wantCode := "agy_permission_denied"
			if enable {
				wantCode = ErrorCodeTOSViolation
			}
			if got.Code != wantCode || got.HTTPStatus != http.StatusForbidden || got.Retryable != enable || got.CredentialScoped != enable {
				t.Fatalf("AutoDisableTOS=%v: got %#v, want 403 %s", enable, got, wantCode)
			}
		}
	}
}

func TestExtractRetryAfterSecondsJSONFields(t *testing.T) {
	now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		msg  string
		want int
	}{
		{
			name: "snake_case retry_delay duration",
			msg:  `{"error":{"details":[{"retry_delay":"45s"}]}}`,
			want: 45,
		},
		{
			name: "snake_case quota_reset_delay compound",
			msg:  `{"error":{"details":[{"metadata":{"quota_reset_delay":"2m30s"}}]}}`,
			want: 150,
		},
		{
			name: "camelCase retryDelay fractional",
			msg:  `{"retryDelay":"12.2s"}`,
			want: 13,
		},
		{
			name: "camelCase quotaResetDelay numeric",
			msg:  `{"quotaResetDelay": 90}`,
			want: 90,
		},
		{
			name: "RFC3339 inside quota_reset_delay",
			msg:  `{"quota_reset_delay":"2026-12-03T10:05:00Z"}`,
			want: 300,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ExtractRetryAfterSeconds(tc.msg, now); got != tc.want {
				t.Fatalf("ExtractRetryAfterSeconds(%q) = %d, want %d", tc.msg, got, tc.want)
			}
		})
	}
}

func TestClassifyError503PreservesStatusAndDoesNotStaleLimits(t *testing.T) {
	InvalidateLimits()
	t.Cleanup(InvalidateLimits)

	cfg := config.Default()
	cfg.AccountHome = "/tmp/acct-503"
	cache := limitsCacheFor(cfg)
	cache.Lock()
	cache.stale = false
	cache.Unlock()

	stderr := "AGY_ERROR: " + `{"short_error":"UNAVAILABLE (code 503): No capacity available","status":"UNAVAILABLE","error_code":503,"retryable":true}` + "\n" +
		`{"retry_delay":"15s"}`
	pe := pluginabi.AsError(ClassifyError(errors.New("exit status 1"), stderr))
	if pe.HTTPStatus != http.StatusServiceUnavailable || pe.Code != "agy_service_unavailable" || !pe.Retryable || pe.RetryAfterSeconds != 15 {
		t.Fatalf("structured 503 = %#v", pe)
	}
	cache.Lock()
	staleAfterStructured := cache.stale
	cache.Unlock()
	if staleAfterStructured {
		t.Fatal("structured 503 must not mark account limits stale")
	}

	unstructured := pluginabi.AsError(ClassifyError(errors.New("MODEL_CAPACITY_EXHAUSTED: no capacity available for model; retry in 20s"), ""))
	if unstructured.HTTPStatus != http.StatusServiceUnavailable || unstructured.Code != "agy_service_unavailable" || !unstructured.Retryable || unstructured.RetryAfterSeconds != 20 {
		t.Fatalf("unstructured capacity 503 = %#v", unstructured)
	}
	cache.Lock()
	staleAfterUnstructured := cache.stale
	cache.Unlock()
	if staleAfterUnstructured {
		t.Fatal("server capacity 503 must not mark account limits stale")
	}
}

func TestClassifyErrorTransientTransport(t *testing.T) {
	opErr := &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
	pe := pluginabi.AsError(ClassifyError(opErr, ""))
	if pe.Code != pluginabi.ErrorCodeTransientTransport || pe.HTTPStatus != http.StatusBadGateway || !pe.Retryable {
		t.Fatalf("net.OpError = %#v", pe)
	}

	for _, msg := range []string{
		"dial tcp 142.250.1.1:443: i/o timeout",
		"Post https://example.com: tls handshake timeout",
		"lookup cloudcode-pa.googleapis.com: no such host",
		"read tcp: connection reset by peer",
	} {
		got := pluginabi.AsError(ClassifyError(errors.New(msg), ""))
		if got.Code != pluginabi.ErrorCodeTransientTransport || got.HTTPStatus != http.StatusBadGateway || !got.Retryable {
			t.Fatalf("ClassifyError(%q) = %#v, want transient_transport", msg, got)
		}
	}

	structured := `AGY_ERROR: {"short_error":"dial tcp upstream failed","status":"INTERNAL","error_code":500,"retryable":true}`
	gotStructured := pluginabi.AsError(ClassifyError(errors.New("exit status 1"), structured))
	if gotStructured.Code != "agy_upstream_error" {
		t.Fatalf("structured 500 = %#v, want agy_upstream_error", gotStructured)
	}
}

func TestClassifyErrorVerificationRequiredAndLogEnrichment(t *testing.T) {
	eligURL := "https://accounts.google.com/v3/signin/continue?plt=test-plt-123"
	eligMsg := "⚠ Eligibility Check\n" +
		"  ⎿  Eligibility check failed: Your current account is not eligible for Antigravity. Verify your account to continue.\n\n" +
		"     Alternatively, try signing in with another personal Google account.\n\n" +
		"     Please verify your account in your browser to continue:\n" +
		"     " + eligURL
	if ErrorCodeVerificationRequired != "validation_required" {
		t.Fatalf("ErrorCodeVerificationRequired = %q, want validation_required", ErrorCodeVerificationRequired)
	}
	pe := pluginabi.AsError(ClassifyError(errors.New(eligMsg), ""))
	if pe.Code != ErrorCodeVerificationRequired || pe.HTTPStatus != http.StatusForbidden || !pe.Retryable || !pe.CredentialScoped {
		t.Fatalf("eligibility classification = %#v", pe)
	}
	if !strings.Contains(pe.Message, eligURL) {
		t.Fatalf("expected eligibility URL in message, got %q", pe.Message)
	}

	structuredStderr := "AGY_ERROR: " + `{"short_error":"Verify your account to continue.","status":"PERMISSION_DENIED","error_code":403,"reason":"VALIDATION_REQUIRED"}`
	peStruct := pluginabi.AsError(ClassifyError(errors.New("exit status 1"), structuredStderr))
	if peStruct.Code != ErrorCodeVerificationRequired || peStruct.HTTPStatus != http.StatusForbidden || !peStruct.Retryable || !peStruct.CredentialScoped {
		t.Fatalf("structured VALIDATION_REQUIRED = %#v", peStruct)
	}

	home := t.TempDir()
	logDir := filepath.Join(StateDir(home), "log")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	oldLog := "Sending user message to conversation sess-old\n" +
		`{"reason":"VALIDATION_REQUIRED","metadata":{"validation_url":"https://accounts.google.com/signin/continue?sarp=1\\u0026plt=old-plt"}}` + "\n"
	curURL := "https://accounts.google.com/v3/signin/continue?sarp=1&continue=https://developers.google.com/gemini-code-assist/auth/auth_success_gemini&plt=fresh-plt"
	curLog := oldLog +
		"Sending user message to conversation sess-cur\n" +
		`{"body":"{\"error\":{\"code\":403,\"status\":\"PERMISSION_DENIED\",\"details\":[{\"reason\":\"VALIDATION_REQUIRED\",\"metadata\":{\"validation_url\":\"https:\\/\\/accounts.google.com\\/v3\\/signin\\/continue?sarp=1\\u0026continue=https:\\/\\/developers.google.com\\/gemini-code-assist\\/auth\\/auth_success_gemini\\u0026plt=fresh-plt\"}}]}}"}}` + "\n"
	if err := os.WriteFile(filepath.Join(logDir, "acp-server-1.log"), []byte(curLog), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.AccountHome = home
	enriched := pluginabi.AsError(EnrichVerificationError(cfg, "sess-cur", "", NewVerificationRequiredError("⚠ Verification Required", "")))
	if enriched.Code != ErrorCodeVerificationRequired || enriched.HTTPStatus != http.StatusForbidden || !enriched.Retryable || !enriched.CredentialScoped {
		t.Fatalf("enriched verification error = %#v", enriched)
	}
	if !strings.Contains(enriched.Message, curURL) {
		t.Fatalf("expected %q in enriched message, got %q", curURL, enriched.Message)
	}
	if strings.Contains(enriched.Message, "old-plt") {
		t.Fatalf("expected session-scoped log lookup to skip old-plt, got %q", enriched.Message)
	}
}

func TestClassifyErrorLicenseUnavailable(t *testing.T) {
	banner := "⚠ You do not have a valid license of this product. Please contact your administrator to request a license. Also, please try using the latest version and logging in again."
	pe := pluginabi.AsError(ClassifyError(errors.New(banner), ""))
	if pe.Code != "agy_license_unavailable" || pe.HTTPStatus != http.StatusServiceUnavailable || !pe.Retryable || pe.RetryAfterSeconds != 30 {
		t.Fatalf("plain license banner = %#v, want agy_license_unavailable/503 retryable=true after=30", pe)
	}

	multiline := "⚠ You do not have a valid license\n of this product. Please contact your administrator to request a license."
	peMulti := pluginabi.AsError(ClassifyError(errors.New(multiline), ""))
	if peMulti.Code != "agy_license_unavailable" || peMulti.HTTPStatus != http.StatusServiceUnavailable || !peMulti.Retryable || peMulti.RetryAfterSeconds != 30 {
		t.Fatalf("multiline license banner = %#v", peMulti)
	}

	structuredStderr := "AGY_ERROR: " + `{"short_error":"You do not have a valid license of this product.","status":"PERMISSION_DENIED","error_code":403,"retryable":false}`
	peStruct := pluginabi.AsError(ClassifyError(errors.New("exit status 1"), structuredStderr))
	if peStruct.Code != "agy_license_unavailable" || peStruct.HTTPStatus != http.StatusServiceUnavailable || !peStruct.Retryable || peStruct.RetryAfterSeconds != 30 {
		t.Fatalf("structured license error = %#v", peStruct)
	}

	if IsLicenseUnavailableMessage("This repository uses the MIT license.") {
		t.Fatal("ordinary prose mentioning license must not match IsLicenseUnavailableMessage")
	}
}

func TestHandleExecutionErrorEvictsFailingAccountCatalog(t *testing.T) {
	useTempModelCache(t)
	InvalidateModels()
	t.Cleanup(InvalidateModels)

	homeA := filepath.Join(t.TempDir(), "acct-a")
	homeB := filepath.Join(t.TempDir(), "acct-b")
	cfgA := config.Default()
	cfgA.AccountHome = homeA
	cfgB := config.Default()
	cfgB.AccountHome = homeB

	stubDiscover := func(_ context.Context, cfg config.Config) ([]pluginabi.ModelInfo, map[string]string, error) {
		return []pluginabi.ModelInfo{{ID: "agy/test-model", Name: "agy/test-model"}}, map[string]string{"agy/test-model": "test-model"}, nil
	}
	if _, _, ok := LoadCatalogWithDiscovererContext(context.Background(), cfgA, stubDiscover); !ok {
		t.Fatal("expected cfgA catalog load to succeed")
	}
	if _, _, ok := LoadCatalogWithDiscovererContext(context.Background(), cfgB, stubDiscover); !ok {
		t.Fatal("expected cfgB catalog load to succeed")
	}

	_ = HandleExecutionError(cfgA, "test-model", &pluginabi.Error{
		Code:             "tos_violation",
		Message:          "service disabled for violation of Terms of Service",
		HTTPStatus:       http.StatusForbidden,
		CredentialScoped: true,
	})

	homes := CatalogHomesForTest()
	if len(homes) != 1 || homes[0] != homeB {
		t.Fatalf("remaining catalog homes after tos_violation on A = %v, want [%s]", homes, homeB)
	}

	// Reload A and verify validation_required also evicts only A.
	if _, _, ok := LoadCatalogWithDiscovererContext(context.Background(), cfgA, stubDiscover); !ok {
		t.Fatal("expected cfgA catalog reload to succeed")
	}
	_ = HandleExecutionError(cfgA, "test-model", NewVerificationRequiredError("Verification required", ""))
	homes = CatalogHomesForTest()
	if len(homes) != 1 || homes[0] != homeB {
		t.Fatalf("remaining catalog homes after validation_required on A = %v, want [%s]", homes, homeB)
	}

	// Reload A and verify model_not_found also evicts only A.
	if _, _, ok := LoadCatalogWithDiscovererContext(context.Background(), cfgA, stubDiscover); !ok {
		t.Fatal("expected cfgA catalog reload to succeed")
	}
	_ = HandleExecutionError(cfgA, "test-model", pluginabi.NewError(pluginabi.ErrorCodeModelNotFound, "unknown model key MODEL_PLACEHOLDER_M532: model not found", http.StatusNotFound))
	homes = CatalogHomesForTest()
	if len(homes) != 1 || homes[0] != homeB {
		t.Fatalf("remaining catalog homes after model_not_found on A = %v, want [%s]", homes, homeB)
	}
}

func TestExtractRetryAfterSecondsResetsInAndMaxPrecedence(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	const want1h19m6s = 3600 + 19*60 + 6

	cases := []struct {
		name string
		msg  string
		want int
	}{
		{
			name: "error.message Resets in",
			msg:  `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Individual quota reached. Resets in 1h19m6s."}}`,
			want: want1h19m6s,
		},
		{
			name: "JSON quote boundary without period",
			msg:  `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Individual quota reached. Resets in 1h19m6s"}}`,
			want: want1h19m6s,
		},
		{
			name: "LocalizedMessage singular Reset in uppercase",
			msg:  `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Resource exhausted","details":[{"@type":"type.googleapis.com/google.rpc.LocalizedMessage","locale":"en-US","message":"Individual quota reached. Reset in 1H19M6S."}]}}`,
			want: want1h19m6s,
		},
		{
			name: "parenthesized reset after",
			msg:  "You've hit your limit (reset after 2m30s)",
			want: 150,
		},
		{
			name: "fractional duration before period",
			msg:  "Rate limited. Resets in 1.5s.",
			want: 2,
		},
		{
			name: "longer LocalizedMessage wins over shorter error.message",
			msg:  `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Please retry in 5s.","details":[{"@type":"type.googleapis.com/google.rpc.LocalizedMessage","locale":"en-US","message":"Individual quota reached. Resets in 1h19m6s."}]}}`,
			want: want1h19m6s,
		},
		{
			name: "longer quotaResetDelay wins over shorter retryDelay",
			msg:  `{"error":{"details":[{"retryDelay":"5s"},{"metadata":{"quotaResetDelay":"2m30s"}}]}}`,
			want: 150,
		},
		{
			name: "truncated JSON with Resets in",
			msg:  `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.LocalizedMessage","message":"Individual quota reached. Resets in 1h19m6s."`,
			want: want1h19m6s,
		},
		{
			name: "zero duration ignored",
			msg:  `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.LocalizedMessage","message":"Individual quota reached. Resets in 0s."}]}}`,
			want: 0,
		},
		{
			name: "non-duration unit words rejected",
			msg:  `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Quota resets in 2steps or reset in 3models."}}`,
			want: 0,
		},
		{
			name: "quota will reset after phrase",
			msg:  "You have exhausted your capacity on this model. Your quota will reset after 4h43m57s.",
			want: 4*3600 + 43*60 + 57,
		},
		{
			name: "plural resets after phrase",
			msg:  "Model quota exceeded; resets after 15m.",
			want: 15 * 60,
		},
		{
			name: "unicode prefix before resets in",
			msg:  "İ ⚠ 配额已满，resets in 2m30s.",
			want: 150,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ExtractRetryAfterSeconds(tc.msg, now); got != tc.want {
				t.Fatalf("ExtractRetryAfterSeconds(%q) = %d, want %d", tc.msg, got, tc.want)
			}
		})
	}
}

func TestClassifyAllCreditsBalanceExhaustionReasons(t *testing.T) {
	InvalidateLimits()
	t.Cleanup(InvalidateLimits)

	reasons := []string{
		"INSUFFICIENT_G1_CREDITS_BALANCE",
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
		"GEMINI_ENTERPRISE_USER_QUOTA_EXHAUSTED",
	}

	for _, reason := range reasons {
		if !IsCreditExhaustionReason(reason) {
			t.Fatalf("IsCreditExhaustionReason(%q) = false, want true", reason)
		}
		stderr := `AGY_ERROR: {"short_error":"Wallet empty","status":"RESOURCE_EXHAUSTED","error_code":429,"retryable":true,"reason":"` + reason + `"}`
		pe := pluginabi.AsError(ClassifyError(errors.New("exit status 1"), stderr))
		if pe.HTTPStatus != http.StatusTooManyRequests || pe.Code != "agy_rate_limit" || !pe.CredentialScoped || !pe.Retryable {
			t.Fatalf("structured reason %s = %#v, want 429 agy_rate_limit credential_scoped=true", reason, pe)
		}

		rawJSON := `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Wallet empty","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"` + reason + `"}]}}`
		peRaw := pluginabi.AsError(ClassifyError(errors.New(rawJSON), ""))
		if peRaw.HTTPStatus != http.StatusTooManyRequests || peRaw.Code != "agy_rate_limit" || !peRaw.CredentialScoped {
			t.Fatalf("raw JSON reason %s = %#v, want 429 credential_scoped=true", reason, peRaw)
		}
	}

	for _, phrase := range []string{
		"Prepaid wallet empty",
		"Credits depleted",
		"Insufficient credits for this request",
		"Account credits exhausted",
	} {
		pe := pluginabi.AsError(ClassifyError(errors.New(phrase), ""))
		if pe.HTTPStatus != http.StatusTooManyRequests || !pe.CredentialScoped {
			t.Fatalf("phrase %q = %#v, want 429 credential_scoped=true", phrase, pe)
		}
	}

	cfg := config.Default()
	cfg.LimitsTracking = true
	cfg.EnforceLimits = true
	cfg.AccountHome = t.TempDir()
	prevFetch := FetchLimitsFunc
	fetchCalls := 0
	FetchLimitsFunc = func(config.Config) (Limits, error) {
		fetchCalls++
		return Limits{}, nil
	}
	t.Cleanup(func() { FetchLimitsFunc = prevFetch })

	// Even when a token word appears in prose, a typed ErrorInfo spend-cap detail still stays credential-scoped.
	spendCapTokenMsg := `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"token billing limit hit","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"USER_SPEND_CAP_EXCEEDED"}]}}`
	peSpend := pluginabi.AsError(ClassifyError(errors.New(spendCapTokenMsg), ""))
	if peSpend.HTTPStatus != http.StatusTooManyRequests || !peSpend.CredentialScoped || !peSpend.Retryable {
		t.Fatalf("spend-cap detail with token prose = %#v, want retryable credential-scoped 429", peSpend)
	}

	credErr := &pluginabi.Error{
		Code:             "agy_rate_limit",
		Message:          "Prepaid wallet empty",
		HTTPStatus:       http.StatusTooManyRequests,
		Retryable:        true,
		CredentialScoped: true,
	}
	_ = HandleExecutionError(cfg, "gemini-4-hydrogen", credErr)
	if fetchCalls != 0 {
		t.Fatalf("credential-scoped 429 should not probe model-group usage buckets, got %d fetch calls", fetchCalls)
	}
}

func TestClassifyServiceSuspendedEnforcementIDMetadata(t *testing.T) {
	previous := config.Current()
	t.Cleanup(func() { config.Set(previous) })

	cfg := config.Default()
	cfg.AutoDisableTOS = true
	config.Set(cfg)

	typedRPC := `PERMISSION_DENIED: {"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"PERMISSION_DENIED","metadata":{"service_suspended_enforcement_id":"enf-123"}}]}}`
	raw := ClassifyError(errors.New(typedRPC), "")
	var marker *StructuredTOSError
	if !errors.As(raw, &marker) {
		t.Fatalf("expected *StructuredTOSError for typed service_suspended_enforcement_id, got %T (%v)", raw, raw)
	}
	pe := pluginabi.AsError(raw)
	if pe.Code != ErrorCodeTOSViolation || pe.HTTPStatus != http.StatusForbidden || !pe.CredentialScoped || !pe.Retryable {
		t.Fatalf("typed service_suspended_enforcement_id = %#v, want 403 tos_violation", pe)
	}

	untypedRPC := `PERMISSION_DENIED: {"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"reason":"PERMISSION_DENIED","metadata":{"service_suspended_enforcement_id":"enf-123"}}]}}`
	rawUntyped := ClassifyError(errors.New(untypedRPC), "")
	var untypedMarker *StructuredTOSError
	if errors.As(rawUntyped, &untypedMarker) {
		t.Fatalf("untyped metadata must not trigger *StructuredTOSError: %#v", rawUntyped)
	}
	peUntyped := pluginabi.AsError(rawUntyped)
	if peUntyped.Code != "agy_permission_denied" || peUntyped.HTTPStatus != http.StatusForbidden {
		t.Fatalf("untyped service_suspended_enforcement_id = %#v, want agy_permission_denied", peUntyped)
	}
}

func TestClassifyNotFoundBanner(t *testing.T) {
	for _, text := range []string{"⚠ NOT_FOUND (code 404): Requested entity was not found.", "\n⚠️ not_found (code 404): requested entity was not found.\n"} {
		pe := pluginabi.AsError(ClassifyError(errors.New("exit status 1"), text))
		if pe.Code != "agy_upstream_not_found" || pe.HTTPStatus != http.StatusBadGateway || !pe.Retryable {
			t.Fatalf("ClassifyError(%q) = %#v, want retryable 502 agy_upstream_not_found", text, pe)
		}
	}
	for _, text := range []string{
		"The API returned ⚠ NOT_FOUND (code 404): Requested entity was not found.",
		"⚠ Your app returned a 404.",
		"NOT_FOUND (code 404): Requested entity was not found.",
		"⚠ NOT_FOUND (code 404): Requested entity was not found.\nThis is an example.",
		"⚠ NOT_FOUND (code 404): Another message.",
	} {
		if IsErrorBanner(text) {
			t.Errorf("IsErrorBanner(%q) = true, want false", text)
		}
	}
}

func TestClassifyUntypedStrictDenials(t *testing.T) {
	// Untyped hard-billing detail (no @type) terminates as credential-scoped 429.
	billing := `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"limit reached","details":[{"reason":"BILLING_ACCOUNT_SPEND_LIMIT_EXHAUSTED"}]}}`
	pe := pluginabi.AsError(ClassifyError(errors.New("exit status 1"), billing))
	if pe.HTTPStatus != http.StatusTooManyRequests || pe.Code != "agy_rate_limit" || !pe.CredentialScoped || !pe.Retryable {
		t.Fatalf("untyped billing denial = %#v, want retryable credential-scoped 429", pe)
	}

	// Untyped policy denial is a terminal 403 permission denial.
	policy := `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"blocked","details":[{"reason":"AI_POLICY_REQUIRED"}]}}`
	pePolicy := pluginabi.AsError(ClassifyError(errors.New("exit status 1"), policy))
	if pePolicy.HTTPStatus != http.StatusForbidden || pePolicy.Code != "agy_permission_denied" || pePolicy.Retryable {
		t.Fatalf("untyped policy denial = %#v, want terminal 403 agy_permission_denied", pePolicy)
	}

	// Untyped authentication denial maps to 401 authentication error.
	auth := `{"error":{"code":401,"status":"UNAUTHENTICATED","message":"bad key","details":[{"reason":"UNAUTHENTICATED"}]}}`
	peAuth := pluginabi.AsError(ClassifyError(errors.New("exit status 1"), auth))
	if peAuth.HTTPStatus != http.StatusUnauthorized || peAuth.Code != "agy_authentication_error" {
		t.Fatalf("untyped auth denial = %#v, want 401 agy_authentication_error", peAuth)
	}
}

func TestPolicyApprovalIDMetadata(t *testing.T) {
	typed := `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"approval needed","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"AI_POLICY_REQUIRED","metadata":{"pa_id":"pa-snake"}},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"AI_POLICY_REQUIRED","metadata":{"paId":"pa-camel"}}]}}`
	if got := PolicyApprovalID(typed); got != "pa-snake" {
		t.Fatalf("PolicyApprovalID = %q, want pa-snake", got)
	}
	camel := `{"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"AI_POLICY_REQUIRED","metadata":{"paId":"pa-camel"}}]}`
	if got := PolicyApprovalID(camel); got != "pa-camel" {
		t.Fatalf("PolicyApprovalID camel = %q, want pa-camel", got)
	}
	pe := pluginabi.AsError(ClassifyError(errors.New(typed), ""))
	if pe.HTTPStatus != http.StatusForbidden || pe.Code != "agy_permission_denied" {
		t.Fatalf("policy approval denial = %#v, want 403 agy_permission_denied", pe)
	}
	if !strings.Contains(pe.Message, "pa-snake") {
		t.Fatalf("policy approval message %q missing approval id", pe.Message)
	}
}

func TestMonetizationDeniedIsBillingNotPolicy(t *testing.T) {
	const reason = "MONETIZATION_DENIED"
	if !IsCreditExhaustionReason(reason) || IsNonValidationStrictPolicyReason(reason) {
		t.Fatal("monetization denial must reach billing classification")
	}
}
