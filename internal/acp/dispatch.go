package acp

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agy"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

func init() {
	agy.SetACPDiscoverer(DiscoverModels)
}

const acpDiscoverTimeout = 20 * time.Second

// UseACP reports whether a request runs on the resident agy. Requests carrying a
// conversation_id stay on print mode so conversation routing handles native resumes and handoffs.
func UseACP(cfg config.Config, opts agy.Options) bool {
	return cfg.IsACP() && strings.TrimSpace(opts.ConversationID) == ""
}

func ExecuteNonStream(req pluginabi.ExecutorRequest, cfg config.Config, opts agy.Options) (agy.Result, error) {
	if cfg.IsACPFat() {
		return executeFatNonStream(req, cfg, opts)
	}
	return executeThinNonStream(req, cfg, opts)
}

func ExecuteStream(req pluginabi.ExecutorRequest, cfg config.Config, opts agy.Options) {
	if cfg.IsACPFat() {
		executeFatStream(req, cfg, opts)
		return
	}
	executeThinStream(req, cfg, opts)
}

// DiscoverModels lists the models of cfg's account from its resident agy.
func DiscoverModels(cfg config.Config) ([]pluginabi.ModelInfo, map[string]string, error) {
	if err := BeginWork(); err != nil {
		return nil, nil, err
	}
	defer EndWork()

	c := livePooled(cfg)
	switch {
	case c != nil:
	case cfg.AccountHome != "" || processHomeServesRequests():
		var err error
		if c, err = Acquire(cfg); err != nil {
			return nil, nil, err
		}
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
	}
	c.busy.Add(1)
	defer c.busy.Add(-1)
	ctx, cancel := context.WithTimeout(context.Background(), acpDiscoverTimeout)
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
		label := agy.NonEmpty(o.Name, agy.HumanizeModelName(o.ID))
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
