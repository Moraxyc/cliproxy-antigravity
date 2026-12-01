package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

const usageFixture = `{"conversation_id":"","status":"SUCCESS","response":"...","duration_seconds":0,"num_turns":0,"usage":{"input_tokens":0,"output_tokens":0,"thinking_tokens":0,"cache_read_tokens":0,"total_tokens":0},"command":{"name":"usage","data":{"description":"Within each group, models share a weekly limit and a 5-hour limit.","groups":[{"name":"Gemini Models","description":"Models within this group: Gemini 3.8 Flash, Gemini 4 Hydrogen (XHigh)","buckets":[{"id":"gemini-weekly","name":"Weekly Limit Remaining","description":"You have used some of your weekly limit.","window":"weekly","remaining_fraction":0.925955057144165,"reset_time":"2099-11-21T06:20:27Z"},{"id":"gemini-5h","name":"Five Hour Limit Remaining","window":"5h","remaining_fraction":0.9974474906921387,"reset_time":"2099-11-15T19:16:01Z"}]},{"name":"Claude and GPT models","description":"Models within this group: Claude Sonnet 4.6, Claude Opus 4.6, GPT-OSS 120B","buckets":[{"id":"3p-weekly","name":"Weekly Limit Remaining","window":"weekly","remaining_fraction":0,"reset_time":"2099-11-19T02:31:24Z"},{"id":"3p-5h","name":"Five Hour Limit Remaining","window":"5h","disabled":true,"remaining_fraction":1}]}]}}}`

func fixtureLimits(t *testing.T) agyLimits {
	t.Helper()
	limits, err := parseAgyUsageOutput([]byte(usageFixture))
	if err != nil {
		t.Fatalf("parseAgyUsageOutput: %v", err)
	}
	return limits
}

func stubLimits(t *testing.T, limits agyLimits, err error) *int {
	t.Helper()
	calls := 0
	prev := fetchLimitsFunc
	fetchLimitsFunc = func(pluginConfig) (agyLimits, error) {
		calls++
		return limits, err
	}
	invalidateLimits()
	t.Cleanup(func() {
		fetchLimitsFunc = prev
		invalidateLimits()
	})
	return &calls
}

func TestParseAgyUsageOutput(t *testing.T) {
	limits := fixtureLimits(t)
	if len(limits.Groups) != 2 || len(limits.Groups[1].Buckets) != 2 {
		t.Fatalf("unexpected groups: %#v", limits.Groups)
	}
	if _, err := parseAgyUsageOutput([]byte(`{"status":"ERROR","error":"boom"}`)); err == nil {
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
		group := limits.groupForModel(model)
		if group == nil || group.Name != want {
			t.Errorf("groupForModel(%q) = %v, want %q", model, group, want)
		}
	}
	if group := limits.groupForModel(""); group != nil {
		t.Errorf("default model should not map to a group, got %q", group.Name)
	}
	if group := limits.groupForModel("gemini-3.80-pro"); group != nil {
		t.Errorf("prefix match must respect slug boundaries, got %q", group.Name)
	}
}

func TestBucketExhausted(t *testing.T) {
	limits := fixtureLimits(t)
	now := time.Now()
	weekly, fiveHour := limits.Groups[1].Buckets[0], limits.Groups[1].Buckets[1]
	if !weekly.exhausted(now) {
		t.Fatal("0% weekly bucket should be exhausted")
	}
	if fiveHour.exhausted(now) {
		t.Fatal("disabled bucket must never count as exhausted")
	}
	if weekly.exhausted(time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatal("bucket past its reset time must not count as exhausted")
	}
}

func TestCheckModelLimitsEnforcement(t *testing.T) {
	stubLimits(t, fixtureLimits(t), nil)
	cfg := defaultConfig()
	if _, _, err := currentLimits(cfg); err != nil {
		t.Fatalf("currentLimits: %v", err)
	}

	if err := checkModelLimits(cfg, "claude-sonnet-4-6"); err != nil {
		t.Fatalf("enforcement is opt-in, got %v", err)
	}
	cfg.EnforceLimits = true
	err := checkModelLimits(cfg, "claude-sonnet-4-6")
	pe := asPluginError(err)
	if err == nil || pe.HTTPStatus != http.StatusTooManyRequests || !pe.Retryable || pe.Code != "agy_quota_exhausted" {
		t.Fatalf("expected retryable 429, got %#v", pe)
	}
	if pe.RetryAfterSeconds <= 0 {
		t.Fatalf("expected retry-after until the bucket resets, got %d", pe.RetryAfterSeconds)
	}
	if !strings.Contains(pe.Message, "Claude and GPT models") || !strings.Contains(pe.Message, "2099-11-19T02:31:24Z") || !strings.Contains(pe.Message, "weekly limit for") {
		t.Fatalf("message should name the group and reset time: %q", pe.Message)
	}
	if err := checkModelLimits(cfg, "gemini-3.8-flash"); err != nil {
		t.Fatalf("gemini group has quota left, got %v", err)
	}
}

func TestLimitHeaders(t *testing.T) {
	stubLimits(t, fixtureLimits(t), nil)
	cfg := defaultConfig()
	_, _, _ = currentLimits(cfg)

	h := limitHeaders(cfg, "gemini-3.8-flash-low")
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

	claude := limitHeaders(cfg, "claude-sonnet-4-6")
	if got := claude.Get("X-AGY-Limit-5h-Remaining"); got != "disabled" {
		t.Fatalf("disabled bucket header = %q", got)
	}
	if got := claude.Get("X-Antigravity-Quota-5h-Remaining-Fraction"); got != "" {
		t.Fatalf("disabled bucket must not emit quota fraction, got %q", got)
	}
	if claude.Get("X-Antigravity-Quota-7d-Remaining-Fraction") != "0" || claude.Get("X-Antigravity-Quota-7d-Reset") != "4098738684" {
		t.Fatalf("unexpected claude 7d quota headers: %#v", claude)
	}

	if got := antigravityQuotaWindowLabel("", "Five Hour Limit Remaining"); got != "5h" {
		t.Fatalf("displayName 5h = %q", got)
	}
	if got := antigravityQuotaWindowLabel("daily", ""); got != "1d" {
		t.Fatalf("daily = %q", got)
	}
	if got := antigravityQuotaWindowLabel("monthly", "Monthly"); got != "" {
		t.Fatalf("unsupported window = %q", got)
	}

	cfg.LimitsTracking = false
	if h := limitHeaders(cfg, "gemini-3.8-flash"); h != nil {
		t.Fatalf("tracking disabled should emit no headers: %#v", h)
	}
}

func TestLimitsCacheRefresh(t *testing.T) {
	calls := stubLimits(t, fixtureLimits(t), nil)
	cfg := defaultConfig()
	_, _, _ = currentLimits(cfg)
	_, _, _ = currentLimits(cfg)
	if *calls != 1 {
		t.Fatalf("fresh cache should not refetch, calls = %d", *calls)
	}
	markLimitsStale()
	_, _, _ = currentLimits(cfg)
	if *calls != 2 {
		t.Fatalf("stale cache should refetch, calls = %d", *calls)
	}
}

func TestHandleManagementLimits(t *testing.T) {
	stubLimits(t, fixtureLimits(t), nil)
	resp := handleManagement(managementRequest{Method: "GET", Path: "/v0/management/agy/limits"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body=%s", resp.StatusCode, resp.Body)
	}
	var report limitsReport
	if err := json.Unmarshal(resp.Body, &report); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if report.Provider != "agy" || len(report.Groups) != 2 || report.FetchedAt == "" {
		t.Fatalf("unexpected report: %#v", report)
	}

	if resp := handleManagement(managementRequest{Method: "GET", Path: "/v0/management/agy/other"}); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown route status = %d", resp.StatusCode)
	}
}

func TestHandleManagementLimitsFetchError(t *testing.T) {
	stubLimits(t, agyLimits{}, errors.New("agy not logged in"))
	resp := handleManagement(managementRequest{Method: "GET", Path: "/agy/limits"})
	if resp.StatusCode != http.StatusBadGateway || !strings.Contains(string(resp.Body), "agy not logged in") {
		t.Fatalf("status = %d body=%s", resp.StatusCode, resp.Body)
	}
}

func TestQuotaFetchFromLimits(t *testing.T) {
	limits := fixtureLimits(t)
	out := quotaFetchFromLimits(&limits)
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
	pe := asPluginError(classifyAgyError(errors.New("Individual quota reached. Resets in 84h11m49s."), stderr))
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
	if pe := asPluginError(classifyAgyError(errors.New("print timeout after 30s"), timeout)); pe.HTTPStatus != http.StatusGatewayTimeout {
		t.Fatalf("timeout status = %d", pe.HTTPStatus)
	}
}

func TestClassifyAgyErrorUnknownModel(t *testing.T) {
	msg := `invalid model selection (--model "nope" --effort ""): model nope is not recognized as a known model or custom model in settings`
	if pe := asPluginError(classifyAgyError(errors.New(msg), "")); pe.HTTPStatus != http.StatusNotFound {
		t.Fatalf("unknown model status = %d (%s)", pe.HTTPStatus, pe.Code)
	}
}

func TestToolCallPrefixState(t *testing.T) {
	tests := map[string]toolPrefixState{
		"":                  toolPrefixPending,
		"  ":                toolPrefixPending,
		"`":                 toolPrefixPending,
		"```tool":           toolPrefixPending,
		"```tool_calls\n[":  toolPrefixMatch,
		"```json":           toolPrefixMatch,
		"\n[{":              toolPrefixMatch,
		"Hello":             toolPrefixNone,
		"```python\nprint)": toolPrefixNone,
		"```\n":             toolPrefixPending,
		"```\n[{":           toolPrefixMatch,
		"```\nhello":        toolPrefixNone,
		"```tool_call\n[":   toolPrefixMatch,
		"````tool_calls\n[": toolPrefixMatch,
		"```JSON\n[":        toolPrefixMatch,
		"``` json\n[":       toolPrefixMatch,
		"~~~tool_calls\n[":  toolPrefixMatch,
		"```\r":             toolPrefixPending,
	}
	for text, want := range tests {
		if got := toolCallPrefixState(text); got != want {
			t.Errorf("toolCallPrefixState(%q) = %v, want %v", text, got, want)
		}
	}
}

func TestParsePluginConfigLimits(t *testing.T) {
	cfg, err := parsePluginConfig([]byte("limits_tracking: false\nlimits-refresh-interval: 5m\nenforce_limits: true\n"))
	if err != nil {
		t.Fatalf("parsePluginConfig: %v", err)
	}
	if cfg.LimitsTracking || cfg.LimitsRefreshInterval != "5m" || !cfg.EnforceLimits {
		t.Fatalf("unexpected cfg: %#v", cfg)
	}
	if _, err := parsePluginConfig([]byte("limits_refresh_interval: 1s\n")); err == nil {
		t.Fatal("expected error for too-short refresh interval")
	}
	if def := defaultConfig(); !def.LimitsTracking || def.EnforceLimits {
		t.Fatalf("unexpected defaults: %#v", def)
	}
}

func TestClassifyAgyErrorExtractsRetryAfter(t *testing.T) {
	pe := asPluginError(classifyAgyError(errors.New("You have exhausted your capacity on this model. Your limit will reset after 4h59m10s."), ""))
	if pe.Code != "agy_rate_limit" || pe.HTTPStatus != http.StatusTooManyRequests || !pe.Retryable {
		t.Fatalf("capacity exhausted = %#v", pe)
	}
	if pe.RetryAfterSeconds != 4*3600+59*60+10 {
		t.Fatalf("RetryAfterSeconds = %d, want %d", pe.RetryAfterSeconds, 4*3600+59*60+10)
	}

	resetAt := time.Now().Add(5 * time.Hour).UTC().Truncate(time.Second)
	peTS := asPluginError(classifyAgyError(errors.New("Model capacity exhausted; resets at "+resetAt.Format(time.RFC3339)), ""))
	if peTS.HTTPStatus != http.StatusTooManyRequests || peTS.RetryAfterSeconds <= 0 {
		t.Fatalf("expected 429 with positive retry-after from timestamp, got %#v", peTS)
	}

	// Context/token limit errors must never be misclassified as 429 rate limits.
	peCtx := asPluginError(classifyAgyError(errors.New("context token limit exceeded"), ""))
	if peCtx.HTTPStatus == http.StatusTooManyRequests {
		t.Fatalf("context limit misclassified as 429: %#v", peCtx)
	}
}

func TestHandleExecutionErrorEnriches5hFromUsageAndEnforcesGroup(t *testing.T) {
	reset5h := time.Now().Add(4*time.Hour + 45*time.Minute).UTC().Format(time.RFC3339)
	initial := agyLimits{
		Groups: []agyLimitGroup{{
			Name:        "Gemini Models",
			Description: "Models within this group: Gemini 3.8 Flash, Gemini 4 Hydrogen (XHigh)",
			Buckets: []agyLimitBucket{
				{ID: "gemini-5h", Window: "5h", RemainingFraction: float64Ptr(0.1), ResetTime: reset5h},
			},
		}},
	}
	exhausted := agyLimits{
		Groups: []agyLimitGroup{{
			Name:        "Gemini Models",
			Description: "Models within this group: Gemini 3.8 Flash, Gemini 4 Hydrogen (XHigh)",
			Buckets: []agyLimitBucket{
				{ID: "gemini-5h", Window: "5h", RemainingFraction: float64Ptr(0), ResetTime: reset5h},
			},
		}},
	}

	step := 0
	prev := fetchLimitsFunc
	fetchLimitsFunc = func(pluginConfig) (agyLimits, error) {
		step++
		if step == 1 {
			return initial, nil
		}
		return exhausted, nil
	}
	invalidateLimits()
	t.Cleanup(func() {
		fetchLimitsFunc = prev
		invalidateLimits()
	})

	cfg := defaultConfig()
	cfg.EnforceLimits = true
	cfg.AccountHome = "/tmp/acct-5h"
	_, _, _ = currentLimits(cfg)

	// Error without duration in msg should refresh /usage and pick up 5h reset_time.
	err := handleExecutionError(cfg, "gemini-4-hydrogen", pRetryableError("agy_rate_limit", "RESOURCE_EXHAUSTED", http.StatusTooManyRequests))
	pe := asPluginError(err)
	if pe.RetryAfterSeconds < 4*3600 {
		t.Fatalf("expected ~5h RetryAfterSeconds, got %d", pe.RetryAfterSeconds)
	}

	// Another model in the same group is immediately blocked by checkModelLimits.
	blocked := asPluginError(checkModelLimits(cfg, "gemini-3.8-flash"))
	if blocked.HTTPStatus != http.StatusTooManyRequests || blocked.Code != "agy_quota_exhausted" || blocked.RetryAfterSeconds < 4*3600 {
		t.Fatalf("expected sibling model to inherit 5h cooldown, got %#v", blocked)
	}
}

func TestHandleExecutionErrorRecordsRuntime5hWhenUsageLagging(t *testing.T) {
	lagging := agyLimits{
		Groups: []agyLimitGroup{{
			Name:        "Claude + GPT models",
			Description: "Models within this group: Claude Sonnet 4.6, Claude Opus 4.6",
			Buckets: []agyLimitBucket{
				{ID: "3p-5h", Window: "5h", Disabled: true, RemainingFraction: float64Ptr(1)},
			},
		}},
	}
	stubLimits(t, lagging, nil)
	cfg := defaultConfig()
	cfg.EnforceLimits = true
	cfg.AccountHome = "/tmp/acct-lagging"
	_, _, _ = currentLimits(cfg)

	orig := classifyAgyError(errors.New("Individual quota reached. Resets in 4h55m0s."), "")
	pe := asPluginError(handleExecutionError(cfg, "claude-sonnet-4-6", orig))
	if pe.RetryAfterSeconds != 4*3600+55*60 {
		t.Fatalf("RetryAfterSeconds = %d", pe.RetryAfterSeconds)
	}

	blocked := asPluginError(checkModelLimits(cfg, "claude-opus-4-6-thinking"))
	if blocked.HTTPStatus != http.StatusTooManyRequests || blocked.Code != "agy_quota_exhausted" || blocked.RetryAfterSeconds <= 4*3600 {
		t.Fatalf("expected runtime 5h cooldown for sibling model, got %#v", blocked)
	}
}

func float64Ptr(v float64) *float64 { return &v }
