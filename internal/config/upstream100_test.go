package config

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMetricsPathDefaultsEmptyAndExpandsHome(t *testing.T) {
	if config := Default(); config.ACPCacheMetricsFile != "" {
		t.Fatalf("default metrics file = %q", config.ACPCacheMetricsFile)
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfg, err := Parse([]byte("acp_cache_metrics_file: ~/metrics.jsonl\n"))
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(home, "metrics.jsonl"); cfg.ACPCacheMetricsFile != want {
		t.Fatalf("metrics path = %q, want %q", cfg.ACPCacheMetricsFile, want)
	}
}

func TestACPTuningConfigParsing(t *testing.T) {
	cfg, err := Parse([]byte(strings.Join([]string{
		"acp_stream_grace_period: 250ms",
		"acp_first_response_timeout: 20s",
		"acp_inactivity_timeout: 1m",
		"acp_small_prompt_timeout: 15s",
		"acp_repair_jsx_spaces: true",
		"acp_reference_repeated_results: true",
		"acp_hybrid_staging: true",
	}, "\n") + "\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ACPStreamGracePeriod != 250*time.Millisecond || cfg.ACPFirstResponseTimeout != 20*time.Second ||
		cfg.ACPInactivityTimeout != time.Minute || cfg.ACPSmallPromptTimeout != 15*time.Second ||
		!cfg.ACPRepairJSXSpaces || !cfg.ACPReferenceRepeatedResults || !cfg.ACPHybridStaging {
		t.Fatalf("parsed config = %+v", cfg)
	}
	for _, bad := range []string{
		"acp_stream_grace_period: -1s",
		"acp_first_response_timeout: nope",
		"acp_inactivity_timeout: -5ms",
		"acp_repair_jsx_spaces: sometimes",
		"acp_reference_repeated_results: 2",
		"acp_hybrid_staging: on",
	} {
		if _, err := Parse([]byte(bad + "\n")); err == nil {
			t.Errorf("accepted invalid %q", bad)
		}
	}
}
