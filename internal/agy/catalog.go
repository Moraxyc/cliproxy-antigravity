package agy

import (
	"bytes"
	"context"
	"encoding/json"
	"os/exec"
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
type ACPDiscoverContextFunc func(ctx context.Context, cfg config.Config) ([]pluginabi.ModelInfo, map[string]string, error)

var (
	acpDiscoverMu        sync.RWMutex
	acpDiscoverer        ACPDiscoverFunc
	acpDiscoverContextFn ACPDiscoverContextFunc
)

// SetACPDiscoverer wires ACP-mode model discovery without introducing a package cycle.
func SetACPDiscoverer(fn ACPDiscoverFunc) {
	acpDiscoverMu.Lock()
	acpDiscoverer = fn
	acpDiscoverMu.Unlock()
}

// SetACPDiscovererContext wires context-aware ACP-mode model discovery.
func SetACPDiscovererContext(fn ACPDiscoverContextFunc) {
	acpDiscoverMu.Lock()
	acpDiscoverContextFn = fn
	acpDiscoverMu.Unlock()
}

func currentACPDiscoverer() ACPDiscoverContextFunc {
	acpDiscoverMu.RLock()
	defer acpDiscoverMu.RUnlock()
	if acpDiscoverContextFn != nil {
		return acpDiscoverContextFn
	}
	if acpDiscoverer != nil {
		fn := acpDiscoverer
		return func(_ context.Context, cfg config.Config) ([]pluginabi.ModelInfo, map[string]string, error) {
			return fn(cfg)
		}
	}
	return nil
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
	return LoadCatalogContext(context.Background(), cfg)
}

func LoadCatalogContext(ctx context.Context, cfg config.Config) (models []pluginabi.ModelInfo, nativeByID map[string]string, ok bool) {
	if ctx == nil {
		ctx = context.Background()
	}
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
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				models, nativeByID = BuiltinCatalog()
				return models, nativeByID, false
			}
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
		if ctx.Err() != nil {
			modelCatalog.Unlock()
			models, nativeByID = BuiltinCatalog()
			return models, nativeByID, false
		}
		loading := make(chan struct{})
		entry.loading = loading
		modelCatalog.Unlock()

		models, nativeByID, ok = DiscoverCatalogContext(ctx, cfg)

		modelCatalog.Lock()
		entry.loading = nil
		if ok {
			if modelCatalog.entries[key] == entry {
				entry.fetchedAt, entry.failedAt = time.Now(), time.Time{}
				entry.models, entry.nativeByID = models, nativeByID
			}
		} else if pluginabi.ContextErr(ctx) != nil {
			// Do not enter failure backoff when a single caller canceled.
			if cached {
				models, nativeByID, ok = entry.models, entry.nativeByID, true
			}
			modelCatalog.Unlock()
			close(loading)
			return models, nativeByID, ok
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
	return DiscoverCatalogContext(context.Background(), cfg)
}

func DiscoverCatalogContext(parentCtx context.Context, cfg config.Config) ([]pluginabi.ModelInfo, map[string]string, bool) {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	models, nativeByID := BuiltinCatalog()
	discoveryComplete := false

	if cfg.IsACP() {
		if discoverACP := currentACPDiscoverer(); discoverACP != nil {
			if discovered, mapping, err := discoverACP(parentCtx, cfg); err == nil {
				models = append(models, discovered...)
				MergeDiscoveredNativeMap(nativeByID, mapping)
				discoveryComplete = true
			}
		}
	}

	if err := config.ValidateBinaryPath(cfg.BinaryPath); err == nil && !discoveryComplete && parentCtx.Err() == nil {
		ctx, cancel := context.WithTimeout(parentCtx, 15*time.Second)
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
	return ResolveNativeModelWithContext(context.Background(), model, cfg, discover)
}

func ResolveNativeModelWithContext(ctx context.Context, model string, cfg config.Config, discover bool) string {
	cleanModel := strings.TrimSpace(model)
	cleanModel = strings.TrimPrefix(cleanModel, "antigravity/")
	cleanModel = strings.TrimPrefix(cleanModel, "agy/")

	if cleanModel == "" || cleanModel == "default" {
		return ""
	}

	var nativeByID map[string]string
	if discover {
		_, nativeByID, _ = LoadCatalogContext(ctx, cfg)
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
	return ResolveExecutionOptionsWithContext(context.Background(), req, cfg, discover)
}

func ResolveExecutionOptionsWithContext(ctx context.Context, req pluginabi.ExecutorRequest, cfg config.Config, discover bool) Options {
	opts, requestedModel := ParseExecutionOptions(req, cfg)
	opts.NativeModel = ResolveNativeModelWithContext(ctx, requestedModel, cfg, discover)
	return opts
}
