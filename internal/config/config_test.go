package config

import (
	"bytes"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestParsePluginConfig(t *testing.T) {
	cfg, err := Parse([]byte(`
enabled: true
binary_path: "/opt/bin/agy"
workdir: '/tmp/project'
print_timeout: 12m
dangerously_skip_permissions: true
sandbox: false
reasoning_effort: high
store:
  version: 0.1.0
`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.BinaryPath != "/opt/bin/agy" {
		t.Fatalf("BinaryPath = %q", cfg.BinaryPath)
	}
	if cfg.Workdir != "/tmp/project" {
		t.Fatalf("Workdir = %q", cfg.Workdir)
	}
	if cfg.PrintTimeout != "12m" {
		t.Fatalf("PrintTimeout = %q", cfg.PrintTimeout)
	}
	if !cfg.DangerouslySkipPermissions {
		t.Fatal("expected dangerously_skip_permissions=true")
	}
	if cfg.Sandbox {
		t.Fatal("expected sandbox=false")
	}
	if cfg.DefaultReasoningEffort != "high" {
		t.Fatalf("expected DefaultReasoningEffort 'high', got %q", cfg.DefaultReasoningEffort)
	}
}

func TestParsePluginConfigRejectsBadTimeout(t *testing.T) {
	if _, err := Parse([]byte("print_timeout: forever\n")); err == nil {
		t.Fatal("expected invalid timeout error")
	}
}

func TestParsePluginConfigRejectsBadReasoningEffort(t *testing.T) {
	if _, err := Parse([]byte("reasoning_effort: extreme\n")); err == nil {
		t.Fatal("expected invalid reasoning_effort error")
	}
}

func TestParsePluginConfigAcceptsExtendedReasoningEfforts(t *testing.T) {
	cases := map[string]string{
		"low":        "low",
		"medium":     "medium",
		"med":        "medium",
		"high":       "high",
		"xhigh":      "xhigh",
		"x-high":     "xhigh",
		"extra-high": "xhigh",
		"max":        "max",
	}
	for input, want := range cases {
		cfg, err := Parse([]byte("reasoning_effort: " + input + "\n"))
		if err != nil {
			t.Fatalf("Parse(%q) unexpected error: %v", input, err)
		}
		if cfg.DefaultReasoningEffort != want {
			t.Fatalf("Parse(%q).DefaultReasoningEffort = %q, want %q", input, cfg.DefaultReasoningEffort, want)
		}
	}
}

func TestParsePluginConfigSecurityValidations(t *testing.T) {
	badBinaries := []string{
		"/bin/sh",
		"/usr/bin/bash",
		"cmd.exe",
		"powershell.exe",
		"curl",
		"/usr/bin/python3",
		"agy; rm -rf /",
		"agy && whoami",
		"agy | cat",
	}
	for _, bad := range badBinaries {
		if _, err := Parse([]byte("binary_path: " + bad + "\n")); err == nil {
			t.Fatalf("expected security violation for binary_path %q, but got nil error", bad)
		}
	}

	goodBinaries := []string{
		"agy",
		"antigravity",
		"/usr/local/bin/agy",
		"/opt/google/antigravity",
		"C:\\Program Files\\Google\\agy.exe",
		"C:\\Tools\\antigravity.exe",
	}
	for _, good := range goodBinaries {
		if _, err := Parse([]byte("binary_path: " + good + "\n")); err != nil {
			t.Fatalf("expected binary_path %q to be allowed, got error: %v", good, err)
		}
	}
}

func TestParsePluginConfigEmptyValuesKeepDefaults(t *testing.T) {
	cfg, err := Parse([]byte(`
enabled: true
priority: 1
reasoning_effort: ""
limits_refresh_interval: ''
enforce_limits: null
`))
	if err != nil {
		t.Fatal(err)
	}
	want := Default()
	if cfg.DefaultReasoningEffort != "" || cfg.LimitsRefreshInterval != want.LimitsRefreshInterval || cfg.EnforceLimits != want.EnforceLimits {
		t.Fatalf("empty values should keep defaults, got %+v", cfg)
	}
}

func TestExpandHome(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		t.Skip("skipping TestExpandHome: cannot determine home dir")
	}

	tests := []struct {
		input string
		want  string
	}{
		{"~", home},
		{"~/", home},
		{"~/.local/bin/agy", filepath.Join(home, ".local", "bin", "agy")},
		{"~/bin/antigravity", filepath.Join(home, "bin", "antigravity")},
		{"/opt/homebrew/bin/agy", "/opt/homebrew/bin/agy"},
		{"agy", "agy"},
	}

	for _, tc := range tests {
		got := ExpandHome(tc.input)
		if got != tc.want {
			t.Errorf("ExpandHome(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}
}

func TestResolveBinaryPathWithTilde(t *testing.T) {
	tmpDir := t.TempDir()
	binName := "agy"
	if runtime.GOOS == "windows" {
		binName = "agy.exe"
	}
	fakeAgy := filepath.Join(tmpDir, binName)
	if err := os.WriteFile(fakeAgy, []byte("#!/bin/sh\necho test\n"), 0755); err != nil {
		t.Fatal(err)
	}

	resolved := ResolveBinaryPath(fakeAgy)
	if resolved != fakeAgy {
		t.Errorf("ResolveBinaryPath(%q) = %q, want %q", fakeAgy, resolved, fakeAgy)
	}
}

func TestResolveBinaryPathCandidateSearch(t *testing.T) {
	dirs := GetBinarySearchDirectories()
	foundLocalBin := false
	foundHomebrew := false
	foundUsrLocal := false

	home, _ := os.UserHomeDir()
	expectedLocalBin := filepath.Join(home, ".local", "bin")

	for _, d := range dirs {
		if d == expectedLocalBin {
			foundLocalBin = true
		}
		if d == "/opt/homebrew/bin" {
			foundHomebrew = true
		}
		if d == "/usr/local/bin" {
			foundUsrLocal = true
		}
	}

	if home != "" && !foundLocalBin {
		t.Errorf("expected %q in search directories", expectedLocalBin)
	}
	if !foundHomebrew {
		t.Errorf("expected /opt/homebrew/bin in search directories")
	}
	if !foundUsrLocal {
		t.Errorf("expected /usr/local/bin in search directories")
	}
}

func TestParsePluginConfigPromptOverflowAndKeepalive(t *testing.T) {
	cfg, err := Parse([]byte(`
max_prompt_bytes: 150000
max_prompt_action: error
stream_keepalive_interval: 15s
`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MaxPromptBytes != 150000 || cfg.MaxPromptAction != PromptActionError || cfg.StreamKeepaliveInterval != "15s" {
		t.Fatalf("unexpected config: %+v", cfg)
	}

	disabled, err := Parse([]byte("max_prompt_bytes: 0\nstream_keepalive_interval: 0s\n"))
	if err != nil {
		t.Fatal(err)
	}
	if disabled.MaxPromptBytes != 0 || disabled.StreamKeepaliveInterval != "" {
		t.Fatalf("expected 0 max_prompt_bytes and 0s keepalive to disable, got %+v", disabled)
	}

	def := Default()
	if def.MaxPromptBytes != DefaultMaxPromptBytes || def.StreamKeepaliveInterval != DefaultStreamKeepalive {
		t.Fatalf("unexpected prompt/keepalive defaults: %+v", def)
	}

	for _, bad := range []string{
		"max_prompt_bytes: -1\n",
		"max_prompt_bytes: 1024\n",
		"max_prompt_action: drop\n",
		"stream_keepalive_interval: 1s\n",
		"stream_keepalive_interval: -5s\n",
		"stream_keepalive_interval: nope\n",
		"acp_defer_stream_start: nope\n",
	} {
		if _, err := Parse([]byte(bad)); err == nil {
			t.Fatalf("expected error for config %q", bad)
		}
	}

	deferred, err := Parse([]byte("acp_defer_stream_start: true\n"))
	if err != nil || !deferred.ACPDeferStreamStart || def.ACPDeferStreamStart {
		t.Fatalf("expected opt-in ACP deferred stream start, got %+v, err=%v", deferred, err)
	}
}

func TestParsePluginConfigLimitsAndModeAndAccountsDir(t *testing.T) {
	cfg, err := Parse([]byte("limits_tracking: false\nlimits-refresh-interval: 5m\nenforce_limits: true\n"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if cfg.LimitsTracking || cfg.LimitsRefreshInterval != "5m" || !cfg.EnforceLimits {
		t.Fatalf("unexpected cfg: %#v", cfg)
	}
	if _, err := Parse([]byte("limits_refresh_interval: 1s\n")); err == nil {
		t.Fatal("expected error for too-short refresh interval")
	}
	if def := Default(); !def.LimitsTracking || def.EnforceLimits || def.Mode != ModePrint {
		t.Fatalf("unexpected defaults: %#v", def)
	}

	cfg, err = Parse([]byte("mode: acp\nconv_debug_file: ~/conv.jsonl\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Mode != ModeACP || !strings.HasSuffix(cfg.ConvDebugFile, "conv.jsonl") {
		t.Fatalf("parsed config = %+v", cfg)
	}
	if _, err := Parse([]byte("mode: invalid\n")); err == nil {
		t.Fatal("expected error for invalid mode")
	}

	dir := t.TempDir()
	cfg, err = Parse([]byte("accounts_dir: " + dir + "\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AccountsDir != dir {
		t.Fatalf("AccountsDir = %q, want %q", cfg.AccountsDir, dir)
	}
	file := filepath.Join(dir, "file")
	_ = os.WriteFile(file, nil, 0o600)
	if _, err := Parse([]byte("accounts_dir: " + file + "\n")); err == nil {
		t.Fatal("expected error for accounts_dir pointing at a file")
	}
}

func TestACPModesThinAndFat(t *testing.T) {
	cases := []struct {
		raw      string
		wantMode string
		wantEff  string
		isACP    bool
		isThin   bool
		isFat    bool
	}{
		{"", ModePrint, ModePrint, false, false, false},
		{"mode: print\n", ModePrint, ModePrint, false, false, false},
		{"mode: acp\n", ModeACP, ModeACPThin, true, true, false},
		{"mode: acp-thin\n", ModeACPThin, ModeACPThin, true, true, false},
		{"mode: acp-fat\n", ModeACPFat, ModeACPFat, true, false, true},
	}
	for _, tc := range cases {
		cfg, err := Parse([]byte(tc.raw))
		if err != nil {
			t.Fatalf("Parse(%q): %v", tc.raw, err)
		}
		if cfg.Mode != tc.wantMode || cfg.EffectiveMode() != tc.wantEff || cfg.IsACP() != tc.isACP || cfg.IsACPThin() != tc.isThin || cfg.IsACPFat() != tc.isFat {
			t.Fatalf("Parse(%q) mode flags mismatch: %+v", tc.raw, cfg)
		}
	}

	thin := Default()
	thin.Mode = ModeACPThin
	fat := Default()
	fat.Mode = ModeACPFat
	alias := Default()
	alias.Mode = ModeACP
	printCfg := Default()
	if ACPSettingsChanged(thin, fat) {
		t.Fatal("switching acp-thin <-> acp-fat should keep resident process")
	}
	if !ACPProfileChanged(thin, fat) {
		t.Fatal("expected ACPProfileChanged(thin, fat) = true")
	}
	if ACPProfileChanged(thin, alias) {
		t.Fatal("acp and acp-thin are the same effective profile")
	}
	if !ACPSettingsChanged(printCfg, thin) || ACPProfileChanged(printCfg, thin) {
		t.Fatal("switching print <-> acp-thin should report ACPSettingsChanged only")
	}

	var logBuf bytes.Buffer
	prevOut := log.Writer()
	log.SetOutput(&logBuf)
	defer log.SetOutput(prevOut)
	_, err := Parse([]byte("mode: acp-thin\nsystem_prompt_append: true\nsensitive_words:\n  - secret\n"))
	if err != nil {
		t.Fatalf("thin with fat-only options should parse with warning: %v", err)
	}
	logged := logBuf.String()
	for _, want := range []string{"ignores acp-fat-only settings", "system_prompt_append", "sensitive_*"} {
		if !strings.Contains(logged, want) {
			t.Fatalf("warning log missing %q:\n%s", want, logged)
		}
	}
}

func TestParseACPSessionSettings(t *testing.T) {
	cfg, err := Parse([]byte("acp_session_idle_ttl: 12h\nacp_oneshot_session_ttl: 2m\nacp_session_cache_size: 512\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ACPSessionIdleTTL.Hours() != 12 || cfg.ACPOneShotSessionTTL.Minutes() != 2 || cfg.ACPSessionCacheSize != 512 {
		t.Fatalf("parsed %v %v %d", cfg.ACPSessionIdleTTL, cfg.ACPOneShotSessionTTL, cfg.ACPSessionCacheSize)
	}
	def := Default()
	if def.ACPSessionIdleTTL != DefaultACPSessionIdleTTL || def.ACPOneShotSessionTTL != DefaultACPSessionIdleTTL || def.ACPSessionCacheSize != DefaultACPSessionCacheSize {
		t.Fatalf("defaults changed: %v %v %d", def.ACPSessionIdleTTL, def.ACPOneShotSessionTTL, def.ACPSessionCacheSize)
	}
	for _, bad := range []string{"acp_session_idle_ttl: 1s", "acp_session_idle_ttl: 200h", "acp_oneshot_session_ttl: soon", "acp_session_cache_size: 3", "acp_session_cache_size: 20000"} {
		if _, err := Parse([]byte(bad + "\n")); err == nil {
			t.Fatalf("%q accepted", bad)
		}
	}
}

func TestParseToolCallRepairAttempts(t *testing.T) {
	if def := Default(); def.ToolCallRepairAttempts != 1 {
		t.Fatalf("default ToolCallRepairAttempts = %d, want 1", def.ToolCallRepairAttempts)
	}
	for _, value := range []string{"0", "5"} {
		cfg, err := Parse([]byte("tool_call_repair_attempts: " + value))
		if err != nil {
			t.Fatalf("Parse(%s): %v", value, err)
		}
		want := 0
		if value == "5" {
			want = 5
		}
		if cfg.ToolCallRepairAttempts != want {
			t.Fatalf("Parse(%s) = %d, want %d", value, cfg.ToolCallRepairAttempts, want)
		}
	}
	for _, value := range []string{"-1", "6", "x"} {
		if _, err := Parse([]byte("tool_call_repair_attempts: " + value)); err == nil {
			t.Errorf("accepted %q", value)
		}
	}
}

func TestParseACPMaxWorkers(t *testing.T) {
	if def := Default(); def.ACPMaxWorkers != 0 {
		t.Fatalf("default ACPMaxWorkers = %d, want 0", def.ACPMaxWorkers)
	}
	cfg, err := Parse([]byte("acp_max_workers: 5\n"))
	if err != nil || cfg.ACPMaxWorkers != 5 {
		t.Fatalf("Parse(5) = (%d, %v), want (5, nil)", cfg.ACPMaxWorkers, err)
	}
	zero, err := Parse([]byte("acp_max_workers: 0\n"))
	if err != nil || zero.ACPMaxWorkers != 0 {
		t.Fatalf("Parse(0) = (%d, %v), want (0, nil)", zero.ACPMaxWorkers, err)
	}
	if ACPSettingsChanged(zero, cfg) {
		t.Fatal("changing acp_max_workers must not trigger full resident pool restart")
	}
	for _, bad := range []string{"acp_max_workers: -1", "acp_max_workers: many"} {
		if _, err := Parse([]byte(bad + "\n")); err == nil {
			t.Fatalf("%q accepted", bad)
		}
	}
}

func TestParseMaxPromptActionTrim(t *testing.T) {
	cfg, err := Parse([]byte("max_prompt_action: trim\n"))
	if err != nil || cfg.MaxPromptAction != PromptActionTrim {
		t.Fatalf("trim not accepted: %v %q", err, cfg.MaxPromptAction)
	}
	if _, err := Parse([]byte("max_prompt_action: shorten\n")); err == nil {
		t.Fatal("unknown action accepted")
	}
}

func TestParseDenyNativeTools(t *testing.T) {
	if Default().DenyNativeTools {
		t.Fatal("deny_native_tools must default to false")
	}
	cfg, err := Parse([]byte("deny_native_tools: true\n"))
	if err != nil || !cfg.DenyNativeTools {
		t.Fatalf("got %v %v", cfg.DenyNativeTools, err)
	}
	if _, err := Parse([]byte("deny_native_tools: maybe\n")); err == nil {
		t.Fatal("expected an error for a non-boolean value")
	}
}

func TestParseStripClientMetadata(t *testing.T) {
	if Default().StripClientMetadata {
		t.Fatal("strip_client_metadata must default to false")
	}
	cfg, err := Parse([]byte("strip_client_metadata: true\n"))
	if err != nil || !cfg.StripClientMetadata {
		t.Fatalf("expected strip_client_metadata: true to parse, got cfg=%+v err=%v", cfg, err)
	}
	if _, err := Parse([]byte("strip_client_metadata: not-a-bool\n")); err == nil {
		t.Fatal("expected error for invalid strip_client_metadata")
	}
}

func TestParseAutoDisableAndModelAPIMaxRetries(t *testing.T) {
	def := Default()
	if def.AutoDisableTOS || def.AutoDisableInvalidLicense || def.ModelAPIMaxRetriesSet || def.ModelAPIMaxRetries != 0 {
		t.Fatalf("unexpected defaults: %+v", def)
	}
	cfg, err := Parse([]byte("auto_disable_tos: true\nauto_disable_invalid_license: true\nmodel_api_max_retries: 0\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.AutoDisableTOS || !cfg.AutoDisableInvalidLicense || !cfg.ModelAPIMaxRetriesSet || cfg.ModelAPIMaxRetries != 0 {
		t.Fatalf("parsed unexpected values: %+v", cfg)
	}
	if !ACPSettingsChanged(def, cfg) {
		t.Fatal("setting model_api_max_retries must trigger ACP resident restart")
	}
	cmd := exec.Command("true")
	ApplyAccountEnv(cmd, cfg)
	foundRetryEnv := false
	for _, kv := range cmd.Env {
		if kv == "AGY_CLI_MODEL_API_MAX_RETRIES=0" {
			foundRetryEnv = true
			break
		}
	}
	if !foundRetryEnv {
		t.Fatalf("expected AGY_CLI_MODEL_API_MAX_RETRIES=0 in env, got %v", cmd.Env)
	}
	for _, bad := range []string{
		"auto_disable_tos: maybe\n",
		"auto_disable_invalid_license: nope\n",
		"model_api_max_retries: -1\n",
		"model_api_max_retries: fast\n",
	} {
		if _, err := Parse([]byte(bad)); err == nil {
			t.Fatalf("expected parse error for %q", bad)
		}
	}
}

func TestParseACPToolProtocol(t *testing.T) {
	def := Default()
	if def.EffectiveACPToolProtocol() != ToolProtocolNative || !def.UseNativeMCPTools() {
		t.Fatalf("default acp_tool_protocol = %q, want native", def.EffectiveACPToolProtocol())
	}
	cfgXML, err := Parse([]byte("acp_tool_protocol: XML\n"))
	if err != nil {
		t.Fatalf("Parse xml: %v", err)
	}
	if cfgXML.EffectiveACPToolProtocol() != ToolProtocolXML || cfgXML.UseNativeMCPTools() {
		t.Fatalf("xml config = %q, want xml", cfgXML.EffectiveACPToolProtocol())
	}
	cfgNative, err := Parse([]byte("acp_tool_protocol: native\n"))
	if err != nil {
		t.Fatalf("Parse native: %v", err)
	}
	if cfgNative.EffectiveACPToolProtocol() != ToolProtocolNative || !cfgNative.UseNativeMCPTools() {
		t.Fatalf("native config = %q, want native", cfgNative.EffectiveACPToolProtocol())
	}
	if _, err := Parse([]byte("acp_tool_protocol: json\n")); err == nil {
		t.Fatal("expected invalid acp_tool_protocol to fail")
	}
}

func TestParseACPXMLRecoveryOptions(t *testing.T) {
	cfg, err := Parse([]byte("acp_recovery_timeout: 180s\nacp_repair_parameter_tags: true\n"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if cfg.ACPRecoveryTimeout != 180*time.Second || !cfg.ACPRepairParameterTags {
		t.Fatalf("got timeout=%v repairTags=%t", cfg.ACPRecoveryTimeout, cfg.ACPRepairParameterTags)
	}
	if _, err := Parse([]byte("acp_recovery_timeout: -5s\n")); err == nil {
		t.Fatal("expected negative acp_recovery_timeout to fail")
	}
	if _, err := Parse([]byte("acp_repair_parameter_tags: maybe\n")); err == nil {
		t.Fatal("expected invalid acp_repair_parameter_tags to fail")
	}
}
