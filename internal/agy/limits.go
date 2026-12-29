package agy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os/exec"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/proc"
)

// Antigravity reports per-account usage limits through the `agy usage` command:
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
	if b.Disabled || b.RemainingFraction == nil || *b.RemainingFraction != 0 {
		return false
	}
	reset, ok := b.ResetAt()
	return ok && reset.After(now)
}

// AllGroupsExhausted reports whether every known quota group already has an
// exhausted bucket whose reset time is still in the future.
func (l *Limits) AllGroupsExhausted(now time.Time) bool {
	if l == nil || len(l.Groups) == 0 {
		return false
	}
	for _, g := range l.Groups {
		exhausted := false
		for _, b := range g.Buckets {
			if b.Exhausted(now) {
				exhausted = true
				break
			}
		}
		if !exhausted {
			return false
		}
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

func quotaModelSlug(model string) string {
	slug := SlugifyModelLabel(model)
	if family, _, ok := BareGeminiFamilyID(slug); ok {
		slug = family
	} else {
		slug = StripEffortSuffix(slug)
	}
	slug = strings.TrimSuffix(slug, "-thinking")
	// agy usage omits the generation or product prefix for these catalog IDs.
	switch slug {
	case "gemini-4-neon", "gemini-4-carbon", "gemini-4-helium", "gemini-4-hydrogen":
		return "gemini-" + strings.TrimPrefix(slug, "gemini-4-")
	case "gemini-pro-orchestrator-neon", "gemini-pro-orchestrator-carbon":
		return strings.TrimPrefix(slug, "gemini-pro-")
	}
	return slug
}

// GroupForModel finds the limit group whose explicit "Models within this group"
// list names the native agy model, e.g. "claude-opus-4-6-thinking" belongs to
// the group listing "Claude Opus 4.6". Only an explicit, unambiguous usage list
// establishes shared quota; a prefix-only match may belong to another group.
func (l *Limits) GroupForModel(nativeModel string) *LimitGroup {
	slug := quotaModelSlug(nativeModel)
	if l == nil || slug == "" || slug == "default" {
		return nil
	}
	var match *LimitGroup
	for i := range l.Groups {
		group := &l.Groups[i]
		label, names, ok := strings.Cut(group.Description, ":")
		if !ok || !strings.EqualFold(strings.TrimSpace(label), "Models within this group") {
			continue
		}
		for _, name := range strings.Split(names, ",") {
			if quotaModelSlug(name) != slug {
				continue
			}
			if match != nil {
				return nil
			}
			match = group
			break
		}
	}
	return match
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
	return fetchLimitsContext(context.Background(), cfg)
}

func fetchLimitsContext(parentCtx context.Context, cfg config.Config) (Limits, error) {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	if err := config.ValidateBinaryPath(cfg.BinaryPath); err != nil {
		return Limits{}, err
	}
	ctx, cancel := context.WithTimeout(parentCtx, 45*time.Second)
	defer cancel()
	limits, err, unsupported := runAgyUsage(ctx, cfg, false)
	if !unsupported {
		return limits, err
	}
	// Older agy builds only expose the read-only quota command via print mode.
	limits, err, _ = runAgyUsage(ctx, cfg, true)
	return limits, err
}

func runAgyUsage(ctx context.Context, cfg config.Config, legacy bool) (Limits, error, bool) {
	args := []string{"usage", "--json"}
	if legacy {
		args = []string{"--output-format", "json", "--print-timeout", "30s"}
	}
	cmd := exec.CommandContext(ctx, config.ResolveBinaryPath(cfg.BinaryPath), args...)
	if cfg.Workdir != "" {
		cmd.Dir = cfg.Workdir
	}
	config.ApplyAccountEnv(cmd, cfg)
	proc.ConfigureSysProcAttr(cmd)
	if legacy {
		cmd.Stdin = strings.NewReader("/usage\n")
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return Limits{}, ClassifyError(err, stderr.String()), false
	}
	proc.Active.Add(cmd)
	errWait := cmd.Wait()
	proc.Active.Remove(cmd)
	if ctxErr := pluginabi.ContextErr(ctx); ctxErr != nil {
		return Limits{}, ClassifyError(ctxErr, stderr.String()), false
	}
	if errWait != nil {
		if challenge := QuotaVerificationError(cfg.AccountHome, stderr.String()+"\n"+stdout.String()); challenge != nil {
			return Limits{}, challenge, false
		}
		return Limits{}, ClassifyError(errWait, stderr.String()), !legacy && unsupportedAgyUsage(stderr.String())
	}
	limits, err := ParseUsageOutput(stdout.Bytes())
	if err != nil {
		if challenge := QuotaVerificationError(cfg.AccountHome, stderr.String()+"\n"+stdout.String()); challenge != nil {
			return Limits{}, challenge, false
		}
	}
	return limits, err, false
}

func unsupportedAgyUsage(stderr string) bool {
	for _, line := range strings.Split(strings.ToLower(stderr), "\n") {
		line = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "error:"))
		for _, prefix := range []string{"unexpected argument ", "unknown command ", "unrecognized subcommand "} {
			if argument, ok := strings.CutPrefix(line, prefix); ok && strings.Trim(argument, " \t.\"'`") == "usage" {
				return true
			}
		}
	}
	return false
}

func fetchLimitsWithContext(ctx context.Context, cfg config.Config) (Limits, error) {
	if reflect.ValueOf(FetchLimitsFunc).Pointer() != reflect.ValueOf(FetchLimits).Pointer() {
		return FetchLimitsFunc(cfg)
	}
	return fetchLimitsContext(ctx, cfg)
}

type limitsFetchResult struct {
	err      error
	canceled bool
}

type limitsCache struct {
	sync.Mutex
	sessionHome string
	limits      *Limits
	fetchedAt   time.Time
	binaryPath  string
	lastErr     error
	stale       bool
	// invalidated stays set from MarkAccountLimitsStale until a probe that
	// started afterwards finishes, so enforcement keeps waiting for it.
	invalidated      bool
	invalidationSeq  uint64
	flight           singleflight.Group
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
		sessionHome := ""
		if cfg.AccountHome != "" {
			sessionHome = config.SessionHome(cfg.AccountHome)
		}
		c = &limitsCache{sessionHome: sessionHome}
		limitsState.byHome[cfg.AccountHome] = c
	}
	return c
}

func limitsCacheForSessionHome(sessionHome string) (*limitsCache, string) {
	limitsState.Lock()
	defer limitsState.Unlock()
	if sessionHome == "" {
		c := limitsState.byHome[""]
		if c == nil {
			return nil, ""
		}
		return c, ""
	}
	for home, c := range limitsState.byHome {
		if home != "" && c.sessionHome == sessionHome {
			return c, home
		}
	}
	return nil, ""
}

func InvalidateLimits() {
	limitsState.Lock()
	limitsState.byHome = map[string]*limitsCache{}
	limitsState.Unlock()
}

// PeekLimits returns already-cached limits without starting a refresh so account
// listing never spawns an agy process per account.
func PeekLimits(cfg config.Config) (*Limits, time.Time) {
	limits, fetchedAt, _ := PeekLimitsState(cfg)
	return limits, fetchedAt
}

// PeekLimitsState returns already-cached limits and the last fetch error without
// starting a refresh.
func PeekLimitsState(cfg config.Config) (*Limits, time.Time, error) {
	c := limitsCacheFor(cfg)
	c.Lock()
	defer c.Unlock()
	if c.binaryPath != cfg.BinaryPath {
		return nil, time.Time{}, nil
	}
	return c.limits, c.fetchedAt, c.lastErr
}

// MarkLimitsStale forces the next lookup to refresh, e.g. after agy reports a quota error.
func MarkLimitsStale() {
	limitsState.Lock()
	defer limitsState.Unlock()
	for _, c := range limitsState.byHome {
		c.Lock()
		c.stale = true
		c.invalidated = true
		c.invalidationSeq++
		c.Unlock()
	}
}

func MarkAccountLimitsStale(cfg config.Config) {
	c := limitsCacheFor(cfg)
	c.Lock()
	c.stale = true
	c.invalidated = true
	c.invalidationSeq++
	c.Unlock()
}

const terminalUsageErrorBackoff = 15 * time.Minute

func isTerminalUsageError(err error) bool {
	if err == nil {
		return false
	}
	pe := pluginabi.AsError(err)
	if pe == nil {
		return false
	}
	switch pe.Code {
	case ErrorCodeTOSViolation, ErrorCodeTOSDisabled, ErrorCodeVerificationRequired, "agy_permission_denied":
		return true
	default:
		return false
	}
}

// skipBackgroundRefreshLocked avoids re-running short-lived agy usage probes
// for accounts that are already cooling down, backed off on a terminal account
// error, or known exhausted across all quota groups until reset. Explicit
// invalidations (stale/invalidated) and binary changes always refresh.
func (c *limitsCache) skipBackgroundRefreshLocked(cfg config.Config, now time.Time) bool {
	if c.stale || c.invalidated || c.binaryPath != cfg.BinaryPath || c.fetchedAt.IsZero() {
		return false
	}
	if AccountCoolingError(cfg) != nil {
		return true
	}
	if c.lastErr != nil && isTerminalUsageError(c.lastErr) && now.Sub(c.fetchedAt) < terminalUsageErrorBackoff {
		return true
	}
	if c.limits != nil && c.lastErr == nil && c.limits.AllGroupsExhausted(now) {
		return true
	}
	return false
}

func (c *limitsCache) needsRefreshLocked(cfg config.Config) bool {
	return c.stale || c.invalidated || c.binaryPath != cfg.BinaryPath || time.Since(c.fetchedAt) >= limitsRefreshInterval(cfg)
}

func (c *limitsCache) hasFreshLimitsLocked(cfg config.Config, now time.Time) bool {
	return c.limits != nil && c.lastErr == nil && !c.stale && !c.invalidated && !c.fetchedAt.IsZero() &&
		c.binaryPath == cfg.BinaryPath && now.Sub(c.fetchedAt) < limitsRefreshInterval(cfg)
}

func (c *limitsCache) store(cfg config.Config, limits Limits, err error) {
	c.Lock()
	defer c.Unlock()
	now := time.Now()
	binaryChanged := c.binaryPath != cfg.BinaryPath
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

func (c *limitsCache) startFlight(ctx context.Context, cfg config.Config) <-chan singleflight.Result {
	return c.flight.DoChan(cfg.BinaryPath, func() (any, error) {
		c.Lock()
		probeSeq := c.invalidationSeq
		// Consume the stale flag at launch, not completion: a generation error
		// during the probe requires another snapshot.
		c.stale = false
		c.Unlock()
		limits, err := fetchLimitsWithContext(ctx, cfg)
		if err != nil && pluginabi.ContextErr(ctx) != nil {
			// Preserve cached/stale state when the caller canceled rather than caching a failure.
			c.Lock()
			c.stale = true
			c.Unlock()
			return limitsFetchResult{err: err, canceled: true}, nil
		}
		c.store(cfg, limits, err)
		c.Lock()
		c.invalidated = c.invalidationSeq != probeSeq
		c.Unlock()
		return limitsFetchResult{err: err}, nil
	})
}

// CurrentLimits returns the cached limits, refreshing synchronously when they are stale.
func CurrentLimits(cfg config.Config) (*Limits, time.Time, error) {
	return CurrentLimitsContext(context.Background(), cfg)
}

func CurrentLimitsContext(ctx context.Context, cfg config.Config) (*Limits, time.Time, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	c := limitsCacheFor(cfg)
	for {
		c.Lock()
		if !c.needsRefreshLocked(cfg) {
			limits, fetchedAt, lastErr := c.limits, c.fetchedAt, c.lastErr
			c.Unlock()
			return limits, fetchedAt, lastErr
		}
		if ctxErr := pluginabi.ContextErr(ctx); ctxErr != nil {
			c.Unlock()
			return nil, time.Time{}, ClassifyError(ctxErr, "")
		}
		c.Unlock()

		ch := c.startFlight(ctx, cfg)
		select {
		case sfRes := <-ch:
			res := sfRes.Val.(limitsFetchResult)
			if res.canceled {
				if pluginabi.ContextErr(ctx) == nil {
					continue
				}
				return nil, time.Time{}, res.err
			}
			c.Lock()
			limits, fetchedAt, lastErr := c.limits, c.fetchedAt, c.lastErr
			c.Unlock()
			return limits, fetchedAt, lastErr
		case <-ctx.Done():
			return nil, time.Time{}, ClassifyError(pluginabi.ContextErr(ctx), "")
		}
	}
}

// CachedLimits never blocks on agy: it returns what is cached and refreshes in the background.
func CachedLimits(cfg config.Config) *Limits {
	c := limitsCacheFor(cfg)
	c.Lock()
	needs := c.needsRefreshLocked(cfg) && !c.skipBackgroundRefreshLocked(cfg, time.Now())
	var cached *Limits
	if c.binaryPath == cfg.BinaryPath {
		cached = c.limits
	}
	c.Unlock()
	if needs {
		_ = c.startFlight(context.Background(), cfg)
	}
	return cached
}

// lookupLimits waits up to wait for a shared probe. Management waits via the
// context-aware path, headers never wait, and enforcement has one time budget
// even when a concurrent invalidation requires a second probe.
func lookupLimits(cfg config.Config, wait time.Duration) (*Limits, time.Time, error) {
	c := limitsCacheFor(cfg)
	var timeout <-chan time.Time
	c.Lock()
	defer c.Unlock()
	// Only a cold or invalidated cache is worth blocking for. A snapshot that
	// merely aged past the refresh interval is served while it refreshes.
	if wait > 0 && c.limits != nil && !c.stale && !c.invalidated && c.binaryPath == cfg.BinaryPath {
		wait = 0
	}
refresh:
	for attempts := 0; attempts < 2 && (c.stale || c.invalidated || c.binaryPath != cfg.BinaryPath || time.Since(c.fetchedAt) >= limitsRefreshInterval(cfg)); attempts++ {
		if wait == 0 && c.skipBackgroundRefreshLocked(cfg, time.Now()) {
			break
		}
		done := c.startFlight(context.Background(), cfg)
		if wait == 0 {
			break
		}
		if timeout == nil {
			timeout = time.After(wait)
		}
		c.Unlock()
		select {
		case <-done:
			c.Lock()
		case <-timeout:
			c.Lock()
			break refresh
		}
	}
	if c.binaryPath != cfg.BinaryPath {
		return nil, time.Time{}, nil
	}
	return c.limits, c.fetchedAt, c.lastErr
}

const staleLimitsWait = 2 * time.Second

func refreshLimitsBounded(cfg config.Config, maxWait time.Duration) *Limits {
	c := limitsCacheFor(cfg)
	deadline := time.Now().Add(maxWait)
	for {
		c.Lock()
		needs := c.needsRefreshLocked(cfg)
		var cached *Limits
		if c.binaryPath == cfg.BinaryPath {
			cached = c.limits
		}
		c.Unlock()
		if !needs {
			return cached
		}
		ch := c.startFlight(context.Background(), cfg)
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return cached
		}
		timer := time.NewTimer(remaining)
		select {
		case sfRes := <-ch:
			timer.Stop()
			if res, ok := sfRes.Val.(limitsFetchResult); ok && res.canceled {
				continue
			}
		case <-timer.C:
			return cached
		}
		c.Lock()
		if c.binaryPath == cfg.BinaryPath {
			cached = c.limits
		} else {
			cached = nil
		}
		c.Unlock()
		return cached
	}
}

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

// LimitMeasurements returns structured quota remaining fractions for the
// requested model's limit group from the already-cached limits snapshot (no
// blocking agy call). Explicit zeros are preserved.
func LimitMeasurements(cfg config.Config, nativeModel string) []pluginabi.UsageMeasurement {
	if !cfg.LimitsTracking {
		return nil
	}
	group := CachedLimits(cfg).GroupForModel(nativeModel)
	if group == nil {
		return nil
	}
	var out []pluginabi.UsageMeasurement
	seen := map[string]bool{}
	for _, b := range group.Buckets {
		if b.Disabled || b.RemainingFraction == nil {
			continue
		}
		val := *b.RemainingFraction
		if math.IsNaN(val) || math.IsInf(val, 0) {
			continue
		}
		label := AntigravityQuotaWindowLabel(b.Window, b.Name)
		if label == "" || seen[label] {
			continue
		}
		seen[label] = true
		out = append(out, pluginabi.UsageMeasurement{
			Name:  "quota_remaining_" + label,
			Value: pluginabi.Float64Ptr(val),
			Unit:  "fraction",
		})
	}
	return out
}

// StagedPromptMeasurements returns a staged_prompt_bytes measurement when an
// oversized prompt was staged to disk.
func StagedPromptMeasurements(stagedBytes int) []pluginabi.UsageMeasurement {
	if stagedBytes <= 0 {
		return nil
	}
	return []pluginabi.UsageMeasurement{{
		Name:  "staged_prompt_bytes",
		Value: pluginabi.Float64Ptr(float64(stagedBytes)),
		Unit:  "bytes",
	}}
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
				Window:            agytypes.NonEmpty(b.Window, b.ID),
				RemainingFraction: remaining,
				ResetTime:         b.ResetTime,
				Description:       agytypes.NonEmpty(b.Description, b.Name),
			})
		}
		out.Groups = append(out.Groups, group)
	}
	return out
}
