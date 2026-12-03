package agy

import (
	"errors"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

func TestClassifyErrorTOSViolationPrecedesQuotaAndAuthKeywords(t *testing.T) {
	msg := "This service has been disabled in this account for violation of Terms of Service. Sign in to review your quota and credential appeal status."
	pe := pluginabi.AsError(ClassifyError(errors.New(msg), ""))
	if pe.Code != "tos_violation" || pe.HTTPStatus != http.StatusForbidden || !pe.CredentialScoped || !pe.Retryable {
		t.Fatalf("unexpected ToS classification: %#v", pe)
	}

	plain := pluginabi.AsError(ClassifyError(errors.New("PERMISSION_DENIED: project access denied"), ""))
	if plain.Code != "agy_permission_denied" || plain.HTTPStatus != http.StatusForbidden || plain.CredentialScoped {
		t.Fatalf("unexpected plain permission_denied classification: %#v", plain)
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
