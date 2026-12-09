package agy

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

func TestAccountCooldownLicenseScopedAndPrunesExpired(t *testing.T) {
	AccountCooldowns.Reset()
	t.Cleanup(AccountCooldowns.Reset)
	t.Cleanup(func() { config.Set(config.Default()) })

	homeA := t.TempDir()
	homeB := t.TempDir()

	// Expired entry is pruned when a new account is cooled.
	AccountCooldowns.Set(homeA, 5*time.Millisecond, ErrorCodeLicenseUnavailable)
	time.Sleep(15 * time.Millisecond)
	AccountCooldowns.Set(homeB, 30*time.Second, ErrorCodeLicenseUnavailable)

	AccountCooldowns.mu.Lock()
	_, stillHasA := AccountCooldowns.entries[AccountCooldownKeyForHome(homeA)]
	AccountCooldowns.mu.Unlock()
	if stillHasA {
		t.Fatal("expected expired entry for homeA to be pruned on Set")
	}

	cfgB := config.Default()
	cfgB.AccountHome = homeB
	coolErr := AccountCoolingError(cfgB)
	if coolErr == nil {
		t.Fatal("expected cooling error for homeB")
	}
	pe := pluginabi.AsError(coolErr)
	if pe.Code != "agy_account_cooling" || pe.HTTPStatus != http.StatusTooManyRequests || !pe.Retryable || !pe.CredentialScoped || pe.RetryAfterSeconds <= 0 {
		t.Fatalf("unexpected cooling error: %#v", pe)
	}

	// ResetAccountRuntimeCooldown clears the account cooldown too.
	if cleared := ResetAccountRuntimeCooldown(cfgB); cleared == 0 {
		t.Fatal("expected ResetAccountRuntimeCooldown to clear license cooldown")
	}
	if err := AccountCoolingError(cfgB); err != nil {
		t.Fatalf("expected cooldown cleared, got %v", err)
	}

	// Quota and rate-limit errors must NEVER enter the account cooldown registry.
	quotaErr := pluginabi.NewRetryableErrorAfter("agy_rate_limit", "quota reached", http.StatusTooManyRequests, 300)
	if NoteAccountCooldownFromError(homeA, quotaErr) {
		t.Fatal("quota error must stay model/group scoped and never set account cooldown")
	}
	if rem, _ := AccountCooldowns.Remaining(homeA); rem > 0 {
		t.Fatalf("unexpected account cooldown after quota error: %v", rem)
	}

	// Retryable license error cools the account.
	licErr := ClassifyError(errors.New("⚠ You do not have a valid license of this product."), "")
	if !NoteAccountCooldownFromError(homeA, licErr) {
		t.Fatal("expected retryable license error to cool account")
	}
	if rem, reason := AccountCooldowns.Remaining(homeA); rem <= 0 || reason != ErrorCodeLicenseUnavailable {
		t.Fatalf("remaining=%v reason=%q, want >0 / %s", rem, reason, ErrorCodeLicenseUnavailable)
	}

	// With auto_disable_invalid_license=true, license errors return non-retryable 403 (never tos_violation) and do not cool.
	cfgTerminal := config.Default()
	cfgTerminal.AutoDisableInvalidLicense = true
	config.Set(cfgTerminal)
	AccountCooldowns.Reset()
	termErr := ClassifyError(errors.New("⚠ You do not have a valid license of this product."), "")
	peTerm := pluginabi.AsError(termErr)
	if peTerm.Code != ErrorCodeLicenseUnavailable || peTerm.HTTPStatus != http.StatusForbidden || peTerm.Retryable {
		t.Fatalf("terminal license error = %#v, want non-retryable 403 agy_license_unavailable", peTerm)
	}
	if NoteAccountCooldownFromError(homeA, termErr) {
		t.Fatal("non-retryable license error must not record cooldown")
	}
}
