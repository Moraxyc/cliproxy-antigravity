package config

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

const (
	PluginID      = "cliproxy-antigravity"
	ProviderID    = "agy"
	SchemaVersion = 13
)

// Version can be overridden with -X github.com/adeebahmad01/cliproxy-antigravity/internal/config.Version at build time.
var Version = "0.19.0"

const (
	ModeACP                    = "acp"
	ModeACPThin                = "acp-thin"
	ModeACPFat                 = "acp-fat"
	ModePrint                  = "print"
	ToolProtocolNative         = "native"
	ToolProtocolXML            = "xml"
	PromptActionStage          = "stage"
	PromptActionError          = "error"
	PromptActionTrim           = "trim"
	DefaultImageMaxConcurrency = 2
	DefaultMaxPromptBytes      = 150000
	DefaultStreamKeepalive     = "15s"
	MinStreamKeepalive         = 2 * time.Second
	DefaultACPSessionIdleTTL   = 30 * time.Minute
	DefaultACPSessionCacheSize = 256
)

type Config struct {
	ImageGenerationEnabled     bool
	ImageMaxConcurrency        int
	ImageCoordinatorModel      string
	BinaryPath                 string
	Workdir                    string
	PrintTimeout               string
	DangerouslySkipPermissions bool
	Sandbox                    bool
	// DenyNativeTools passes print-mode agy a --settings deny list for its
	// side-effecting native tools when permissions are not skipped.
	DenyNativeTools           bool
	DefaultReasoningEffort    string
	LimitsTracking            bool
	LimitsRefreshInterval     string
	EnforceLimits             bool
	AutoDisableTOS            bool
	AutoDisableInvalidLicense bool
	ModelAPIMaxRetries        int
	ModelAPIMaxRetriesSet     bool
	AccountsDir               string
	// MaxPromptBytes, when > 0, applies MaxPromptAction ("stage", "error", or "trim") to
	// requests larger than this many bytes. Defaults to 150000 (below agy's ~190-198 KB
	// inline prompt truncation cliff); set to 0 to disable.
	MaxPromptBytes              int
	MaxPromptAction             string
	ACPReferenceRepeatedResults bool
	ACPRepairJSXSpaces          bool
	ACPRepairParameterTags      bool
	ACPHybridStaging            bool
	StreamKeepaliveInterval     string
	ACPDeferStreamStart         bool
	Mode                        string
	ACPToolProtocol             string
	ACPStreamGracePeriod        time.Duration
	ACPRecoveryTimeout          time.Duration
	ACPFirstResponseTimeout     time.Duration
	ACPSmallPromptTimeout       time.Duration
	ACPInactivityTimeout        time.Duration
	ConvDebugFile               string
	ACPCacheMetricsFile         string
	StripClientMetadata         bool
	ACPSessionIdleTTL           time.Duration
	ACPOneShotSessionTTL        time.Duration
	ACPSessionCacheSize         int
	EmptyResponseRepairAttempts int
	ToolCallRepairAttempts      int
	ACPMaxWorkers               int
	DisableSystemPromptAppend   bool
	SensitiveWords              []string
	SensitiveWordsReplace       map[string]string
	SensitivePatternsReplace    []SensitivePatternRule
	// AccountHome is the HOME given to agy for the account selected by CLIProxyAPI.
	// It comes from the "home" field of the agy auth file, never from the plugin YAML.
	AccountHome string
	// ProxyURL is the outbound proxy URL from the account metadata or host config.
	ProxyURL string
}

func Default() Config {
	return Config{
		BinaryPath:                  "agy",
		PrintTimeout:                "30m",
		LimitsTracking:              true,
		LimitsRefreshInterval:       "1m",
		ImageMaxConcurrency:         DefaultImageMaxConcurrency,
		MaxPromptBytes:              DefaultMaxPromptBytes,
		MaxPromptAction:             PromptActionStage,
		StreamKeepaliveInterval:     DefaultStreamKeepalive,
		Mode:                        ModePrint,
		ACPToolProtocol:             ToolProtocolNative,
		ACPSessionIdleTTL:           DefaultACPSessionIdleTTL,
		ACPOneShotSessionTTL:        DefaultACPSessionIdleTTL,
		ACPSessionCacheSize:         DefaultACPSessionCacheSize,
		ToolCallRepairAttempts:      1,
		EmptyResponseRepairAttempts: 1,
	}
}

// EffectiveMode normalizes configured execution modes; "acp" aliases "acp-thin".
func (c Config) EffectiveMode() string {
	switch strings.ToLower(strings.TrimSpace(c.Mode)) {
	case ModeACP, ModeACPThin:
		return ModeACPThin
	case ModeACPFat:
		return ModeACPFat
	default:
		return ModePrint
	}
}

func (c Config) IsACP() bool {
	m := c.EffectiveMode()
	return m == ModeACPThin || m == ModeACPFat
}

func (c Config) IsACPThin() bool {
	return c.EffectiveMode() == ModeACPThin
}

func (c Config) IsACPFat() bool {
	return c.EffectiveMode() == ModeACPFat
}

// EffectiveACPToolProtocol normalizes acp_tool_protocol; defaults to native.
func (c Config) EffectiveACPToolProtocol() string {
	switch strings.ToLower(strings.TrimSpace(c.ACPToolProtocol)) {
	case ToolProtocolXML:
		return ToolProtocolXML
	default:
		return ToolProtocolNative
	}
}

func (c Config) UseNativeMCPTools() bool {
	return c.EffectiveACPToolProtocol() == ToolProtocolNative
}

// ACPSettingsChanged reports a change that running resident agy processes cannot pick up.
func ACPSettingsChanged(a, b Config) bool {
	return a.IsACP() != b.IsACP() || a.BinaryPath != b.BinaryPath || a.Workdir != b.Workdir ||
		a.Sandbox != b.Sandbox || a.DangerouslySkipPermissions != b.DangerouslySkipPermissions ||
		a.ModelAPIMaxRetries != b.ModelAPIMaxRetries || a.ModelAPIMaxRetriesSet != b.ModelAPIMaxRetriesSet
}

// ACPProfileChanged reports switching between acp-thin and acp-fat while keeping the resident process.
func ACPProfileChanged(a, b Config) bool {
	return a.IsACP() && b.IsACP() && a.EffectiveMode() != b.EffectiveMode()
}

var configState = struct {
	sync.RWMutex
	value        Config
	hostProxyURL string
}{value: Default()}

// RememberHostProxyURL records the proxy_url advertised in HostConfigSummary.
func RememberHostProxyURL(raw string) {
	trimmed := strings.TrimSpace(raw)
	if trimmed != "" {
		validated, err := ValidateProxyURL(trimmed)
		if err != nil {
			return
		}
		trimmed = validated
	}
	configState.Lock()
	configState.hostProxyURL = trimmed
	configState.Unlock()
}

// HostProxyURL returns the last valid proxy URL advertised by the host.
func HostProxyURL() string {
	configState.RLock()
	defer configState.RUnlock()
	return configState.hostProxyURL
}

// ValidateProxyURL verifies that raw is an HTTP(S) or SOCKS5 proxy URL without control characters.
func ValidateProxyURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if strings.ContainsAny(trimmed, "\r\n\x00") {
		return "", fmt.Errorf("proxy_url contains control characters")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", err
	}
	switch strings.ToLower(parsed.Scheme) {
	case "http", "https", "socks5", "socks5h":
	default:
		return "", fmt.Errorf("unsupported proxy scheme %q", parsed.Scheme)
	}
	if parsed.Host == "" {
		return "", fmt.Errorf("proxy_url must include a host")
	}
	return trimmed, nil
}

// ProxyEnvVars returns uppercase and lowercase proxy environment entries for proxyURL.
func ProxyEnvVars(proxyURL string) []string {
	if strings.TrimSpace(proxyURL) == "" {
		return nil
	}
	return []string{
		"HTTP_PROXY=" + proxyURL,
		"HTTPS_PROXY=" + proxyURL,
		"ALL_PROXY=" + proxyURL,
		"http_proxy=" + proxyURL,
		"https_proxy=" + proxyURL,
		"all_proxy=" + proxyURL,
	}
}

// Set stores cfg as the active configuration and returns the previous configuration.
func Set(cfg Config) Config {
	configState.Lock()
	old := configState.value
	configState.value = cfg
	configState.Unlock()
	return old
}

// Current returns the active plugin configuration.
func Current() Config {
	configState.RLock()
	defer configState.RUnlock()
	return configState.value
}

// WithAccount returns cfg bound to the account described by an agy auth record's metadata.
// Records without a "home" field use the HOME of the CLIProxyAPI process.
func WithAccount(cfg Config, authMetadata map[string]any) (Config, error) {
	rawProxy, _ := authMetadata["proxy_url"].(string)
	if strings.TrimSpace(rawProxy) != "" {
		proxyURL, err := ValidateProxyURL(rawProxy)
		if err != nil {
			return cfg, pluginabi.NewError("agy_proxy_url_invalid", "invalid agy proxy_url "+strconv.Quote(rawProxy)+": "+err.Error(), http.StatusServiceUnavailable)
		}
		cfg.ProxyURL = proxyURL
	} else if cfg.ProxyURL == "" {
		cfg.ProxyURL = HostProxyURL()
	}

	raw, _ := authMetadata["home"].(string)
	if strings.TrimSpace(raw) == "" {
		return cfg, nil
	}
	home, err := ValidateWorkdir(raw)
	if err != nil {
		return cfg, pluginabi.NewError("agy_account_home_invalid", "invalid agy account home "+strconv.Quote(raw)+": "+err.Error(), http.StatusServiceUnavailable)
	}
	if stat, err := os.Stat(home); err != nil || !stat.IsDir() {
		return cfg, pluginabi.NewError("agy_account_home_missing", "agy account home does not exist: "+home, http.StatusServiceUnavailable)
	}
	cfg.AccountHome = home
	return cfg, nil
}

// ApplyAccountEnv points agy at the account's home, optional model API retry budget, and outbound proxy.
func ApplyAccountEnv(cmd *exec.Cmd, cfg Config) {
	if cfg.AccountHome == "" && cfg.ProxyURL == "" && !cfg.ModelAPIMaxRetriesSet {
		return
	}
	// Later duplicates win, so these override the inherited values.
	env := os.Environ()
	if cfg.ModelAPIMaxRetriesSet {
		env = append(env, "AGY_CLI_MODEL_API_MAX_RETRIES="+strconv.Itoa(cfg.ModelAPIMaxRetries))
	}
	if cfg.AccountHome != "" {
		env = append(env, "HOME="+cfg.AccountHome, "USERPROFILE="+cfg.AccountHome, "AGY_CLI_FORCE_FILE_TOKEN_STORAGE=1")
		if runtime.GOOS == "linux" {
			// Isolate per-account homes from the user's shared D-Bus/Secret Service keyring
			// so agy stores and reads tokens from HOME/.gemini/antigravity-cli/.
			env = append(env, "DBUS_SESSION_BUS_ADDRESS=/dev/null", "SSH_CONNECTION=127.0.0.1 1 127.0.0.1 22")
		}
	}
	env = append(env, ProxyEnvVars(cfg.ProxyURL)...)
	cmd.Env = env
}

// SessionHome hashes the canonical account home path so session bindings survive
// filename changes without exposing local paths.
func SessionHome(home string) string {
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	if home == "" {
		return ""
	}
	home, err := filepath.Abs(home)
	if err != nil {
		return ""
	}
	if real, err := filepath.EvalSymlinks(home); err == nil {
		home = real
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(home)))
}

// StreamKeepaliveOverride lets unit tests exercise keepalive ticks quickly.
var StreamKeepaliveOverride time.Duration

func StreamKeepaliveInterval(cfg Config) time.Duration {
	if StreamKeepaliveOverride > 0 {
		return StreamKeepaliveOverride
	}
	if strings.TrimSpace(cfg.StreamKeepaliveInterval) == "" {
		return 0
	}
	d, err := time.ParseDuration(cfg.StreamKeepaliveInterval)
	if err != nil || d < MinStreamKeepalive {
		return 0
	}
	return d
}

func NormalizeEffort(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "minimal":
		return "minimal"
	case "low":
		return "low"
	case "medium", "med":
		return "medium"
	case "high":
		return "high"
	case "xhigh", "x-high", "x_high", "extra-high", "extra_high", "extra high":
		return "xhigh"
	case "max":
		return "max"
	default:
		return ""
	}
}
