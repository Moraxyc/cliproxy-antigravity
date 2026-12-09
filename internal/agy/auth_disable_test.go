package agy

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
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
