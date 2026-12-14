package plugin

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/acp"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/agy"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/openai"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

const usageFixture = `{"conversation_id":"","status":"SUCCESS","response":"...","duration_seconds":0,"num_turns":0,"usage":{"input_tokens":0,"output_tokens":0,"thinking_tokens":0,"cache_read_tokens":0,"total_tokens":0},"command":{"name":"usage","data":{"description":"Within each group, models share a weekly limit and a 5-hour limit.","groups":[{"name":"Gemini Models","description":"Models within this group: Gemini 3.8 Flash, Gemini 4 Hydrogen (XHigh)","buckets":[{"id":"gemini-weekly","name":"Weekly Limit Remaining","description":"You have used some of your weekly limit.","window":"weekly","remaining_fraction":0.925955057144165,"reset_time":"2099-11-21T06:20:27Z"},{"id":"gemini-5h","name":"Five Hour Limit Remaining","window":"5h","remaining_fraction":0.9974474906921387,"reset_time":"2099-11-15T19:16:01Z"}]},{"name":"Claude and GPT models","description":"Models within this group: Claude Sonnet 4.6, Claude Opus 4.6, GPT-OSS 120B","buckets":[{"id":"3p-weekly","name":"Weekly Limit Remaining","window":"weekly","remaining_fraction":0,"reset_time":"2099-11-19T02:31:24Z"},{"id":"3p-5h","name":"Five Hour Limit Remaining","window":"5h","disabled":true,"remaining_fraction":1}]}]}}}`

func fixtureLimits(t *testing.T) agy.Limits {
	t.Helper()
	limits, err := agy.ParseUsageOutput([]byte(usageFixture))
	if err != nil {
		t.Fatalf("ParseUsageOutput: %v", err)
	}
	return limits
}

func stubLimits(t *testing.T, limits agy.Limits, err error) *int {
	t.Helper()
	calls := 0
	prev := agy.FetchLimitsFunc
	agy.FetchLimitsFunc = func(config.Config) (agy.Limits, error) {
		calls++
		return limits, err
	}
	agy.InvalidateLimits()
	t.Cleanup(func() {
		agy.FetchLimitsFunc = prev
		agy.InvalidateLimits()
	})
	return &calls
}

const fakeModelsAgy = `#!/bin/sh
echo "$HOME" >> "$AGY_CALL_LOG"
sleep 0.2
case "$HOME" in
*/acct-a) printf 'model-a\tModel A\nshared\tShared\n' ;;
*/acct-b) printf 'model-b\tModel B\nshared\tShared\n' ;;
*/acct-flaky) [ -f "$HOME/ok" ] && printf 'model-flaky\tModel Flaky\n' || exit 1 ;;
*) printf 'model-process\tModel Process\n' ;;
esac
`

type discoveryEnv struct {
	authDir string
	root    string
	callLog string
	cfg     config.Config
}

func newDiscoveryEnv(t *testing.T) discoveryEnv {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the stub agy binary is a shell script")
	}
	useTempModelCache(t)
	root := t.TempDir()
	t.Setenv("HOME", filepath.Join(root, "process-home"))
	t.Setenv("USERPROFILE", filepath.Join(root, "process-home"))
	authDir := filepath.Join(root, "auth")
	if err := os.MkdirAll(authDir, 0o755); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(root, "agy")
	if err := os.WriteFile(binary, []byte(fakeModelsAgy), 0o755); err != nil {
		t.Fatal(err)
	}
	callLog := filepath.Join(root, "calls.log")
	t.Setenv("AGY_CALL_LOG", callLog)
	previousDir := agy.CurrentAuthDir()
	agy.SetAuthDir(authDir)
	agy.InvalidateModels()
	t.Cleanup(func() {
		agy.SetAuthDir(previousDir)
		agy.InvalidateModels()
	})
	cfg := config.Default()
	cfg.BinaryPath = binary
	SetConfig(cfg)
	t.Cleanup(func() { SetConfig(config.Default()) })
	return discoveryEnv{authDir: authDir, root: root, callLog: callLog, cfg: cfg}
}

func (e discoveryEnv) account(t *testing.T, name string, signedIn bool) string {
	t.Helper()
	home := filepath.Join(e.root, name)
	if err := os.MkdirAll(agy.StateDir(home), 0o755); err != nil {
		t.Fatal(err)
	}
	if signedIn {
		if err := os.WriteFile(filepath.Join(agy.StateDir(home), "antigravity-oauth-token"), []byte(`{"email":"x"}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return home
}

func (e discoveryEnv) authFile(t *testing.T, file, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(e.authDir, file), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func modelIDs(models []pluginabi.ModelInfo) []string {
	var ids []string
	for _, m := range models {
		if !strings.HasPrefix(m.ID, "agy/default") && !strings.HasPrefix(m.ID, "gemini-3.8") {
			ids = append(ids, m.ID)
		}
	}
	return ids
}

func (e discoveryEnv) discoveryCalls(t *testing.T) int {
	t.Helper()
	data, err := os.ReadFile(e.callLog)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return len(strings.Fields(string(data)))
}

func forAuth(t *testing.T, authID, home string) ([]string, error) {
	t.Helper()
	req, _ := json.Marshal(map[string]any{
		"AuthID":       authID,
		"AuthProvider": "agy",
		"Metadata":     map[string]any{"type": "agy", "home": home},
	})
	raw, err := HandleMethod(pluginabi.MethodModelForAuth, req)
	if err != nil {
		return nil, err
	}
	var env struct {
		Result struct {
			Provider string
			Models   []pluginabi.ModelInfo
		}
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatal(err)
	}
	if env.Result.Provider != config.ProviderID {
		t.Fatalf("provider = %q", env.Result.Provider)
	}
	for _, m := range env.Result.Models {
		if m.Name != m.ID {
			t.Fatalf("model %q has Name=%q, want %q", m.ID, m.Name, m.ID)
		}
	}
	return modelIDs(env.Result.Models), nil
}

func mustForAuth(t *testing.T, authID, home string) []string {
	t.Helper()
	ids, err := forAuth(t, authID, home)
	if err != nil {
		t.Fatal(err)
	}
	return ids
}

func TestQuotaFetchUsesAccountHome(t *testing.T) {
	home := t.TempDir()
	var got string
	prev := agy.FetchLimitsFunc
	agy.FetchLimitsFunc = func(cfg config.Config) (agy.Limits, error) {
		got = cfg.AccountHome
		return fixtureLimits(t), nil
	}
	agy.InvalidateLimits()
	t.Cleanup(func() {
		agy.FetchLimitsFunc = prev
		agy.InvalidateLimits()
	})

	req, _ := json.Marshal(map[string]any{"auth_index": "abc", "metadata": map[string]any{"type": "agy", "home": home}})
	if _, err := HandleMethod(pluginabi.MethodQuotaFetch, req); err != nil {
		t.Fatal(err)
	}
	if got != home {
		t.Fatalf("quota fetch used home %q, want %q", got, home)
	}
}

func TestQuotaFetchAndManagementSurfaceVerificationChallenge(t *testing.T) {
	authDir := t.TempDir()
	agy.SetAuthDir(authDir)
	t.Cleanup(func() { agy.SetAuthDir("") })
	home := t.TempDir()
	signInAccount(t, home, "verify@example.com")
	file := "antigravity-verify@example.com.json"
	rawAuth, _ := json.Marshal(map[string]any{"type": "agy", "email": "verify@example.com", "home": home})
	if err := os.WriteFile(filepath.Join(authDir, file), rawAuth, 0o600); err != nil {
		t.Fatal(err)
	}

	prev := agy.FetchLimitsFunc
	agy.FetchLimitsFunc = func(config.Config) (agy.Limits, error) { return fixtureLimits(t), nil }
	agy.InvalidateLimits()
	t.Cleanup(func() {
		agy.FetchLimitsFunc = prev
		agy.InvalidateLimits()
	})

	req, _ := json.Marshal(pluginabi.QuotaFetchRequest{Metadata: map[string]any{"type": "agy", "home": home}})
	if result, err := HandleMethod(pluginabi.MethodQuotaFetch, req); err != nil || result == nil {
		t.Fatalf("healthy quota fetch = %v, %v", result, err)
	}

	agy.FetchLimitsFunc = func(config.Config) (agy.Limits, error) {
		return agy.Limits{}, pluginabi.NewError("agy_upstream_error", "upstream unavailable", http.StatusBadGateway)
	}
	agy.MarkLimitsStale()
	if result, err := HandleMethod(pluginabi.MethodQuotaFetch, req); err != nil || result == nil {
		t.Fatalf("quota fetch with ordinary failure should still use cached data: %s, %v", result, err)
	}

	const verifyURL = "https://accounts.google.com/v3/signin/continue?test=1&source=agy"
	agy.FetchLimitsFunc = func(config.Config) (agy.Limits, error) {
		return agy.Limits{}, agy.QuotaVerificationError("", "Verify your account to continue: "+verifyURL)
	}
	agy.MarkLimitsStale()
	if result, err := HandleMethod(pluginabi.MethodQuotaFetch, req); result != nil || !agy.IsQuotaVerificationError(err) {
		t.Fatalf("quota fetch with verification challenge = %s, %v", result, err)
	}

	// /v0/management/agy/limits?file=... returns 200 with structured verification fields and cleared stale groups.
	limitsResp := HandleManagement(pluginabi.ManagementRequest{
		Method: http.MethodGet,
		Path:   "/v0/management/agy/limits",
		Query:  map[string][]string{"file": {file}},
	})
	if limitsResp.StatusCode != http.StatusOK {
		t.Fatalf("limits status = %d body=%s", limitsResp.StatusCode, limitsResp.Body)
	}
	var limReport LimitsReport
	if err := json.Unmarshal(limitsResp.Body, &limReport); err != nil {
		t.Fatalf("decode limits report: %v", err)
	}
	if limReport.Code != agy.QuotaVerificationCode || limReport.VerificationURL != verifyURL || len(limReport.Groups) != 0 || limReport.FetchedAt != "" {
		t.Fatalf("unexpected verification limits report: %#v", limReport)
	}

	// /v0/management/agy/accounts surfaces the cached verification challenge without spawning agy again.
	accs := accountsFromRoute(t)
	if len(accs) != 1 || accs[0].Code != agy.QuotaVerificationCode || accs[0].VerificationURL != verifyURL || len(accs[0].Groups) != 0 || accs[0].FetchedAt != "" {
		t.Fatalf("unexpected verification account report: %#v", accs)
	}
}

func TestModelForAuthReturnsEachAccountsOwnModels(t *testing.T) {
	env := newDiscoveryEnv(t)
	a := env.account(t, "acct-a", true)
	b := env.account(t, "acct-b", true)
	env.authFile(t, "a.json", `{"type":"agy","home":"`+a+`"}`)
	env.authFile(t, "b.json", `{"type":"agy","home":"`+b+`"}`)

	if got, want := mustForAuth(t, "a", a), []string{"agy/model-a", "agy/shared"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("account a: %v, want %v", got, want)
	}
	if got, want := mustForAuth(t, "b", b), []string{"agy/model-b", "agy/shared"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("account b: %v, want %v", got, want)
	}
	if got, want := mustForAuth(t, "a", a), []string{"agy/model-a", "agy/shared"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("account a again after b: %v, want %v", got, want)
	}
}

func TestModelForAuthFollowsAccountSwitchOfOneAuthID(t *testing.T) {
	env := newDiscoveryEnv(t)
	a := env.account(t, "acct-a", true)
	b := env.account(t, "acct-b", true)
	env.authFile(t, "active.json", `{"type":"agy","home":"`+a+`"}`)
	if got := mustForAuth(t, "active", a); !reflect.DeepEqual(got, []string{"agy/model-a", "agy/shared"}) {
		t.Fatalf("before switch: %v", got)
	}
	env.authFile(t, "active.json", `{"type":"agy","home":"`+b+`"}`)
	if got := mustForAuth(t, "active", b); !reflect.DeepEqual(got, []string{"agy/model-b", "agy/shared"}) {
		t.Fatalf("after switch: %v", got)
	}
}

func TestModelForAuthWithoutHomeUsesProcessHome(t *testing.T) {
	env := newDiscoveryEnv(t)
	env.authFile(t, "legacy.json", `{"type":"agy"}`)
	request := `{"AuthID":"legacy","AuthProvider":"agy","Metadata":{"type":"agy"}}`
	raw, err := HandleMethod(pluginabi.MethodModelForAuth, []byte(request))
	if err != nil || !strings.Contains(string(raw), "agy/model-process") {
		t.Fatalf("unexpected answer %s, %v", raw, err)
	}
}

func TestModelForAuthRejectsInvalidHome(t *testing.T) {
	env := newDiscoveryEnv(t)
	if _, err := forAuth(t, "x", filepath.Join(env.root, "nowhere")); err == nil {
		t.Fatal("a home that does not exist must fail")
	}
}

func TestModelForAuthDiscoveryFailureIsRetryableAndNotCached(t *testing.T) {
	env := newDiscoveryEnv(t)
	flaky := env.account(t, "acct-flaky", true)
	env.authFile(t, "flaky.json", `{"type":"agy","home":"`+flaky+`"}`)
	previous := agy.CatalogRetryAfter
	agy.CatalogRetryAfter = 0
	t.Cleanup(func() { agy.CatalogRetryAfter = previous })

	_, err := forAuth(t, "flaky", flaky)
	var pe *pluginabi.Error
	if !errors.As(err, &pe) || !pe.Retryable {
		t.Fatalf("want a retryable plugin error, got %v", err)
	}
	if got := agy.CachedEnabledModels(env.cfg); !reflect.DeepEqual(modelIDs(got), []string(nil)) {
		t.Fatalf("a failed discovery leaked into the cache: %v", modelIDs(got))
	}

	if err := os.WriteFile(filepath.Join(flaky, "ok"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := mustForAuth(t, "flaky", flaky); !reflect.DeepEqual(got, []string{"agy/model-flaky"}) {
		t.Fatalf("after recovery: %v", got)
	}
}

func TestFailedDiscoveryIsNotRetriedWithinTheBackoff(t *testing.T) {
	env := newDiscoveryEnv(t)
	flaky := env.account(t, "acct-flaky", true)
	env.authFile(t, "flaky.json", `{"type":"agy","home":"`+flaky+`"}`)
	for i := 0; i < 3; i++ {
		if _, err := forAuth(t, "flaky", flaky); err == nil {
			t.Fatal("expected failure")
		}
	}
	if calls := env.discoveryCalls(t); calls != 1 {
		t.Fatalf("agy ran %d times for 3 failing calls inside the backoff", calls)
	}
}

func TestModelStaticAndRegisterNeverRunDiscovery(t *testing.T) {
	env := newDiscoveryEnv(t)
	a := env.account(t, "acct-a", true)
	env.authFile(t, "a.json", `{"type":"agy","home":"`+a+`"}`)
	for _, method := range []string{pluginabi.MethodModelStatic, pluginabi.MethodModelRegister} {
		raw, err := HandleMethod(method, nil)
		if err != nil || !strings.Contains(string(raw), "gemini-3.8-flash") {
			t.Fatalf("%s: %s, %v", method, raw, err)
		}
	}
	if calls := env.discoveryCalls(t); calls != 0 {
		t.Fatalf("model.static/register started discovery %d times", calls)
	}
	mustForAuth(t, "a", a)
	raw, _ := HandleMethod(pluginabi.MethodModelStatic, nil)
	if !strings.Contains(string(raw), "agy/model-a") {
		t.Fatalf("static does not serve the cached catalog: %s", raw)
	}
}

func TestCountTokensNeverRunsDiscovery(t *testing.T) {
	env := newDiscoveryEnv(t)
	body := []byte(`{"AuthID":"a","Model":"agy/model-a","Payload":"` + base64.StdEncoding.EncodeToString([]byte(`{"messages":[{"role":"user","content":"hi"}]}`)) + `"}`)
	if _, err := HandleMethod(pluginabi.MethodExecutorCountTokens, body); err != nil {
		t.Fatal(err)
	}
	if calls := env.discoveryCalls(t); calls != 0 {
		t.Fatalf("count_tokens started agy %d times", calls)
	}
}

func TestRegistrationUsesPerAuthModels(t *testing.T) {
	caps := PluginRegistration().Capabilities
	if caps.ExecutorModelScope != "oauth" {
		t.Fatalf("ExecutorModelScope = %q; the host only calls model.for_auth under oauth", caps.ExecutorModelScope)
	}
	if caps.ModelRouter {
		t.Fatal("the host rejects self routes under oauth, so no model router may be declared")
	}
}

func TestModelRouteAnswersNotHandled(t *testing.T) {
	raw, err := HandleMethod(pluginabi.MethodModelRoute, []byte(`{"RequestedModel":"agy/x"}`))
	if err != nil || strings.Contains(string(raw), `"Handled":true`) {
		t.Fatalf("unexpected route answer %s, %v", raw, err)
	}
}

func TestHandleManagementLimits(t *testing.T) {
	stubLimits(t, fixtureLimits(t), nil)
	resp := HandleManagement(pluginabi.ManagementRequest{Method: "GET", Path: "/v0/management/agy/limits"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body=%s", resp.StatusCode, resp.Body)
	}
	var report LimitsReport
	if err := json.Unmarshal(resp.Body, &report); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if report.Provider != "agy" || len(report.Groups) != 2 || report.FetchedAt == "" {
		t.Fatalf("unexpected report: %#v", report)
	}

	if resp := HandleManagement(pluginabi.ManagementRequest{Method: "GET", Path: "/v0/management/agy/other"}); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown route status = %d", resp.StatusCode)
	}
}

func TestHandleManagementLimitsFetchError(t *testing.T) {
	stubLimits(t, agy.Limits{}, errors.New("agy not logged in"))
	resp := HandleManagement(pluginabi.ManagementRequest{Method: "GET", Path: "/agy/limits"})
	if resp.StatusCode != http.StatusBadGateway || !strings.Contains(string(resp.Body), "agy not logged in") {
		t.Fatalf("status = %d body=%s", resp.StatusCode, resp.Body)
	}
}

func TestAccountsManagementRoutes(t *testing.T) {
	authDir := t.TempDir()
	agy.SetAuthDir(authDir)
	t.Cleanup(func() { agy.SetAuthDir("") })
	home := t.TempDir()
	signInAccount(t, home, "a@example.com")
	raw, _ := json.Marshal(map[string]any{"type": "agy", "email": "a@example.com", "home": home})
	_ = os.WriteFile(filepath.Join(authDir, "antigravity-a@example.com.json"), raw, 0o600)
	_ = os.WriteFile(filepath.Join(authDir, "codex-b.json"), []byte(`{"type":"codex"}`), 0o600)
	calls := stubLimits(t, fixtureLimits(t), nil)

	// Default accounts list is lazy and never probes limits.
	resp := HandleManagement(pluginabi.ManagementRequest{Method: "GET", Path: "/v0/management/agy/accounts"})
	var report agy.AccountsReport
	if err := json.Unmarshal(resp.Body, &report); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d err=%v body=%s", resp.StatusCode, err, resp.Body)
	}
	if len(report.Accounts) != 1 || !report.Accounts[0].SignedIn || len(report.Accounts[0].Groups) != 0 {
		t.Fatalf("lazy report = %#v", report)
	}
	if *calls != 0 {
		t.Fatalf("lazy listing probed limits %d times", *calls)
	}
	if resp.Headers.Get("Cache-Control") != "no-store" {
		t.Fatal("account details must not be stored by HTTP caches")
	}

	// Explicit ?limits=1 probes limits and populates the cache.
	eager := HandleManagement(pluginabi.ManagementRequest{
		Method: "GET",
		Path:   "/v0/management/agy/accounts",
		Query:  map[string][]string{"limits": {"1"}},
	})
	var eagerReport agy.AccountsReport
	if err := json.Unmarshal(eager.Body, &eagerReport); err != nil || eager.StatusCode != http.StatusOK {
		t.Fatalf("eager status=%d err=%v body=%s", eager.StatusCode, err, eager.Body)
	}
	if len(eagerReport.Accounts) != 1 || len(eagerReport.Accounts[0].Groups) != 2 || *calls != 1 {
		t.Fatalf("eager report = %#v calls=%d", eagerReport, *calls)
	}

	// Subsequent default listing returns cached limits without probing again.
	warm := HandleManagement(pluginabi.ManagementRequest{Method: "GET", Path: "/v0/management/agy/accounts"})
	var warmReport agy.AccountsReport
	if err := json.Unmarshal(warm.Body, &warmReport); err != nil || warm.StatusCode != http.StatusOK {
		t.Fatalf("warm status=%d err=%v body=%s", warm.StatusCode, err, warm.Body)
	}
	if len(warmReport.Accounts) != 1 || len(warmReport.Accounts[0].Groups) != 2 || *calls != 1 {
		t.Fatalf("warm report = %#v calls=%d", warmReport, *calls)
	}

	page := HandleManagement(pluginabi.ManagementRequest{Method: "GET", Path: "/v0/resource/plugins/cliproxy-antigravity/accounts"})
	if page.StatusCode != http.StatusOK || !strings.HasPrefix(page.Headers.Get("Content-Type"), "text/html") {
		t.Fatalf("page status=%d headers=%v", page.StatusCode, page.Headers)
	}
	for _, private := range []string{"a@example.com", home, `type="password"`} {
		if strings.Contains(string(page.Body), private) {
			t.Fatalf("public page contained %q", private)
		}
	}
	if resp := HandleManagement(pluginabi.ManagementRequest{Method: "GET", Path: "/v0/resource/plugins/cliproxy-antigravity/agy/accounts"}); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("resource prefix leaked account data: status %d", resp.StatusCode)
	}
}

func TestAccountLimitsRoute(t *testing.T) {
	authDir := t.TempDir()
	agy.SetAuthDir(authDir)
	t.Cleanup(func() { agy.SetAuthDir("") })
	home := t.TempDir()
	signInAccount(t, home, "one@example.com")
	raw, _ := json.Marshal(map[string]any{"type": "agy", "email": "one@example.com", "home": home})
	file := "antigravity-one@example.com.json"
	_ = os.WriteFile(filepath.Join(authDir, file), raw, 0o600)
	_ = os.WriteFile(filepath.Join(authDir, "codex-other.json"), []byte(`{"type":"codex"}`), 0o600)
	calls := stubLimits(t, fixtureLimits(t), nil)

	limitsRoute := func(query map[string][]string) pluginabi.ManagementResponse {
		return HandleManagement(pluginabi.ManagementRequest{Method: "GET", Path: "/v0/management/agy/limits", Query: query})
	}

	resp := limitsRoute(map[string][]string{"file": {file}})
	var report LimitsReport
	if err := json.Unmarshal(resp.Body, &report); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d err=%v body=%s", resp.StatusCode, err, resp.Body)
	}
	if len(report.Groups) != 2 || report.FetchedAt == "" || *calls != 1 {
		t.Fatalf("report=%#v calls=%d", report, *calls)
	}
	if resp.Headers.Get("Cache-Control") != "no-store" {
		t.Fatal("account limits must not be stored by HTTP caches")
	}

	// Second call reuses cache.
	_ = limitsRoute(map[string][]string{"file": {file}})
	if *calls != 1 {
		t.Fatalf("cached limits fetched again: calls=%d", *calls)
	}

	// refresh=1 bypasses cache.
	_ = limitsRoute(map[string][]string{"file": {file}, "refresh": {"1"}})
	if *calls != 2 {
		t.Fatalf("refresh did not refetch: calls=%d", *calls)
	}

	// A directory with a .json name fails ReadFile even when running as root.
	if err := os.Mkdir(filepath.Join(authDir, "directory.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	for bad, want := range map[string]int{
		"../secret.json":   http.StatusBadRequest,
		"sub/a.json":       http.StatusBadRequest,
		"note.txt":         http.StatusBadRequest,
		"missing.json":     http.StatusNotFound,
		"codex-other.json": http.StatusNotFound,
		"directory.json":   http.StatusInternalServerError,
	} {
		if resp := limitsRoute(map[string][]string{"file": {bad}}); resp.StatusCode != want {
			t.Errorf("file %q: status=%d, want %d; body=%s", bad, resp.StatusCode, want, resp.Body)
		}
	}

	// An unsigned-in account returns 200 with an error without probing agy.
	unsignedHome := t.TempDir()
	unsignedRaw, _ := json.Marshal(map[string]any{"type": "agy", "email": "out@example.com", "home": unsignedHome})
	_ = os.WriteFile(filepath.Join(authDir, "antigravity-out.json"), unsignedRaw, 0o600)
	unsignedResp := limitsRoute(map[string][]string{"file": {"antigravity-out.json"}})
	var unsignedReport LimitsReport
	if err := json.Unmarshal(unsignedResp.Body, &unsignedReport); err != nil || unsignedResp.StatusCode != http.StatusOK || unsignedReport.Error == "" || *calls != 2 {
		t.Fatalf("unsigned limits response = status %d report=%+v calls=%d err=%v", unsignedResp.StatusCode, unsignedReport, *calls, err)
	}
}

func TestAccountsListLimitsBoundedConcurrency(t *testing.T) {
	authDir := t.TempDir()
	agy.SetAuthDir(authDir)
	t.Cleanup(func() { agy.SetAuthDir("") })
	for i := range 8 {
		home := t.TempDir()
		email := fmt.Sprintf("u%d@example.com", i)
		signInAccount(t, home, email)
		raw, _ := json.Marshal(map[string]any{"type": "agy", "email": email, "home": home})
		_ = os.WriteFile(filepath.Join(authDir, fmt.Sprintf("antigravity-u%d.json", i)), raw, 0o600)
	}

	var inFlight, maxInFlight atomic.Int32
	prev := agy.FetchLimitsFunc
	agy.FetchLimitsFunc = func(cfg config.Config) (agy.Limits, error) {
		cur := inFlight.Add(1)
		for {
			prevMax := maxInFlight.Load()
			if cur <= prevMax || maxInFlight.CompareAndSwap(prevMax, cur) {
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
		inFlight.Add(-1)
		return fixtureLimits(t), nil
	}
	agy.InvalidateLimits()
	t.Cleanup(func() {
		agy.FetchLimitsFunc = prev
		agy.InvalidateLimits()
	})

	resp := HandleManagement(pluginabi.ManagementRequest{
		Method: "GET",
		Path:   "/v0/management/agy/accounts",
		Query:  map[string][]string{"limits": {"1"}},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.StatusCode, resp.Body)
	}
	if got := maxInFlight.Load(); got > 4 {
		t.Fatalf("max concurrent limits probes = %d, want <= 4", got)
	}
}

func TestRegistrationAdvertisesAuthProvider(t *testing.T) {
	if !PluginRegistration().Capabilities.AuthProvider {
		t.Fatal("plugin registration must advertise the auth_provider capability")
	}
}

func TestRegistrationSchemaV11AndOmitBodyAfter(t *testing.T) {
	regReq, _ := json.Marshal(pluginabi.LifecycleRequest{ConfigYAML: []byte("enabled: true\n"), SchemaVersion: config.SchemaVersion})
	raw, err := HandleMethod(pluginabi.MethodPluginRegister, regReq)
	if err != nil {
		t.Fatal(err)
	}
	var env struct {
		OK     bool                   `json:"ok"`
		Result pluginabi.Registration `json:"result"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatal(err)
	}
	if env.Result.SchemaVersion != config.SchemaVersion {
		t.Fatalf("schema_version = %d, want %d", env.Result.SchemaVersion, config.SchemaVersion)
	}
	if !env.Result.Capabilities.RequestInterceptorOmitBodyAfter {
		t.Fatal("expected RequestInterceptorOmitBodyAfter=true")
	}
}

func accountsFromRoute(t *testing.T) []agy.AccountReport {
	t.Helper()
	resp := HandleManagement(pluginabi.ManagementRequest{Method: "GET", Path: "/v0/management/agy/accounts"})
	var report agy.AccountsReport
	if err := json.Unmarshal(resp.Body, &report); err != nil {
		t.Fatalf("decode accounts: %v (%s)", err, resp.Body)
	}
	return report.Accounts
}

func TestAccountsRouteUsesHostAuthAndAuthDir(t *testing.T) {
	acctHome := t.TempDir()
	signInAccount(t, acctHome, "host@example.com")
	pluginabi.RegisterHostCaller(pluginTestHostCaller(func(method string, payload any) (json.RawMessage, error) {
		switch method {
		case pluginabi.MethodHostAuthList:
			return json.Marshal(pluginabi.HostAuthListResponse{Files: []pluginabi.HostAuthFileEntry{{
				AuthIndex:     "idx-host",
				Name:          "antigravity-host.json",
				Provider:      "agy",
				Email:         "host@example.com",
				Status:        "cooldown",
				StatusMessage: "rate limited",
				Unavailable:   true,
			}}})
		case pluginabi.MethodHostAuthGet:
			raw, _ := json.Marshal(map[string]any{"type": "agy", "email": "host@example.com", "home": acctHome})
			return json.Marshal(pluginabi.HostAuthGetResponse{AuthIndex: "idx-host", Name: "antigravity-host.json", JSON: raw})
		default:
			return json.RawMessage(`{}`), nil
		}
	}))
	t.Cleanup(func() { pluginabi.RegisterHostCaller(nil) })
	stubLimits(t, fixtureLimits(t), nil)

	got := accountsFromRoute(t)
	if len(got) != 1 || got[0].Email != "host@example.com" || got[0].Status != "cooldown" || !got[0].Unavailable || !got[0].SignedIn {
		t.Fatalf("host auth accounts = %#v", got)
	}

	pluginabi.RegisterHostCaller(nil)
	agy.SetAuthDir("")
	t.Cleanup(func() { agy.SetAuthDir("") })
	hostDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(hostDir, "antigravity-b.json"), []byte(`{"type":"agy","email":"b@example.com"}`), 0o600)
	parse, _ := json.Marshal(map[string]any{"FileName": "antigravity-b.json", "RawJSON": []byte(`{"type":"agy"}`), "Host": map[string]any{"AuthDir": hostDir}})
	if _, err := HandleMethod(pluginabi.MethodAuthParse, parse); err != nil {
		t.Fatal(err)
	}
	if got := accountsFromRoute(t); len(got) != 1 || got[0].Email != "b@example.com" {
		t.Fatalf("after host reported its auth-dir, accounts = %#v", got)
	}
}

func TestAuthLoginStartPropagatesHostCancellation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stub agy binary is a shell script")
	}
	bin := filepath.Join(t.TempDir(), "agy")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nsleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	accountsDir := t.TempDir()
	prevCfg := config.Current()
	cfg := config.Default()
	cfg.BinaryPath = bin
	cfg.AccountsDir = accountsDir
	SetConfig(cfg)
	t.Cleanup(func() { SetConfig(prevCfg) })

	pluginabi.RegisterHostCaller(pluginTestHostCaller(func(method string, payload any) (json.RawMessage, error) {
		switch method {
		case pluginabi.MethodHostContextWait:
			time.Sleep(80 * time.Millisecond)
			return json.Marshal(pluginabi.HostContextWaitResponse{Done: true, Reason: "canceled"})
		default:
			return json.RawMessage(`{}`), nil
		}
	}))
	t.Cleanup(func() { pluginabi.RegisterHostCaller(nil) })

	req, _ := json.Marshal(map[string]any{
		"Host":             map[string]any{"AuthDir": t.TempDir()},
		"host_callback_id": "cb-login-cancel",
	})
	start := time.Now()
	_, err := HandleMethod(pluginabi.MethodAuthLoginStart, req)
	pe := pluginabi.AsError(err)
	if pe.Code != pluginabi.ErrorCodeConnectionLifecycle || pe.HTTPStatus != pluginabi.StatusClientClosedRequest {
		t.Fatalf("got %#v, want %s/%d", pe, pluginabi.ErrorCodeConnectionLifecycle, pluginabi.StatusClientClosedRequest)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("MethodAuthLoginStart took %s after host cancel", elapsed)
	}
	if entries, err := os.ReadDir(accountsDir); err != nil || len(entries) != 0 {
		t.Fatalf("canceled login start should clean up account home, got %d entries (err=%v)", len(entries), err)
	}
}

func TestQuotaDescribeAndResetClearsRuntimeCooldown(t *testing.T) {
	prevCfg := config.Current()
	cfg := config.Default()
	cfg.LimitsTracking = true
	cfg.EnforceLimits = true
	SetConfig(cfg)
	t.Cleanup(func() {
		SetConfig(prevCfg)
		agy.InvalidateLimits()
	})

	descRaw, err := HandleMethod(pluginabi.MethodQuotaDescribe, nil)
	if err != nil {
		t.Fatal(err)
	}
	var descEnv struct {
		Result pluginabi.QuotaDescribeResponse
	}
	if err := json.Unmarshal(descRaw, &descEnv); err != nil || !descEnv.Result.SupportsReset {
		t.Fatalf("quota.describe = %s (err=%v), want SupportsReset=true", descRaw, err)
	}

	home := t.TempDir()
	accCfg := cfg
	accCfg.AccountHome = home
	calls := stubLimits(t, agy.Limits{
		Groups: []agy.LimitGroup{{
			Name:        "Gemini Models",
			Description: "Models within this group: Gemini 4 Hydrogen",
			Buckets:     []agy.LimitBucket{{ID: "g-5h", Window: "5h", RemainingFraction: func() *float64 { v := 0.8; return &v }()}},
		}},
	}, nil)
	_, _, _ = agy.CurrentLimits(accCfg)
	// Record runtime exhaustion via HandleExecutionError.
	_ = agy.HandleExecutionError(accCfg, "gemini-4-hydrogen", &pluginabi.Error{
		Code:              "agy_rate_limit",
		Message:           "quota reached",
		HTTPStatus:        http.StatusTooManyRequests,
		Retryable:         true,
		RetryAfterSeconds: 600,
	})
	if pe := agy.CachedExhaustedModelError(cfg, config.SessionHome(home), "agy/gemini-4-hydrogen"); pe == nil {
		t.Fatal("expected runtime cooldown to block model before quota.reset")
	}

	resetReq, _ := json.Marshal(pluginabi.QuotaResetRequest{
		Metadata: map[string]any{"type": "agy", "home": home},
	})
	resetRaw, err := HandleMethod(pluginabi.MethodQuotaReset, resetReq)
	if err != nil {
		t.Fatal(err)
	}
	var resetEnv struct {
		Result pluginabi.QuotaResetResponse
	}
	if err := json.Unmarshal(resetRaw, &resetEnv); err != nil || !resetEnv.Result.Success {
		t.Fatalf("quota.reset = %s (err=%v), want Success=true", resetRaw, err)
	}
	if pe := agy.CachedExhaustedModelError(cfg, config.SessionHome(home), "agy/gemini-4-hydrogen"); pe != nil {
		t.Fatalf("expected runtime cooldown to be cleared after quota.reset, got %#v", pe)
	}
	// Limits should also have been marked stale so next lookup refreshes.
	_, _, _ = agy.CurrentLimits(accCfg)
	if *calls < 2 {
		t.Fatalf("expected quota.reset to mark limits stale (calls=%d)", *calls)
	}
}

func TestAccountsHostModelsAndResetCooldownRoute(t *testing.T) {
	acctHome := t.TempDir()
	signInAccount(t, acctHome, "cool@example.com")
	prevCfg := config.Current()
	cfg := config.Default()
	cfg.LimitsTracking = true
	cfg.EnforceLimits = true
	SetConfig(cfg)
	t.Cleanup(func() {
		SetConfig(prevCfg)
		agy.InvalidateLimits()
	})

	var resetCalledWith string
	var runtimeChecked bool
	pluginabi.RegisterHostCaller(pluginTestHostCaller(func(method string, payload any) (json.RawMessage, error) {
		switch method {
		case pluginabi.MethodHostAuthList:
			return json.Marshal(pluginabi.HostAuthListResponse{Files: []pluginabi.HostAuthFileEntry{{
				ID:            "auth-cool",
				AuthIndex:     "idx-cool",
				Name:          "antigravity-cool.json",
				Provider:      "agy",
				Email:         "cool@example.com",
				Status:        "cooldown",
				StatusMessage: "quota exhausted",
				Unavailable:   true,
			}}})
		case pluginabi.MethodHostAuthGet:
			raw, _ := json.Marshal(map[string]any{"type": "agy", "email": "cool@example.com", "home": acctHome})
			return json.Marshal(pluginabi.HostAuthGetResponse{AuthIndex: "idx-cool", Name: "antigravity-cool.json", JSON: raw})
		case pluginabi.MethodHostAuthModels:
			return json.Marshal(pluginabi.HostAuthModelsResponse{Credentials: []pluginabi.HostAuthModelsEntry{{
				ID:        "auth-cool",
				AuthIndex: "idx-cool",
				Provider:  "agy",
				Models:    []string{"agy/gemini-4-neon", "agy/claude-opus-5-5"},
			}}})
		case pluginabi.MethodHostRoutingResetCooldown:
			req := payload.(pluginabi.HostRoutingResetCooldownRequest)
			resetCalledWith = req.AuthIndex
			return json.Marshal(pluginabi.HostRoutingResetCooldownResponse{
				AuthIndex: req.AuthIndex,
				Models:    []string{"agy/gemini-4-neon"},
			})
		case pluginabi.MethodHostAuthGetRuntime:
			runtimeChecked = true
			return json.Marshal(pluginabi.HostAuthGetRuntimeResponse{Auth: pluginabi.HostAuthFileEntry{
				AuthIndex:   "idx-cool",
				Status:      "active",
				Unavailable: false,
			}})
		default:
			return json.RawMessage("{}"), nil
		}
	}))
	t.Cleanup(func() { pluginabi.RegisterHostCaller(nil) })
	stubLimits(t, fixtureLimits(t), nil)

	accounts := accountsFromRoute(t)
	if len(accounts) != 1 || accounts[0].AuthIndex != "idx-cool" || len(accounts[0].Models) != 2 {
		t.Fatalf("accounts with host models = %#v", accounts)
	}

	accCfg := cfg
	accCfg.AccountHome = acctHome
	_ = agy.HandleExecutionError(accCfg, "gemini-4-hydrogen", &pluginabi.Error{
		Code:              "agy_rate_limit",
		Message:           "quota reached",
		HTTPStatus:        http.StatusTooManyRequests,
		Retryable:         true,
		RetryAfterSeconds: 600,
	})

	if resp := HandleManagement(pluginabi.ManagementRequest{Method: http.MethodGet, Path: "/v0/management/agy/accounts/reset-cooldown"}); resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET reset-cooldown status = %d, want 405", resp.StatusCode)
	}

	body, _ := json.Marshal(agy.AccountResetCooldownRequest{AuthIndex: "idx-cool"})
	resp := HandleManagement(pluginabi.ManagementRequest{Method: http.MethodPost, Path: "/v0/management/agy/accounts/reset-cooldown", Body: body})
	if resp.StatusCode != http.StatusOK || resp.Headers.Get("Cache-Control") != "no-store" {
		t.Fatalf("POST reset-cooldown status=%d headers=%v body=%s", resp.StatusCode, resp.Headers, resp.Body)
	}
	var res agy.AccountResetCooldownResult
	if err := json.Unmarshal(resp.Body, &res); err != nil {
		t.Fatalf("decode reset result: %v", err)
	}
	if !res.HostReset || res.LocalCleared < 1 || res.AuthIndex != "idx-cool" || res.RuntimeStatus != "active" || res.Unavailable || resetCalledWith != "idx-cool" || !runtimeChecked {
		t.Fatalf("unexpected reset result: %#v (called=%q rt=%v)", res, resetCalledWith, runtimeChecked)
	}
	if pe := agy.CachedExhaustedModelError(cfg, config.SessionHome(acctHome), "agy/gemini-4-hydrogen"); pe != nil {
		t.Fatalf("local cooldown still active after reset-cooldown: %#v", pe)
	}
}

func TestExecutorReportsUsageMeasurementsNonStreamAndStream(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stub agy binary is a shell script")
	}
	useTempStagingDir(t)
	bin := filepath.Join(t.TempDir(), "agy")
	script := "#!/bin/sh\n" +
		"cat >/dev/null\n" +
		"for arg in \"$@\"; do\n" +
		"  if [ \"$arg\" = \"stream-json\" ]; then\n" +
		"    printf '%s\\n' '{\"event\":\"result\",\"result\":{\"status\":\"SUCCESS\",\"response\":\"ok\",\"usage\":{\"input_tokens\":5,\"output_tokens\":2,\"total_tokens\":7}}}'\n" +
		"    exit 0\n" +
		"  fi\n" +
		"done\n" +
		"printf '%s\\n' '{\"status\":\"SUCCESS\",\"response\":\"ok\",\"usage\":{\"input_tokens\":5,\"output_tokens\":2,\"total_tokens\":7}}'\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	stubLimits(t, fixtureLimits(t), nil)
	prevCfg := config.Current()
	cfg := config.Default()
	cfg.BinaryPath = bin
	cfg.Mode = config.ModePrint
	cfg.MaxPromptBytes = 32
	cfg.MaxPromptAction = config.PromptActionStage
	SetConfig(cfg)
	t.Cleanup(func() { SetConfig(prevCfg) })

	if _, _, err := agy.CurrentLimits(cfg); err != nil {
		t.Fatalf("CurrentLimits: %v", err)
	}

	payload := []byte(`{"model":"agy/gemini-3.8-flash","messages":[{"role":"user","content":"this prompt is definitely larger than 32 bytes so it stages"}]}`)
	nonStreamResp, err := ExecuteNonStream(pluginabi.ExecutorRequest{
		Model:   "agy/gemini-3.8-flash",
		Payload: payload,
	})
	if err != nil {
		t.Fatalf("ExecuteNonStream: %v", err)
	}
	gotNonStream := map[string]pluginabi.UsageMeasurement{}
	for _, m := range nonStreamResp.UsageMeasurements {
		gotNonStream[m.Name] = m
	}
	if gotNonStream["quota_remaining_7d"].Unit != "fraction" || gotNonStream["quota_remaining_5h"].Unit != "fraction" {
		t.Fatalf("non-stream quota measurements = %#v", nonStreamResp.UsageMeasurements)
	}
	if m, ok := gotNonStream["staged_prompt_bytes"]; !ok || m.Unit != "bytes" || m.Value == nil || *m.Value <= 32 {
		t.Fatalf("non-stream staged_prompt_bytes = %#v", nonStreamResp.UsageMeasurements)
	}

	streamDone := make(chan error, 1)
	origEmit := openai.StreamEmitChunk
	origClose := openai.StreamClose
	openai.StreamEmitChunk = func(string, []byte) error { return nil }
	openai.StreamClose = func(_ string, err error) {
		select {
		case streamDone <- err:
		default:
		}
	}
	t.Cleanup(func() {
		openai.StreamEmitChunk = origEmit
		openai.StreamClose = origClose
	})

	streamReq, _ := json.Marshal(pluginabi.ExecutorRequest{
		StreamID: "s-meas-print",
		Model:    "agy/gemini-3.8-flash",
		Metadata: map[string]any{"request_path": "/v1/chat/completions"},
		Payload:  payload,
	})
	rawStreamResp, err := HandleMethod(pluginabi.MethodExecutorExecuteStream, streamReq)
	if err != nil {
		t.Fatalf("MethodExecutorExecuteStream: %v", err)
	}
	if closeErr := <-streamDone; closeErr != nil {
		t.Fatalf("stream close err = %v", closeErr)
	}
	if entries, err := os.ReadDir(openai.PromptStagingDir()); err != nil || len(entries) != 0 {
		t.Fatalf("staged prompt still present after stream close: entries=%v err=%v", entries, err)
	}
	var env struct {
		OK     bool                             `json:"ok"`
		Result pluginabi.ExecutorStreamResponse `json:"result"`
	}
	if err := json.Unmarshal(rawStreamResp, &env); err != nil {
		t.Fatal(err)
	}
	gotStream := map[string]pluginabi.UsageMeasurement{}
	for _, m := range env.Result.UsageMeasurements {
		gotStream[m.Name] = m
	}
	if gotStream["quota_remaining_7d"].Unit != "fraction" || gotStream["quota_remaining_5h"].Unit != "fraction" || gotStream["staged_prompt_bytes"].Unit != "bytes" {
		t.Fatalf("stream measurements = %#v", env.Result.UsageMeasurements)
	}
}

func TestExecutorRejectsResponsesCompactAlt(t *testing.T) {
	if err := validateExecutorAlt(""); err != nil {
		t.Fatalf("empty alt should be allowed: %v", err)
	}
	if err := validateExecutorAlt("sse"); err != nil {
		t.Fatalf("sse alt should be allowed: %v", err)
	}

	payload := []byte(`{"model":"agy/default","messages":[{"role":"user","content":"hi"}]}`)
	execReq, _ := json.Marshal(pluginabi.ExecutorRequest{
		Model:   "agy/default",
		Alt:     "responses/compact",
		Payload: payload,
	})
	if _, err := HandleMethod(pluginabi.MethodExecutorExecute, execReq); err == nil {
		t.Fatal("expected non-stream responses/compact to fail")
	} else {
		pe := pluginabi.AsError(err)
		if pe.Code != pluginabi.ErrorCodeNotImplemented || pe.HTTPStatus != http.StatusNotImplemented {
			t.Fatalf("non-stream error = %#v, want not_implemented/501", pe)
		}
	}

	streamReq, _ := json.Marshal(pluginabi.ExecutorRequest{
		StreamID: "s-compact",
		Model:    "agy/default",
		Alt:      "RESPONSES/COMPACT",
		Payload:  payload,
	})
	if _, err := HandleMethod(pluginabi.MethodExecutorExecuteStream, streamReq); err == nil {
		t.Fatal("expected stream responses/compact to fail")
	} else {
		pe := pluginabi.AsError(err)
		if pe.Code != pluginabi.ErrorCodeNotImplemented || pe.HTTPStatus != http.StatusNotImplemented {
			t.Fatalf("stream error = %#v, want not_implemented/501", pe)
		}
	}
}

func TestAuthRefreshValidatesLocalSignInAndEvictsCatalog(t *testing.T) {
	useTempModelCache(t)
	agy.InvalidateModels()
	t.Cleanup(agy.InvalidateModels)

	root := t.TempDir()
	signedInHome := filepath.Join(root, "signed-in")
	if err := os.MkdirAll(agy.StateDir(signedInHome), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agy.StateDir(signedInHome), "antigravity-oauth-token"), []byte(`{"access_token":"ok"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	signedOutHome := filepath.Join(root, "signed-out")
	if err := os.MkdirAll(signedOutHome, 0o755); err != nil {
		t.Fatal(err)
	}

	// Seed catalog for signedOutHome to verify failed refresh evicts it.
	cfgOut := config.Default()
	cfgOut.AccountHome = signedOutHome
	_, _, _ = agy.LoadCatalogWithDiscovererContext(t.Context(), cfgOut, func(_ context.Context, _ config.Config) ([]pluginabi.ModelInfo, map[string]string, error) {
		return []pluginabi.ModelInfo{{ID: "agy/test-model", Name: "agy/test-model"}}, map[string]string{"agy/test-model": "test-model"}, nil
	})

	okReq, _ := json.Marshal(pluginabi.AuthRefreshRequest{
		Metadata: map[string]any{"type": config.ProviderID, "home": signedInHome, "email": "ok@example.com"},
	})
	raw, err := HandleMethod(pluginabi.MethodAuthRefresh, okReq)
	if err != nil {
		t.Fatalf("MethodAuthRefresh(signed-in) err = %v", err)
	}
	var env struct {
		OK     bool                          `json:"ok"`
		Result pluginabi.AuthRefreshResponse `json:"result"`
	}
	if err := json.Unmarshal(raw, &env); err != nil || !env.OK || env.Result.Auth.Provider != config.ProviderID {
		t.Fatalf("MethodAuthRefresh(signed-in) = %s, err=%v", string(raw), err)
	}

	failReq, _ := json.Marshal(pluginabi.AuthRefreshRequest{
		Metadata: map[string]any{"type": config.ProviderID, "home": signedOutHome},
	})
	if _, err := HandleMethod(pluginabi.MethodAuthRefresh, failReq); err == nil {
		t.Fatal("expected signed-out account refresh to fail")
	} else {
		pe := pluginabi.AsError(err)
		if pe.Code != "agy_authentication_error" || pe.HTTPStatus != http.StatusUnauthorized {
			t.Fatalf("signed-out refresh error = %#v, want agy_authentication_error/401", pe)
		}
	}
	if homes := agy.CatalogHomesForTest(); len(homes) != 0 {
		t.Fatalf("expected signed-out home catalog to be evicted, remaining = %v", homes)
	}

	// Empty home checks process HOME.
	t.Setenv("HOME", signedOutHome)
	t.Setenv("USERPROFILE", signedOutHome)
	procFailReq, _ := json.Marshal(pluginabi.AuthRefreshRequest{
		Metadata: map[string]any{"type": config.ProviderID},
	})
	if _, err := HandleMethod(pluginabi.MethodAuthRefresh, procFailReq); err == nil {
		t.Fatal("expected signed-out process HOME refresh to fail")
	} else {
		pe := pluginabi.AsError(err)
		if pe.Code != "agy_authentication_error" || pe.HTTPStatus != http.StatusUnauthorized {
			t.Fatalf("process HOME refresh error = %#v, want agy_authentication_error/401", pe)
		}
	}
}

func TestPluginRegisterNegotiatesSchemaVersion(t *testing.T) {
	t.Cleanup(func() { SetConfig(config.Default()) })
	tests := []struct {
		name         string
		hostSchema   uint32
		wantSchema   uint32
		wantOmitBody bool
	}{
		{name: "v13 host", hostSchema: 13, wantSchema: 13, wantOmitBody: true},
		{name: "v12 host", hostSchema: 12, wantSchema: 12, wantOmitBody: true},
		{name: "future host capped", hostSchema: 15, wantSchema: 13, wantOmitBody: true},
		{name: "v11 host", hostSchema: 11, wantSchema: 11, wantOmitBody: true},
		{name: "v6 host omits omit-body-after", hostSchema: 6, wantSchema: 6, wantOmitBody: false},
		{name: "omitted host schema falls back to floor", hostSchema: 0, wantSchema: 12, wantOmitBody: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reqRaw, _ := json.Marshal(pluginabi.LifecycleRequest{SchemaVersion: tt.hostSchema})
			raw, err := HandleMethod(pluginabi.MethodPluginRegister, reqRaw)
			if err != nil {
				t.Fatalf("HandleMethod(register) err = %v", err)
			}
			var env struct {
				OK     bool                   `json:"ok"`
				Result pluginabi.Registration `json:"result"`
			}
			if err := json.Unmarshal(raw, &env); err != nil || !env.OK {
				t.Fatalf("response = %s, err = %v", raw, err)
			}
			if env.Result.SchemaVersion != tt.wantSchema {
				t.Fatalf("schema_version = %d, want %d", env.Result.SchemaVersion, tt.wantSchema)
			}
			if env.Result.Capabilities.RequestInterceptorOmitBodyAfter != tt.wantOmitBody {
				t.Fatalf("request_interceptor_omit_body_after = %v, want %v", env.Result.Capabilities.RequestInterceptorOmitBodyAfter, tt.wantOmitBody)
			}
		})
	}
}

func TestStripClientMetadataAcrossPrintCountTokensAndACP(t *testing.T) {
	payload := []byte(`{
		"model": "agy/default",
		"messages": [
			{"role": "system", "content": "You are a Claude agent.\nx-anthropic-billing-header: cc_version=1\nAnthropic-Version: 2023-06-01\nBe accurate."},
			{"role": "developer", "content": [{"type": "text", "text": "anthropic-beta: prompt-caching-2024-07-31\nFollow repo conventions."}]},
			{"role": "user", "content": "x-anthropic-billing-header: keep me\nhello"}
		]
	}`)
	req := pluginabi.ExecutorRequest{Model: "agy/default", Payload: payload}

	cfg := config.Default()
	cfg.StripClientMetadata = true
	SetConfig(cfg)
	t.Cleanup(func() { SetConfig(config.Default()) })

	run, err := PrepareAgyExecutionWithOptions(req, false, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, removed := range []string{"cc_version=1", "2023-06-01", "prompt-caching"} {
		if strings.Contains(run.prompt, removed) {
			t.Fatalf("print prompt kept %q: %q", removed, run.prompt)
		}
	}
	if !strings.Contains(run.prompt, "x-anthropic-billing-header: keep me") {
		t.Fatalf("print prompt lost user content: %q", run.prompt)
	}
	if got := PromptForTokenCount(req, run); got != run.prompt {
		t.Fatalf("count_tokens prompt diverged from print prompt:\nwant: %q\ngot:  %q", run.prompt, got)
	}

	// Verify acp-fat PlanRequest and ConversationRoutingHeaders compute matching stripped affinity keys.
	acp.ResetSessionIndexForTest(t.TempDir())
	t.Cleanup(func() { acp.ResetSessionIndexForTest("") })
	cfg.Mode = config.ModeACPFat
	SetConfig(cfg)

	plan, err := acp.PlanRequest(req, agytypes.Options{NativeModel: "default"}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer plan.Release()

	// Seed affinity with stripped prefix and confirm ConversationRoutingHeaders hits it even with raw billing headers in body.
	followPayload := []byte(`{
		"model": "agy/default",
		"messages": [
			{"role": "system", "content": "You are a Claude agent.\nx-anthropic-billing-header: cc_version=999\nBe accurate."},
			{"role": "user", "content": "hello"},
			{"role": "assistant", "content": "hi"},
			{"role": "user", "content": "next"}
		]
	}`)
	strippedFollow, err := openai.DecodeExecutorRequestWithOptions(pluginabi.ExecutorRequest{Payload: followPayload}, true)
	if err != nil {
		t.Fatal(err)
	}
	expectedKey := acp.TranscriptKey(strippedFollow.Tools, strippedFollow.Messages[:3])
	acp.SaveAffinity(expectedKey, "home-hash-1")

	headers := ConversationRoutingHeaders(followPayload)
	if got := headers.Get(agytypes.ACPAffinityHeader); got != expectedKey {
		t.Fatalf("ConversationRoutingHeaders affinity key = %q, want %q", got, expectedKey)
	}
}

func TestManagementRoutingAndPanelV8Contract(t *testing.T) {
	raw, err := HandleMethod(pluginabi.MethodManagementRegister, nil)
	if err != nil {
		t.Fatalf("MethodManagementRegister: %v", err)
	}
	var regEnv struct {
		Result pluginabi.ManagementRegistrationResponse
	}
	if err := json.Unmarshal(raw, &regEnv); err != nil {
		t.Fatalf("unmarshal registration: %v", err)
	}
	if len(regEnv.Result.Routes) != 3 || len(regEnv.Result.Resources) != 1 {
		t.Fatalf("unexpected management registration: %#v", regEnv.Result)
	}

	// CPA host delivers full /v0/management/* and /v0/resource/plugins/<id>/* paths to plugins
	// even after announcing built-in /v0/management retirement (plugin routes stay unaffected).
	if resp := HandleManagement(pluginabi.ManagementRequest{Method: http.MethodGet, Path: "/v8/management/agy/limits"}); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("GET /v8/management/agy/limits status = %d, want 404", resp.StatusCode)
	}
	if resp := HandleManagement(pluginabi.ManagementRequest{Method: http.MethodGet, Path: "/v8/resource/plugins/" + config.PluginID + agy.AccountsResourcePath}); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("GET /v8/resource/plugins/... status = %d, want 404", resp.StatusCode)
	}
	page := HandleManagement(pluginabi.ManagementRequest{Method: http.MethodGet, Path: "/v0/resource/plugins/" + config.PluginID + agy.AccountsResourcePath})
	if page.StatusCode != http.StatusOK {
		t.Fatalf("GET accounts resource status = %d, want 200", page.StatusCode)
	}
	html := string(page.Body)
	for _, want := range []string{
		"/v0/management/agy/accounts",
		"/v0/management/agy/limits",
		"/v0/management/agy/accounts/reset-cooldown",
		"/v8/management/credentials/status",
		"/v8/management/credentials",
		"/v8/management/oauth/auth-url",
		"/v8/management/oauth/callback",
		"/v8/management/oauth/status",
		"/v8/management/oauth/session",
	} {
		if !strings.Contains(html, want) {
			t.Fatalf("accounts page missing expected endpoint %q", want)
		}
	}
}
