package agy

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

func TestModelCatalogCacheRoundTrip(t *testing.T) {
	useTempModelCache(t)
	cfg := config.Config{BinaryPath: "agy"}
	models := []pluginabi.ModelInfo{{ID: "agy/gemini-4-neon", Name: "Neon"}, {ID: "agy/default", Name: "Default"}}
	WriteModelCatalogCache(cfg, models, map[string]string{"agy/gemini-4-neon": "gemini-4-neon"})

	gotModels, gotMapping := ReadModelCatalogCache(cfg)
	if len(gotModels) != 2 || gotModels[0].ID != "agy/gemini-4-neon" {
		t.Fatalf("cached models = %+v", gotModels)
	}
	if gotMapping["agy/gemini-4-neon"] != "gemini-4-neon" {
		t.Fatalf("cached mapping = %+v", gotMapping)
	}

	// A cache written for another binary must not apply.
	if other, _ := ReadModelCatalogCache(config.Config{BinaryPath: "other-agy"}); other != nil {
		t.Fatalf("cache leaked across binaries: %+v", other)
	}
}

func TestMergeCatalogModelsPrefersPrimary(t *testing.T) {
	primary := []pluginabi.ModelInfo{{ID: "agy/default", Name: "fresh"}}
	extra := []pluginabi.ModelInfo{{ID: "agy/default", Name: "stale"}, {ID: "agy/gemini-4-neon", Name: "cached"}}
	merged := MergeCatalogModels(primary, extra)
	if len(merged) != 2 || merged[0].Name != "fresh" {
		t.Fatalf("merged = %+v", merged)
	}
	mapping := MergeCatalogMapping(map[string]string{"agy/default": "fresh-native"}, map[string]string{"agy/default": "stale-native", "agy/other": "y"})
	if mapping["agy/default"] != "fresh-native" || mapping["agy/other"] != "y" {
		t.Fatalf("mapping = %+v", mapping)
	}
}

func TestDiscoverModelsFallsBackToCachedCatalog(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stub agy binary is a shell script")
	}
	useTempModelCache(t)
	dir := t.TempDir()
	bin := filepath.Join(dir, "agy")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{BinaryPath: bin}
	WriteModelCatalogCache(cfg, []pluginabi.ModelInfo{{ID: "agy/gemini-4-neon", Name: "Neon"}},
		map[string]string{"agy/gemini-4-neon": "gemini-4-neon"})

	InvalidateModels()
	defer InvalidateModels()
	models := DiscoverModels(cfg)
	for _, model := range models {
		if model.ID == "agy/gemini-4-neon" {
			if model.Name != "agy/gemini-4-neon" {
				t.Fatalf("legacy cached model Name = %q, want agy/gemini-4-neon", model.Name)
			}
			return
		}
	}
	t.Fatalf("cached model missing after a failed discovery: %+v", models)
}

func TestModelCatalogCacheSkipsDiskWithoutUserCacheDir(t *testing.T) {
	previous := ModelCacheDirOverride
	ModelCacheDirOverride = ""
	t.Cleanup(func() { ModelCacheDirOverride = previous })
	t.Setenv("XDG_CACHE_HOME", "")
	t.Setenv("HOME", "")
	if os.Getenv("LOCALAPPDATA") != "" {
		t.Setenv("LOCALAPPDATA", "")
	}
	if path, ok := ModelCatalogCachePath(); ok {
		t.Fatalf("expected no cache path without a user cache dir, got %q", path)
	}
	WriteModelCatalogCache(config.Config{BinaryPath: "agy"}, []pluginabi.ModelInfo{{ID: "agy/default"}}, nil)
	if models, _ := ReadModelCatalogCache(config.Config{BinaryPath: "agy"}); models != nil {
		t.Fatalf("expected no disk cache read, got %+v", models)
	}
}

func TestWriteModelCatalogCacheKeepsOldFileOnInvalidPayload(t *testing.T) {
	useTempModelCache(t)
	cfg := config.Config{BinaryPath: "agy"}
	WriteModelCatalogCache(cfg, []pluginabi.ModelInfo{{ID: "agy/default", Name: "first"}}, nil)
	WriteModelCatalogCache(cfg, []pluginabi.ModelInfo{{ID: "agy/default", Name: "second"}}, nil)
	models, _ := ReadModelCatalogCache(cfg)
	if len(models) != 1 || models[0].Name != "second" {
		t.Fatalf("cache = %+v, want the replaced entry", models)
	}
	dir := filepath.Dir(mustCachePath(t))
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "models-") && strings.HasSuffix(entry.Name(), ".json") {
			t.Fatalf("temporary cache file left behind: %s", entry.Name())
		}
	}
}

func mustCachePath(t *testing.T) string {
	t.Helper()
	path, ok := ModelCatalogCachePath()
	if !ok {
		t.Fatal("no cache path")
	}
	return path
}

func TestCloneModelsFillsKnownLimits(t *testing.T) {
	out := CloneModels([]pluginabi.ModelInfo{{ID: "agy/gemini-4-neon-high"}, {ID: "agy/claude-opus-5-5"}, {ID: "agy/default"}, {ID: "agy/gemini-4-neon", ContextLength: 5}})
	if out[0].ContextLength != 1048576 || out[0].MaxCompletionTokens != 65536 {
		t.Fatalf("gemini limits = %d/%d", out[0].ContextLength, out[0].MaxCompletionTokens)
	}
	if out[1].ContextLength != 1000000 || out[2].ContextLength != 0 || out[3].ContextLength != 5 {
		t.Fatalf("unexpected limits: %+v", out)
	}
}

func TestDiscoverCatalogDeduplicatesBuiltinAndDiscoveredModels(t *testing.T) {
	useTempModelCache(t)
	cfg := config.Config{BinaryPath: "agy"}
	models, _, ok := DiscoverCatalogWithDiscovererContext(context.Background(), cfg, func(_ context.Context, _ config.Config) ([]pluginabi.ModelInfo, map[string]string, error) {
		return []pluginabi.ModelInfo{
			{ID: "gemini-3.8-flash", DisplayName: "Discovered Flash"},
			{ID: "agy/gemini-4-neon", DisplayName: "Gemini 4 Neon"},
			{ID: "agy/gemini-4-neon", DisplayName: "Duplicate Neon"},
		}, map[string]string{"gemini-3.8-flash": "gemini-3.8-flash", "agy/gemini-4-neon": "gemini-4-neon"}, nil
	})
	if !ok {
		t.Fatal("expected discovery to succeed")
	}

	seen := map[string]int{}
	byID := map[string]pluginabi.ModelInfo{}
	for _, m := range models {
		seen[m.ID]++
		byID[m.ID] = m
	}
	for id, count := range seen {
		if count != 1 {
			t.Fatalf("model %q appeared %d times in discovered catalog", id, count)
		}
	}
	if got := byID["gemini-3.8-flash"].DisplayName; got != "Discovered Flash" {
		t.Fatalf("gemini-3.8-flash DisplayName = %q, want Discovered Flash", got)
	}
	if got := byID["agy/gemini-4-neon"].DisplayName; got != "Gemini 4 Neon" {
		t.Fatalf("agy/gemini-4-neon DisplayName = %q, want Gemini 4 Neon", got)
	}
	if _, ok := byID["agy/default"]; !ok {
		t.Fatal("expected builtin agy/default to remain in catalog")
	}
}
