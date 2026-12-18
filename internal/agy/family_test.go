package agy

import (
	"context"
	"testing"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

func TestBareGeminiFamilyHelpers(t *testing.T) {
	cases := []struct {
		id      string
		family  string
		variant string
		ok      bool
	}{
		{"gemini-4-neon-high", "gemini-4-neon", "high", true},
		{"gemini-3.8-flash-tiered", "gemini-3.8-flash", "tiered", true},
		{"gemini-4-neon", "", "", false},
		{"claude-opus-5-5-high", "", "", false},
	}
	for _, tc := range cases {
		family, variant, ok := BareGeminiFamilyID(tc.id)
		if family != tc.family || variant != tc.variant || ok != tc.ok {
			t.Fatalf("BareGeminiFamilyID(%q) = (%q, %q, %v), want (%q, %q, %v)", tc.id, family, variant, ok, tc.family, tc.variant, tc.ok)
		}
	}
	if !IsBareGeminiFamilyID("gemini-4-neon") || IsBareGeminiFamilyID("gemini-4-neon-high") {
		t.Fatal("IsBareGeminiFamilyID mismatch")
	}
	if got := NormalizeThinkingLevelString("THINKING_LEVEL_MAX"); got != "max" {
		t.Fatalf("NormalizeThinkingLevelString(THINKING_LEVEL_MAX) = %q", got)
	}
	if got := NormalizeThinkingLevelString("EXTRA_HIGH"); got != "xhigh" {
		t.Fatalf("NormalizeThinkingLevelString(EXTRA_HIGH) = %q", got)
	}
	if BareGeminiVariantPriority("high") != 0 || BareGeminiVariantPriority("tiered") != 6 || BareGeminiVariantPriority("bogus") != -1 {
		t.Fatal("BareGeminiVariantPriority order mismatch")
	}
}

func TestResolveBareGeminiVariant(t *testing.T) {
	models := []pluginabi.ModelInfo{
		{ID: "agy/gemini-4-neon-high"},
		{ID: "agy/gemini-4-neon-medium"},
		{ID: "agy/gemini-4-neon-low"},
		{ID: "agy/gemini-4-carbon-tiered"},
	}
	if variant, level, ok := ResolveBareGeminiVariant("gemini-4-neon", "low", models); !ok || variant != "gemini-4-neon-low" || level != "low" {
		t.Fatalf("requested low = (%q, %q, %v)", variant, level, ok)
	}
	if variant, level, ok := ResolveBareGeminiVariant("agy/gemini-4-neon", "", models); !ok || variant != "gemini-4-neon-high" || level != "high" {
		t.Fatalf("default order = (%q, %q, %v)", variant, level, ok)
	}
	if variant, level, ok := ResolveBareGeminiVariant("gemini-4-neon", "max", models); !ok || variant != "gemini-4-neon-high" || level != "high" {
		t.Fatalf("missing max falls back to default order = (%q, %q, %v)", variant, level, ok)
	}
	if variant, level, ok := ResolveBareGeminiVariant("gemini-4-carbon", "", models); !ok || variant != "gemini-4-carbon-tiered" || level != "" {
		t.Fatalf("tiered resolution = (%q, %q, %v)", variant, level, ok)
	}
	if _, _, ok := ResolveBareGeminiVariant("gemini-9-unknown", "", models); ok {
		t.Fatal("unknown family must not resolve")
	}
	if _, _, ok := ResolveBareGeminiVariant("gemini-4-neon-high", "", models); ok {
		t.Fatal("suffixed variant must not resolve as a bare family")
	}
}

func TestResolveExecutionOptionsBareGeminiFamily(t *testing.T) {
	useTempModelCache(t)
	InvalidateModels()
	t.Cleanup(InvalidateModels)

	cfg := config.Default()
	discovered := []pluginabi.ModelInfo{
		{ID: "agy/gemini-4-neon-high"},
		{ID: "agy/gemini-4-neon-medium"},
		{ID: "agy/gemini-4-neon-low"},
	}
	stub := func(context.Context, config.Config) ([]pluginabi.ModelInfo, map[string]string, error) {
		return discovered, map[string]string{}, nil
	}
	if _, _, ok := LoadCatalogWithDiscovererContext(context.Background(), cfg, stub); !ok {
		t.Fatal("catalog discovery stub failed")
	}

	opts := ResolveExecutionOptions(pluginabi.ExecutorRequest{
		Model:   "agy/gemini-4-neon",
		Payload: []byte(`{"messages":[{"role":"user","content":"hi"}],"reasoning_effort":"low"}`),
	}, cfg)
	if opts.NativeModel != "gemini-4-neon-low" || opts.ReasoningEffort != "low" {
		t.Fatalf("requested low resolved to model %q effort %q", opts.NativeModel, opts.ReasoningEffort)
	}

	opts = ResolveExecutionOptions(pluginabi.ExecutorRequest{
		Model:   "agy/gemini-4-neon",
		Payload: []byte(`{"messages":[{"role":"user","content":"hi"}],"reasoning_effort":"max"}`),
	}, cfg)
	if opts.NativeModel != "gemini-4-neon-high" || opts.ReasoningEffort != "high" {
		t.Fatalf("requested max resolved to model %q effort %q", opts.NativeModel, opts.ReasoningEffort)
	}

	opts = ResolveExecutionOptions(pluginabi.ExecutorRequest{
		Model:   "agy/gemini-4-neon-medium",
		Payload: []byte(`{"messages":[{"role":"user","content":"hi"}]}`),
	}, cfg)
	if opts.NativeModel != "gemini-4-neon-medium" || opts.ReasoningEffort != "medium" {
		t.Fatalf("direct variant resolved to model %q effort %q", opts.NativeModel, opts.ReasoningEffort)
	}
}
