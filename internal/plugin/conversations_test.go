package plugin

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/acp"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/agy"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/openai"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func setTestConversationConfig(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("APPDATA", dir)
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
}

func TestConversationSchedulerOnlyOverridesNativeRequests(t *testing.T) {
	setTestConversationConfig(t)
	owner := config.SessionHome(t.TempDir())
	ref := ConversationRef{NativeID: "native-session", Home: owner, Managed: true}
	pickReq := pluginabi.SchedulerRequest{
		Providers: []string{"agy"},
		Candidates: []pluginabi.SchedulerCandidate{
			{ID: "second", Provider: "agy", Priority: 10, Attributes: map[string]string{agytypes.SessionHomeAttr: config.SessionHome(t.TempDir())}},
			{ID: "original", Provider: "agy", Priority: 0, Attributes: map[string]string{agytypes.SessionHomeAttr: owner}},
			{ID: "duplicate-home", Provider: "agy", Priority: -1, Attributes: map[string]string{agytypes.SessionHomeAttr: owner}},
			{ID: "foreign", Provider: "openai", Priority: 20, Attributes: map[string]string{agytypes.SessionHomeAttr: "foreign"}},
		},
	}

	if pick, err := PickConversationAccount(pickReq); err != nil || pick.Handled {
		t.Fatalf("new chats must be left to CLIProxyAPI: %+v, %v", pick, err)
	}
	// Verify the body-to-scheduler path, and ensure the owner beats higher priorities.
	pickReq.Options.Headers = ConversationRoutingHeaders([]byte(`{"conversation_id":"` + ref.ClientID() + `"}`))
	if pick, err := PickConversationAccount(pickReq); err != nil || pick.AuthID != "original" {
		t.Fatalf("resume selected %+v, error %v", pick, err)
	}
	pickReq.Candidates = pickReq.Candidates[:1]
	if pick, err := PickConversationAccount(pickReq); err != nil || !pick.Handled || !pick.Reject || pick.RejectHTTPStatus != http.StatusConflict || pick.RejectCode != pluginabi.ErrorCodeRequestScoped {
		t.Fatalf("unavailable original should return native scheduler 409 reject: %+v, %v", pick, err)
	}
	rawPick, err := HandleMethod(pluginabi.MethodSchedulerPick, mustJSON(t, pickReq))
	if err != nil {
		t.Fatalf("HandleMethod(MethodSchedulerPick) returned RPC error: %v", err)
	}
	var pickEnv struct {
		OK     bool                        `json:"ok"`
		Result pluginabi.SchedulerResponse `json:"result"`
	}
	if err := json.Unmarshal(rawPick, &pickEnv); err != nil || !pickEnv.OK || !pickEnv.Result.Reject || pickEnv.Result.RejectHTTPStatus != http.StatusConflict {
		t.Fatalf("unexpected MethodSchedulerPick envelope: %s (%v)", rawPick, err)
	}
	pickReq.Options.Headers.Set(agytypes.HandoffHeader, "true")
	if pick, err := PickConversationAccount(pickReq); err != nil || pick.AuthID != "second" {
		t.Fatalf("handoff selected %+v, error %v", pick, err)
	}
	pickReq.Candidates[0].Attributes[agytypes.SessionHomeAttr] = owner
	if pick, err := PickConversationAccount(pickReq); err != nil || !pick.Handled || !pick.Reject || pick.RejectHTTPStatus != http.StatusConflict || pick.RejectCode != pluginabi.ErrorCodeRequestScoped {
		t.Fatalf("same-home duplicate should return native scheduler 409 reject: %+v, %v", pick, err)
	}

	badHeaderReq := pickReq
	badHeaderReq.Options.Headers = http.Header{http.CanonicalHeaderKey(agytypes.HandoffHeader): []string{"maybe"}}
	if pick, err := PickConversationAccount(badHeaderReq); err != nil || !pick.Handled || !pick.Reject || pick.RejectHTTPStatus != http.StatusBadRequest || pick.RejectCode != pluginabi.ErrorCodeRequestScoped {
		t.Fatalf("invalid handoff header should return native 400 reject: %+v, %v", pick, err)
	}

	noIDHandoffReq := pickReq
	noIDHandoffReq.Options.Headers = http.Header{http.CanonicalHeaderKey(agytypes.HandoffHeader): []string{"true"}}
	if pick, err := PickConversationAccount(noIDHandoffReq); err != nil || !pick.Handled || !pick.Reject || pick.RejectHTTPStatus != http.StatusBadRequest || pick.RejectCode != pluginabi.ErrorCodeRequestScoped {
		t.Fatalf("handoff without conversation ID should return native 400 reject: %+v, %v", pick, err)
	}

	tamperedReq := pickReq
	tamperedReq.Options.Headers = http.Header{http.CanonicalHeaderKey(agytypes.ConversationHeader): []string{conversationPrefix + "tampered"}}
	if pick, err := PickConversationAccount(tamperedReq); err != nil || !pick.Handled || !pick.Reject || pick.RejectHTTPStatus != http.StatusBadRequest || pick.RejectCode != pluginabi.ErrorCodeRequestScoped {
		t.Fatalf("tampered conversation ID should return native 400 reject: %+v, %v", pick, err)
	}

	pickReq.Providers = []string{"openai"}
	if pick, err := PickConversationAccount(pickReq); err != nil || pick.Handled {
		t.Fatalf("unrelated providers must not be affected: %+v, %v", pick, err)
	}
}

func TestPrepareExecutionPinsOrReplaysConversation(t *testing.T) {
	setTestConversationConfig(t)
	owner, alternate := t.TempDir(), t.TempDir()
	ref := ConversationRef{NativeID: "native-session", Home: config.SessionHome(owner), Managed: true}
	id := ref.ClientID()
	req := pluginabi.ExecutorRequest{
		Model:        "agy/default",
		AuthID:       "alice@example.invalid.json",
		AuthMetadata: map[string]any{"home": owner},
		Payload: []byte(`{"conversation_id":"` + id + `","messages":[
			{"role":"user","content":"Earlier question"},
			{"role":"assistant","content":"Earlier answer"},
			{"role":"user","content":"Next turn"}
		]}`),
	}
	run, err := PrepareAgyExecution(req)
	if err != nil || run.opts.ConversationID != "native-session" || run.prompt != "Next turn" {
		t.Fatalf("resume should send just the new turn and native ID: %+v, %v", run, err)
	}
	req.AuthMetadata["home"] = alternate
	if _, err := PrepareAgyExecution(req); pluginabi.AsError(err).HTTPStatus != http.StatusConflict {
		t.Fatalf("executor must enforce affinity even if the scheduler is bypassed: %v", err)
	}
	req.Headers = make(http.Header)
	req.Headers.Set(agytypes.HandoffHeader, "true")
	run, err = PrepareAgyExecution(req)
	if err != nil || run.opts.ConversationID != "" || !strings.Contains(run.prompt, "Earlier question") || !strings.Contains(run.prompt, "Earlier answer") || !strings.Contains(run.prompt, "Next turn") {
		t.Fatalf("handoff should clear the native ID and keep the transcript: %+v, %v", run, err)
	}
	req.AuthMetadata["home"] = owner
	if _, err := PrepareAgyExecution(req); pluginabi.AsError(err).HTTPStatus != http.StatusConflict {
		t.Fatalf("executor must not hand off to the original home: %v", err)
	}
	req.AuthMetadata["home"] = alternate
	req.Payload = []byte(`{"conversation_id":"` + id + `","messages":[{"role":"user","content":"Next turn"}]}`)
	if _, err := PrepareAgyExecution(req); pluginabi.AsError(err).HTTPStatus != http.StatusBadRequest {
		t.Fatalf("handoff without past context must fail: %v", err)
	}
	req.Payload = []byte(`{"conversation_id":"` + id + `","agy_replay_summary":"Prior chat summary","messages":[{"role":"user","content":"Next turn"}]}`)
	run, err = PrepareAgyExecution(req)
	if err != nil || run.opts.ConversationID != "" || !strings.Contains(run.prompt, "Prior chat summary") {
		t.Fatalf("handoff may replay a supplied summary: %+v, %v", run, err)
	}
}

func TestManagedSessionCannotResumeThroughDefaultHomeFallback(t *testing.T) {
	setTestConversationConfig(t)
	ref := ConversationRef{NativeID: "native-session", Home: config.SessionHome(""), Managed: true}
	dest := ConversationRef{Home: ref.Home}
	if _, _, err := ResolveConversation(ref.ClientID(), nil, dest); pluginabi.AsError(err).HTTPStatus != http.StatusConflict {
		t.Fatalf("disabled managed credentials must not be bypassed via direct routing: %v", err)
	}
	ref.Managed = false
	if id, _, err := ResolveConversation(ref.ClientID(), nil, dest); err != nil || id != ref.NativeID {
		t.Fatalf("normal default-HOME resumes must work: %q, %v", id, err)
	}
}

func TestInvalidConversationIDFailsClosed(t *testing.T) {
	setTestConversationConfig(t)
	ref := ConversationRef{NativeID: "native-session", Home: config.SessionHome(filepath.Join(t.TempDir(), "private@example.invalid"))}
	id := ref.ClientID()
	if !strings.HasPrefix(id, conversationPrefix) {
		t.Fatalf("expected signed ID, got %q", id)
	}
	replacement := byte('A')
	if id[len(conversationPrefix)] == replacement {
		replacement = 'B'
	}
	tampered := conversationPrefix + string(replacement) + id[len(conversationPrefix)+1:]
	if _, _, err := ResolveConversation(tampered, nil, ref); pluginabi.AsError(err).HTTPStatus != http.StatusBadRequest {
		t.Fatalf("modified ID must fail closed: %v", err)
	}
}

func TestConversationRoutingHeadersSingleDecodeWithAffinityAndNativeID(t *testing.T) {
	setTestConversationConfig(t)
	acp.ResetSessionIndexForTest(t.TempDir())
	prevCfg := config.Current()
	cfg := prevCfg
	cfg.Mode = config.ModeACPFat
	SetConfig(cfg)
	t.Cleanup(func() {
		acp.ResetSessionIndexForTest("")
		SetConfig(prevCfg)
	})

	history := []openai.Message{
		{Role: "user", Content: json.RawMessage(`"hello"`)},
		{Role: "assistant", Content: json.RawMessage(`"world"`)},
	}
	tKey := acp.TranscriptKey(nil, history)
	acp.SaveAffinity(tKey, "home-hash-1")

	ref := ConversationRef{NativeID: "native-1", Home: "home-hash-1", Managed: true}
	nativeOnly := []byte(`{"conversation_id":"` + ref.ClientID() + `"}`)
	if got := ConversationRoutingHeaders(nativeOnly).Get(agytypes.ConversationHeader); got != ref.ClientID() {
		t.Fatalf("expected native conversation header even when messages is empty under acp-fat affinity, got %q", got)
	}

	follow := []byte(`{"messages":[{"role":"user","content":"hello"},{"role":"assistant","content":"world"},{"role":"user","content":"next"}]}`)
	if got := ConversationRoutingHeaders(follow).Get(agytypes.ACPAffinityHeader); got != tKey {
		t.Fatalf("expected affinity header %q, got %q", tKey, got)
	}

	if got := ConversationRoutingHeaders([]byte(`{bad json`)); got != nil {
		t.Fatalf("expected nil headers for invalid JSON, got %v", got)
	}
}

func TestConversationSchedulerExcludesCachedExhaustedCandidates(t *testing.T) {
	setTestConversationConfig(t)
	acp.ResetSessionIndexForTest(t.TempDir())
	prevCfg := config.Current()
	cfg := config.Default()
	cfg.Mode = config.ModeACPFat
	SetConfig(cfg)
	t.Cleanup(func() {
		acp.ResetSessionIndexForTest("")
		SetConfig(prevCfg)
	})

	homeA := t.TempDir()
	homeB := t.TempDir()
	exhaustedClaude := fixtureLimits(t)
	healthyAll := agy.Limits{
		Groups: []agy.LimitGroup{{
			Name:        "Claude and GPT models",
			Description: "Models within this group: Claude Sonnet 4.6, Claude Opus 4.6, GPT-OSS 120B",
			Buckets: []agy.LimitBucket{{
				ID:                "3p-weekly",
				Window:            "weekly",
				RemainingFraction: float64Ptr(0.5),
				ResetTime:         time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339),
			}},
		}},
	}

	var fetchCalls int
	prevFetch := agy.FetchLimitsFunc
	agy.FetchLimitsFunc = func(c config.Config) (agy.Limits, error) {
		fetchCalls++
		if c.AccountHome == homeA || c.AccountHome == "" {
			return exhaustedClaude, nil
		}
		return healthyAll, nil
	}
	agy.InvalidateLimits()
	t.Cleanup(func() {
		agy.FetchLimitsFunc = prevFetch
		agy.InvalidateLimits()
	})

	cfgA := cfg
	cfgA.AccountHome = homeA
	cfgB := cfg
	cfgB.AccountHome = homeB
	if _, _, err := agy.CurrentLimits(cfgA); err != nil {
		t.Fatalf("warm homeA limits: %v", err)
	}
	if _, _, err := agy.CurrentLimits(cfgB); err != nil {
		t.Fatalf("warm homeB limits: %v", err)
	}
	if _, _, err := agy.CurrentLimits(cfg); err != nil {
		t.Fatalf("warm default home limits: %v", err)
	}
	callsAfterWarm := fetchCalls

	sessionA := config.SessionHome(homeA)
	sessionB := config.SessionHome(homeB)

	// Exhausted acct-a is excluded while healthy acct-b remains; never invokes agy /usage.
	pickReq := pluginabi.SchedulerRequest{
		Provider:  "agy",
		Providers: []string{"agy"},
		Model:     "agy/claude-sonnet-4-6",
		Candidates: []pluginabi.SchedulerCandidate{
			{ID: "acct-a", Provider: "agy", Priority: 10, Attributes: map[string]string{agytypes.SessionHomeAttr: sessionA}},
			{ID: "acct-b", Provider: "agy", Priority: 0, Attributes: map[string]string{agytypes.SessionHomeAttr: sessionB}},
		},
	}
	rawPick, err := HandleMethod(pluginabi.MethodSchedulerPick, mustJSON(t, pickReq))
	if err != nil {
		t.Fatalf("MethodSchedulerPick: %v", err)
	}
	var pickEnv struct {
		OK     bool                        `json:"ok"`
		Result pluginabi.SchedulerResponse `json:"result"`
	}
	if err := json.Unmarshal(rawPick, &pickEnv); err != nil || !pickEnv.OK || pickEnv.Result.Handled || !reflect.DeepEqual(pickEnv.Result.ExcludeCandidates, []string{"acct-a"}) {
		t.Fatalf("unexpected MethodSchedulerPick result: %s (%v)", rawPick, err)
	}

	// Healthy model produces no exclusions.
	geminiReq := pickReq
	geminiReq.Model = "agy/gemini-3.8-flash"
	if pick, err := PickConversationAccount(geminiReq); err != nil || pick.Handled || len(pick.ExcludeCandidates) != 0 {
		t.Fatalf("healthy gemini model should not exclude candidates: %+v, %v", pick, err)
	}

	// Default-HOME candidate (no SessionHomeAttr) uses the default cache too.
	defaultReq := pickReq
	defaultReq.Candidates = []pluginabi.SchedulerCandidate{
		{ID: "acct-default", Provider: "agy"},
		{ID: "acct-b", Provider: "agy", Attributes: map[string]string{agytypes.SessionHomeAttr: sessionB}},
	}
	if pick, err := PickConversationAccount(defaultReq); err != nil || pick.Handled || !reflect.DeepEqual(pick.ExcludeCandidates, []string{"acct-default"}) {
		t.Fatalf("expected default-HOME candidate excluded, got %+v, %v", pick, err)
	}

	// Mixed providers still exclude exhausted agy candidates when non-agy alternatives exist.
	mixedReq := pickReq
	mixedReq.Candidates = []pluginabi.SchedulerCandidate{
		{ID: "acct-a", Provider: "agy", Attributes: map[string]string{agytypes.SessionHomeAttr: sessionA}},
		{ID: "openai-1", Provider: "openai"},
	}
	if pick, err := PickConversationAccount(mixedReq); err != nil || pick.Handled || !reflect.DeepEqual(pick.ExcludeCandidates, []string{"acct-a"}) {
		t.Fatalf("mixed provider request should exclude exhausted agy candidate: %+v, %v", pick, err)
	}

	// All candidates exhausted with EnforceLimits=false leaves ExcludeCandidates empty so CPA does not return auth_not_found.
	allExhaustedReq := pickReq
	allExhaustedReq.Candidates = pickReq.Candidates[:1]
	if pick, err := PickConversationAccount(allExhaustedReq); err != nil || pick.Handled || pick.Reject || len(pick.ExcludeCandidates) != 0 {
		t.Fatalf("all exhausted with EnforceLimits=false must not exclude all candidates: %+v, %v", pick, err)
	}

	// With EnforceLimits=true and all candidates exhausted, return native 429 reject with Retry-After.
	enforceCfg := cfg
	enforceCfg.EnforceLimits = true
	config.Set(enforceCfg)
	if pick, err := PickConversationAccount(allExhaustedReq); err != nil || !pick.Handled || !pick.Reject || pick.RejectHTTPStatus != http.StatusTooManyRequests || pick.RejectCode != "agy_quota_exhausted" || pick.RejectRetryAfterSeconds <= 0 {
		t.Fatalf("all exhausted with EnforceLimits=true should return native 429 reject: %+v, %v", pick, err)
	}
	config.Set(cfg)

	// acp-fat soft affinity skips an exhausted warm account and excludes it so CPA routes to acct-b.
	history := []openai.Message{
		{Role: "user", Content: json.RawMessage(`"hi"`)},
		{Role: "assistant", Content: json.RawMessage(`"there"`)},
	}
	tKey := acp.TranscriptKey(nil, history)
	acp.SaveAffinity(tKey, sessionA)
	affinityReq := pickReq
	affinityReq.Options.Headers = http.Header{http.CanonicalHeaderKey(agytypes.ACPAffinityHeader): []string{tKey}}
	if pick, err := PickConversationAccount(affinityReq); err != nil || pick.Handled || !reflect.DeepEqual(pick.ExcludeCandidates, []string{"acct-a"}) {
		t.Fatalf("exhausted soft affinity target should be skipped and excluded: %+v, %v", pick, err)
	}

	// Explicit handoff prefers non-exhausted alternate over higher-priority exhausted alternate.
	ownerHome := config.SessionHome(t.TempDir())
	ref := ConversationRef{NativeID: "native-1", Home: ownerHome, Managed: true}
	handoffReq := pickReq
	handoffReq.Options.Headers = http.Header{
		http.CanonicalHeaderKey(agytypes.ConversationHeader): []string{ref.ClientID()},
		http.CanonicalHeaderKey(agytypes.HandoffHeader):      []string{"true"},
	}
	if pick, err := PickConversationAccount(handoffReq); err != nil || !pick.Handled || pick.AuthID != "acct-b" {
		t.Fatalf("handoff should prefer non-exhausted alternate acct-b: %+v, %v", pick, err)
	}

	if fetchCalls != callsAfterWarm {
		t.Fatalf("scheduler.pick triggered FetchLimitsFunc %d times, want 0", fetchCalls-callsAfterWarm)
	}
}
