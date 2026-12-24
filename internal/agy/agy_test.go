package agy

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

func TestParseAgyModelLines(t *testing.T) {
	models, mapping := ParseModelLines(`
gemini-3.6-flash-high	Gemini 3.6 Flash (High)
gemini-3.6-flash-medium    Gemini 3.6 Flash (Medium)
gemini-4-hydrogen-xhigh	Gemini 4 Hydrogen (XHigh)
* Claude Sonnet 4.6 (Thinking)
`)
	if len(models) != 6 {
		t.Fatalf("len(models) = %d, want 6: %#v", len(models), models)
	}
	if mapping["agy/gemini-3.6-flash-high"] != "gemini-3.6-flash-high" {
		t.Fatalf("unexpected mapping: %#v", mapping)
	}
	if got := mapping["agy/gemini-3.6-flash"]; got != "" {
		t.Fatalf("synthesized base model must not map to a native ID, got %q: %#v", got, mapping)
	}
	if mapping["agy/gemini-4-hydrogen-xhigh"] != "gemini-4-hydrogen-xhigh" || mapping["agy/gemini-4-hydrogen"] != "" {
		t.Fatalf("gemini-4-hydrogen mapping unexpected: %#v", mapping)
	}
	if mapping["agy/claude-sonnet-4-6-thinking"] != "Claude Sonnet 4.6 (Thinking)" {
		t.Fatalf("legacy label mapping missing: %#v", mapping)
	}

	byID := map[string]pluginabi.ModelInfo{}
	for _, m := range models {
		byID[m.ID] = m
		if m.Name != m.ID {
			t.Fatalf("model %q has Name=%q, want %q", m.ID, m.Name, m.ID)
		}
	}
	if byID["agy/gemini-3.6-flash-high"].DisplayName != "Gemini 3.6 Flash (High)" {
		t.Fatalf("unexpected DisplayName for gemini-3.6-flash-high: %q", byID["agy/gemini-3.6-flash-high"].DisplayName)
	}
	if byID["agy/gemini-3.6-flash"].DisplayName != "Gemini 3.6 Flash" {
		t.Fatalf("unexpected DisplayName for base gemini-3.6-flash: %q", byID["agy/gemini-3.6-flash"].DisplayName)
	}
	if byID["agy/gemini-4-hydrogen-xhigh"].DisplayName != "Gemini 4 Hydrogen (XHigh)" {
		t.Fatalf("unexpected DisplayName for gemini-4-hydrogen-xhigh: %q", byID["agy/gemini-4-hydrogen-xhigh"].DisplayName)
	}
	if byID["agy/gemini-4-hydrogen"].DisplayName != "Gemini 4 Hydrogen" {
		t.Fatalf("unexpected DisplayName for base gemini-4-hydrogen: %q", byID["agy/gemini-4-hydrogen"].DisplayName)
	}

	rawModels, _ := ParseModelLines(`
gemini-3.8-flash-high
gemini-4-hydrogen-max
gpt-oss-120b-medium
claude-sonnet-4-6
`)
	rawByID := map[string]pluginabi.ModelInfo{}
	for _, m := range rawModels {
		rawByID[m.ID] = m
	}
	if rawByID["agy/gemini-3.8-flash"].DisplayName != "Gemini 3.8 Flash" {
		t.Fatalf("unexpected humanized DisplayName for raw base slug: %q", rawByID["agy/gemini-3.8-flash"].DisplayName)
	}
	if rawByID["agy/gemini-4-hydrogen"].DisplayName != "Gemini 4 Hydrogen" || rawByID["agy/gemini-4-hydrogen-max"].DisplayName != "Gemini 4 Hydrogen (Max)" {
		t.Fatalf("unexpected humanized DisplayName for raw max slug: %#v", rawByID)
	}
	if rawByID["agy/gpt-oss-120b"].DisplayName != "GPT-OSS 120B" {
		t.Fatalf("unexpected humanized DisplayName for raw base slug: %q", rawByID["agy/gpt-oss-120b"].DisplayName)
	}
	if rawByID["agy/claude-sonnet-4-6"].DisplayName != "Claude Sonnet 4.6" {
		t.Fatalf("unexpected humanized DisplayName for raw claude slug: %q", rawByID["agy/claude-sonnet-4-6"].DisplayName)
	}

	// A variant-only listing must not synthesize a native base mapping: the bare
	// family ID is resolved to a concrete variant on demand. A directly listed
	// bare label keeps its own mapping regardless of line order.
	variantOnly, variantMapping := ParseModelLines("* Gemini 4 Hydrogen (XHigh)\n")
	if len(variantOnly) != 2 {
		t.Fatalf("len(variantOnly) = %d, want 2: %#v", len(variantOnly), variantOnly)
	}
	if got := variantMapping["agy/gemini-4-hydrogen"]; got != "" {
		t.Fatalf("variant-only listing mapped base to %q", got)
	}
	if got := variantMapping["agy/gemini-4-hydrogen-xhigh"]; got != "Gemini 4 Hydrogen (XHigh)" {
		t.Fatalf("variant mapping = %q", got)
	}
	for i := 0; i < 20; i++ {
		nativeByID := map[string]string{}
		MergeDiscoveredNativeMap(nativeByID, variantMapping)
		for _, key := range []string{"gemini-4-hydrogen", "agy/gemini-4-hydrogen", "antigravity/gemini-4-hydrogen"} {
			if got := nativeByID[key]; got != "" {
				t.Fatalf("nativeByID[%q] = %q, want empty", key, got)
			}
		}
	}
	for _, lines := range []string{
		"* Gemini 4 Hydrogen\n* Gemini 4 Hydrogen (XHigh)\n",
		"* Gemini 4 Hydrogen (XHigh)\n* Gemini 4 Hydrogen\n",
	} {
		_, labelMapping := ParseModelLines(lines)
		if got := labelMapping["agy/gemini-4-hydrogen"]; got != "Gemini 4 Hydrogen" {
			t.Fatalf("ParseModelLines(%q) mapping[\"agy/gemini-4-hydrogen\"] = %q, want %q", lines, got, "Gemini 4 Hydrogen")
		}
		nativeByID := map[string]string{}
		MergeDiscoveredNativeMap(nativeByID, labelMapping)
		if got := nativeByID["gemini-4-hydrogen"]; got != "Gemini 4 Hydrogen" {
			t.Fatalf("lines %q: nativeByID[gemini-4-hydrogen] = %q, want label", lines, got)
		}
	}
}

func TestHumanizeModelName(t *testing.T) {
	tests := map[string]string{
		"gemini-3.8-flash-high":        "Gemini 3.8 Flash (High)",
		"gemini-3.8-flash":             "Gemini 3.8 Flash",
		"gemini-4-hydrogen-xhigh":      "Gemini 4 Hydrogen (XHigh)",
		"gemini-4-hydrogen-x-high":     "Gemini 4 Hydrogen (XHigh)",
		"gemini-4-hydrogen-extra-high": "Gemini 4 Hydrogen (XHigh)",
		"gemini-4-hydrogen-max":        "Gemini 4 Hydrogen (Max)",
		"gemini-4-hydrogen":            "Gemini 4 Hydrogen",
		"gpt-oss-120b-medium":          "GPT-OSS 120B (Medium)",
		"gpt-oss-120b":                 "GPT-OSS 120B",
		"claude-sonnet-4-6":            "Claude Sonnet 4.6",
		"claude-opus-4-6-thinking":     "Claude Opus 4.6 (Thinking)",
		"default":                      "Antigravity CLI (default model)",
	}
	for slug, want := range tests {
		got := HumanizeModelName(slug)
		if got != want {
			t.Errorf("HumanizeModelName(%q) = %q, want %q", slug, got, want)
		}
	}
}

func TestStandardBuiltinModelsHaveCleanNames(t *testing.T) {
	for _, m := range StandardBuiltinModels() {
		if m.DisplayName == "" || LooksLikeModelSlug(m.DisplayName) {
			t.Fatalf("builtin model %s has ugly slug DisplayName %q", m.ID, m.DisplayName)
		}
		if m.Name != m.ID {
			t.Fatalf("builtin model %s has Name %q, want %q", m.ID, m.Name, m.ID)
		}
	}
}

func TestAgyArgs(t *testing.T) {
	cfg := config.Default()
	cfg.DangerouslySkipPermissions = true
	cfg.Sandbox = true
	opts := agytypes.Options{
		NativeModel:     "gemini-3.8-flash",
		OutputFormat:    "stream-json",
		ConversationID:  "test-conv-123",
		ReasoningEffort: "high",
	}
	got := Args(cfg, opts)
	want := []string{
		"--output-format", "stream-json",
		"--print-timeout", "30m",
		"--disable-slash-commands",
		"--dangerously-skip-permissions",
		"--sandbox",
		"--model", "gemini-3.8-flash",
		"--conversation", "test-conv-123",
		"--effort", "high",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Args() = %#v, want %#v", got, want)
	}
}

func TestAgyArgsResolvesConflict(t *testing.T) {
	cfg := config.Default()
	cases := []struct {
		model  string
		effort string
		want   []string
	}{
		{
			model:  "gemini-3.8-flash-high",
			effort: "low",
			want: []string{
				"--output-format", "json",
				"--print-timeout", "30m",
				"--disable-slash-commands",
				"--model", "gemini-3.8-flash",
				"--effort", "low",
			},
		},
		{
			model:  "gemini-4-hydrogen-xhigh",
			effort: "max",
			want: []string{
				"--output-format", "json",
				"--print-timeout", "30m",
				"--disable-slash-commands",
				"--model", "gemini-4-hydrogen",
				"--effort", "max",
			},
		},
		{
			model:  "gemini-4-hydrogen-max",
			effort: "xhigh",
			want: []string{
				"--output-format", "json",
				"--print-timeout", "30m",
				"--disable-slash-commands",
				"--model", "gemini-4-hydrogen",
				"--effort", "xhigh",
			},
		},
	}
	for _, tc := range cases {
		got := Args(cfg, agytypes.Options{
			NativeModel:     tc.model,
			ReasoningEffort: tc.effort,
		})
		if !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("Args(%q, %q) = %#v, want %#v", tc.model, tc.effort, got, tc.want)
		}
	}
}

func TestAgyArgsClaudeOmitsEffort(t *testing.T) {
	cfg := config.Default()
	opts := agytypes.Options{
		NativeModel:     "claude-sonnet-4-6",
		ReasoningEffort: "high",
	}
	got := Args(cfg, opts)
	want := []string{
		"--output-format", "json",
		"--print-timeout", "30m",
		"--disable-slash-commands",
		"--model", "claude-sonnet-4-6",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Args() = %#v, want %#v", got, want)
	}
}

func TestAgyArgsDenyNativeTools(t *testing.T) {
	cfg := config.Default()
	cfg.DenyNativeTools = true
	args := strings.Join(Args(cfg, agytypes.Options{}), " ")
	if !strings.Contains(args, `--settings {"permissions":{"deny":["command(*)","write_file(*)","mcp(*)","execute_url(*)"]}}`) {
		t.Fatalf("expected deny settings, got %s", args)
	}
	if args := strings.Join(Args(cfg, agytypes.Options{WebSearch: true}), " "); !strings.Contains(args, "execute_url(*)") {
		t.Fatalf("web search turns must still deny URL fetching, got %s", args)
	}
	cfg.DangerouslySkipPermissions = true
	if args := strings.Join(Args(cfg, agytypes.Options{}), " "); strings.Contains(args, "--settings") {
		t.Fatalf("skipped permissions need no deny list, got %s", args)
	}
	cfg = config.Default()
	if args := strings.Join(Args(cfg, agytypes.Options{}), " "); strings.Contains(args, "--settings") {
		t.Fatalf("deny list must be opt-in, got %s", args)
	}
}

func TestAgyArgsOrchestratorOmitsEffort(t *testing.T) {
	cfg := config.Default()
	for _, model := range []string{"gemini-pro-orchestrator", "gemini-pro-orchestrator-argon", "gemini-pro-orchestrator-neon"} {
		got := Args(cfg, agytypes.Options{NativeModel: model, ReasoningEffort: "high"})
		want := []string{
			"--output-format", "json",
			"--print-timeout", "30m",
			"--disable-slash-commands",
			"--model", model,
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("Args(%q) = %#v, want %#v", model, got, want)
		}
	}
}

func TestDefaultEffortSkipsOrchestrator(t *testing.T) {
	if SupportsEffort("agy/gemini-pro-orchestrator") {
		t.Fatal("SupportsEffort(agy/gemini-pro-orchestrator) = true, want false")
	}
	if SupportsEffort("agy/claude-sonnet-4-6") {
		t.Fatal("SupportsEffort(agy/claude-sonnet-4-6) = true, want false")
	}
	if !SupportsEffort("agy/claude-opus-5-5") {
		t.Fatal("SupportsEffort(agy/claude-opus-5-5) = false, want true")
	}
	if !SupportsEffort("agy/gemini-4-neon") {
		t.Fatal("SupportsEffort(agy/gemini-4-neon) = false, want true")
	}
}

func TestResolveExecutionOptions(t *testing.T) {
	useTempModelCache(t)
	InvalidateModels()
	t.Cleanup(InvalidateModels)

	cfg := config.Default()
	cfg.DefaultReasoningEffort = "low"

	// 1. From payload JSON
	payload, _ := json.Marshal(map[string]any{
		"model":            "agy/default",
		"reasoning_effort": "medium",
		"conversation_id":  "conv-from-payload",
	})
	req := pluginabi.ExecutorRequest{
		Model:   "agy/default",
		Payload: payload,
	}
	opts := ResolveExecutionOptions(req, cfg)
	if opts.ReasoningEffort != "medium" {
		t.Fatalf("expected effort 'medium', got %q", opts.ReasoningEffort)
	}
	if opts.ConversationID != "conv-from-payload" {
		t.Fatalf("expected conversation 'conv-from-payload', got %q", opts.ConversationID)
	}

	// 2. From model suffix: e.g. agy/default:high
	req2 := pluginabi.ExecutorRequest{
		Model:   "agy/default:high",
		Payload: []byte(`{"messages":[{"role":"user","content":"hi"}]}`),
	}
	opts2 := ResolveExecutionOptions(req2, cfg)
	if opts2.ReasoningEffort != "high" {
		t.Fatalf("expected effort 'high' from model suffix, got %q", opts2.ReasoningEffort)
	}

	// 3. From headers
	headers := http.Header{}
	headers.Set("X-AGY-Conversation-ID", "conv-from-header")
	headers.Set("X-AGY-Effort", "low")
	req3 := pluginabi.ExecutorRequest{
		Model:   "agy/default",
		Headers: headers,
		Payload: []byte(`{"messages":[{"role":"user","content":"hi"}]}`),
	}
	opts3 := ResolveExecutionOptions(req3, cfg)
	if opts3.ConversationID != "conv-from-header" {
		t.Fatalf("expected conversation 'conv-from-header', got %q", opts3.ConversationID)
	}
	if opts3.ReasoningEffort != "low" {
		t.Fatalf("expected effort 'low', got %q", opts3.ReasoningEffort)
	}

	// 4. Built-in alias: antigravity/gemini-3.8-flash-high splits suffix into high effort and base model gemini-3.8-flash
	req4 := pluginabi.ExecutorRequest{
		Model:   "antigravity/gemini-3.8-flash-high",
		Payload: []byte(`{"messages":[{"role":"user","content":"hi"}]}`),
	}
	opts4 := ResolveExecutionOptions(req4, cfg)
	if opts4.ReasoningEffort != "high" {
		t.Fatalf("expected implicit high effort from gemini-3.8-flash-high, got %q", opts4.ReasoningEffort)
	}
	if opts4.NativeModel != "gemini-3.8-flash" {
		t.Fatalf("expected native model gemini-3.8-flash, got %q", opts4.NativeModel)
	}

	// 5. Explicit model alias (gemini-3.8-flash-high) splits into base model and high effort, ignoring payload low effort
	req5 := pluginabi.ExecutorRequest{
		Model:   "agy/gemini-3.8-flash-high",
		Payload: []byte(`{"messages":[{"role":"user","content":"hi"}],"reasoning_effort":"low"}`),
	}
	opts5 := ResolveExecutionOptions(req5, cfg)
	if opts5.ReasoningEffort != "high" {
		t.Fatalf("expected model alias to take priority for effort, got %q", opts5.ReasoningEffort)
	}
	if opts5.NativeModel != "gemini-3.8-flash" {
		t.Fatalf("expected native model gemini-3.8-flash, got %q", opts5.NativeModel)
	}

	// 6. Colon override on model with effort suffix: gemini-3.8-flash-high:low overrides effort to low and strips -high
	req6 := pluginabi.ExecutorRequest{
		Model:   "agy/gemini-3.8-flash-high:low",
		Payload: []byte(`{"messages":[{"role":"user","content":"hi"}]}`),
	}
	opts6 := ResolveExecutionOptions(req6, cfg)
	if opts6.ReasoningEffort != "low" {
		t.Fatalf("expected colon override to set effort to 'low', got %q", opts6.ReasoningEffort)
	}
	if opts6.NativeModel != "gemini-3.8-flash" {
		t.Fatalf("expected native model gemini-3.8-flash after stripping conflicting suffix, got %q", opts6.NativeModel)
	}

	// 7. Base model gemini-3.8-flash with payload reasoning_effort
	req7 := pluginabi.ExecutorRequest{
		Model:   "agy/gemini-3.8-flash",
		Payload: []byte(`{"messages":[{"role":"user","content":"hi"}],"reasoning_effort":"low"}`),
	}
	opts7 := ResolveExecutionOptions(req7, cfg)
	if opts7.ReasoningEffort != "low" {
		t.Fatalf("expected effort 'low' from payload, got %q", opts7.ReasoningEffort)
	}
	if opts7.NativeModel != "gemini-3.8-flash" {
		t.Fatalf("expected native model gemini-3.8-flash, got %q", opts7.NativeModel)
	}

	// 8. Base model without any effort provided falls back to model default (high)
	req8 := pluginabi.ExecutorRequest{
		Model:   "agy/gemini-3.8-flash",
		Payload: []byte(`{"messages":[{"role":"user","content":"hi"}]}`),
	}
	opts8 := ResolveExecutionOptions(req8, config.Default())
	if opts8.ReasoningEffort != "high" {
		t.Fatalf("expected fallback effort 'high' for base gemini model, got %q", opts8.ReasoningEffort)
	}
	if opts8.NativeModel != "gemini-3.8-flash" {
		t.Fatalf("expected native model gemini-3.8-flash, got %q", opts8.NativeModel)
	}

	// 9. Claude model does not support effort and effort is cleared
	req9 := pluginabi.ExecutorRequest{
		Model:   "agy/claude-sonnet-4-6",
		Payload: []byte(`{"messages":[{"role":"user","content":"hi"}],"reasoning_effort":"high"}`),
	}
	opts9 := ResolveExecutionOptions(req9, cfg)
	if opts9.ReasoningEffort != "" {
		t.Fatalf("expected effort to be cleared for claude model, got %q", opts9.ReasoningEffort)
	}
	if opts9.NativeModel != "claude-sonnet-4-6" {
		t.Fatalf("expected native model claude-sonnet-4-6, got %q", opts9.NativeModel)
	}

	// 10. CLIProxyAPI thinking suffix that the host passed through: agy/gemini-3.8-flash(low)
	req10 := pluginabi.ExecutorRequest{
		Model:   "agy/gemini-3.8-flash(low)",
		Payload: []byte(`{"messages":[{"role":"user","content":"hi"}],"reasoning_effort":"high"}`),
	}
	opts10 := ResolveExecutionOptions(req10, cfg)
	if opts10.ReasoningEffort != "low" || opts10.NativeModel != "gemini-3.8-flash" {
		t.Fatalf("expected low effort on gemini-3.8-flash from (low) suffix, got %q on %q", opts10.ReasoningEffort, opts10.NativeModel)
	}

	// 11. A numeric budget suffix is stripped from the model and falls back to other sources
	req11 := pluginabi.ExecutorRequest{
		Model:   "agy/gemini-3.8-flash(8192)",
		Payload: []byte(`{"messages":[{"role":"user","content":"hi"}],"reasoning_effort":"medium"}`),
	}
	opts11 := ResolveExecutionOptions(req11, cfg)
	if opts11.ReasoningEffort != "medium" || opts11.NativeModel != "gemini-3.8-flash" {
		t.Fatalf("expected payload effort on gemini-3.8-flash, got %q on %q", opts11.ReasoningEffort, opts11.NativeModel)
	}

	// 12. Extended effort levels (xhigh, max) across model suffix, colon override, paren suffix, payload, header, and alias normalization
	extendedCases := []struct {
		name       string
		req        pluginabi.ExecutorRequest
		wantModel  string
		wantEffort string
	}{
		{
			name: "dash xhigh suffix",
			req: pluginabi.ExecutorRequest{
				Model:   "agy/gemini-4-hydrogen-xhigh",
				Payload: []byte(`{"messages":[{"role":"user","content":"hi"}]}`),
			},
			wantModel:  "gemini-4-hydrogen",
			wantEffort: "xhigh",
		},
		{
			name: "dash extra-high alias suffix",
			req: pluginabi.ExecutorRequest{
				Model:   "agy/gemini-4-hydrogen-extra-high",
				Payload: []byte(`{"messages":[{"role":"user","content":"hi"}]}`),
			},
			wantModel:  "gemini-4-hydrogen",
			wantEffort: "xhigh",
		},
		{
			name: "dash max suffix",
			req: pluginabi.ExecutorRequest{
				Model:   "agy/gemini-4-hydrogen-max",
				Payload: []byte(`{"messages":[{"role":"user","content":"hi"}]}`),
			},
			wantModel:  "gemini-4-hydrogen",
			wantEffort: "max",
		},
		{
			name: "colon xhigh on default",
			req: pluginabi.ExecutorRequest{
				Model:   "agy/default:xhigh",
				Payload: []byte(`{"messages":[{"role":"user","content":"hi"}]}`),
			},
			wantModel:  "",
			wantEffort: "xhigh",
		},
		{
			name: "colon max overrides dash suffix",
			req: pluginabi.ExecutorRequest{
				Model:   "agy/gemini-4-hydrogen-xhigh:max",
				Payload: []byte(`{"messages":[{"role":"user","content":"hi"}]}`),
			},
			wantModel:  "gemini-4-hydrogen",
			wantEffort: "max",
		},
		{
			name: "paren xhigh suffix",
			req: pluginabi.ExecutorRequest{
				Model:   "agy/gemini-4-hydrogen(xhigh)",
				Payload: []byte(`{"messages":[{"role":"user","content":"hi"}],"reasoning_effort":"low"}`),
			},
			wantModel:  "gemini-4-hydrogen",
			wantEffort: "xhigh",
		},
		{
			name: "paren max suffix",
			req: pluginabi.ExecutorRequest{
				Model:   "agy/gemini-4-hydrogen(max)",
				Payload: []byte(`{"messages":[{"role":"user","content":"hi"}]}`),
			},
			wantModel:  "gemini-4-hydrogen",
			wantEffort: "max",
		},
		{
			name: "payload xhigh",
			req: pluginabi.ExecutorRequest{
				Model:   "agy/gemini-4-hydrogen",
				Payload: []byte(`{"messages":[{"role":"user","content":"hi"}],"reasoning_effort":"xhigh"}`),
			},
			wantModel:  "gemini-4-hydrogen",
			wantEffort: "xhigh",
		},
		{
			name: "header x-high alias",
			req: func() pluginabi.ExecutorRequest {
				h := http.Header{}
				h.Set("X-AGY-Effort", "x-high")
				return pluginabi.ExecutorRequest{
					Model:   "agy/gemini-4-hydrogen",
					Headers: h,
					Payload: []byte(`{"messages":[{"role":"user","content":"hi"}]}`),
				}
			}(),
			wantModel:  "gemini-4-hydrogen",
			wantEffort: "xhigh",
		},
		{
			name: "header max",
			req: func() pluginabi.ExecutorRequest {
				h := http.Header{}
				h.Set("X-Reasoning-Effort", "max")
				return pluginabi.ExecutorRequest{
					Model:   "agy/gemini-4-hydrogen",
					Headers: h,
					Payload: []byte(`{"messages":[{"role":"user","content":"hi"}]}`),
				}
			}(),
			wantModel:  "gemini-4-hydrogen",
			wantEffort: "max",
		},
		{
			name: "claude clears max effort",
			req: pluginabi.ExecutorRequest{
				Model:   "agy/claude-opus-4-6-thinking",
				Payload: []byte(`{"messages":[{"role":"user","content":"hi"}],"reasoning_effort":"max"}`),
			},
			wantModel:  "claude-opus-4-6-thinking",
			wantEffort: "",
		},
	}
	for _, tc := range extendedCases {
		got := ResolveExecutionOptions(tc.req, cfg)
		if got.NativeModel != tc.wantModel || got.ReasoningEffort != tc.wantEffort {
			t.Errorf("%s: got (model=%q, effort=%q), want (%q, %q)", tc.name, got.NativeModel, got.ReasoningEffort, tc.wantModel, tc.wantEffort)
		}
	}
}

func TestClassifyAgyErrorModelNotFoundUsesHostCode(t *testing.T) {
	pe := pluginabi.AsError(ClassifyError(errors.New("invalid model selection: nope"), ""))
	if pe.Code != pluginabi.ErrorCodeModelNotFound || pe.HTTPStatus != http.StatusNotFound {
		t.Fatalf("expected %s/404, got %s/%d", pluginabi.ErrorCodeModelNotFound, pe.Code, pe.HTTPStatus)
	}
}

func TestClassifyAgyErrorPermissionDeniedAndTOSViolation(t *testing.T) {
	t.Cleanup(func() { config.Set(config.Default()) })

	// Plain-text ToS banners stay agy_permission_denied (403) even when auto_disable_tos is true.
	tosMsg := "This service has been disabled in this account for violation\n of Terms of Service. Please submit an appeal to continue using\n this product."
	tosErr := pluginabi.AsError(ClassifyError(errors.New(tosMsg), ""))
	if tosErr.Code != "agy_permission_denied" || tosErr.HTTPStatus != http.StatusForbidden || tosErr.Retryable {
		t.Fatalf("plain-text TOS classification (default) = %#v, want non-retryable 403 agy_permission_denied", tosErr)
	}

	structuredStderr := "AGY_ERROR: {\"short_error\":\"access denied\",\"status\":\"PERMISSION_DENIED\",\"error_code\":403,\"reason\":\"TOS_VIOLATION\"}\n"
	// With auto_disable_tos disabled (default), structured TOS_VIOLATION stays agy_permission_denied.
	structuredOff := pluginabi.AsError(ClassifyError(errors.New("exit status 1"), structuredStderr))
	if structuredOff.Code != "agy_permission_denied" || structuredOff.HTTPStatus != http.StatusForbidden {
		t.Fatalf("structured TOS (auto_disable_tos=false) = %#v, want 403 agy_permission_denied", structuredOff)
	}

	// With auto_disable_tos enabled, structured TOS_VIOLATION returns *StructuredTOSError wrapping tos_violation/403.
	cfg := config.Default()
	cfg.AutoDisableTOS = true
	config.Set(cfg)
	rawOn := ClassifyError(errors.New("exit status 1"), structuredStderr)
	var structuredMarker *StructuredTOSError
	if !errors.As(rawOn, &structuredMarker) {
		t.Fatalf("structured TOS (auto_disable_tos=true) missing *StructuredTOSError wrapper: %#v", rawOn)
	}
	structuredOn := pluginabi.AsError(rawOn)
	if structuredOn.Code != ErrorCodeTOSViolation || structuredOn.HTTPStatus != http.StatusForbidden || !structuredOn.CredentialScoped {
		t.Fatalf("structured TOS (auto_disable_tos=true) = %#v, want 403 tos_violation credential_scoped", structuredOn)
	}

	// Plain-text TOS never becomes tos_violation even when auto_disable_tos is enabled.
	plainOn := pluginabi.AsError(ClassifyError(errors.New(tosMsg), ""))
	if plainOn.Code != "agy_permission_denied" || plainOn.HTTPStatus != http.StatusForbidden {
		t.Fatalf("plain-text TOS (auto_disable_tos=true) = %#v, want agy_permission_denied", plainOn)
	}

	permErr := pluginabi.AsError(ClassifyError(errors.New("PERMISSION_DENIED: missing scope"), ""))
	if permErr.Code != "agy_permission_denied" || permErr.HTTPStatus != http.StatusForbidden || permErr.CredentialScoped {
		t.Fatalf("unexpected permission denied classification: %#v", permErr)
	}
}

func TestClassifyAgyErrorCreditExhaustionSetsCredentialScoped(t *testing.T) {
	creditErr := pluginabi.AsError(ClassifyError(errors.New("credits balance is too low"), ""))
	if !creditErr.CredentialScoped || creditErr.HTTPStatus != http.StatusTooManyRequests {
		t.Fatalf("expected CredentialScoped 429 for credit exhaustion, got %#v", creditErr)
	}
	quotaErr := pluginabi.AsError(ClassifyError(errors.New("model quota reached, resets in 5m"), ""))
	if quotaErr.CredentialScoped || quotaErr.HTTPStatus != http.StatusTooManyRequests || quotaErr.Code != "agy_rate_limit" {
		t.Fatalf("model-group quota must stay model-scoped, got %#v", quotaErr)
	}
}

func TestClassifyAndHandleTransientRateLimit(t *testing.T) {
	cfg := config.Default()
	cfg.LimitsTracking = true
	cfg.EnforceLimits = true
	cfg.AccountHome = t.TempDir()
	InvalidateLimits()
	t.Cleanup(InvalidateLimits)

	err := ClassifyError(errors.New("too many requests; retry in 12s"), "")
	pe := pluginabi.AsError(err)
	if pe.Code != pluginabi.ErrorCodeTransientRateLimit || pe.HTTPStatus != http.StatusTooManyRequests || pe.RetryAfterSeconds != 12 || pe.CredentialScoped {
		t.Fatalf("transient 429 = %#v", pe)
	}
	_ = HandleExecutionError(cfg, "gemini-4-hydrogen", err)
	if checkErr := CheckModelLimits(cfg, "gemini-4-hydrogen"); checkErr != nil {
		t.Fatalf("transient 429 must not record runtime quota exhaustion: %v", checkErr)
	}
}

func TestEnrichModelInfoPopulatesThinkingAndModalities(t *testing.T) {
	models := CloneModels([]pluginabi.ModelInfo{
		{ID: "agy/gemini-4-hydrogen"},
		{ID: "agy/claude-sonnet-4-6"},
		{ID: "agy/gemini-pro-orchestrator"},
		{ID: "agy/claude-opus-5-5"},
		{ID: "agy/gpt-oss-120b"},
		{ID: "agy/gemini-3.1-flash-image"},
		{ID: "agy/gemini-3.5-flash-lite"},
	})
	if models[0].InputTokenLimit != 1048576 || models[0].OutputTokenLimit != 65536 {
		t.Fatalf("gemini token limits = (%d, %d)", models[0].InputTokenLimit, models[0].OutputTokenLimit)
	}
	if models[0].Thinking == nil || !reflect.DeepEqual(models[0].Thinking.Levels, []string{"low", "medium", "high", "xhigh", "max"}) {
		t.Fatalf("gemini thinking = %#v", models[0].Thinking)
	}
	if !reflect.DeepEqual(models[0].SupportedInputModalities, []string{"text", "image", "audio", "video"}) || !reflect.DeepEqual(models[0].SupportedOutputModalities, []string{"text"}) {
		t.Fatalf("gemini modalities = in:%#v out:%#v", models[0].SupportedInputModalities, models[0].SupportedOutputModalities)
	}
	if models[1].Thinking != nil || models[1].InputTokenLimit != 200000 || models[1].OutputTokenLimit != 64000 {
		t.Fatalf("claude 4.x model = %#v", models[1])
	}
	if !reflect.DeepEqual(models[1].SupportedInputModalities, []string{"text", "image"}) || !reflect.DeepEqual(models[1].SupportedOutputModalities, []string{"text"}) {
		t.Fatalf("claude modalities = in:%#v out:%#v", models[1].SupportedInputModalities, models[1].SupportedOutputModalities)
	}
	if models[2].Thinking != nil {
		t.Fatalf("orchestrator should not advertise effort levels: %#v", models[2].Thinking)
	}
	if models[3].Thinking == nil || models[3].InputTokenLimit != 1000000 || models[3].OutputTokenLimit != 128000 {
		t.Fatalf("claude 5.x model = %#v", models[3])
	}
	if models[4].InputTokenLimit != 114000 || models[4].OutputTokenLimit != 32768 || !reflect.DeepEqual(models[4].SupportedInputModalities, []string{"text"}) || !reflect.DeepEqual(models[4].SupportedOutputModalities, []string{"text"}) {
		t.Fatalf("gpt-oss model = %#v", models[4])
	}
	if models[5].InputTokenLimit != 0 || models[5].OutputTokenLimit != 0 || !reflect.DeepEqual(models[5].SupportedInputModalities, []string{"text", "image"}) || !reflect.DeepEqual(models[5].SupportedOutputModalities, []string{"text", "image"}) {
		t.Fatalf("image model = %#v", models[5])
	}
	if models[6].InputTokenLimit != 1048576 || models[6].OutputTokenLimit != 65535 {
		t.Fatalf("flash-lite limits = (%d, %d)", models[6].InputTokenLimit, models[6].OutputTokenLimit)
	}

	// Variant-derived effort levels: base models get only discovered variant efforts,
	// and variant entries themselves do not advertise Thinking levels.
	discovered, _ := ParseModelLines(`
gemini-4-carbon-low	Gemini 4 Carbon (Low)
gemini-4-carbon-high	Gemini 4 Carbon (High)
claude-opus-5-5-low	Claude Opus 5.5 (Low)
claude-opus-5-5-high	Claude Opus 5.5 (High)
claude-sonnet-4-6	Claude Sonnet 4.6
`)
	byID := map[string]pluginabi.ModelInfo{}
	for _, m := range discovered {
		byID[m.ID] = m
	}
	if got := byID["agy/gemini-4-carbon"].Thinking; got == nil || !reflect.DeepEqual(got.Levels, []string{"low", "high"}) {
		t.Fatalf("gemini-4-carbon thinking = %#v, want [low high]", got)
	}
	if got := byID["agy/gemini-4-carbon-high"].Thinking; got != nil || len(byID["agy/gemini-4-carbon-high"].SupportedParameters) != 0 {
		t.Fatalf("variant model should not advertise thinking: %#v", byID["agy/gemini-4-carbon-high"])
	}
	if got := byID["agy/claude-opus-5-5"].Thinking; got == nil || !reflect.DeepEqual(got.Levels, []string{"low", "high"}) {
		t.Fatalf("claude-opus-5-5 thinking = %#v, want [low high]", got)
	}
	if got := byID["agy/claude-sonnet-4-6"].Thinking; got != nil {
		t.Fatalf("claude-sonnet-4-6 thinking = %#v, want nil", got)
	}
}

func TestClassifyAgyErrorUnsupportedEffortIsRequestScoped(t *testing.T) {
	cases := []string{
		`invalid model selection (--model "gemini-4-hydrogen" --effort "max"): gemini-4-hydrogen has no "max" effort (available: low, medium, high, xhigh)`,
		`invalid model selection (--model "gemini-3.8-flash" --effort "xhigh"): gemini-3.8-flash has no "xhigh" effort (available: low, medium, high)`,
		`invalid model selection (--model "gemini-4-hydrogen" --effort "invalid"): invalid --effort "invalid" (valid: low, medium, high, xhigh, max)`,
		`invalid model selection (--model "claude-sonnet-4-6" --effort "max"): --effort is not supported for model "claude-sonnet-4-6"`,
	}
	for _, msg := range cases {
		pe := pluginabi.AsError(ClassifyError(errors.New(msg), ""))
		if pe.Code != pluginabi.ErrorCodeRequestScoped || pe.HTTPStatus != http.StatusBadRequest {
			t.Fatalf("ClassifyError(%q) = %s/%d, want %s/400", msg, pe.Code, pe.HTTPStatus, pluginabi.ErrorCodeRequestScoped)
		}
	}
}

func TestParseAgyJSONOutputUsesTerminalLine(t *testing.T) {
	got, err := ParseJSONOutput([]byte("diagnostic\n{\"status\":\"SUCCESS\",\"response\":\"ok\"}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "SUCCESS" || got.Response != "ok" {
		t.Fatalf("unexpected result: %#v", got)
	}
}

func TestRunJSONContextCancelsProcess(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stub is a shell script")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "agy")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nsleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.BinaryPath = bin
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(30*time.Millisecond, cancel)
	start := time.Now()
	_, _, err := RunJSONContext(ctx, cfg, agytypes.Options{}, "hi")
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("RunJSONContext took %s after cancel", elapsed)
	}
	pe := pluginabi.AsError(err)
	if pe.Code != pluginabi.ErrorCodeConnectionLifecycle || pe.HTTPStatus != pluginabi.StatusClientClosedRequest {
		t.Fatalf("got %#v, want %s/%d", pe, pluginabi.ErrorCodeConnectionLifecycle, pluginabi.StatusClientClosedRequest)
	}
}

func TestLoadCatalogContextCancelDoesNotPoisonBackoff(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stub is a shell script")
	}
	useTempModelCache(t)
	InvalidateModels()
	t.Cleanup(InvalidateModels)
	dir := t.TempDir()
	bin := filepath.Join(dir, "agy")
	script := "#!/bin/sh\nif [ ! -f \"" + filepath.Join(dir, "fast") + "\" ]; then sleep 2; fi\nprintf 'gemini-4-hydrogen\\tGemini 4 Hydrogen\\n'\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.BinaryPath = bin
	cfg.Mode = config.ModePrint
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(30*time.Millisecond, cancel)
	if _, _, ok := LoadCatalogContext(ctx, cfg); ok {
		t.Fatal("canceled LoadCatalogContext should report ok=false")
	}
	if err := os.WriteFile(filepath.Join(dir, "fast"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	models, _, ok := LoadCatalogContext(context.Background(), cfg)
	if !ok || len(models) == 0 {
		t.Fatalf("follow-up LoadCatalogContext was poisoned by cancel: ok=%v len=%d", ok, len(models))
	}
}

func TestCurrentLimitsContextCancelDoesNotPoisonCache(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stub is a shell script")
	}
	InvalidateLimits()
	t.Cleanup(InvalidateLimits)
	dir := t.TempDir()
	bin := filepath.Join(dir, "agy")
	fastFile := filepath.Join(dir, "fast")
	script := "#!/bin/sh\nif [ ! -f \"" + fastFile + "\" ]; then sleep 2; fi\nprintf '{\"status\":\"SUCCESS\",\"command\":{\"name\":\"usage\",\"data\":{\"groups\":[{\"name\":\"G\",\"description\":\"Models within this group: Gemini 4 Hydrogen\",\"buckets\":[{\"id\":\"b1\",\"window\":\"5h\",\"remaining_fraction\":1}]}]}}}\n'\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.BinaryPath = bin
	cfg.AccountHome = t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(30*time.Millisecond, cancel)
	if _, _, err := CurrentLimitsContext(ctx, cfg); pluginabi.AsError(err).Code != pluginabi.ErrorCodeConnectionLifecycle {
		t.Fatalf("expected connection_lifecycle error on cancel, got %v", err)
	}
	if err := os.WriteFile(fastFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	limits, _, err := CurrentLimitsContext(context.Background(), cfg)
	if err != nil || limits == nil || len(limits.Groups) != 1 {
		t.Fatalf("follow-up CurrentLimitsContext was poisoned by cancel: limits=%#v err=%v", limits, err)
	}
}

func useTempModelCache(t *testing.T) {
	t.Helper()
	previous := ModelCacheDirOverride
	ModelCacheDirOverride = t.TempDir()
	t.Cleanup(func() { ModelCacheDirOverride = previous })
}
