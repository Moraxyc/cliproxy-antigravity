package agy

import (
	"bytes"
	"context"
	"encoding/json"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/openai"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/proc"
)

const CatalogTTL = time.Minute

var CatalogRetryAfter = 10 * time.Second

// CatalogDiscoverFunc optionally supplies mode-specific model discovery before falling back to `agy models`.
type CatalogDiscoverFunc func(ctx context.Context, cfg config.Config) ([]pluginabi.ModelInfo, map[string]string, error)

type catalogEntry struct {
	home       string
	fetchedAt  time.Time
	failedAt   time.Time
	models     []pluginabi.ModelInfo
	nativeByID map[string]string
	inFlight   bool
}

type catalogLoadResult struct {
	models     []pluginabi.ModelInfo
	nativeByID map[string]string
	ok         bool
	canceled   bool
}

type catalogState struct {
	sync.Mutex
	gen     uint64
	entries map[string]*catalogEntry
	flight  singleflight.Group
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
	modelCatalog.gen++
	modelCatalog.entries = map[string]*catalogEntry{}
	modelCatalog.Unlock()
}

func sameCatalogHome(a, b string) bool {
	if a == b {
		return true
	}
	sa, sb := config.SessionHome(a), config.SessionHome(b)
	return sa != "" && sa == sb
}

// InvalidateAccountModels drops in-memory catalog entries for one account home.
func InvalidateAccountModels(home string) {
	modelCatalog.Lock()
	for key, entry := range modelCatalog.entries {
		if sameCatalogHome(entry.home, home) {
			delete(modelCatalog.entries, key)
		}
	}
	modelCatalog.Unlock()
}

func CatalogConfigs(cfg config.Config) []config.Config {
	if cfg.AccountHome != "" {
		return []config.Config{cfg}
	}
	homes, hasRecords, ok := HealthyAgyHomes(CurrentAuthDir())
	if !ok || !hasRecords {
		return []config.Config{cfg}
	}
	if len(homes) == 0 {
		return nil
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
	cloned := CloneModels(merged)
	ApplyVariantEffortLevels(cloned)
	return cloned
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
	return LoadCatalogWithDiscovererContext(ctx, cfg, nil)
}

func LoadCatalogWithDiscovererContext(ctx context.Context, cfg config.Config, discoverer CatalogDiscoverFunc) (models []pluginabi.ModelInfo, nativeByID map[string]string, ok bool) {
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
		case cached && (time.Since(entry.fetchedAt) < CatalogTTL || entry.inFlight || time.Since(entry.failedAt) < CatalogRetryAfter):
			models, nativeByID = entry.models, entry.nativeByID
			modelCatalog.Unlock()
			return models, nativeByID, true
		case !entry.inFlight && time.Since(entry.failedAt) < CatalogRetryAfter:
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
		sfKey := strconv.FormatUint(modelCatalog.gen, 10) + "\x00" + key
		entry.inFlight = true
		modelCatalog.Unlock()

		ch := modelCatalog.flight.DoChan(sfKey, func() (any, error) {
			m, n, ok := DiscoverCatalogWithDiscovererContext(ctx, cfg, discoverer)
			modelCatalog.Lock()
			entry.inFlight = false
			if ok {
				if modelCatalog.entries[key] == entry {
					entry.fetchedAt, entry.failedAt = time.Now(), time.Time{}
					entry.models, entry.nativeByID = m, n
				}
			} else if pluginabi.ContextErr(ctx) != nil {
				// Do not enter failure backoff when a single caller canceled.
				if cached && modelCatalog.entries[key] == entry {
					m, n, ok = entry.models, entry.nativeByID, true
				}
				modelCatalog.Unlock()
				return catalogLoadResult{models: m, nativeByID: n, ok: ok, canceled: true}, nil
			} else {
				if modelCatalog.entries[key] == entry {
					entry.failedAt = time.Now()
				}
				if cached && modelCatalog.entries[key] == entry {
					m, n, ok = entry.models, entry.nativeByID, true
				} else if cachedModels, cachedMapping := ReadModelCatalogCache(cfg); len(cachedModels) > 0 {
					m = MergeCatalogModels(m, NormalizeCachedModelNames(cachedModels))
					n = MergeCatalogMapping(n, cachedMapping)
					if modelCatalog.entries[key] == entry {
						entry.models, entry.nativeByID = m, n
					}
					ok = true
				}
			}
			modelCatalog.Unlock()
			return catalogLoadResult{models: m, nativeByID: n, ok: ok}, nil
		})

		select {
		case sfRes := <-ch:
			res := sfRes.Val.(catalogLoadResult)
			if res.canceled && ctx.Err() == nil {
				continue
			}
			return res.models, res.nativeByID, res.ok
		case <-ctx.Done():
			models, nativeByID = BuiltinCatalog()
			return models, nativeByID, false
		}
	}
}

func DiscoverCatalogContext(parentCtx context.Context, cfg config.Config) ([]pluginabi.ModelInfo, map[string]string, bool) {
	return DiscoverCatalogWithDiscovererContext(parentCtx, cfg, nil)
}

func DiscoverCatalogWithDiscovererContext(parentCtx context.Context, cfg config.Config, discoverer CatalogDiscoverFunc) ([]pluginabi.ModelInfo, map[string]string, bool) {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	models, nativeByID := BuiltinCatalog()
	discoveryComplete := false

	if discoverer != nil {
		if discovered, mapping, err := discoverer(parentCtx, cfg); err == nil {
			models = MergeCatalogModels(discovered, models)
			MergeDiscoveredNativeMap(nativeByID, mapping)
			discoveryComplete = true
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
				models = MergeCatalogModels(discovered, models)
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
	ApplyVariantEffortLevels(models)
	if discoveryComplete {
		WriteModelCatalogCache(cfg, models, nativeByID)
	}
	return models, nativeByID, discoveryComplete
}

// MergeDiscoveredNativeMap records direct mappings deterministically. Base slugs
// synthesized from suffixed variants are intentionally not mapped: they have no
// native agy model ID and are resolved to a concrete variant on demand.
func MergeDiscoveredNativeMap(nativeByID, mapping map[string]string) {
	for id, native := range mapping {
		nativeByID[id] = native
		slug := strings.TrimPrefix(id, "agy/")
		nativeByID[slug] = native
		nativeByID["antigravity/"+slug] = native
	}
}

func ResolveNativeModel(model string, cfg config.Config) string {
	return ResolveNativeModelWithContext(context.Background(), model, cfg, true)
}

func ResolveNativeModelWithContext(ctx context.Context, model string, cfg config.Config, discover bool) string {
	return ResolveNativeModelWithDiscovererContext(ctx, model, cfg, discover, nil)
}

func ResolveNativeModelWithDiscovererContext(ctx context.Context, model string, cfg config.Config, discover bool, discoverer CatalogDiscoverFunc) string {
	native, _ := resolveNativeModelForEffort(ctx, model, "", cfg, discover, discoverer)
	return native
}

// ResolveNativeModelForEffort resolves the native agy model ID together with the
// reasoning effort that matches it. A bare Gemini family ID that the account
// catalog only exposes through suffixed variants resolves to a concrete variant
// (requested thinking level first, then CLIProxyAPI's default variant order).
func ResolveNativeModelForEffort(ctx context.Context, model, effort string, cfg config.Config, discover bool) (string, string) {
	return resolveNativeModelForEffort(ctx, model, effort, cfg, discover, nil)
}

func resolveNativeModelForEffort(ctx context.Context, model, effort string, cfg config.Config, discover bool, discoverer CatalogDiscoverFunc) (string, string) {
	cleanModel := strings.TrimSpace(model)
	cleanModel = strings.TrimPrefix(cleanModel, "antigravity/")
	cleanModel = strings.TrimPrefix(cleanModel, "agy/")

	if cleanModel == "" || cleanModel == "default" {
		return "", effort
	}

	var models []pluginabi.ModelInfo
	var nativeByID map[string]string
	if discover {
		models, nativeByID, _ = LoadCatalogWithDiscovererContext(ctx, cfg, discoverer)
	} else {
		models, nativeByID = CachedCatalog(cfg)
	}

	for _, key := range []string{cleanModel, "agy/" + cleanModel, "antigravity/" + cleanModel} {
		if native := nativeByID[key]; native != "" {
			return native, effort
		}
	}
	if variant, level, ok := ResolveBareGeminiVariant(cleanModel, effort, models); ok {
		if level != "" {
			effort = level
		}
		return variant, effort
	}
	return cleanModel, effort
}

// CachedCatalog returns the cached model list and native mapping without
// triggering discovery.
func CachedCatalog(cfg config.Config) ([]pluginabi.ModelInfo, map[string]string) {
	nativeByID := CachedNativeMapping(cfg)
	key := CatalogKey(cfg)
	modelCatalog.Lock()
	entry := modelCatalog.entries[key]
	var models []pluginabi.ModelInfo
	if entry != nil && len(entry.models) > 0 {
		models = entry.models
	}
	modelCatalog.Unlock()
	if len(models) > 0 {
		return models, nativeByID
	}
	if cached, _ := ReadModelCatalogCache(cfg); len(cached) > 0 {
		return NormalizeCachedModelNames(cached), nativeByID
	}
	builtinModels, _ := BuiltinCatalog()
	return builtinModels, nativeByID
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

func ParseExecutionOptions(req pluginabi.ExecutorRequest, cfg config.Config) (agytypes.Options, string) {
	var chatReq struct {
		Model           string            `json:"model"`
		Messages        []openai.Message  `json:"messages,omitempty"`
		Tools           []json.RawMessage `json:"tools,omitempty"`
		ToolChoice      any               `json:"tool_choice,omitempty"`
		ReasoningEffort string            `json:"reasoning_effort,omitempty"`
		agytypes.ConversationFields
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

	hasTools := len(chatReq.Tools) > 0
	if hasTools {
		if tcStr, ok := chatReq.ToolChoice.(string); ok && strings.EqualFold(strings.TrimSpace(tcStr), "none") {
			hasTools = false
		}
	}
	return agytypes.Options{
		ConversationID:  agytypes.RequestConversationID(chatReq.ConversationFields, req.Headers, req.Metadata),
		ReasoningEffort: effort,
		HasTools:        hasTools,
		HasVideo:        messagesHaveVideo(chatReq.Messages),
		WebSearch:       agytypes.ExecutorWebSearch(req),
	}, requestedModel
}

// messagesHaveVideo reports whether the current turn carries a video block.
// agy acp's file tool extracts visual frames only (dropping audio tracks), while
// print mode attaches @path mentions natively with full video+audio analysis.
func messagesHaveVideo(messages []openai.Message) bool {
	for _, msg := range messages[openai.CurrentTurnStart(messages):] {
		var blocks []map[string]any
		if err := json.Unmarshal(msg.Content, &blocks); err != nil {
			continue
		}
		for _, block := range blocks {
			switch block["type"] {
			case "video_url", "input_video":
				return true
			}
		}
	}
	return false
}

func ResolveExecutionOptions(req pluginabi.ExecutorRequest, cfg config.Config) agytypes.Options {
	return ResolveExecutionOptionsWithContext(context.Background(), req, cfg, true)
}

func ResolveExecutionOptionsWithContext(ctx context.Context, req pluginabi.ExecutorRequest, cfg config.Config, discover bool) agytypes.Options {
	opts, requestedModel := ParseExecutionOptions(req, cfg)
	opts.NativeModel, opts.ReasoningEffort = ResolveNativeModelForEffort(ctx, requestedModel, opts.ReasoningEffort, cfg, discover)
	return opts
}
