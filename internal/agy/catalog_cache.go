package agy

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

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
