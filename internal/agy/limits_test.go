package agy

import (
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

const usageFixture = `{"conversation_id":"","status":"SUCCESS","response":"...","duration_seconds":0,"num_turns":0,"usage":{"input_tokens":0,"output_tokens":0,"thinking_tokens":0,"cache_read_tokens":0,"total_tokens":0},"command":{"name":"usage","data":{"description":"Within each group, models share a weekly limit and a 5-hour limit.","groups":[{"name":"Gemini Models","description":"Models within this group: Gemini 3.8 Flash, Gemini 4 Hydrogen (XHigh)","buckets":[{"id":"gemini-weekly","name":"Weekly Limit Remaining","description":"You have used some of your weekly limit.","window":"weekly","remaining_fraction":0.925955057144165,"reset_time":"2099-11-21T06:20:27Z"},{"id":"gemini-5h","name":"Five Hour Limit Remaining","window":"5h","remaining_fraction":0.9974474906921387,"reset_time":"2099-11-15T19:16:01Z"}]},{"name":"Claude and GPT models","description":"Models within this group: Claude Sonnet 4.6, Claude Opus 4.6, GPT-OSS 120B","buckets":[{"id":"3p-weekly","name":"Weekly Limit Remaining","window":"weekly","remaining_fraction":0,"reset_time":"2099-11-19T02:31:24Z"},{"id":"3p-5h","name":"Five Hour Limit Remaining","window":"5h","disabled":true,"remaining_fraction":1}]}]}}}`

func fixtureLimits(t *testing.T) Limits {
	t.Helper()
	limits, err := ParseUsageOutput([]byte(usageFixture))
	if err != nil {
		t.Fatalf("ParseUsageOutput: %v", err)
	}
	return limits
}

func stubLimits(t *testing.T, limits Limits, err error) *int {
	t.Helper()
	calls := 0
	prev := FetchLimitsFunc
	FetchLimitsFunc = func(config.Config) (Limits, error) {
		calls++
		return limits, err
	}
	InvalidateLimits()
	t.Cleanup(func() {
		FetchLimitsFunc = prev
		InvalidateLimits()
	})
	return &calls
}

func TestParseAgyUsageOutput(t *testing.T) {
	limits := fixtureLimits(t)
	if len(limits.Groups) != 2 || len(limits.Groups[1].Buckets) != 2 {
		t.Fatalf("unexpected groups: %#v", limits.Groups)
	}
	if _, err := ParseUsageOutput([]byte(`{"status":"ERROR","error":"boom"}`)); err == nil {
		t.Fatal("expected error for failed usage command")
	}
}

func TestGroupForModel(t *testing.T) {
	limits := fixtureLimits(t)
	tests := map[string]string{
		"gemini-3.8-flash-high":    "Gemini Models",
		"gemini-3.8-flash":         "Gemini Models",
		"gemini-4-hydrogen-xhigh":  "Gemini Models",
		"gemini-4-hydrogen-max":    "Gemini Models",
		"gemini-4-hydrogen":        "Gemini Models",
		"claude-sonnet-4-6":        "Claude and GPT models",
		"claude-opus-4-6-thinking": "Claude and GPT models",
		"gpt-oss-120b-medium":      "Claude and GPT models",
	}
	for model, want := range tests {
		group := limits.GroupForModel(model)
		if group == nil || group.Name != want {
			t.Errorf("GroupForModel(%q) = %v, want %q", model, group, want)
		}
	}
	if group := limits.GroupForModel(""); group != nil {
		t.Errorf("default model should not map to a group, got %q", group.Name)
	}
	if group := limits.GroupForModel("gemini-3.80-pro"); group != nil {
		t.Errorf("prefix match must respect slug boundaries, got %q", group.Name)
	}
}

func TestGeminiQuotaAliases(t *testing.T) {
	limits := fixtureLimits(t)
	group := limits.GroupForModel("gemini-3.8-flash")
	if group == nil {
		t.Fatal("missing Gemini fixture group")
	}
	group.Description = "Models within this group: Gemini Neon, Gemini Carbon, Gemini Helium, Gemini Hydrogen, Orchestrator (Neon), Orchestrator (Carbon)"
	stubLimits(t, limits, nil)
	cfg := config.Default()
	_, _, _ = CurrentLimits(cfg)
	for _, model := range []string{
		"gemini-4-neon", "gemini-4-neon-high", "gemini-4-carbon-tiered", "gemini-helium", "gemini-4-hydrogen-xhigh",
		"gemini-pro-orchestrator-neon", "gemini-pro-orchestrator-carbon",
	} {
		h := LimitHeaders(cfg, model)
		if h.Get("X-Antigravity-Quota-5h-Remaining-Fraction") == "" || h.Get("X-Antigravity-Quota-7d-Reset") == "" {
			t.Errorf("%s: missing quota headers: %v", model, h)
		}
	}
	for _, model := range []string{"gemini-5-neon", "gemini-4-neon-preview", "gemini-pro-orchestrator-argon"} {
		if limits.GroupForModel(model) != nil {
			t.Errorf("unexpected quota match for %s", model)
		}
	}
	limits.Groups = append(limits.Groups, LimitGroup{Description: "Models within this group: Gemini 4 Neon"})
	if limits.GroupForModel("gemini-4-neon") != nil {
		t.Fatal("ambiguous alias must not select a quota group")
	}
}

func TestBucketExhausted(t *testing.T) {
	limits := fixtureLimits(t)
	now := time.Now()
	weekly, fiveHour := limits.Groups[1].Buckets[0], limits.Groups[1].Buckets[1]
	if !weekly.Exhausted(now) {
		t.Fatal("0% weekly bucket should be exhausted")
	}
	if fiveHour.Exhausted(now) {
		t.Fatal("disabled bucket must never count as exhausted")
	}
	if weekly.Exhausted(time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatal("bucket past its reset time must not count as exhausted")
	}
}

func TestCheckModelLimitsEnforcement(t *testing.T) {
	stubLimits(t, fixtureLimits(t), nil)
	cfg := config.Default()
	if _, _, err := CurrentLimits(cfg); err != nil {
		t.Fatalf("CurrentLimits: %v", err)
	}

	if err := CheckModelLimits(cfg, "claude-sonnet-4-6"); err != nil {
		t.Fatalf("enforcement is opt-in, got %v", err)
	}
	cfg.EnforceLimits = true
	err := CheckModelLimits(cfg, "claude-sonnet-4-6")
	pe := pluginabi.AsError(err)
	if err == nil || pe.HTTPStatus != http.StatusTooManyRequests || !pe.Retryable || pe.Code != "agy_quota_exhausted" {
		t.Fatalf("expected retryable 429, got %#v", pe)
	}
	if pe.RetryAfterSeconds <= 0 {
		t.Fatalf("expected retry-after until the bucket resets, got %d", pe.RetryAfterSeconds)
	}
	if !strings.Contains(pe.Message, "Claude and GPT models") || !strings.Contains(pe.Message, "2099-11-19T02:31:24Z") || !strings.Contains(pe.Message, "weekly limit for") {
		t.Fatalf("message should name the group and reset time: %q", pe.Message)
	}
	if err := CheckModelLimits(cfg, "gemini-3.8-flash"); err != nil {
		t.Fatalf("gemini group has quota left, got %v", err)
	}
}

func TestLimitHeaders(t *testing.T) {
	stubLimits(t, fixtureLimits(t), nil)
	cfg := config.Default()
	_, _, _ = CurrentLimits(cfg)

	h := LimitHeaders(cfg, "gemini-3.8-flash-low")
	if h.Get("X-AGY-Limit-Group") != "Gemini Models" {
		t.Fatalf("unexpected headers: %#v", h)
	}
	if h.Get("X-AGY-Limit-Weekly-Remaining") != "92.6%" || h.Get("X-AGY-Limit-5h-Remaining") != "99.7%" {
		t.Fatalf("unexpected remaining headers: %#v", h)
	}
	if h.Get("X-AGY-Limit-Weekly-Reset") != "2099-11-21T06:20:27Z" {
		t.Fatalf("unexpected reset header: %#v", h)
	}
	if h.Get("X-Antigravity-Quota-7d-Remaining-Fraction") != "0.925955057144165" || h.Get("X-Antigravity-Quota-7d-Reset") != "4098925227" {
		t.Fatalf("unexpected 7d quota headers: %#v", h)
	}
	if h.Get("X-Antigravity-Quota-5h-Remaining-Fraction") != "0.9974474906921387" || h.Get("X-Antigravity-Quota-5h-Reset") != "4098453361" {
		t.Fatalf("unexpected 5h quota headers: %#v", h)
	}

	claude := LimitHeaders(cfg, "claude-sonnet-4-6")
	if got := claude.Get("X-AGY-Limit-5h-Remaining"); got != "disabled" {
		t.Fatalf("disabled bucket header = %q", got)
	}
	if got := claude.Get("X-Antigravity-Quota-5h-Remaining-Fraction"); got != "" {
		t.Fatalf("disabled bucket must not emit quota fraction, got %q", got)
	}
	if claude.Get("X-Antigravity-Quota-7d-Remaining-Fraction") != "0" || claude.Get("X-Antigravity-Quota-7d-Reset") != "4098738684" {
		t.Fatalf("unexpected claude 7d quota headers: %#v", claude)
	}

	if got := AntigravityQuotaWindowLabel("", "Five Hour Limit Remaining"); got != "5h" {
		t.Fatalf("displayName 5h = %q", got)
	}
	if got := AntigravityQuotaWindowLabel("daily", ""); got != "1d" {
		t.Fatalf("daily = %q", got)
	}
	if got := AntigravityQuotaWindowLabel("monthly", "Monthly"); got != "" {
		t.Fatalf("unsupported window = %q", got)
	}

	cfg.LimitsTracking = false
	if h := LimitHeaders(cfg, "gemini-3.8-flash"); h != nil {
		t.Fatalf("tracking disabled should emit no headers: %#v", h)
	}
}

func TestLimitsCacheRefresh(t *testing.T) {
	calls := stubLimits(t, fixtureLimits(t), nil)
	cfg := config.Default()
	_, _, _ = CurrentLimits(cfg)
	_, _, _ = CurrentLimits(cfg)
	if *calls != 1 {
		t.Fatalf("fresh cache should not refetch, calls = %d", *calls)
	}
	MarkLimitsStale()
	_, _, _ = CurrentLimits(cfg)
	if *calls != 2 {
		t.Fatalf("stale cache should refetch, calls = %d", *calls)
	}
}

func TestQuotaFetchFromLimits(t *testing.T) {
	limits := fixtureLimits(t)
	out := QuotaFetchFromLimits(&limits)
	if len(out.Groups) != 2 || out.Groups[1].DisplayName != "Claude and GPT models" {
		t.Fatalf("unexpected groups: %#v", out.Groups)
	}
	if b := out.Groups[1].Buckets[0]; b.Window != "weekly" || b.RemainingFraction != 0 {
		t.Fatalf("unexpected weekly bucket: %#v", b)
	}
	if b := out.Groups[1].Buckets[1]; b.RemainingFraction != 1 {
		t.Fatalf("disabled bucket should report full remaining: %#v", b)
	}
}

func TestClassifyAgyErrorStructured(t *testing.T) {
	stderr := "error: Individual quota reached. Resets in 84h11m49s.\n" +
		`AGY_ERROR: {"short_error":"RESOURCE_EXHAUSTED (code 429): Individual quota reached.","status":"RESOURCE_EXHAUSTED","error_code":429,"code_kind":"http","retryable":true}` + "\n"
	pe := pluginabi.AsError(ClassifyError(errors.New("Individual quota reached. Resets in 84h11m49s."), stderr))
	if pe.Code != "agy_rate_limit" || pe.HTTPStatus != http.StatusTooManyRequests || !pe.Retryable {
		t.Fatalf("unexpected error: %#v", pe)
	}
	if pe.RetryAfterSeconds != 84*3600+11*60+49 {
		t.Fatalf("expected retry-after 303109s from error text, got %d", pe.RetryAfterSeconds)
	}
	if strings.Contains(pe.Message, "AGY_ERROR") {
		t.Fatalf("structured line leaked into message: %q", pe.Message)
	}
	if strings.Count(pe.Message, "Individual quota reached") != 1 {
		t.Fatalf("duplicated message: %q", pe.Message)
	}

	timeout := `AGY_ERROR: {"short_error":"print timeout after 30s","status":"DEADLINE_EXCEEDED","retryable":false,"reason":"print_timeout"}`
	if pe := pluginabi.AsError(ClassifyError(errors.New("print timeout after 30s"), timeout)); pe.HTTPStatus != http.StatusGatewayTimeout {
		t.Fatalf("timeout status = %d", pe.HTTPStatus)
	}
}

func TestClassifyAgyErrorUnknownModel(t *testing.T) {
	msg := `invalid model selection (--model "nope" --effort ""): model nope is not recognized as a known model or custom model in settings`
	if pe := pluginabi.AsError(ClassifyError(errors.New(msg), "")); pe.HTTPStatus != http.StatusNotFound {
		t.Fatalf("unknown model status = %d (%s)", pe.HTTPStatus, pe.Code)
	}
}

func TestClassifyAgyErrorExtractsRetryAfter(t *testing.T) {
	pe := pluginabi.AsError(ClassifyError(errors.New("You have exhausted your capacity on this model. Your limit will reset after 4h59m10s."), ""))
	if pe.Code != "agy_rate_limit" || pe.HTTPStatus != http.StatusTooManyRequests || !pe.Retryable {
		t.Fatalf("capacity exhausted = %#v", pe)
	}
	if pe.RetryAfterSeconds != 4*3600+59*60+10 {
		t.Fatalf("RetryAfterSeconds = %d, want %d", pe.RetryAfterSeconds, 4*3600+59*60+10)
	}

	resetAt := time.Now().Add(5 * time.Hour).UTC().Truncate(time.Second)
	peTS := pluginabi.AsError(ClassifyError(errors.New("Model capacity exhausted; resets at "+resetAt.Format(time.RFC3339)), ""))
	if peTS.HTTPStatus != http.StatusTooManyRequests || peTS.RetryAfterSeconds <= 0 {
		t.Fatalf("expected 429 with positive retry-after from timestamp, got %#v", peTS)
	}

	// Context/token limit errors must never be misclassified as 429 rate limits.
	peCtx := pluginabi.AsError(ClassifyError(errors.New("context token limit exceeded"), ""))
	if peCtx.HTTPStatus == http.StatusTooManyRequests {
		t.Fatalf("context limit misclassified as 429: %#v", peCtx)
	}
}

func TestHandleExecutionErrorEnriches5hFromUsageAndEnforcesGroup(t *testing.T) {
	reset5h := time.Now().Add(4*time.Hour + 45*time.Minute).UTC().Format(time.RFC3339)
	initial := Limits{
		Groups: []LimitGroup{{
			Name:        "Gemini Models",
			Description: "Models within this group: Gemini 3.8 Flash, Gemini 4 Hydrogen (XHigh)",
			Buckets: []LimitBucket{
				{ID: "gemini-5h", Window: "5h", RemainingFraction: float64Ptr(0.1), ResetTime: reset5h},
			},
		}},
	}
	exhausted := Limits{
		Groups: []LimitGroup{{
			Name:        "Gemini Models",
			Description: "Models within this group: Gemini 3.8 Flash, Gemini 4 Hydrogen (XHigh)",
			Buckets: []LimitBucket{
				{ID: "gemini-5h", Window: "5h", RemainingFraction: float64Ptr(0), ResetTime: reset5h},
			},
		}},
	}

	step := 0
	prev := FetchLimitsFunc
	FetchLimitsFunc = func(config.Config) (Limits, error) {
		step++
		if step == 1 {
			return initial, nil
		}
		return exhausted, nil
	}
	InvalidateLimits()
	t.Cleanup(func() {
		FetchLimitsFunc = prev
		InvalidateLimits()
	})

	cfg := config.Default()
	cfg.EnforceLimits = true
	cfg.AccountHome = "/tmp/acct-5h"
	_, _, _ = CurrentLimits(cfg)

	// Error without duration in msg should refresh /usage and pick up 5h reset_time.
	err := HandleExecutionError(cfg, "gemini-4-hydrogen", pluginabi.NewRetryableError("agy_rate_limit", "RESOURCE_EXHAUSTED", http.StatusTooManyRequests))
	pe := pluginabi.AsError(err)
	if pe.RetryAfterSeconds < 4*3600 {
		t.Fatalf("expected ~5h RetryAfterSeconds, got %d", pe.RetryAfterSeconds)
	}
	if !strings.Contains(pe.Message, "You've hit your limit · resets ") || !strings.Contains(pe.Message, "(UTC)") || !strings.Contains(pe.Message, "(reset after 4h") {
		t.Fatalf("expected standardized reset message, got %q", pe.Message)
	}

	// Another model in the same group is immediately blocked by CheckModelLimits.
	blocked := pluginabi.AsError(CheckModelLimits(cfg, "gemini-3.8-flash"))
	if blocked.HTTPStatus != http.StatusTooManyRequests || blocked.Code != "agy_quota_exhausted" || blocked.RetryAfterSeconds < 4*3600 {
		t.Fatalf("expected sibling model to inherit 5h cooldown, got %#v", blocked)
	}
}

func TestHandleExecutionErrorRecordsRuntime5hWhenUsageLagging(t *testing.T) {
	lagging := Limits{
		Groups: []LimitGroup{{
			Name:        "Claude + GPT models",
			Description: "Models within this group: Claude Sonnet 4.6, Claude Opus 4.6",
			Buckets: []LimitBucket{
				{ID: "3p-5h", Window: "5h", Disabled: true, RemainingFraction: float64Ptr(1)},
			},
		}},
	}
	stubLimits(t, lagging, nil)
	cfg := config.Default()
	cfg.EnforceLimits = true
	cfg.AccountHome = "/tmp/acct-lagging"
	_, _, _ = CurrentLimits(cfg)

	orig := ClassifyError(errors.New("Individual quota reached. Resets in 4h55m0s."), "")
	pe := pluginabi.AsError(HandleExecutionError(cfg, "claude-sonnet-4-6", orig))
	if pe.RetryAfterSeconds != 4*3600+55*60 {
		t.Fatalf("RetryAfterSeconds = %d", pe.RetryAfterSeconds)
	}

	if !strings.Contains(pe.Message, "You've hit your limit · resets ") || !strings.Contains(pe.Message, "(reset after 4h55m0s)") {
		t.Fatalf("expected runtime 429 message to carry standardized reset phrasing, got %q", pe.Message)
	}

	blocked := pluginabi.AsError(CheckModelLimits(cfg, "claude-opus-4-6-thinking"))
	if blocked.HTTPStatus != http.StatusTooManyRequests || blocked.Code != "agy_quota_exhausted" || blocked.RetryAfterSeconds <= 4*3600 {
		t.Fatalf("expected runtime 5h cooldown for sibling model, got %#v", blocked)
	}
}

func TestConcurrentCurrentLimitsShareOneFetch(t *testing.T) {
	var calls atomic.Int32
	prev := FetchLimitsFunc
	limits := fixtureLimits(t)
	FetchLimitsFunc = func(config.Config) (Limits, error) {
		calls.Add(1)
		time.Sleep(50 * time.Millisecond)
		return limits, nil
	}
	InvalidateLimits()
	t.Cleanup(func() {
		FetchLimitsFunc = prev
		InvalidateLimits()
	})

	cfg := config.Default()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, _, err := CurrentLimits(cfg)
			if err != nil || got == nil || len(got.Groups) != 2 {
				t.Errorf("CurrentLimits = (%#v, %v)", got, err)
			}
		}()
	}
	wg.Wait()
	if got := calls.Load(); got != 1 {
		t.Fatalf("FetchLimitsFunc ran %d times for 8 concurrent callers, want 1", got)
	}
}

func TestCachedExhaustedModelError(t *testing.T) {
	calls := stubLimits(t, fixtureLimits(t), nil)
	homeA := t.TempDir()
	homeB := t.TempDir()
	cfgA := config.Default()
	cfgA.AccountHome = homeA
	cfgB := config.Default()
	cfgB.AccountHome = homeB

	// Empty cache must never trigger /usage.
	if pe := CachedExhaustedModelError(cfgA, config.SessionHome(homeA), "agy/claude-sonnet-4-6"); pe != nil {
		t.Fatalf("empty cache must return nil, got %#v", pe)
	}
	if *calls != 0 {
		t.Fatalf("CachedExhaustedModelError triggered FetchLimitsFunc %d times", *calls)
	}

	// Populate homeA and default process HOME caches, leaving homeB uncached.
	if _, _, err := CurrentLimits(cfgA); err != nil {
		t.Fatalf("CurrentLimits(cfgA): %v", err)
	}
	if _, _, err := CurrentLimits(config.Default()); err != nil {
		t.Fatalf("CurrentLimits(default): %v", err)
	}
	callsAfterWarm := *calls

	if pe := CachedExhaustedModelError(config.Default(), config.SessionHome(homeA), "agy/claude-sonnet-4-6(high)"); pe == nil || pe.HTTPStatus != http.StatusTooManyRequests || pe.Code != "agy_quota_exhausted" || pe.RetryAfterSeconds <= 0 {
		t.Fatalf("expected 429 for exhausted cached group, got %#v", pe)
	}
	if pe := CachedExhaustedModelError(config.Default(), "", "agy/claude-opus-4-6-thinking"); pe == nil || pe.HTTPStatus != http.StatusTooManyRequests {
		t.Fatalf("expected 429 for exhausted default HOME cache, got %#v", pe)
	}
	if pe := CachedExhaustedModelError(config.Default(), config.SessionHome(homeA), "agy/gemini-3.8-flash"); pe != nil {
		t.Fatalf("non-exhausted group must return nil, got %#v", pe)
	}
	if pe := CachedExhaustedModelError(config.Default(), config.SessionHome(homeB), "agy/claude-sonnet-4-6"); pe != nil {
		t.Fatalf("uncached homeB must return nil, got %#v", pe)
	}

	// Expired or stale /usage cache must not be used for bucket exhaustion.
	cA := limitsCacheFor(cfgA)
	cA.Lock()
	cA.fetchedAt = time.Now().Add(-2 * time.Minute)
	cA.Unlock()
	if pe := CachedExhaustedModelError(config.Default(), config.SessionHome(homeA), "agy/claude-sonnet-4-6"); pe != nil {
		t.Fatalf("expired /usage cache must return nil, got %#v", pe)
	}

	// Failed refresh must not keep treating an older snapshot as fresh.
	cA.Lock()
	cA.fetchedAt = time.Now()
	cA.lastErr = errors.New("usage failed")
	cA.Unlock()
	if pe := CachedExhaustedModelError(config.Default(), config.SessionHome(homeA), "agy/claude-sonnet-4-6"); pe != nil {
		t.Fatalf("failed /usage cache must return nil, got %#v", pe)
	}

	// Stale /usage + unexpired runtime exhaustion must still exclude the group without fetching.
	cA.Lock()
	cA.lastErr = nil
	cA.Unlock()
	MarkAccountLimitsStale(cfgA)
	orig := ClassifyError(errors.New("Individual quota reached. Resets in 4h55m0s."), "")
	_ = HandleExecutionError(cfgA, "gemini-3.8-flash", orig)
	if pe := CachedExhaustedModelError(config.Default(), config.SessionHome(homeA), "agy/gemini-4-hydrogen"); pe == nil || pe.HTTPStatus != http.StatusTooManyRequests || pe.RetryAfterSeconds <= 4*3600 {
		t.Fatalf("expected runtime group exhaustion while stale, got %#v", pe)
	}

	disabledCfg := config.Default()
	disabledCfg.LimitsTracking = false
	if pe := CachedExhaustedModelError(disabledCfg, config.SessionHome(homeA), "agy/gemini-4-hydrogen"); pe != nil {
		t.Fatalf("limits_tracking=false must return nil, got %#v", pe)
	}
	if *calls != callsAfterWarm {
		t.Fatalf("CachedExhaustedModelError started /usage %d extra times", *calls-callsAfterWarm)
	}
}

func TestLimitAndStagedPromptMeasurements(t *testing.T) {
	stubLimits(t, fixtureLimits(t), nil)
	cfg := config.Default()
	if _, _, err := CurrentLimits(cfg); err != nil {
		t.Fatalf("CurrentLimits: %v", err)
	}

	gemini := LimitMeasurements(cfg, "gemini-3.8-flash")
	if len(gemini) != 2 {
		t.Fatalf("gemini measurements = %#v, want 2", gemini)
	}
	if gemini[0].Name != "quota_remaining_7d" || gemini[0].Unit != "fraction" || gemini[0].Value == nil || *gemini[0].Value <= 0.9 {
		t.Fatalf("gemini[0] = %#v", gemini[0])
	}
	if gemini[1].Name != "quota_remaining_5h" || gemini[1].Unit != "fraction" || gemini[1].Value == nil || *gemini[1].Value <= 0.99 {
		t.Fatalf("gemini[1] = %#v", gemini[1])
	}

	// Claude group has explicit 0 on weekly and disabled on 5h: zero preserved, disabled omitted.
	claude := LimitMeasurements(cfg, "claude-sonnet-4-6")
	if len(claude) != 1 || claude[0].Name != "quota_remaining_7d" || claude[0].Value == nil || *claude[0].Value != 0 || claude[0].Unit != "fraction" {
		t.Fatalf("claude measurements = %#v, want explicit 0 on quota_remaining_7d only", claude)
	}

	disabledCfg := cfg
	disabledCfg.LimitsTracking = false
	if got := LimitMeasurements(disabledCfg, "gemini-3.8-flash"); len(got) != 0 {
		t.Fatalf("limits_tracking=false measurements = %#v, want empty", got)
	}

	if got := StagedPromptMeasurements(0); len(got) != 0 {
		t.Fatalf("StagedPromptMeasurements(0) = %#v, want empty", got)
	}
	staged := StagedPromptMeasurements(163840)
	if len(staged) != 1 || staged[0].Name != "staged_prompt_bytes" || staged[0].Unit != "bytes" || staged[0].Value == nil || *staged[0].Value != 163840 {
		t.Fatalf("StagedPromptMeasurements(163840) = %#v", staged)
	}
}

func TestQuota429OnlyInvalidatesFailingAccountLimits(t *testing.T) {
	calls := stubLimits(t, fixtureLimits(t), nil)
	cfgA := config.Default()
	cfgA.AccountHome = "/tmp/acct-a"
	cfgB := config.Default()
	cfgB.AccountHome = "/tmp/acct-b"

	if _, _, err := CurrentLimits(cfgA); err != nil {
		t.Fatalf("CurrentLimits(A): %v", err)
	}
	if _, _, err := CurrentLimits(cfgB); err != nil {
		t.Fatalf("CurrentLimits(B): %v", err)
	}
	if *calls != 2 {
		t.Fatalf("warm calls = %d, want 2", *calls)
	}

	err := ClassifyError(errors.New("Individual quota reached. Resets in 4h55m0s."), "")
	_ = HandleExecutionError(cfgA, "gemini-4-hydrogen", err)

	if _, _, err := CurrentLimits(cfgB); err != nil {
		t.Fatalf("CurrentLimits(B) after A 429: %v", err)
	}
	if *calls != 2 {
		t.Fatalf("account B limits cache was unexpectedly invalidated, calls = %d, want 2", *calls)
	}
	if _, _, err := CurrentLimits(cfgA); err != nil {
		t.Fatalf("CurrentLimits(A) after A 429: %v", err)
	}
	if *calls != 3 {
		t.Fatalf("account A limits cache should refetch after 429, calls = %d, want 3", *calls)
	}
}

func float64Ptr(v float64) *float64 { return &v }
func TestSharedQuotaColdAndScopedRefresh(t *testing.T) {
	limits := fixtureLimits(t)
	calls := stubLimits(t, limits, nil)
	cfg := config.Default()
	cfg.EnforceLimits = true
	cfg.AccountHome = t.TempDir()
	other := cfg
	other.AccountHome = t.TempDir()
	_, _, _ = CurrentLimits(other)
	if err := CheckModelLimits(cfg, "claude-opus-4-6-thinking"); err == nil {
		t.Error("cold gate missed confirmed exhaustion")
		return
	}
	if err := CheckModelLimits(cfg, "gpt-oss-120b-high"); err == nil || *calls != 2 {
		t.Fatalf("shared bucket not reused: err=%v calls=%d", err, *calls)
	}
	ClassifyErrorForAccount(cfg, errors.New("Individual quota reached. Resets in 8h."), "")
	_, _, _ = CurrentLimits(other)
	if *calls != 2 {
		t.Fatal("generation invalidated another account")
	}
	available := fixtureLimits(t)
	available.Groups[1].Buckets[0].ResetTime = "2000-01-01T00:00:00Z"
	FetchLimitsFunc = func(config.Config) (Limits, error) { return available, nil }
	if err := CheckModelLimits(cfg, "claude-sonnet-4-6"); err != nil {
		t.Fatalf("stale exhaustion survived recovery: %v", err)
	}
	ClassifyErrorForAccount(cfg, errors.New("too many requests"), "")
	if err := CheckModelLimits(cfg, "claude-sonnet-4-6"); err != nil {
		t.Fatalf("generic rate limit became a group cooldown: %v", err)
	}
}

func TestSharedQuotaExactMembership(t *testing.T) {
	limits := fixtureLimits(t)
	limits.Groups[0].Description += ", Claude Sonnet 4.6 (High)"
	stubLimits(t, limits, nil)
	cfg := config.Default()
	cfg.EnforceLimits = true
	_, _, _ = CurrentLimits(cfg)
	for _, model := range []string{"claude-opus-4-6-preview-high", "claude-sonnet-4-6-low", "gemini-3.8-flash", ""} {
		if err := CheckModelLimits(cfg, model); err != nil {
			t.Errorf("unconfirmed or unrelated %q blocked: %v", model, err)
		}
	}
	cfg.LimitsTracking = false
	if err := CheckModelLimits(cfg, "gpt-120b"); err != nil {
		t.Fatal(err)
	}
}

func TestSharedQuotaRefreshDuringGenerationError(t *testing.T) {
	limits := fixtureLimits(t)
	stubLimits(t, limits, nil)
	cfg := config.Default()
	cfg.EnforceLimits = true
	cfg.AccountHome = t.TempDir()
	started, release := make(chan struct{}), make(chan struct{})
	calls := 0
	FetchLimitsFunc = func(c config.Config) (Limits, error) {
		if c.AccountHome != cfg.AccountHome {
			return limits, nil
		}
		calls++
		if calls == 1 {
			close(started)
			<-release
			return Limits{}, nil
		}
		return limits, nil
	}
	CachedLimits(cfg)
	<-started
	ClassifyErrorForAccount(cfg, errors.New("Individual quota reached. Resets in 1h."), "")
	close(release)
	if err := CheckModelLimits(cfg, "gpt-oss-120b-medium"); err == nil {
		t.Fatal("refresh started before generation error swallowed invalidation")
	}
	if calls != 2 {
		t.Fatalf("got %d probes, want one before and one after error", calls)
	}
}

func TestSharedQuotaBoundedColdProbe(t *testing.T) {
	limits := fixtureLimits(t)
	stubLimits(t, limits, nil)
	cfg := config.Default()
	cfg.EnforceLimits = true
	cfg.AccountHome = t.TempDir()
	release := make(chan struct{})
	FetchLimitsFunc = func(c config.Config) (Limits, error) {
		if c.AccountHome != cfg.AccountHome {
			return limits, nil
		}
		<-release
		return limits, nil
	}
	result := make(chan error, 1)
	go func() { result <- CheckModelLimits(cfg, "gpt-oss-120b-high") }()
	select {
	case err := <-result:
		if err != nil {
			t.Errorf("cold timeout: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Error("gate waited for hung usage command")
	}
	close(release)
	_, _, _ = CurrentLimits(cfg)
	if err := CheckModelLimits(cfg, "gpt-oss-120b-low"); err == nil {
		t.Fatal("late result not cached")
	}
}

func TestSharedQuotaAgedCacheDoesNotWait(t *testing.T) {
	limits := fixtureLimits(t)
	stubLimits(t, limits, nil)
	cfg := config.Default()
	cfg.EnforceLimits = true
	cfg.AccountHome = t.TempDir()
	_, _, _ = CurrentLimits(cfg)
	c := limitsCacheFor(cfg)
	c.Lock()
	c.fetchedAt = time.Now().Add(-2 * limitsRefreshInterval(cfg))
	c.Unlock()
	release := make(chan struct{})
	refreshed := make(chan struct{})
	var refreshDone sync.Once
	FetchLimitsFunc = func(cfg2 config.Config) (Limits, error) {
		if cfg2.AccountHome != cfg.AccountHome {
			return limits, nil
		}
		<-release
		refreshDone.Do(func() { close(refreshed) })
		return limits, nil
	}
	start := time.Now()
	err := CheckModelLimits(cfg, "gpt-oss-120b-high")
	if elapsed := time.Since(start); elapsed > 300*time.Millisecond {
		t.Errorf("aged cache waited %s for refresh", elapsed)
	}
	if err == nil {
		t.Error("aged cache ignored known exhaustion")
	}
	close(release)
	select {
	case <-refreshed:
	case <-time.After(2 * time.Second):
		t.Fatal("aged cache refresh did not complete")
	}
}

func TestSharedQuotaInvalidBucket(t *testing.T) {
	negative := -1.0
	for _, b := range []LimitBucket{
		{RemainingFraction: &negative, ResetTime: "2099-01-01T00:00:00Z"},
		{RemainingFraction: new(float64)},
		{RemainingFraction: new(float64), ResetTime: "bad"},
		{RemainingFraction: new(float64), ResetTime: "2099-01-01T00:00:00Z", Disabled: true},
		{ResetTime: "2099-01-01T00:00:00Z"},
	} {
		if b.Exhausted(time.Now()) {
			t.Errorf("unconfirmed exhaustion: %+v", b)
		}
	}
}

func TestSharedQuotaConcurrentStaleReaders(t *testing.T) {
	available := fixtureLimits(t)
	available.Groups[1].Buckets[0].Disabled = true
	stubLimits(t, available, nil)
	cfg := config.Default()
	cfg.EnforceLimits = true
	cfg.AccountHome = t.TempDir()
	_, _, _ = CurrentLimits(cfg)
	limits := fixtureLimits(t)
	calls := 0
	FetchLimitsFunc = func(c config.Config) (Limits, error) {
		if c.AccountHome != cfg.AccountHome {
			return limits, nil
		}
		calls++
		return limits, nil
	}
	NoteAccountCooldownFromError(cfg.AccountHome, &pluginabi.Error{Code: "agy_rate_limit", Message: "quota", HTTPStatus: 429, Retryable: true})
	results := make(chan error, 16)
	for range cap(results) {
		go func() { results <- CheckModelLimits(cfg, "gpt-oss-120b-low") }()
	}
	for range cap(results) {
		if err := <-results; err == nil {
			t.Error("stale positive quota let generation through")
		}
	}
	if calls != 1 {
		t.Errorf("got %d refreshes, want 1", calls)
	}
}

func TestRateLimitInvalidatesBothProcessHomeSnapshots(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	other := t.TempDir()
	stubLimits(t, Limits{}, nil)
	calls := map[string]int{}
	expected := map[string]bool{"": true, home: true, other: true}
	FetchLimitsFunc = func(cfg config.Config) (Limits, error) {
		if !expected[cfg.AccountHome] {
			return Limits{Description: cfg.AccountHome}, nil
		}
		calls[cfg.AccountHome]++
		return Limits{Description: cfg.AccountHome}, nil
	}
	check := func(want int) {
		t.Helper()
		for _, key := range []string{"", home, other} {
			cfg := config.Default()
			cfg.AccountHome = key
			limits, _, err := CurrentLimits(cfg)
			if err != nil || limits == nil || limits.Description != key {
				t.Fatalf("wrong snapshot for %q: %+v, %v", key, limits, err)
			}
		}
		if calls[""] != want || calls[home] != want || calls[other] != 1 {
			t.Fatalf("want %d probes per process-home scope and 1 unrelated, got %v", want, calls)
		}
	}
	check(1)
	for i, source := range []string{"", home} {
		NoteAccountCooldownFromError(source, &pluginabi.Error{Code: "agy_rate_limit", Message: "quota", HTTPStatus: 429, Retryable: true})
		check(i + 2)
	}
}

func TestBackgroundLimitsRefreshSuppressedForExhaustedCoolingAndTerminalErrors(t *testing.T) {
	InvalidateLimits()
	AccountCooldowns.Reset()
	t.Cleanup(func() {
		InvalidateLimits()
		AccountCooldowns.Reset()
	})

	future := time.Now().Add(48 * time.Hour).UTC().Format(time.RFC3339)
	zero := 0.0
	exhaustedLimits := Limits{
		Groups: []LimitGroup{{
			Name:        "Gemini",
			Description: "Models within this group: gemini-4-neon",
			Buckets:     []LimitBucket{{Window: "7d", RemainingFraction: &zero, ResetTime: future}},
		}},
	}

	var calls int
	prevFetch := FetchLimitsFunc
	FetchLimitsFunc = func(cfg config.Config) (Limits, error) {
		calls++
		return exhaustedLimits, nil
	}
	t.Cleanup(func() { FetchLimitsFunc = prevFetch })

	cfg := config.Default()
	cfg.AccountHome = t.TempDir()
	cfg.LimitsRefreshInterval = "1m"

	if _, _, err := CurrentLimits(cfg); err != nil {
		t.Fatalf("CurrentLimits: %v", err)
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1", calls)
	}

	c := limitsCacheFor(cfg)
	c.Lock()
	c.fetchedAt = time.Now().Add(-5 * time.Minute)
	c.Unlock()
	if got := CachedLimits(cfg); got == nil {
		t.Fatal("expected cached exhausted limits")
	}
	if calls != 1 {
		t.Fatalf("exhausted account triggered extra background usage probe: calls=%d", calls)
	}

	MarkAccountLimitsStale(cfg)
	if _, _, err := CurrentLimits(cfg); err != nil {
		t.Fatalf("CurrentLimits after invalidation: %v", err)
	}
	if calls != 2 {
		t.Fatalf("invalidated cache did not refresh: calls=%d", calls)
	}

	cfgErr := config.Default()
	cfgErr.AccountHome = t.TempDir()
	cfgErr.LimitsRefreshInterval = "1m"
	FetchLimitsFunc = func(cfg config.Config) (Limits, error) {
		calls++
		return Limits{}, pluginabi.NewError("agy_permission_denied", "Terms of Service", http.StatusForbidden)
	}
	_, _, _ = CurrentLimits(cfgErr)
	beforeErr := calls
	ce := limitsCacheFor(cfgErr)
	ce.Lock()
	ce.fetchedAt = time.Now().Add(-5 * time.Minute)
	ce.Unlock()
	_ = CachedLimits(cfgErr)
	if calls != beforeErr {
		t.Fatalf("terminal ToS/permission error triggered background refresh within 15m: calls=%d want %d", calls, beforeErr)
	}

	cfgCool := config.Default()
	cfgCool.AccountHome = t.TempDir()
	cfgCool.LimitsRefreshInterval = "1m"
	half := 0.5
	FetchLimitsFunc = func(cfg config.Config) (Limits, error) {
		calls++
		return Limits{Groups: []LimitGroup{{Name: "G", Buckets: []LimitBucket{{Window: "5h", RemainingFraction: &half}}}}}, nil
	}
	_, _, _ = CurrentLimits(cfgCool)
	beforeCool := calls
	AccountCooldowns.Set(cfgCool.AccountHome, 10*time.Minute, ErrorCodeLicenseUnavailable)
	cc := limitsCacheFor(cfgCool)
	cc.Lock()
	cc.fetchedAt = time.Now().Add(-5 * time.Minute)
	cc.Unlock()
	_ = CachedLimits(cfgCool)
	if calls != beforeCool {
		t.Fatalf("cooling account triggered background refresh: calls=%d want %d", calls, beforeCool)
	}
}
