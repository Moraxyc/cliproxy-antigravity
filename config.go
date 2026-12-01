package main

import (
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

type pluginConfig struct {
	BinaryPath                 string
	Workdir                    string
	PrintTimeout               string
	DangerouslySkipPermissions bool
	Sandbox                    bool
	DefaultReasoningEffort     string
	LimitsTracking             bool
	LimitsRefreshInterval      string
	EnforceLimits              bool
	AccountsDir                string
	// MaxPromptBytes, when > 0, applies MaxPromptAction ("stage" or "error") to
	// requests larger than this many bytes. Defaults to 150000 (below agy's ~190-198 KB
	// inline prompt truncation cliff); set to 0 to disable.
	MaxPromptBytes            int
	MaxPromptAction           string
	StreamKeepaliveInterval   string
	Mode                      string
	ConvDebugFile             string
	DisableSystemPromptAppend bool
	ToolCallFormat            string
	SensitiveWords            []string
	SensitiveWordsReplace     map[string]string
	SensitivePatternsReplace  []sensitivePatternRule
	// AccountHome is the HOME given to agy for the account selected by CLIProxyAPI.
	// It comes from the "home" field of the agy auth file, never from the plugin YAML.
	AccountHome string
}

func defaultConfig() pluginConfig {
	return pluginConfig{
		BinaryPath:              "agy",
		PrintTimeout:            "30m",
		LimitsTracking:          true,
		LimitsRefreshInterval:   "1m",
		MaxPromptBytes:          defaultMaxPromptBytes,
		MaxPromptAction:         promptActionStage,
		StreamKeepaliveInterval: defaultStreamKeepalive,
		Mode:                    modePrint,
		ToolCallFormat:          toolCallFormatTag,
	}
}

const (
	modeACP                = "acp"
	modePrint              = "print"
	promptActionStage      = "stage"
	promptActionError      = "error"
	defaultMaxPromptBytes  = 150000
	defaultStreamKeepalive = "15s"
	minStreamKeepalive     = 15 * time.Second
)

// acpSettingsChanged reports a change that running resident agy processes cannot pick up.
func acpSettingsChanged(a, b pluginConfig) bool {
	return a.Mode != b.Mode || a.BinaryPath != b.BinaryPath || a.Workdir != b.Workdir ||
		a.Sandbox != b.Sandbox || a.DangerouslySkipPermissions != b.DangerouslySkipPermissions
}

var configState = struct {
	sync.RWMutex
	value pluginConfig
}{value: defaultConfig()}

func setConfig(cfg pluginConfig) {
	configState.Lock()
	old := configState.value
	configState.value = cfg
	var detached []*acpClient
	if acpSettingsChanged(old, cfg) {
		detached = detachACPGeneration()
	}
	configState.Unlock()
	if len(detached) > 0 {
		closeDetachedACP(detached)
	}
	invalidateModels()
	invalidateLimits()
}

func currentConfig() pluginConfig {
	configState.RLock()
	defer configState.RUnlock()
	return configState.value
}

// withAccount returns cfg bound to the account described by an agy auth record's metadata.
// Records without a "home" field use the HOME of the CLIProxyAPI process.
func withAccount(cfg pluginConfig, authMetadata map[string]any) (pluginConfig, error) {
	raw, _ := authMetadata["home"].(string)
	if strings.TrimSpace(raw) == "" {
		return cfg, nil
	}
	home, err := validateWorkdir(raw)
	if err != nil {
		return cfg, pError("agy_account_home_invalid", "invalid agy account home "+strconv.Quote(raw)+": "+err.Error(), http.StatusServiceUnavailable)
	}
	if stat, err := os.Stat(home); err != nil || !stat.IsDir() {
		return cfg, pError("agy_account_home_missing", "agy account home does not exist: "+home, http.StatusServiceUnavailable)
	}
	cfg.AccountHome = home
	return cfg, nil
}

// applyAccountEnv points agy at the account's home, where it keeps its login and sessions.
func applyAccountEnv(cmd *exec.Cmd, cfg pluginConfig) {
	if cfg.AccountHome == "" {
		return
	}
	// Later duplicates win, so these override the inherited values.
	env := append(os.Environ(), "HOME="+cfg.AccountHome, "USERPROFILE="+cfg.AccountHome, "AGY_CLI_FORCE_FILE_TOKEN_STORAGE=1")
	if runtime.GOOS == "linux" {
		// Isolate per-account homes from the user's shared D-Bus/Secret Service keyring
		// so agy stores and reads tokens from HOME/.gemini/antigravity-cli/.
		env = append(env, "DBUS_SESSION_BUS_ADDRESS=/dev/null", "SSH_CONNECTION=127.0.0.1 1 127.0.0.1 22")
	}
	cmd.Env = env
}

func isExecutableFile(path string) bool {
	stat, err := os.Stat(path)
	if err != nil || stat.IsDir() {
		return false
	}
	if runtime.GOOS == "windows" {
		return true
	}
	return stat.Mode().Perm()&0111 != 0
}

// binarySearchDirectories is swapped in tests so real local agy installations are never probed.
var binarySearchDirectories = getBinarySearchDirectories

func getBinarySearchDirectories() []string {
	var dirs []string
	home, _ := os.UserHomeDir()

	if home != "" {
		dirs = append(dirs,
			filepath.Join(home, ".local", "bin"),
			filepath.Join(home, "bin"),
			filepath.Join(home, ".gemini", "antigravity-cli"),
			filepath.Join(home, ".gemini", "antigravity-cli", "bin"),
			filepath.Join(home, ".gemini", "bin"),
			filepath.Join(home, ".antigravity", "bin"),
			filepath.Join(home, ".antigravity"),
			filepath.Join(home, "Applications", "Antigravity.app", "Contents", "MacOS"),
			filepath.Join(home, "Library", "Application Support", "Antigravity", "bin"),
			filepath.Join(home, "Library", "Application Support", "antigravity-cli"),
			filepath.Join(home, ".cargo", "bin"),
			filepath.Join(home, ".npm-global", "bin"),
			filepath.Join(home, ".yarn", "bin"),
			filepath.Join(home, ".nix-profile", "bin"),
			filepath.Join(home, "go", "bin"),
		)
		if runtime.GOOS == "windows" {
			dirs = append(dirs,
				filepath.Join(home, "AppData", "Local", "Programs", "Antigravity"),
				filepath.Join(home, "AppData", "Local", "Programs", "antigravity-cli"),
				filepath.Join(home, "AppData", "Local", "Microsoft", "WinGet", "Links"),
				filepath.Join(home, "scoop", "shims"),
			)
		}
	}

	// Standard system paths across macOS, Linux, and Unix
	dirs = append(dirs,
		"/opt/homebrew/bin",
		"/opt/homebrew/sbin",
		"/usr/local/bin",
		"/usr/local/sbin",
		"/usr/bin",
		"/bin",
		"/usr/sbin",
		"/sbin",
		"/opt/local/bin",
		"/opt/local/sbin",
		"/nix/var/nix/profiles/default/bin",
		"/var/lib/snapd/snap/bin",
		"/snap/bin",
		"/Applications/Antigravity.app/Contents/MacOS",
	)

	// Windows system paths
	if runtime.GOOS == "windows" {
		if pf := os.Getenv("ProgramFiles"); pf != "" {
			dirs = append(dirs, filepath.Join(pf, "Antigravity"), filepath.Join(pf, "antigravity-cli"))
		}
		if pfx86 := os.Getenv("ProgramFiles(x86)"); pfx86 != "" {
			dirs = append(dirs, filepath.Join(pfx86, "Antigravity"), filepath.Join(pfx86, "antigravity-cli"))
		}
		if pd := os.Getenv("ProgramData"); pd != "" {
			dirs = append(dirs, filepath.Join(pd, "chocolatey", "bin"))
		}
		if la := os.Getenv("LOCALAPPDATA"); la != "" {
			dirs = append(dirs,
				filepath.Join(la, "Programs", "Antigravity"),
				filepath.Join(la, "Microsoft", "WinGet", "Links"),
			)
		}
	}

	return dirs
}

func resolveBinaryPath(path string) string {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		trimmed = "agy"
	}
	expanded := expandHome(trimmed)

	// If explicit path with directory separators was provided:
	if strings.ContainsAny(expanded, `/\`) {
		if isExecutableFile(expanded) {
			return expanded
		}
		if lp, err := exec.LookPath(expanded); err == nil {
			return lp
		}
		return expanded
	}

	// Try in current process PATH first
	if lp, err := exec.LookPath(expanded); err == nil {
		return lp
	}

	// Not in PATH, search comprehensive candidate locations
	baseNames := []string{expanded}
	if expanded == "agy" {
		baseNames = append(baseNames, "antigravity")
	} else if expanded == "antigravity" {
		baseNames = append(baseNames, "agy")
	}

	if runtime.GOOS == "windows" {
		var winNames []string
		for _, name := range baseNames {
			winNames = append(winNames, name)
			if !strings.HasSuffix(strings.ToLower(name), ".exe") {
				winNames = append(winNames, name+".exe", name+".cmd", name+".bat")
			}
		}
		baseNames = winNames
	}

	for _, dir := range binarySearchDirectories() {
		for _, name := range baseNames {
			target := filepath.Join(dir, name)
			if isExecutableFile(target) {
				return target
			}
		}
	}

	return expanded
}

func validateBinaryPath(path string) error {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return fmt.Errorf("binary_path cannot be empty")
	}
	if strings.ContainsAny(trimmed, ";|&$`\n\r<>") {
		return fmt.Errorf("security violation: binary_path contains illegal shell metacharacters: %q", path)
	}

	expanded := expandHome(trimmed)
	base := strings.ToLower(filepath.Base(strings.ReplaceAll(expanded, "\\", "/")))
	base = strings.TrimSuffix(base, ".exe")
	base = strings.TrimSuffix(base, ".cmd")
	base = strings.TrimSuffix(base, ".bat")
	if base != "agy" && base != "antigravity" {
		return fmt.Errorf("security policy violation: binary_path must be an 'agy' or 'antigravity' executable, got %q", filepath.Base(trimmed))
	}
	return nil
}

func validateWorkdir(dir string) (string, error) {
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" {
		return "", nil
	}
	expanded := expandHome(trimmed)
	clean := filepath.Clean(expanded)
	abs, err := filepath.Abs(clean)
	if err != nil {
		return "", fmt.Errorf("invalid workdir path: %w", err)
	}
	if stat, err := os.Stat(abs); err == nil {
		if !stat.IsDir() {
			return "", fmt.Errorf("workdir is not a directory: %s", abs)
		}
	}
	return abs, nil
}

func yamlNodeUnwrap(n *yaml.Node) *yaml.Node {
	for n != nil && n.Kind == yaml.AliasNode {
		n = n.Alias
	}
	return n
}

func yamlNodeIsNullOrEmpty(n *yaml.Node) bool {
	n = yamlNodeUnwrap(n)
	if n == nil || n.Kind == 0 {
		return true
	}
	if n.Kind == yaml.ScalarNode {
		if n.Tag == "!!null" {
			return true
		}
		if strings.TrimSpace(n.Value) == "" {
			return true
		}
	}
	return false
}

func parseSensitiveWordsNode(val *yaml.Node) ([]string, error) {
	val = yamlNodeUnwrap(val)
	if yamlNodeIsNullOrEmpty(val) {
		return nil, nil
	}
	if val.Kind != yaml.SequenceNode {
		return nil, fmt.Errorf("line %d: sensitive_words must be a list of strings", val.Line)
	}
	out := make([]string, 0, len(val.Content))
	for _, item := range val.Content {
		item = yamlNodeUnwrap(item)
		if item == nil || item.Kind != yaml.ScalarNode || item.Tag == "!!null" {
			continue
		}
		if s := strings.TrimSpace(item.Value); s != "" {
			out = append(out, s)
		}
	}
	return out, nil
}

func parseSensitiveWordsReplaceNode(val *yaml.Node) (map[string]string, error) {
	val = yamlNodeUnwrap(val)
	if yamlNodeIsNullOrEmpty(val) {
		return nil, nil
	}
	if val.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("line %d: sensitive_words_replace must be a string map", val.Line)
	}
	out := make(map[string]string, len(val.Content)/2)
	for i := 0; i+1 < len(val.Content); i += 2 {
		k := yamlNodeUnwrap(val.Content[i])
		v := yamlNodeUnwrap(val.Content[i+1])
		if k == nil || k.Kind != yaml.ScalarNode || strings.TrimSpace(k.Value) == "" {
			continue
		}
		if v == nil || v.Kind != yaml.ScalarNode {
			return nil, fmt.Errorf("line %d: sensitive_words_replace value for %q must be a string", k.Line, k.Value)
		}
		if v.Tag == "!!null" {
			out[k.Value] = ""
			continue
		}
		out[k.Value] = v.Value
	}
	return out, nil
}

func parseSensitivePatternsReplaceNode(val *yaml.Node) ([]sensitivePatternRule, error) {
	val = yamlNodeUnwrap(val)
	if yamlNodeIsNullOrEmpty(val) {
		return nil, nil
	}
	if val.Kind != yaml.SequenceNode {
		return nil, fmt.Errorf("line %d: sensitive_patterns_replace must be a list of {pattern, replacement} objects", val.Line)
	}
	out := make([]sensitivePatternRule, 0, len(val.Content))
	for _, item := range val.Content {
		item = yamlNodeUnwrap(item)
		if item == nil || item.Kind != yaml.MappingNode {
			return nil, fmt.Errorf("line %d: sensitive_patterns_replace entry must be a mapping", item.Line)
		}
		var rule sensitivePatternRule
		for i := 0; i+1 < len(item.Content); i += 2 {
			k := yamlNodeUnwrap(item.Content[i])
			v := yamlNodeUnwrap(item.Content[i+1])
			if k == nil || k.Kind != yaml.ScalarNode || v == nil || v.Kind != yaml.ScalarNode {
				continue
			}
			switch normalizeConfigKey(k.Value) {
			case "pattern":
				if v.Tag != "!!null" {
					rule.Pattern = v.Value
				}
			case "replacement":
				if v.Tag != "!!null" {
					rule.Replacement = v.Value
				}
			}
		}
		if strings.TrimSpace(rule.Pattern) != "" {
			out = append(out, rule)
		}
	}
	return out, nil
}

func applySensitiveConfigNode(cfg *pluginConfig, key string, val *yaml.Node) (bool, error) {
	switch key {
	case "sensitive_words":
		words, err := parseSensitiveWordsNode(val)
		if err != nil {
			return true, err
		}
		cfg.SensitiveWords = append(cfg.SensitiveWords, words...)
		return true, nil
	case "sensitive_words_replace":
		repl, err := parseSensitiveWordsReplaceNode(val)
		if err != nil {
			return true, err
		}
		if len(repl) > 0 {
			if cfg.SensitiveWordsReplace == nil {
				cfg.SensitiveWordsReplace = make(map[string]string, len(repl))
			}
			for k, v := range repl {
				cfg.SensitiveWordsReplace[k] = v
			}
		}
		return true, nil
	case "sensitive_patterns_replace":
		pats, err := parseSensitivePatternsReplaceNode(val)
		if err != nil {
			return true, err
		}
		cfg.SensitivePatternsReplace = append(cfg.SensitivePatternsReplace, pats...)
		return true, nil
	}
	return false, nil
}

func parsePluginConfig(raw []byte) (pluginConfig, error) {
	cfg := defaultConfig()
	if len(strings.TrimSpace(string(raw))) == 0 {
		return cfg, nil
	}

	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return pluginConfig{}, fmt.Errorf("parse plugin config YAML: %w", err)
	}
	if len(doc.Content) == 0 {
		return cfg, nil
	}
	root := yamlNodeUnwrap(doc.Content[0])
	if root == nil || root.Kind == 0 || (root.Kind == yaml.ScalarNode && root.Tag == "!!null") {
		return cfg, nil
	}
	if root.Kind != yaml.MappingNode {
		return pluginConfig{}, fmt.Errorf("line %d: plugin config must be a YAML mapping", root.Line)
	}

	for i := 0; i+1 < len(root.Content); i += 2 {
		keyNode := yamlNodeUnwrap(root.Content[i])
		valNode := yamlNodeUnwrap(root.Content[i+1])
		if keyNode == nil || keyNode.Kind != yaml.ScalarNode || valNode == nil {
			continue
		}
		key := normalizeConfigKey(keyNode.Value)
		lineNo := valNode.Line

		if handled, err := applySensitiveConfigNode(&cfg, key, valNode); handled {
			if err != nil {
				return pluginConfig{}, err
			}
			continue
		}
		if key == "antigravity" && valNode.Kind == yaml.MappingNode {
			for j := 0; j+1 < len(valNode.Content); j += 2 {
				subK := yamlNodeUnwrap(valNode.Content[j])
				subV := yamlNodeUnwrap(valNode.Content[j+1])
				if subK == nil || subK.Kind != yaml.ScalarNode || subV == nil {
					continue
				}
				subKey := normalizeConfigKey(subK.Value)
				if handled, err := applySensitiveConfigNode(&cfg, subKey, subV); handled {
					if err != nil {
						return pluginConfig{}, err
					}
					continue
				}
				if subKey == "system_prompt_append" && subV.Kind == yaml.ScalarNode && !yamlNodeIsNullOrEmpty(subV) {
					parsed, err := strconv.ParseBool(strings.TrimSpace(subV.Value))
					if err != nil {
						return pluginConfig{}, fmt.Errorf("line %d: system_prompt_append must be true or false", subV.Line)
					}
					cfg.DisableSystemPromptAppend = !parsed
				}
				if subKey == "tool_call_format" && subV.Kind == yaml.ScalarNode && !yamlNodeIsNullOrEmpty(subV) {
					fmtVal := strings.ToLower(strings.TrimSpace(subV.Value))
					if fmtVal != toolCallFormatTag && fmtVal != toolCallFormatJSON {
						return pluginConfig{}, fmt.Errorf("line %d: tool_call_format must be tag or json", subV.Line)
					}
					cfg.ToolCallFormat = fmtVal
				}
			}
			continue
		}

		if valNode.Kind != yaml.ScalarNode {
			continue
		}
		if yamlNodeIsNullOrEmpty(valNode) {
			continue
		}
		value := strings.TrimSpace(valNode.Value)

		switch key {
		case "binary_path":
			if value != "" {
				if err := validateBinaryPath(value); err != nil {
					return pluginConfig{}, fmt.Errorf("line %d: %w", lineNo, err)
				}
				cfg.BinaryPath = expandHome(value)
			}
		case "workdir":
			cleaned, err := validateWorkdir(value)
			if err != nil {
				return pluginConfig{}, fmt.Errorf("line %d: %w", lineNo, err)
			}
			cfg.Workdir = cleaned
		case "print_timeout":
			if _, err := time.ParseDuration(value); err != nil {
				return pluginConfig{}, fmt.Errorf("line %d: invalid print_timeout %q: %w", lineNo, value, err)
			}
			cfg.PrintTimeout = value
		case "dangerously_skip_permissions":
			parsed, err := strconv.ParseBool(value)
			if err != nil {
				return pluginConfig{}, fmt.Errorf("line %d: dangerously_skip_permissions must be true or false", lineNo)
			}
			cfg.DangerouslySkipPermissions = parsed
		case "sandbox":
			parsed, err := strconv.ParseBool(value)
			if err != nil {
				return pluginConfig{}, fmt.Errorf("line %d: sandbox must be true or false", lineNo)
			}
			cfg.Sandbox = parsed
		case "reasoning_effort", "effort":
			effort := normalizeEffort(value)
			if effort == "" {
				return pluginConfig{}, fmt.Errorf("line %d: invalid reasoning_effort %q: must be low, medium, high, xhigh, or max", lineNo, value)
			}
			cfg.DefaultReasoningEffort = effort
		case "limits_tracking":
			parsed, err := strconv.ParseBool(value)
			if err != nil {
				return pluginConfig{}, fmt.Errorf("line %d: limits_tracking must be true or false", lineNo)
			}
			cfg.LimitsTracking = parsed
		case "limits_refresh_interval":
			d, err := time.ParseDuration(value)
			if err != nil || d < 10*time.Second {
				return pluginConfig{}, fmt.Errorf("line %d: invalid limits_refresh_interval %q: must be a duration of at least 10s", lineNo, value)
			}
			cfg.LimitsRefreshInterval = value
		case "enforce_limits":
			parsed, err := strconv.ParseBool(value)
			if err != nil {
				return pluginConfig{}, fmt.Errorf("line %d: enforce_limits must be true or false", lineNo)
			}
			cfg.EnforceLimits = parsed
		case "max_prompt_bytes":
			parsed, err := strconv.Atoi(value)
			if err != nil || (parsed != 0 && parsed < 16*1024) {
				return pluginConfig{}, fmt.Errorf("line %d: invalid max_prompt_bytes %q: must be 0 (disabled) or an integer >= 16384", lineNo, value)
			}
			cfg.MaxPromptBytes = parsed
		case "max_prompt_action":
			action := strings.ToLower(value)
			if action != promptActionStage && action != promptActionError {
				return pluginConfig{}, fmt.Errorf("line %d: max_prompt_action must be stage or error", lineNo)
			}
			cfg.MaxPromptAction = action
		case "stream_keepalive_interval":
			d, err := time.ParseDuration(value)
			if err != nil {
				return pluginConfig{}, fmt.Errorf("line %d: invalid stream_keepalive_interval %q: %w", lineNo, value, err)
			}
			if d == 0 {
				cfg.StreamKeepaliveInterval = ""
			} else if d < minStreamKeepalive {
				return pluginConfig{}, fmt.Errorf("line %d: invalid stream_keepalive_interval %q: must be at least 15s (or 0s to disable)", lineNo, value)
			} else {
				cfg.StreamKeepaliveInterval = value
			}
		case "mode":
			mode := strings.ToLower(value)
			if mode != modeACP && mode != modePrint {
				return pluginConfig{}, fmt.Errorf("line %d: mode must be acp or print", lineNo)
			}
			cfg.Mode = mode
		case "conv_debug_file":
			cfg.ConvDebugFile = expandHome(value)
		case "accounts_dir":
			cleaned, err := validateWorkdir(value)
			if err != nil {
				return pluginConfig{}, fmt.Errorf("line %d: invalid accounts_dir: %w", lineNo, err)
			}
			cfg.AccountsDir = cleaned
		case "system_prompt_append":
			parsed, err := strconv.ParseBool(value)
			if err != nil {
				return pluginConfig{}, fmt.Errorf("line %d: system_prompt_append must be true or false", lineNo)
			}
			cfg.DisableSystemPromptAppend = !parsed
		case "tool_call_format":
			fmtVal := strings.ToLower(value)
			if fmtVal != toolCallFormatTag && fmtVal != toolCallFormatJSON {
				return pluginConfig{}, fmt.Errorf("line %d: tool_call_format must be tag or json", lineNo)
			}
			cfg.ToolCallFormat = fmtVal
		}
	}

	if err := validateBinaryPath(cfg.BinaryPath); err != nil {
		return pluginConfig{}, err
	}
	if _, err := buildSensitiveWordMatcher(cfg.SensitiveWords, cfg.SensitiveWordsReplace, cfg.SensitivePatternsReplace); err != nil {
		return pluginConfig{}, err
	}
	return cfg, nil
}

// streamKeepaliveOverride lets unit tests exercise keepalive ticks quickly.
var streamKeepaliveOverride time.Duration

func streamKeepaliveInterval(cfg pluginConfig) time.Duration {
	if streamKeepaliveOverride > 0 {
		return streamKeepaliveOverride
	}
	if strings.TrimSpace(cfg.StreamKeepaliveInterval) == "" {
		return 0
	}
	d, err := time.ParseDuration(cfg.StreamKeepaliveInterval)
	if err != nil || d < minStreamKeepalive {
		return 0
	}
	return d
}

func normalizeConfigKey(s string) string {
	s = strings.TrimSpace(strings.ToLower(s))
	s = strings.ReplaceAll(s, "-", "_")
	return s
}

func stripYAMLComment(line string) string {
	var quote rune
	escaped := false
	for i, r := range line {
		if escaped {
			escaped = false
			continue
		}
		if quote == '"' && r == '\\' {
			escaped = true
			continue
		}
		if r == '\'' || r == '"' {
			if quote == 0 {
				quote = r
			} else if quote == r {
				quote = 0
			}
			continue
		}
		if r == '#' && quote == 0 {
			return line[:i]
		}
	}
	return line
}

func unquoteYAMLScalar(v string) string {
	v = strings.TrimSpace(v)
	if len(v) >= 2 {
		if v[0] == '\'' && v[len(v)-1] == '\'' {
			return strings.ReplaceAll(v[1:len(v)-1], "''", "'")
		}
		if v[0] == '"' && v[len(v)-1] == '"' {
			if unquoted, err := strconv.Unquote(v); err == nil {
				return unquoted
			}
		}
	}
	return v
}
