package acp

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agy"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

const acpDiscoverTimeout = 20 * time.Second

// UseACP reports whether a request runs on the resident agy. Requests carrying a
// conversation_id stay on print mode so conversation routing handles native resumes and handoffs.
// CloseAll detaches the current resident pool, closes its clients, and clears cached conversations.
func CloseAll() {
	detached := DetachGeneration()
	DropAllConvs()
	FlushSessionIndexes()
	CloseDetached(detached)
}

// RetireAll prevents new ACP work, closes all residents and temporary clients, and clears cached conversations.
func RetireAll() {
	retirePool()
	DropAllConvs()
	FlushSessionIndexes()
}

// Drain waits up to limit for in-flight ACP work before retiring the pool and dropping cached conversations.
func Drain(limit time.Duration) {
	beginDrain(limit, func() {
		DropAllConvs()
		FlushSessionIndexes()
	})
}

// UseACP reports whether a request executes on a resident agy acp process.
// Requests with conversation_id stay on print mode for native resume/handoff,
// and video requests route to print mode so agy analyzes both frames and audio.
func UseACP(cfg config.Config, opts agytypes.Options) bool {
	return cfg.IsACP() && strings.TrimSpace(opts.ConversationID) == "" && !opts.HasVideo
}

func ExecuteNonStreamContext(ctx context.Context, req pluginabi.ExecutorRequest, cfg config.Config, opts agytypes.Options) (agytypes.Result, error) {
	if cfg.IsACPFat() {
		return executeFatNonStreamContext(ctx, req, cfg, opts)
	}
	return executeThinNonStreamContext(ctx, req, cfg, opts)
}

func ExecuteStream(req pluginabi.ExecutorRequest, cfg config.Config, opts agytypes.Options) {
	watchCtx, stopWatch := pluginabi.WatchHostContext(context.Background(), req.HostCallbackID)
	defer stopWatch()
	ExecuteStreamContext(watchCtx, req, cfg, opts)
}

func ExecuteStreamContext(ctx context.Context, req pluginabi.ExecutorRequest, cfg config.Config, opts agytypes.Options) {
	if ctx == nil {
		ctx = context.Background()
	}
	if cfg.IsACPFat() {
		executeFatStreamContext(ctx, req, cfg, opts)
		return
	}
	executeThinStreamContext(ctx, req, cfg, opts)
}

// DiscoverModelsContext lists the models of cfg's account while honoring ctx cancellation.
func DiscoverModelsContext(parentCtx context.Context, cfg config.Config) ([]pluginabi.ModelInfo, map[string]string, error) {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	if parentCtx.Err() != nil {
		return nil, nil, agy.ClassifyError(parentCtx.Err(), "")
	}
	if err := BeginWork(); err != nil {
		return nil, nil, err
	}
	defer EndWork()

	c, release := livePooledLease(cfg)
	switch {
	case c != nil:
		defer release()
	case cfg.AccountHome != "" || processHomeServesRequests():
		var err error
		if c, release, err = AcquireLease(cfg); err != nil {
			return nil, nil, err
		}
		defer release()
	default:
		temp, err := startACP(cfg, "discovery", true)
		if err != nil {
			return nil, nil, err
		}
		defer func() {
			untrackTempACP(temp)
			temp.shutdown(errors.New("discovery finished"))
		}()
		c = temp
		c.busy.Add(1)
		defer c.busy.Add(-1)
	}
	ctx, cancel := context.WithTimeout(parentCtx, acpDiscoverTimeout)
	defer cancel()
	cwd := ResolveSessionWorkdir(cfg.Workdir)
	set, err := c.listModels(ctx, cwd)
	if err != nil {
		return nil, nil, err
	}
	var models []pluginabi.ModelInfo
	mapping := map[string]string{}
	seen := map[string]bool{}
	add := func(o acpModelOption, description string) {
		id := "agy/" + o.ID
		if seen[id] {
			return
		}
		seen[id] = true
		label := agytypes.NonEmpty(o.Name, agy.HumanizeModelName(o.ID))
		model := pluginabi.ModelInfo{
			ID:                         id,
			Object:                     "model",
			OwnedBy:                    "google-antigravity-cli",
			DisplayName:                label,
			Name:                       id,
			Description:                description,
			SupportedGenerationMethods: []string{"chat"},
			UserDefined:                true,
		}
		agy.EnrichModelInfo(&model)
		models = append(models, model)
		mapping[id] = o.ID
		mapping[label] = o.ID
	}
	for _, o := range set.Bases {
		add(o, "Discovered from the resident agy acp session with configurable reasoning effort.")
	}
	for _, o := range set.Variants {
		add(o, "Discovered from the resident agy acp session.")
	}
	if len(models) == 0 {
		return nil, nil, fmt.Errorf("agy acp reported no models")
	}
	agy.ApplyVariantEffortLevels(models)
	return models, mapping, nil
}

func processHomeServesRequests() bool {
	homes, _ := agy.EnabledAgyHomes(agy.CurrentAuthDir())
	for _, home := range homes {
		if home == "" {
			return true
		}
	}
	return false
}
