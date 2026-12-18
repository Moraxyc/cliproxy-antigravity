package agy

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

func writeTestAgyAuth(t *testing.T, authDir, name, home string, disabled bool) string {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"type":     config.ProviderID,
		"email":    "user@example.com",
		"home":     home,
		"disabled": disabled,
	})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(authDir, name)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestHandleTOSFailoverHostOwnedDisable(t *testing.T) {
	authDir := t.TempDir()
	home := t.TempDir()
	authPath := writeTestAgyAuth(t, authDir, "antigravity-user.json", home, false)

	prevDir := CurrentAuthDir()
	SetAuthDir(authDir)
	prevSave := AuthSaveFunc
	t.Cleanup(func() {
		SetAuthDir(prevDir)
		AuthSaveFunc = prevSave
		config.Set(config.Default())
	})

	var savedNames []string
	AuthSaveFunc = func(name string, rawJSON json.RawMessage) (pluginabi.HostAuthSaveResponse, error) {
		savedNames = append(savedNames, name)
		target := filepath.Join(authDir, name)
		if err := os.WriteFile(target, rawJSON, 0o600); err != nil {
			return pluginabi.HostAuthSaveResponse{}, err
		}
		return pluginabi.HostAuthSaveResponse{Name: name, Path: target}, nil
	}

	stderr := "AGY_ERROR: " + `{"short_error":"Account suspended.","status":"PERMISSION_DENIED","error_code":403,"reason":"SERVICE_SUSPENDED"}`

	// Default auto_disable_tos=false: no host save, returns 403 agy_permission_denied.
	errOff := ApplyAccountError(home, ClassifyError(errors.New("exit status 1"), stderr))
	if pe := pluginabi.AsError(errOff); pe.Code != "agy_permission_denied" || pe.HTTPStatus != http.StatusForbidden {
		t.Fatalf("auto_disable_tos=false got %#v, want 403 agy_permission_denied", pe)
	}
	if len(savedNames) != 0 {
		t.Fatalf("unexpected host.auth.save calls when auto_disable_tos=false: %v", savedNames)
	}

	// Opt-in auto_disable_tos=true: saves disabled=true via host and returns retryable 503 agy_tos_disabled.
	cfg := config.Default()
	cfg.AutoDisableTOS = true
	config.Set(cfg)

	errOn := ApplyAccountError(home, ClassifyError(errors.New("exit status 1"), stderr))
	peOn := pluginabi.AsError(errOn)
	if peOn.Code != ErrorCodeTOSDisabled || peOn.HTTPStatus != http.StatusServiceUnavailable || !peOn.Retryable || peOn.RetryAfterSeconds != 1 {
		t.Fatalf("auto_disable_tos=true got %#v, want retryable 503 agy_tos_disabled", peOn)
	}
	if len(savedNames) != 1 || savedNames[0] != "antigravity-user.json" {
		t.Fatalf("savedNames = %v, want [antigravity-user.json]", savedNames)
	}
	raw, err := os.ReadFile(authPath)
	if err != nil {
		t.Fatal(err)
	}
	if !isDisabledAgyAuth(raw, home) {
		t.Fatalf("auth file was not marked disabled: %s", string(raw))
	}
}

func TestTOSFailoverTextBannerFlagsManualReview(t *testing.T) {
	const banner = "⚠ This service has been disabled in this account for violation of Terms of Service. Please submit an appeal to continue using this product. Submit Appeal: https://antigravity.google.com/appeal"
	for _, tc := range []struct {
		name, msg, stderr string
		autoDisable, note bool
	}{
		{"text banner", banner, "", true, true},
		{"structured banner without reason", "failed", `AGY_ERROR: {"status":"PERMISSION_DENIED","error_code":403,"short_error":` + mustJSONString(t, banner) + `}`, true, true},
		{"stderr banner with reasonless AGY_ERROR", "failed", banner + "\n" + `AGY_ERROR: {"status":"PERMISSION_DENIED","error_code":403}`, true, true},
		{"opted out", banner, "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			authDir := t.TempDir()
			home := t.TempDir()
			authPath := writeTestAgyAuth(t, authDir, "antigravity-user.json", home, false)
			prevDir := CurrentAuthDir()
			SetAuthDir(authDir)
			prevSave := AuthSaveFunc
			t.Cleanup(func() {
				SetAuthDir(prevDir)
				AuthSaveFunc = prevSave
				config.Set(config.Default())
			})
			var saves []string
			AuthSaveFunc = func(name string, rawJSON json.RawMessage) (pluginabi.HostAuthSaveResponse, error) {
				saves = append(saves, name)
				return pluginabi.HostAuthSaveResponse{Name: name}, nil
			}
			var logs strings.Builder
			previousLog := log.Writer()
			log.SetOutput(&logs)
			t.Cleanup(func() { log.SetOutput(previousLog) })
			cfg := config.Default()
			cfg.AutoDisableTOS = tc.autoDisable
			config.Set(cfg)
			got := ApplyAccountError(home, ClassifyError(errors.New(tc.msg), tc.stderr))
			pe := pluginabi.AsError(got)
			if pe.Code != "agy_permission_denied" || pe.HTTPStatus != http.StatusForbidden || pe.Retryable || pe.CredentialScoped {
				t.Fatalf("got %#v, want 403 agy_permission_denied", pe)
			}
			if strings.Contains(pe.Message, UnconfirmedTOSManualReviewNote) != tc.note {
				t.Fatalf("message = %q, want manual review note = %t", pe.Message, tc.note)
			}
			if strings.Contains(logs.String(), "left enabled for manual review") != tc.note {
				t.Fatalf("log = %q, want manual review log = %t", logs.String(), tc.note)
			}
			raw, err := os.ReadFile(authPath)
			if err != nil {
				t.Fatal(err)
			}
			if len(saves) != 0 || isDisabledAgyAuth(raw, home) {
				t.Fatalf("text banner disabled the auth: saves = %v, auth = %s", saves, raw)
			}
		})
	}
}

func TestTOSBannerDoesNotReplaceQuotaErrorWhenOptedOut(t *testing.T) {
	const banner = "⚠ This service has been disabled in this account for violation of Terms of Service. Please submit an appeal to continue using this product. Submit Appeal: https://antigravity.google.com/appeal"
	stderr := banner + "\n" + `AGY_ERROR: {"status":"RESOURCE_EXHAUSTED","error_code":429,"retryable":true}`
	for _, tc := range []struct {
		name        string
		autoDisable bool
		code        string
		status      int
		retryable   bool
	}{
		{"opted out keeps quota error", false, "agy_rate_limit", 429, true},
		{"opted in flags manual review", true, "agy_permission_denied", 403, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			authDir := t.TempDir()
			home := t.TempDir()
			authPath := writeTestAgyAuth(t, authDir, "antigravity-user.json", home, false)
			prevDir := CurrentAuthDir()
			SetAuthDir(authDir)
			prevSave := AuthSaveFunc
			t.Cleanup(func() {
				SetAuthDir(prevDir)
				AuthSaveFunc = prevSave
				config.Set(config.Default())
			})
			var saves []string
			AuthSaveFunc = func(name string, rawJSON json.RawMessage) (pluginabi.HostAuthSaveResponse, error) {
				saves = append(saves, name)
				return pluginabi.HostAuthSaveResponse{Name: name}, nil
			}
			cfg := config.Default()
			cfg.AutoDisableTOS = tc.autoDisable
			config.Set(cfg)
			got := pluginabi.AsError(ApplyAccountError(home, ClassifyError(errors.New("failed"), stderr)))
			if got.Code != tc.code || got.HTTPStatus != tc.status || got.Retryable != tc.retryable {
				t.Fatalf("error = %#v, want %s/%d retryable=%t", got, tc.code, tc.status, tc.retryable)
			}
			if strings.Contains(got.Message, UnconfirmedTOSManualReviewNote) != tc.autoDisable {
				t.Fatalf("message = %q, want manual review note = %t", got.Message, tc.autoDisable)
			}
			raw, err := os.ReadFile(authPath)
			if err != nil {
				t.Fatal(err)
			}
			if len(saves) != 0 || isDisabledAgyAuth(raw, home) {
				t.Fatalf("banner disabled the auth: saves = %v, auth = %s", saves, raw)
			}
		})
	}
}

func TestHandleTOSFailoverFallbackWhenDisableUnconfirmed(t *testing.T) {
	authDir := t.TempDir()
	home := t.TempDir()
	writeTestAgyAuth(t, authDir, "antigravity-user.json", home, false)

	prevDir := CurrentAuthDir()
	SetAuthDir(authDir)
	prevSave := AuthSaveFunc
	t.Cleanup(func() {
		SetAuthDir(prevDir)
		AuthSaveFunc = prevSave
		config.Set(config.Default())
	})

	cfg := config.Default()
	cfg.AutoDisableTOS = true
	config.Set(cfg)

	// Failing host.auth.save must fall back to original tos_violation/403 instead of returning 503 failover.
	AuthSaveFunc = func(string, json.RawMessage) (pluginabi.HostAuthSaveResponse, error) {
		return pluginabi.HostAuthSaveResponse{}, errors.New("host save failed")
	}
	stderr := "AGY_ERROR: " + `{"short_error":"Suspended","status":"PERMISSION_DENIED","error_code":403,"reason":"TOS_VIOLATION"}`
	got := ApplyAccountError(home, ClassifyError(errors.New("exit status 1"), stderr))
	if pe := pluginabi.AsError(got); pe.Code != ErrorCodeTOSViolation || pe.HTTPStatus != http.StatusForbidden {
		t.Fatalf("failed save fallback = %#v, want 403 tos_violation", pe)
	}

	// Empty account home cannot be matched safely; must fall back to tos_violation/403.
	gotEmpty := ApplyAccountError("", ClassifyError(errors.New("exit status 1"), stderr))
	if pe := pluginabi.AsError(gotEmpty); pe.Code != ErrorCodeTOSViolation || pe.HTTPStatus != http.StatusForbidden {
		t.Fatalf("empty home fallback = %#v, want 403 tos_violation", pe)
	}

	// Contradictory license or eligibility banner on stderr must override TOS_VIOLATION and never disable.
	contradictory := "⚠ Eligibility check failed: Your current account is not eligible for Antigravity.\n" + stderr
	gotElig := ApplyAccountError(home, ClassifyError(errors.New("exit status 1"), contradictory))
	if pe := pluginabi.AsError(gotElig); pe.Code != ErrorCodeAccountNotEligible || pe.HTTPStatus != http.StatusForbidden || !pe.Retryable {
		t.Fatalf("contradictory eligibility = %#v, want retryable 403 agy_account_not_eligible", pe)
	}

	// Concurrent modification before host.auth.save aborts the save instead of clobbering.
	otherPath := writeTestAgyAuth(t, authDir, "antigravity-race.json", home, false)
	origRaw, _ := os.ReadFile(otherPath)
	_ = os.WriteFile(otherPath, append(origRaw, '\n'), 0o600)
	if err := disableAuthFile(otherPath, home, origRaw); err == nil {
		t.Fatal("expected disableAuthFile to refuse saving when file changed concurrently")
	}
}
