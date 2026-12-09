package agy

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

func limitsForCheck(cfg config.Config) *Limits {
	c := limitsCacheFor(cfg)
	c.Lock()
	stale := c.stale
	c.Unlock()
	if stale {
		return refreshLimitsBounded(cfg, staleLimitsWait)
	}
	return CachedLimits(cfg)
}

func runtimeLimitKey(limits *Limits, nativeModel string) string {
	if group := limits.GroupForModel(nativeModel); group != nil && strings.TrimSpace(group.Name) != "" {
		return "group:" + group.Name
	}
	if slug := SlugifyModelLabel(nativeModel); slug != "" {
		return "model:" + slug
	}
	return ""
}

func recordRuntimeQuotaExhaustion(cfg config.Config, nativeModel string, retryAfterSeconds int, now time.Time) {
	if !cfg.LimitsTracking || retryAfterSeconds <= 0 {
		return
	}
	c := limitsCacheFor(cfg)
	c.Lock()
	defer c.Unlock()
	key := runtimeLimitKey(c.limits, nativeModel)
	if key == "" {
		return
	}
	resetAt := now.Add(time.Duration(retryAfterSeconds) * time.Second)
	if c.runtimeExhausted == nil {
		c.runtimeExhausted = map[string]time.Time{}
	}
	for k, existing := range c.runtimeExhausted {
		if !existing.After(now) {
			delete(c.runtimeExhausted, k)
		}
	}
	if resetAt.After(c.runtimeExhausted[key]) {
		c.runtimeExhausted[key] = resetAt
	}
}

func (c *limitsCache) activeRuntimeResetLocked(group *LimitGroup, nativeModel string, now time.Time) (time.Time, bool) {
	var best time.Time
	checkKey := func(key string) {
		if key == "" {
			return
		}
		if t, ok := c.runtimeExhausted[key]; ok {
			if !t.After(now) {
				delete(c.runtimeExhausted, key)
				return
			}
			if t.After(best) {
				best = t
			}
		}
	}
	if group != nil && strings.TrimSpace(group.Name) != "" {
		checkKey("group:" + group.Name)
	}
	if slug := SlugifyModelLabel(nativeModel); slug != "" {
		checkKey("model:" + slug)
	}
	if group != nil && strings.TrimSpace(group.Name) != "" {
		for k, t := range c.runtimeExhausted {
			if !t.After(now) {
				delete(c.runtimeExhausted, k)
				continue
			}
			if !strings.HasPrefix(k, "model:") {
				continue
			}
			modelSlug := strings.TrimPrefix(k, "model:")
			if g := c.limits.GroupForModel(modelSlug); g != nil && g.Name == group.Name && t.After(best) {
				best = t
			}
		}
	}
	return best, !best.IsZero()
}

func exhaustedModelErrorLocked(c *limitsCache, limits *Limits, nativeModel string, checkBuckets, checkRuntime bool, now time.Time) *pluginabi.Error {
	group := limits.GroupForModel(nativeModel)
	var (
		exhaustedBucket *LimitBucket
		bestReset       time.Time
	)
	if checkBuckets && group != nil {
		for i := range group.Buckets {
			b := &group.Buckets[i]
			if !b.Exhausted(now) {
				continue
			}
			if reset, ok := b.ResetAt(); ok {
				if exhaustedBucket == nil || reset.After(bestReset) {
					exhaustedBucket = b
					bestReset = reset
				}
			} else if exhaustedBucket == nil {
				exhaustedBucket = b
			}
		}
	}
	var (
		rtReset time.Time
		hasRT   bool
	)
	if checkRuntime {
		rtReset, hasRT = c.activeRuntimeResetLocked(group, nativeModel, now)
	}
	if exhaustedBucket == nil && !hasRT {
		return nil
	}
	if hasRT && rtReset.After(bestReset) {
		bestReset = rtReset
	}
	var msg string
	if exhaustedBucket != nil {
		msg = fmt.Sprintf("Antigravity %s limit for %s is exhausted", agytypes.NonEmpty(exhaustedBucket.Window, exhaustedBucket.ID), group.Name)
	} else if group != nil {
		msg = fmt.Sprintf("Antigravity limit for %s is exhausted", group.Name)
	} else {
		msg = fmt.Sprintf("Antigravity limit for %s is exhausted", agytypes.NonEmpty(nativeModel, "model"))
	}
	retryAfter := 0
	if bestReset.After(now) {
		msg = formatQuotaResetMessage(msg, bestReset, now)
		retryAfter = int(math.Ceil(bestReset.Sub(now).Seconds()))
	}
	return &pluginabi.Error{Code: "agy_quota_exhausted", Message: msg, HTTPStatus: http.StatusTooManyRequests, Retryable: true, RetryAfterSeconds: retryAfter}
}

// formatClaudeResetTime formats reset in the phrasing Claude Code recognizes for
// rate-limit banners (e.g. "3pm (UTC)", "3:30pm (UTC)", or "Dec 5, 3pm (UTC)").
func formatClaudeResetTime(reset, now time.Time) string {
	u := reset.UTC()
	hour := u.Hour()
	ampm := "am"
	if hour >= 12 {
		ampm = "pm"
	}
	h12 := hour % 12
	if h12 == 0 {
		h12 = 12
	}
	timePart := fmt.Sprintf("%d%s", h12, ampm)
	if u.Minute() != 0 {
		timePart = fmt.Sprintf("%d:%02d%s", h12, u.Minute(), ampm)
	}
	if u.Sub(now) >= 24*time.Hour {
		return fmt.Sprintf("%s %d, %s (UTC)", u.Month().String()[:3], u.Day(), timePart)
	}
	return timePart + " (UTC)"
}

// formatResetAfterDuration formats a positive duration as "XhYmZs" / "YmZs" / "Zs"
// for downstream clients (e.g. T3 Code) that parse "(reset after ...)".
func formatResetAfterDuration(d time.Duration) string {
	secs := int64(math.Ceil(d.Seconds()))
	if secs < 1 {
		secs = 1
	}
	h := secs / 3600
	m := (secs % 3600) / 60
	s := secs % 60
	switch {
	case h > 0:
		return fmt.Sprintf("%dh%dm%ds", h, m, s)
	case m > 0:
		return fmt.Sprintf("%dm%ds", m, s)
	default:
		return fmt.Sprintf("%ds", s)
	}
}

func formatQuotaResetMessage(detail string, reset, now time.Time) string {
	remaining := reset.Sub(now)
	return fmt.Sprintf("You've hit your limit · resets %s (%s; resets at %s) (reset after %s)",
		formatClaudeResetTime(reset, now),
		detail,
		reset.UTC().Format(time.RFC3339),
		formatResetAfterDuration(remaining),
	)
}

// ResetAccountRuntimeCooldown clears local runtime exhaustion and account cooldown
// entries for cfg's account and marks its cached /usage limits stale so the next check refreshes.
func ResetAccountRuntimeCooldown(cfg config.Config) int {
	c := limitsCacheFor(cfg)
	c.Lock()
	cleared := len(c.runtimeExhausted)
	clear(c.runtimeExhausted)
	c.stale = true
	c.Unlock()
	if AccountCooldowns.Clear(cfg.AccountHome) {
		cleared++
	}
	return cleared
}

// CheckModelLimits rejects a request up front when the model's quota group is known to be exhausted.
func CheckModelLimits(cfg config.Config, nativeModel string) error {
	if !cfg.LimitsTracking || !cfg.EnforceLimits {
		return nil
	}
	limits := limitsForCheck(cfg)
	c := limitsCacheFor(cfg)
	c.Lock()
	defer c.Unlock()
	if pe := exhaustedModelErrorLocked(c, limits, nativeModel, true, true, time.Now()); pe != nil {
		return pe
	}
	return nil
}

// CachedExhaustedModelError reports whether already-cached, unexpired limit data for
// sessionHome shows model is exhausted, without ever starting agy /usage or models.
func CachedExhaustedModelError(cfg config.Config, sessionHome, model string) *pluginabi.Error {
	if !cfg.LimitsTracking || strings.TrimSpace(model) == "" {
		return nil
	}
	c, home := limitsCacheForSessionHome(sessionHome)
	if c == nil {
		return nil
	}
	candCfg := cfg
	candCfg.AccountHome = home
	_, requestedModel := ParseExecutionOptions(pluginabi.ExecutorRequest{Model: model}, candCfg)
	nativeModel := ResolveNativeModelWithContext(context.Background(), requestedModel, candCfg, false)
	if nativeModel == "" {
		return nil
	}
	now := time.Now()
	c.Lock()
	defer c.Unlock()
	freshUsage := c.hasFreshLimitsLocked(cfg, now)
	allowRuntime := c.binaryPath == "" || c.binaryPath == cfg.BinaryPath
	if !freshUsage && (!allowRuntime || len(c.runtimeExhausted) == 0) {
		return nil
	}
	var limits *Limits
	if c.binaryPath == cfg.BinaryPath {
		limits = c.limits
	}
	return exhaustedModelErrorLocked(c, limits, nativeModel, freshUsage, allowRuntime, now)
}

// HandleExecutionError enriches 429 quota failures with RetryAfterSeconds from /usage
// and records runtime group exhaustion so CLIProxyAPI can cool down and rotate accounts.
func HandleExecutionError(cfg config.Config, nativeModel string, err error) error {
	if err == nil {
		return nil
	}
	var pe *pluginabi.Error
	if !errors.As(err, &pe) {
		return err
	}
	switch pe.Code {
	case ErrorCodeTOSViolation, ErrorCodeTOSDisabled, "agy_authentication_error", pluginabi.ErrorCodeModelNotFound:
		InvalidateAccountModels(cfg.AccountHome)
		return err
	case ErrorCodeVerificationRequired, ErrorCodeAccountNotEligible:
		InvalidateAccountModels(cfg.AccountHome)
		return EnrichVerificationError(cfg, "", "", err)
	}
	if pe.HTTPStatus != http.StatusTooManyRequests || pe.Code == pluginabi.ErrorCodeTransientRateLimit {
		return err
	}
	MarkAccountLimitsStale(cfg)
	if pe.CredentialScoped {
		return err
	}
	now := time.Now()
	if pe.RetryAfterSeconds > 0 {
		recordRuntimeQuotaExhaustion(cfg, nativeModel, pe.RetryAfterSeconds, now)
		if !strings.Contains(pe.Message, "(reset after ") {
			resetAt := now.Add(time.Duration(pe.RetryAfterSeconds) * time.Second)
			detail := agytypes.NonEmpty(strings.TrimSpace(pe.Message), fmt.Sprintf("Antigravity limit for %s is exhausted", agytypes.NonEmpty(nativeModel, "model")))
			pe.Message = formatQuotaResetMessage(detail, resetAt, now)
		}
		return err
	}
	if !cfg.LimitsTracking {
		return err
	}
	limits := refreshLimitsBounded(cfg, staleLimitsWait)
	group := limits.GroupForModel(nativeModel)
	if group == nil {
		return err
	}
	var (
		exhaustedBucket *LimitBucket
		bestReset       time.Time
	)
	for i := range group.Buckets {
		b := &group.Buckets[i]
		if !b.Exhausted(now) {
			continue
		}
		if reset, ok := b.ResetAt(); ok && reset.After(bestReset) {
			exhaustedBucket = b
			bestReset = reset
		}
	}
	if bestReset.After(now) {
		retryAfter := int(math.Ceil(bestReset.Sub(now).Seconds()))
		if retryAfter > 0 {
			pe.RetryAfterSeconds = retryAfter
			recordRuntimeQuotaExhaustion(cfg, nativeModel, retryAfter, now)
			if !strings.Contains(pe.Message, "(reset after ") {
				detail := strings.TrimSpace(pe.Message)
				if (detail == "" || strings.EqualFold(detail, "RESOURCE_EXHAUSTED")) && exhaustedBucket != nil {
					detail = fmt.Sprintf("Antigravity %s limit for %s is exhausted", agytypes.NonEmpty(exhaustedBucket.Window, exhaustedBucket.ID), group.Name)
				}
				pe.Message = formatQuotaResetMessage(detail, bestReset, now)
			}
		}
	}
	return err
}

// LimitHeaders describes the quota group of a model as response headers.
// It also emits X-Antigravity-Quota-* headers expected by downstream clients.
