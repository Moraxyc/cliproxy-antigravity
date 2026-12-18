package agy

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

// AccountCooldownNote temporarily pauses an account for account-wide failures.
// Quota errors stay scoped to the host's model or the usage cache's quota group.
type AccountCooldownNote struct {
	Until  time.Time
	Reason string
}

type AccountCooldownRegistry struct {
	mu      sync.Mutex
	entries map[string]AccountCooldownNote
}

var AccountCooldowns = &AccountCooldownRegistry{entries: map[string]AccountCooldownNote{}}

// AccountCooldownKeyForHome returns the canonical account cooldown key for home.
func AccountCooldownKeyForHome(home string) string {
	if trimmed := strings.TrimSpace(home); trimmed != "" {
		if abs, err := filepath.Abs(trimmed); err == nil {
			return abs
		}
		return filepath.Clean(trimmed)
	}
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		return filepath.Clean(home)
	}
	return "default-home"
}

func (r *AccountCooldownRegistry) Set(home string, d time.Duration, reason string) {
	if d <= 0 {
		return
	}
	key := AccountCooldownKeyForHome(home)
	now := time.Now()
	until := now.Add(d)
	r.mu.Lock()
	defer r.mu.Unlock()
	// Prune expired entries so a long-lived process does not retain an entry
	// for every account it has ever cooled.
	for k, note := range r.entries {
		if !note.Until.After(now) {
			delete(r.entries, k)
		}
	}
	if existing, ok := r.entries[key]; ok && existing.Until.After(until) {
		return
	}
	r.entries[key] = AccountCooldownNote{Until: until, Reason: reason}
}

func (r *AccountCooldownRegistry) Remaining(home string) (time.Duration, string) {
	key := AccountCooldownKeyForHome(home)
	r.mu.Lock()
	defer r.mu.Unlock()
	note, ok := r.entries[key]
	if !ok {
		return 0, ""
	}
	if d := time.Until(note.Until); d > 0 {
		return d, note.Reason
	}
	delete(r.entries, key)
	return 0, ""
}

func (r *AccountCooldownRegistry) Clear(home string) bool {
	key := AccountCooldownKeyForHome(home)
	r.mu.Lock()
	_, existed := r.entries[key]
	delete(r.entries, key)
	r.mu.Unlock()
	return existed
}

func (r *AccountCooldownRegistry) Reset() {
	r.mu.Lock()
	r.entries = map[string]AccountCooldownNote{}
	r.mu.Unlock()
}

// AccountCoolingError reports a cooling account as a retryable 429 so
// CLIProxyAPI fails over to another credential instead of queueing the request
// against an account that cannot serve it yet.
func AccountCoolingError(cfg config.Config) error {
	remaining, reason := AccountCooldowns.Remaining(cfg.AccountHome)
	if remaining <= 0 {
		return nil
	}
	label := "quota"
	switch reason {
	case ErrorCodeLicenseUnavailable:
		label = "license"
	case "agy_rate_limit", "":
		label = "quota"
	}
	seconds := int(math.Ceil(remaining.Seconds()))
	if seconds < 1 {
		seconds = 1
	}
	message := fmt.Sprintf("Antigravity account is cooling down for another %s (%s)", remaining.Round(time.Second), label)
	return &pluginabi.Error{
		Code:              "agy_account_cooling",
		Message:           message,
		HTTPStatus:        http.StatusTooManyRequests,
		Retryable:         true,
		RetryAfterSeconds: seconds,
		CredentialScoped:  true,
	}
}

// ClassifyErrorForAccount classifies an execution error and applies any
// account-wide policy that follows from it. Quota and rate-limit results stay
// scoped to their model/quota group and never reach the account registry.
func ClassifyErrorForAccount(cfg config.Config, err error, stderr string) error {
	return ApplyAccountError(cfg.AccountHome, ClassifyError(err, stderr))
}

// ApplyAccountError applies host-owned ToS failover and license-scoped account
// cooldown policy to a classified execution error.
func ApplyAccountError(home string, err error) error {
	err = HandleTOSFailover(home, err)
	NoteAccountCooldownFromError(home, err)
	return err
}

// NoteAccountCooldownFromError only pauses a whole account for retryable
// license errors. Quota and rate-limit errors stay scoped to their model/group.
// Returns true when an account-wide cooldown was recorded.
func NoteAccountCooldownFromError(home string, err error) bool {
	if err == nil {
		return false
	}
	var pe *pluginabi.Error
	if !errors.As(err, &pe) {
		return false
	}
	if pe.Code == "agy_rate_limit" {
		markRateLimitLimitsStale(home)
		return false
	}
	if !pe.Retryable {
		return false
	}
	switch pe.Code {
	case ErrorCodeLicenseUnavailable:
	default:
		return false
	}
	d := time.Duration(pe.RetryAfterSeconds) * time.Second
	if d <= 0 {
		d = time.Minute
	}
	AccountCooldowns.Set(home, d, pe.Code)
	return true
}

// markRateLimitLimitsStale refreshes only the account that reported the quota
// error. Explicit HOME can isolate the keyring, so both views of the process
// home are invalidated without sharing their credentials or snapshots.
func markRateLimitLimitsStale(home string) {
	cfg := config.Default()
	cfg.AccountHome = home
	MarkAccountLimitsStale(cfg)
	if processHome, err := os.UserHomeDir(); err == nil && processHome != "" {
		if home == "" {
			c := config.Default()
			c.AccountHome = filepath.Clean(processHome)
			MarkAccountLimitsStale(c)
		} else if filepath.Clean(home) == filepath.Clean(processHome) {
			MarkAccountLimitsStale(config.Default())
		}
	}
}
