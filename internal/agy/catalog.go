package agy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/proc"
)

const CatalogTTL = time.Minute

var CatalogRetryAfter = 10 * time.Second

type ACPDiscoverFunc func(cfg config.Config) ([]pluginabi.ModelInfo, map[string]string, error)

var (
	acpDiscoverMu sync.RWMutex
	acpDiscoverer ACPDiscoverFunc
)

// SetACPDiscoverer wires ACP-mode model discovery without introducing a package cycle.
func SetACPDiscoverer(fn ACPDiscoverFunc) {
	acpDiscoverMu.Lock()
	acpDiscoverer = fn
	acpDiscoverMu.Unlock()
}

func currentACPDiscoverer() ACPDiscoverFunc {
	acpDiscoverMu.RLock()
	defer acpDiscoverMu.RUnlock()
	return acpDiscoverer
}

type catalogEntry struct {
	home       string
	fetchedAt  time.Time
	failedAt   time.Time
	models     []pluginabi.ModelInfo
	nativeByID map[string]string
	loading    chan struct{}
}

type catalogState struct {
	sync.Mutex
	entries map[string]*catalogEntry
}

var modelCatalog = catalogState{entries: map[string]*catalogEntry{}}

func CatalogKey(cfg config.Config) string {
	mode := cfg.EffectiveMode()
	if cfg.IsACP() {
		mode = config.ModeACP
	}
	return strings.Join([]string{cfg.BinaryPath, mode, cfg.AccountHome}, "\x00")
}

// modelCatalogDiskCache is the last discovery that succeeded. `agy models` fails
// while an account is rate limited, when the CLI times out, or on a transient
// network error, and publishing a catalog without the discovered models makes
// every agy/* request fail with an unknown model, so a failed refresh falls back
// to the previous catalog and to this cache.
type modelCatalogDiskCache struct {
	BinaryPath  string                `json:"binary_path"`
	AccountHome string                `json:"account_home,omitempty"`
	Models      []pluginabi.ModelInfo `json:"models"`
	NativeByID  map[string]string     `json:"native_by_id"`
}

// ModelCacheDirOverride lets tests point the cache at a temporary directory; the
// platform cache root differs per OS, so redirecting $HOME/XDG_CACHE_HOME is not
// portable.
var ModelCacheDirOverride string

// ModelCatalogCachePath returns the cached catalog path. It reports false when no
// per-user cache directory exists: falling back to os.TempDir() would put a
// predictable path in a shared directory where another local user could pre-create
// a symlink or FIFO for the plugin to follow or block on.
func ModelCatalogCachePath() (string, bool) {
	if ModelCacheDirOverride != "" {
		return filepath.Join(ModelCacheDirOverride, config.PluginID, "models.json"), true
	}
	dir, err := os.UserCacheDir()
	if err != nil || dir == "" {
		return "", false
	}
	return filepath.Join(dir, config.PluginID, "models.json"), true
}

func ModelCatalogCachePathFor(cfg config.Config) (string, bool) {
	base, ok := ModelCatalogCachePath()
	if !ok {
		return "", false
	}
	if cfg.AccountHome == "" {
		return base, true
	}
	sum := sha256.Sum256([]byte(cfg.AccountHome))
	return filepath.Join(filepath.Dir(base), "accounts", hex.EncodeToString(sum[:6])+".json"), true
}

// WriteModelCatalogCache persists a discovery. Only call it after `agy models`
// exited successfully; a partial catalog would otherwise outlive the failure.
func WriteModelCatalogCache(cfg config.Config, models []pluginabi.ModelInfo, nativeByID map[string]string) {
	path, ok := ModelCatalogCachePathFor(cfg)
	if !ok {
		return
	}
	payload, err := json.Marshal(modelCatalogDiskCache{
		BinaryPath:  cfg.BinaryPath,
		AccountHome: cfg.AccountHome,
		Models:      models,
		NativeByID:  nativeByID,
	})
	if err != nil {
		return
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	// Write beside the target and rename: a partial write must not destroy the
	// last valid catalog.
	tmp, err := os.CreateTemp(dir, "models-*.json")
	if err != nil {
		return
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(payload); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return
	}
	if err := os.Chmod(tmpName, 0o600); err != nil {
		os.Remove(tmpName)
		return
	}
	if err := os.Rename(tmpName, path); err != nil {
		os.Remove(tmpName)
	}
}

func ReadModelCatalogCache(cfg config.Config) ([]pluginabi.ModelInfo, map[string]string) {
	path, ok := ModelCatalogCachePathFor(cfg)
	if !ok {
		return nil, nil
	}
	payload, err := os.ReadFile(path)
	if err != nil {
		return nil, nil
	}
	var cached modelCatalogDiskCache
	if err := json.Unmarshal(payload, &cached); err != nil {
		return nil, nil
	}
	if cached.BinaryPath != cfg.BinaryPath || cached.AccountHome != cfg.AccountHome || len(cached.Models) == 0 {
		return nil, nil
	}
	return cached.Models, cached.NativeByID
}

// MergeCatalogModels keeps the first entry per ID so a stale cache cannot shadow
// a freshly discovered model.
func MergeCatalogModels(primary, extra []pluginabi.ModelInfo) []pluginabi.ModelInfo {
	seen := make(map[string]struct{}, len(primary))
	merged := make([]pluginabi.ModelInfo, 0, len(primary)+len(extra))
	for _, group := range [][]pluginabi.ModelInfo{primary, extra} {
		for _, model := range group {
			if _, ok := seen[model.ID]; ok {
				continue
			}
			seen[model.ID] = struct{}{}
			merged = append(merged, model)
		}
	}
	return merged
}

func MergeCatalogMapping(primary, extra map[string]string) map[string]string {
	merged := make(map[string]string, len(primary)+len(extra))
	for key, value := range extra {
		merged[key] = value
	}
	for key, value := range primary {
		merged[key] = value
	}
	return merged
}

func InvalidateModels() {
	modelCatalog.Lock()
	modelCatalog.entries = map[string]*catalogEntry{}
	modelCatalog.Unlock()
}

func CatalogConfigs(cfg config.Config) []config.Config {
	if cfg.AccountHome != "" {
		return []config.Config{cfg}
	}
	homes, _ := EnabledAgyHomes(CurrentAuthDir())
	if len(homes) == 0 {
		return []config.Config{cfg}
	}
	configs := make([]config.Config, 0, len(homes))
	for _, home := range homes {
		accountCfg := cfg
		accountCfg.AccountHome = home
		configs = append(configs, accountCfg)
	}
	return configs
}

func CachedEnabledModels(cfg config.Config) []pluginabi.ModelInfo {
	configs := CatalogConfigs(cfg)
	var merged []pluginabi.ModelInfo
	seen := map[string]bool{}
	modelCatalog.Lock()
	for _, accountCfg := range configs {
		if entry := modelCatalog.entries[CatalogKey(accountCfg)]; entry != nil {
			for _, m := range entry.models {
				if !seen[m.ID] {
					seen[m.ID] = true
					merged = append(merged, m)
				}
			}
		}
	}
	modelCatalog.Unlock()
	if len(merged) == 0 {
		merged, _ = BuiltinCatalog()
	}
	return CloneModels(merged)
}

// ReconcileAccounts prunes catalog entries for disabled/removed homes and returns the enabled home set.
func ReconcileAccounts() (map[string]bool, bool) {
	homes, ok := EnabledAgyHomes(CurrentAuthDir())
	if !ok {
		return nil, false
	}
	enabled := make(map[string]bool, len(homes))
	for _, home := range homes {
		enabled[home] = true
	}
	modelCatalog.Lock()
	for key, entry := range modelCatalog.entries {
		if !enabled[entry.home] {
			delete(modelCatalog.entries, key)
		}
	}
	modelCatalog.Unlock()
	return enabled, true
}

// CatalogHomesForTest returns the account homes currently cached in memory.
func CatalogHomesForTest() []string {
	modelCatalog.Lock()
	defer modelCatalog.Unlock()
	homes := make([]string, 0, len(modelCatalog.entries))
	for _, entry := range modelCatalog.entries {
		homes = append(homes, entry.home)
	}
	return homes
}

func DiscoverModels(cfg config.Config) []pluginabi.ModelInfo {
	models, _, _ := LoadCatalog(cfg)
	return CloneModels(models)
}

// LoadCatalog returns the catalog of cfg's account home; ok is false when discovery failed and the
// builtin list stands in. Concurrent first loads of one home wait for a single discovery.
func LoadCatalog(cfg config.Config) (models []pluginabi.ModelInfo, nativeByID map[string]string, ok bool) {
	key := CatalogKey(cfg)
	for {
		modelCatalog.Lock()
		entry := modelCatalog.entries[key]
		if entry == nil {
			entry = &catalogEntry{home: cfg.AccountHome}
			modelCatalog.entries[key] = entry
		}
		cached := len(entry.models) > 0
		switch {
		case cached && (time.Since(entry.fetchedAt) < CatalogTTL || entry.loading != nil || time.Since(entry.failedAt) < CatalogRetryAfter):
			models, nativeByID = entry.models, entry.nativeByID
			modelCatalog.Unlock()
			return models, nativeByID, true
		case entry.loading != nil:
			wait := entry.loading
			modelCatalog.Unlock()
			<-wait
			continue
		case time.Since(entry.failedAt) < CatalogRetryAfter:
			if cachedModels, cachedMapping := ReadModelCatalogCache(cfg); len(cachedModels) > 0 {
				cachedModels = NormalizeCachedModelNames(cachedModels)
				if modelCatalog.entries[key] == entry {
					entry.models, entry.nativeByID = cachedModels, cachedMapping
				}
				modelCatalog.Unlock()
				return cachedModels, cachedMapping, true
			}
			modelCatalog.Unlock()
			models, nativeByID = BuiltinCatalog()
			return models, nativeByID, false
		}
		loading := make(chan struct{})
		entry.loading = loading
		modelCatalog.Unlock()

		models, nativeByID, ok = DiscoverCatalog(cfg)

		modelCatalog.Lock()
		entry.loading = nil
		if ok {
			if modelCatalog.entries[key] == entry {
				entry.fetchedAt, entry.failedAt = time.Now(), time.Time{}
				entry.models, entry.nativeByID = models, nativeByID
			}
		} else {
			entry.failedAt = time.Now()
			if cached {
				models, nativeByID, ok = entry.models, entry.nativeByID, true
			} else if cachedModels, cachedMapping := ReadModelCatalogCache(cfg); len(cachedModels) > 0 {
				models = MergeCatalogModels(models, NormalizeCachedModelNames(cachedModels))
				nativeByID = MergeCatalogMapping(nativeByID, cachedMapping)
				if modelCatalog.entries[key] == entry {
					entry.models, entry.nativeByID = models, nativeByID
				}
				ok = true
			}
		}
		modelCatalog.Unlock()
		close(loading)
		return models, nativeByID, ok
	}
}

func DiscoverCatalog(cfg config.Config) ([]pluginabi.ModelInfo, map[string]string, bool) {
	models, nativeByID := BuiltinCatalog()
	discoveryComplete := false

	if cfg.IsACP() {
		if discoverACP := currentACPDiscoverer(); discoverACP != nil {
			if discovered, mapping, err := discoverACP(cfg); err == nil {
				models = append(models, discovered...)
				MergeDiscoveredNativeMap(nativeByID, mapping)
				discoveryComplete = true
			}
		}
	}

	if err := config.ValidateBinaryPath(cfg.BinaryPath); err == nil && !discoveryComplete {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		binPath := config.ResolveBinaryPath(cfg.BinaryPath)
		cmd := exec.CommandContext(ctx, binPath, "models")
		proc.ConfigureSysProcAttr(cmd)
		config.ApplyAccountEnv(cmd, cfg)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if cfg.Workdir != "" {
			cmd.Dir = cfg.Workdir
		}

		if err := cmd.Start(); err == nil {
			proc.Active.Add(cmd)
			waitErr := cmd.Wait()
			proc.Active.Remove(cmd)
			discovered, mapping := ParseModelLines(stdout.String())
			// Only a clean exit means the listing is complete.
			if waitErr == nil && len(discovered) > 0 {
				models = append(models, discovered...)
				MergeDiscoveredNativeMap(nativeByID, mapping)
				discoveryComplete = true
			}
		}
	}

	// CLIProxyAPI lists Gemini-format models as models/<Name>; keep the routable ID there and
	// the label in DisplayName, so clients that fetch the Gemini list get usable model IDs.
	for i := range models {
		models[i].Name = models[i].ID
	}
	if discoveryComplete {
		WriteModelCatalogCache(cfg, models, nativeByID)
	}
	return models, nativeByID, discoveryComplete
}

// MergeDiscoveredNativeMap records direct and base-slug mappings deterministically.
func MergeDiscoveredNativeMap(nativeByID, mapping map[string]string) {
	// Pass 1: record direct mappings. Pass 2: normalize derived base slugs so
	// map iteration order never lets a display label overwrite a clean base slug.
	for id, native := range mapping {
		nativeByID[id] = native
		slug := strings.TrimPrefix(id, "agy/")
		nativeByID[slug] = native
		nativeByID["antigravity/"+slug] = native
	}
	for id := range mapping {
		slug := strings.TrimPrefix(id, "agy/")
		baseSlug := StripEffortSuffix(slug)
		if baseSlug != slug {
			nativeByID[baseSlug] = baseSlug
			nativeByID["agy/"+baseSlug] = baseSlug
			nativeByID["antigravity/"+baseSlug] = baseSlug
		}
	}
}

func ResolveNativeModel(model string, cfg config.Config) string {
	return ResolveNativeModelWithDiscovery(model, cfg, true)
}

func ResolveNativeModelWithDiscovery(model string, cfg config.Config, discover bool) string {
	cleanModel := strings.TrimSpace(model)
	cleanModel = strings.TrimPrefix(cleanModel, "antigravity/")
	cleanModel = strings.TrimPrefix(cleanModel, "agy/")

	if cleanModel == "" || cleanModel == "default" {
		return ""
	}

	var nativeByID map[string]string
	if discover {
		_, nativeByID, _ = LoadCatalog(cfg)
	} else {
		nativeByID = CachedNativeMapping(cfg)
	}

	if native, ok := nativeByID[cleanModel]; ok && native != "" {
		return native
	}
	if native, ok := nativeByID["agy/"+cleanModel]; ok && native != "" {
		return native
	}
	return cleanModel
}

func CachedNativeMapping(cfg config.Config) map[string]string {
	key := CatalogKey(cfg)
	modelCatalog.Lock()
	entry := modelCatalog.entries[key]
	var mapping map[string]string
	if entry != nil && len(entry.nativeByID) > 0 {
		mapping = entry.nativeByID
	}
	modelCatalog.Unlock()
	if len(mapping) > 0 {
		return mapping
	}
	if _, diskMapping := ReadModelCatalogCache(cfg); len(diskMapping) > 0 {
		return diskMapping
	}
	_, builtinMapping := BuiltinCatalog()
	return builtinMapping
}

func ParseExecutionOptions(req pluginabi.ExecutorRequest, cfg config.Config) (Options, string) {
	var chatReq struct {
		Model           string            `json:"model"`
		Tools           []json.RawMessage `json:"tools,omitempty"`
		ReasoningEffort string            `json:"reasoning_effort,omitempty"`
		ConversationFields
	}
	_ = json.Unmarshal(req.Payload, &chatReq)

	requestedModel := strings.TrimSpace(req.Model)
	if requestedModel == "" {
		requestedModel = strings.TrimSpace(chatReq.Model)
	}

	effort := ""
	// 1. CLIProxyAPI thinking suffix (e.g. model(high)). The host normally moves it into
	// reasoning_effort itself, but passes it through for models it has no metadata for.
	if open := strings.LastIndex(requestedModel, "("); open > 0 && strings.HasSuffix(requestedModel, ")") {
		effort = config.NormalizeEffort(requestedModel[open+1 : len(requestedModel)-1])
		requestedModel = strings.TrimSpace(requestedModel[:open])
	}

	// 2. Check explicit model colon suffix override :low, :medium, :med, :high, :xhigh, :max (e.g. model:xhigh)
	if base, colonEffort := SplitColonEffortSuffix(requestedModel); colonEffort != "" {
		if effort == "" {
			effort = colonEffort
		}
		requestedModel = base
	}

	// 3. Split model name: if model has a reasoning effort suffix (e.g. -high, -medium, -low),
	// split the last part into reasoning effort and strip it to the base model name.
	modelEffort := ExtractEffortSuffix(requestedModel)
	if modelEffort != "" {
		if effort == "" {
			effort = modelEffort
		}
		requestedModel = StripEffortSuffix(requestedModel)
	}

	// 4. Fallback: Check chatReq.ReasoningEffort from request payload
	if effort == "" && chatReq.ReasoningEffort != "" {
		effort = config.NormalizeEffort(chatReq.ReasoningEffort)
	}

	// 5. Fallback: Check request headers (X-AGY-Effort, X-Reasoning-Effort)
	if effort == "" && req.Headers != nil {
		if val := req.Headers.Get("X-AGY-Effort"); val != "" {
			effort = config.NormalizeEffort(val)
		} else if val := req.Headers.Get("X-Reasoning-Effort"); val != "" {
			effort = config.NormalizeEffort(val)
		}
	}

	// 6. Fallback: Check request metadata (reasoning_effort, effort)
	if effort == "" && req.Metadata != nil {
		if val, ok := req.Metadata["reasoning_effort"].(string); ok && val != "" {
			effort = config.NormalizeEffort(val)
		} else if val, ok := req.Metadata["effort"].(string); ok && val != "" {
			effort = config.NormalizeEffort(val)
		}
	}

	// 7. Fallback: Check config default if specified
	if effort == "" && cfg.DefaultReasoningEffort != "" {
		effort = cfg.DefaultReasoningEffort
	}

	// 8. Fallback: If the model requires an effort flag but none was provided, use model default fallback
	if effort == "" {
		effort = DefaultEffortForModel(requestedModel)
	}

	// If the model does not support reasoning effort (e.g. claude-*), clear effort
	if !SupportsEffort(requestedModel) {
		effort = ""
	}

	return Options{
		ConversationID:  RequestConversationID(chatReq.ConversationFields, req.Headers, req.Metadata),
		ReasoningEffort: effort,
		HasTools:        len(chatReq.Tools) > 0,
	}, requestedModel
}

func ResolveExecutionOptions(req pluginabi.ExecutorRequest, cfg config.Config) Options {
	return ResolveExecutionOptionsWithDiscovery(req, cfg, true)
}

func ResolveExecutionOptionsWithDiscovery(req pluginabi.ExecutorRequest, cfg config.Config, discover bool) Options {
	opts, requestedModel := ParseExecutionOptions(req, cfg)
	opts.NativeModel = ResolveNativeModelWithDiscovery(requestedModel, cfg, discover)
	return opts
}
