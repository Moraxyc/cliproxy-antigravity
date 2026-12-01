package agy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/proc"
)

// Antigravity reports per-account usage limits through the `/usage` slash command:
// models are grouped, and every group has a weekly and a five-hour bucket.

type LimitBucket struct {
	ID                string   `json:"id"`
	Name              string   `json:"name"`
	Description       string   `json:"description"`
	Window            string   `json:"window"`
	Disabled          bool     `json:"disabled"`
	RemainingFraction *float64 `json:"remaining_fraction"`
	ResetTime         string   `json:"reset_time"`
}

type LimitGroup struct {
	Name        string        `json:"name"`
	Description string        `json:"description"`
	Buckets     []LimitBucket `json:"buckets"`
}

type Limits struct {
	Description string       `json:"description"`
	Groups      []LimitGroup `json:"groups"`
}

type UsageCommandOutput struct {
	Status  string `json:"status"`
	Error   string `json:"error"`
	Command *struct {
		Name string `json:"name"`
		Data Limits `json:"data"`
	} `json:"command"`
}

// Exhausted reports whether an enabled bucket has no quota left and has not reset yet.
func (b LimitBucket) Exhausted(now time.Time) bool {
	if b.Disabled || b.RemainingFraction == nil || *b.RemainingFraction > 0 {
		return false
	}
	if reset, ok := b.ResetAt(); ok && !reset.After(now) {
		return false
	}
	return true
}

func (b LimitBucket) ResetAt() (time.Time, bool) {
	if strings.TrimSpace(b.ResetTime) == "" {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339, b.ResetTime)
	return t, err == nil
}

// ModelSlugs returns slugified model names from "Models within this group: A, B, C".
func (g LimitGroup) ModelSlugs() []string {
	desc := g.Description
	if idx := strings.IndexByte(desc, ':'); idx >= 0 {
		desc = desc[idx+1:]
	}
	var slugs []string
	for _, name := range strings.Split(desc, ",") {
		if slug := SlugifyModelLabel(StripEffortLabel(name)); slug != "" {
			slugs = append(slugs, slug)
		}
	}
	return slugs
}

// GroupForModel finds the limit group whose model list matches the native agy model,
// e.g. "claude-opus-4-6-thinking" belongs to the group listing "Claude Opus 4.6".
func (l *Limits) GroupForModel(nativeModel string) *LimitGroup {
	if l == nil {
		return nil
	}
	slug := SlugifyModelLabel(nativeModel)
	if slug == "" {
		return nil
	}
	var best *LimitGroup
	bestLen := 0
	for i := range l.Groups {
		for _, candidate := range l.Groups[i].ModelSlugs() {
			if (slug == candidate || strings.HasPrefix(slug, candidate+"-")) && len(candidate) > bestLen {
				best = &l.Groups[i]
				bestLen = len(candidate)
			}
		}
	}
	return best
}

func ParseUsageOutput(raw []byte) (Limits, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return Limits{}, fmt.Errorf("empty stdout")
	}
	var out UsageCommandOutput
	if err := json.Unmarshal(trimmed, &out); err != nil {
		// Fall back to the last JSON line if agy printed anything before the result.
		lines := bytes.Split(trimmed, []byte("\n"))
		if errLine := json.Unmarshal(bytes.TrimSpace(lines[len(lines)-1]), &out); errLine != nil {
			return Limits{}, fmt.Errorf("decode usage output: %w", err)
		}
	}
	if !strings.EqualFold(out.Status, "SUCCESS") {
		return Limits{}, fmt.Errorf("usage command ended with status %q: %s", out.Status, out.Error)
	}
	if out.Command == nil || len(out.Command.Data.Groups) == 0 {
		return Limits{}, fmt.Errorf("usage command returned no limit groups")
	}
	return out.Command.Data, nil
}

func FetchLimits(cfg config.Config) (Limits, error) {
	if err := config.ValidateBinaryPath(cfg.BinaryPath); err != nil {
		return Limits{}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	// Slash commands are deliberately enabled here: the prompt is our fixed "/usage", never client text.
	binPath := config.ResolveBinaryPath(cfg.BinaryPath)
	cmd := exec.CommandContext(ctx, binPath, "--output-format", "json", "--print-timeout", "30s")
	if cfg.Workdir != "" {
		cmd.Dir = cfg.Workdir
	}
	config.ApplyAccountEnv(cmd, cfg)
	proc.ConfigureSysProcAttr(cmd)
	cmd.Stdin = strings.NewReader("/usage\n")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return Limits{}, ClassifyError(err, stderr.String())
	}
	proc.Active.Add(cmd)
	errWait := cmd.Wait()
	proc.Active.Remove(cmd)

	limits, err := ParseUsageOutput(stdout.Bytes())
	if err != nil {
		if errWait != nil {
			return Limits{}, ClassifyError(errWait, stderr.String())
		}
		return Limits{}, err
	}
	return limits, nil
}

type limitsCache struct {
	sync.Mutex
	limits           *Limits
	fetchedAt        time.Time
	binaryPath       string
	lastErr          error
	stale            bool
	refreshing       bool
	refreshDone      chan struct{}
	runtimeExhausted map[string]time.Time
}

// limitsState holds one cache per account home ("" is the CLIProxyAPI process HOME).
var limitsState = struct {
	sync.Mutex
	byHome map[string]*limitsCache
}{byHome: map[string]*limitsCache{}}

// FetchLimitsFunc is swapped out in tests.
var FetchLimitsFunc = FetchLimits

func limitsRefreshInterval(cfg config.Config) time.Duration {
	d, err := time.ParseDuration(cfg.LimitsRefreshInterval)
	if err != nil || d <= 0 {
		return time.Minute
	}
	return d
}

func limitsCacheFor(cfg config.Config) *limitsCache {
	limitsState.Lock()
	defer limitsState.Unlock()
	c := limitsState.byHome[cfg.AccountHome]
	if c == nil {
		c = &limitsCache{}
		limitsState.byHome[cfg.AccountHome] = c
	}
	return c
}

func InvalidateLimits() {
	limitsState.Lock()
	limitsState.byHome = map[string]*limitsCache{}
	limitsState.Unlock()
}

// MarkLimitsStale forces the next lookup to refresh, e.g. after agy reports a quota error.
func MarkLimitsStale() {
	limitsState.Lock()
	defer limitsState.Unlock()
	for _, c := range limitsState.byHome {
		c.Lock()
		c.stale = true
		c.Unlock()
	}
}

func MarkAccountLimitsStale(cfg config.Config) {
	c := limitsCacheFor(cfg)
	c.Lock()
	c.stale = true
	c.Unlock()
}

func (c *limitsCache) needsRefreshLocked(cfg config.Config) bool {
	return c.stale || c.binaryPath != cfg.BinaryPath || time.Since(c.fetchedAt) >= limitsRefreshInterval(cfg)
}

func (c *limitsCache) store(cfg config.Config, limits Limits, err error) {
	c.Lock()
	defer c.Unlock()
	now := time.Now()
	binaryChanged := c.binaryPath != cfg.BinaryPath
	c.refreshing = false
	if c.refreshDone != nil {
		close(c.refreshDone)
		c.refreshDone = nil
	}
	c.fetchedAt = now
	c.binaryPath = cfg.BinaryPath
	c.stale = false
	c.lastErr = err
	if err == nil {
		c.limits = &limits
	} else if binaryChanged {
		c.limits = nil
	}
	for k, resetAt := range c.runtimeExhausted {
		if !resetAt.After(now) {
			delete(c.runtimeExhausted, k)
		}
	}
}

func (c *limitsCache) startRefreshLocked(cfg config.Config) chan struct{} {
	if !c.refreshing {
		c.refreshing = true
		c.refreshDone = make(chan struct{})
		go func() {
			limits, err := FetchLimitsFunc(cfg)
			c.store(cfg, limits, err)
		}()
	}
	return c.refreshDone
}

// CurrentLimits returns the cached limits, refreshing synchronously when they are stale.
func CurrentLimits(cfg config.Config) (*Limits, time.Time, error) {
	c := limitsCacheFor(cfg)
	c.Lock()
	if !c.needsRefreshLocked(cfg) {
		limits, fetchedAt, lastErr := c.limits, c.fetchedAt, c.lastErr
		c.Unlock()
		return limits, fetchedAt, lastErr
	}
	c.refreshing = true
	c.Unlock()

	limits, err := FetchLimitsFunc(cfg)
	c.store(cfg, limits, err)

	c.Lock()
	defer c.Unlock()
	return c.limits, c.fetchedAt, c.lastErr
}

// CachedLimits never blocks on agy: it returns what is cached and refreshes in the background.
func CachedLimits(cfg config.Config) *Limits {
	c := limitsCacheFor(cfg)
	c.Lock()
	defer c.Unlock()
	if c.needsRefreshLocked(cfg) {
		c.startRefreshLocked(cfg)
	}
	if c.binaryPath != cfg.BinaryPath {
		return nil
	}
	return c.limits
}

const staleLimitsWait = 2 * time.Second

func refreshLimitsBounded(cfg config.Config, maxWait time.Duration) *Limits {
	c := limitsCacheFor(cfg)
	c.Lock()
	var done chan struct{}
	if c.needsRefreshLocked(cfg) {
		done = c.startRefreshLocked(cfg)
	} else if c.refreshing {
		done = c.refreshDone
	}
	c.Unlock()
	if done != nil && maxWait > 0 {
		timer := time.NewTimer(maxWait)
		select {
		case <-done:
			timer.Stop()
		case <-timer.C:
		}
	}
	c.Lock()
	defer c.Unlock()
	if c.binaryPath != cfg.BinaryPath {
		return nil
	}
	return c.limits
}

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

func activeRuntimeQuotaReset(cfg config.Config, group *LimitGroup, nativeModel string, now time.Time) (time.Time, bool) {
	c := limitsCacheFor(cfg)
	c.Lock()
	defer c.Unlock()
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

// CheckModelLimits rejects a request up front when the model's quota group is known to be exhausted.
func CheckModelLimits(cfg config.Config, nativeModel string) error {
	if !cfg.LimitsTracking || !cfg.EnforceLimits {
		return nil
	}
	limits := limitsForCheck(cfg)
	group := limits.GroupForModel(nativeModel)
	now := time.Now()
	var (
		exhaustedBucket *LimitBucket
		bestReset       time.Time
	)
	if group != nil {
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
	rtReset, hasRT := activeRuntimeQuotaReset(cfg, group, nativeModel, now)
	if exhaustedBucket == nil && !hasRT {
		return nil
	}
	if hasRT && rtReset.After(bestReset) {
		bestReset = rtReset
	}
	var msg string
	if exhaustedBucket != nil {
		msg = fmt.Sprintf("Antigravity %s limit for %s is exhausted", NonEmpty(exhaustedBucket.Window, exhaustedBucket.ID), group.Name)
	} else if group != nil {
		msg = fmt.Sprintf("Antigravity limit for %s is exhausted", group.Name)
	} else {
		msg = fmt.Sprintf("Antigravity limit for %s is exhausted", NonEmpty(nativeModel, "model"))
	}
	retryAfter := 0
	if bestReset.After(now) {
		msg += fmt.Sprintf("; resets at %s (in %s)", bestReset.UTC().Format(time.RFC3339), bestReset.Sub(now).Round(time.Minute))
		retryAfter = int(math.Ceil(bestReset.Sub(now).Seconds()))
	}
	return &pluginabi.Error{Code: "agy_quota_exhausted", Message: msg, HTTPStatus: http.StatusTooManyRequests, Retryable: true, RetryAfterSeconds: retryAfter}
}

// HandleExecutionError enriches 429 quota failures with RetryAfterSeconds from /usage
// and records runtime group exhaustion so CLIProxyAPI can cool down and rotate accounts.
func HandleExecutionError(cfg config.Config, nativeModel string, err error) error {
	if err == nil {
		return nil
	}
	var pe *pluginabi.Error
	if !errors.As(err, &pe) || pe.HTTPStatus != http.StatusTooManyRequests {
		return err
	}
	MarkAccountLimitsStale(cfg)
	now := time.Now()
	if pe.RetryAfterSeconds > 0 {
		recordRuntimeQuotaExhaustion(cfg, nativeModel, pe.RetryAfterSeconds, now)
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
	var bestReset time.Time
	for _, b := range group.Buckets {
		if !b.Exhausted(now) {
			continue
		}
		if reset, ok := b.ResetAt(); ok && reset.After(bestReset) {
			bestReset = reset
		}
	}
	if bestReset.After(now) {
		retryAfter := int(math.Ceil(bestReset.Sub(now).Seconds()))
		if retryAfter > 0 {
			pe.RetryAfterSeconds = retryAfter
			recordRuntimeQuotaExhaustion(cfg, nativeModel, retryAfter, now)
		}
	}
	return err
}

// LimitHeaders describes the quota group of a model as response headers.
// It also emits X-Antigravity-Quota-* headers expected by downstream clients.
func LimitHeaders(cfg config.Config, nativeModel string) http.Header {
	if !cfg.LimitsTracking {
		return nil
	}
	group := CachedLimits(cfg).GroupForModel(nativeModel)
	if group == nil {
		return nil
	}
	h := http.Header{}
	h.Set("X-AGY-Limit-Group", group.Name)
	for _, b := range group.Buckets {
		window := strings.TrimSpace(b.Window)
		if window == "" {
			window = b.ID
		}
		prefix := "X-AGY-Limit-" + http.CanonicalHeaderKey(window)
		switch {
		case b.Disabled:
			h.Set(prefix+"-Remaining", "disabled")
		case b.RemainingFraction != nil:
			h.Set(prefix+"-Remaining", FormatPercent(*b.RemainingFraction))
		}
		if reset, ok := b.ResetAt(); ok {
			h.Set(prefix+"-Reset", reset.UTC().Format(time.RFC3339))
		}
		if !b.Disabled {
			if label := AntigravityQuotaWindowLabel(b.Window, b.Name); label != "" {
				quotaPrefix := "X-Antigravity-Quota-" + label + "-"
				if b.RemainingFraction != nil {
					h.Set(quotaPrefix+"Remaining-Fraction", strconv.FormatFloat(*b.RemainingFraction, 'f', -1, 64))
				}
				if reset, ok := b.ResetAt(); ok {
					h.Set(quotaPrefix+"Reset", strconv.FormatInt(reset.Unix(), 10))
				}
			}
		}
	}
	return h
}

func AntigravityQuotaWindowLabel(window, displayName string) string {
	switch strings.ToLower(strings.TrimSpace(window)) {
	case "5h", "five-hour", "five_hour":
		return "5h"
	case "1d", "daily", "day":
		return "1d"
	case "7d", "weekly", "week":
		return "7d"
	}
	name := strings.ToLower(displayName)
	switch {
	case strings.Contains(name, "five hour"), strings.Contains(name, "5 hour"), strings.Contains(name, "5-hour"):
		return "5h"
	case strings.Contains(name, "daily"):
		return "1d"
	case strings.Contains(name, "weekly"):
		return "7d"
	}
	return ""
}

func FormatPercent(fraction float64) string {
	return strconv.FormatFloat(math.Round(fraction*1000)/10, 'f', -1, 64) + "%"
}

func MergeHeaders(dst, src http.Header) {
	for k, values := range src {
		for _, v := range values {
			dst.Add(k, v)
		}
	}
}

func QuotaFetchFromLimits(limits *Limits) pluginabi.QuotaFetchResponse {
	var out pluginabi.QuotaFetchResponse
	for _, g := range limits.Groups {
		group := pluginabi.QuotaGroup{DisplayName: g.Name}
		for _, b := range g.Buckets {
			remaining := 1.0
			if b.RemainingFraction != nil && !b.Disabled {
				remaining = *b.RemainingFraction
			}
			group.Buckets = append(group.Buckets, pluginabi.QuotaBucket{
				Window:            NonEmpty(b.Window, b.ID),
				RemainingFraction: remaining,
				ResetTime:         b.ResetTime,
				Description:       NonEmpty(b.Description, b.Name),
			})
		}
		out.Groups = append(out.Groups, group)
	}
	return out
}
