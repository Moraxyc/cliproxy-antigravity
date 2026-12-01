package acp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
)

// agy keeps every conversation on disk, so a session that left the in-memory cache (idle eviction,
// restarted agy, or restarted CLIProxyAPI) can still be continued with session/resume instead of
// replaying the whole transcript in one oversized prompt. The index maps the same transcript
// fingerprint as acpConvs to the agy session ID and survives restarts in the user cache dir.

const (
	acpSessionIndexTTL = 7 * 24 * time.Hour
	acpSessionIndexMax = 2048
)

type savedACPSession struct {
	SessionID string    `json:"session_id"`
	Saved     time.Time `json:"saved"`
}

type savedACPAffinity struct {
	Home  string    `json:"home"`
	Saved time.Time `json:"saved"`
}

// acpSessionIndexDirOverride lets tests isolate the index files.
var acpSessionIndexDirOverride string

type persistentIndex[T any] struct {
	mu      sync.Mutex
	loaded  bool
	m       map[string]T
	file    string
	tmpPref string
	valid   func(T) bool
	savedAt func(T) time.Time
}

var (
	acpSessionIndex = &persistentIndex[savedACPSession]{
		file:    "acp-sessions.json",
		tmpPref: ".acp-sessions-*",
		valid:   func(v savedACPSession) bool { return v.SessionID != "" },
		savedAt: func(v savedACPSession) time.Time { return v.Saved },
	}
	acpAffinityIndex = &persistentIndex[savedACPAffinity]{
		file:    "acp-affinity.json",
		tmpPref: ".acp-affinity-*",
		valid:   func(v savedACPAffinity) bool { return v.Home != "" },
		savedAt: func(v savedACPAffinity) time.Time { return v.Saved },
	}
)

func (idx *persistentIndex[T]) path() string {
	dir := acpSessionIndexDirOverride
	if dir == "" {
		cache, err := os.UserCacheDir()
		if err != nil || cache == "" {
			return ""
		}
		dir = filepath.Join(cache, config.PluginID)
	}
	return filepath.Join(dir, idx.file)
}

// loadLocked reads the index once; a missing or corrupt file starts empty.
func (idx *persistentIndex[T]) loadLocked() {
	if idx.loaded {
		return
	}
	idx.loaded = true
	idx.m = map[string]T{}
	path := idx.path()
	if path == "" {
		return
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var m map[string]T
	if json.Unmarshal(raw, &m) == nil {
		for k, v := range m {
			if idx.valid(v) && time.Since(idx.savedAt(v)) < acpSessionIndexTTL {
				idx.m[k] = v
			}
		}
	}
}

func (idx *persistentIndex[T]) persistLocked() {
	path := idx.path()
	if path == "" {
		return
	}
	raw, err := json.Marshal(idx.m)
	if err != nil {
		return
	}
	if os.MkdirAll(filepath.Dir(path), 0o700) != nil {
		return
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), idx.tmpPref)
	if err != nil {
		return
	}
	_, writeErr := tmp.Write(raw)
	closeErr := tmp.Close()
	if writeErr != nil || closeErr != nil || os.Rename(tmp.Name(), path) != nil {
		_ = os.Remove(tmp.Name())
	}
}

func (idx *persistentIndex[T]) put(key string, val T) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	idx.loadLocked()
	idx.m[key] = val
	for k, v := range idx.m {
		if time.Since(idx.savedAt(v)) >= acpSessionIndexTTL {
			delete(idx.m, k)
		}
	}
	for len(idx.m) > acpSessionIndexMax {
		oldestKey := ""
		var oldest time.Time
		for k, v := range idx.m {
			ts := idx.savedAt(v)
			if oldestKey == "" || ts.Before(oldest) {
				oldestKey, oldest = k, ts
			}
		}
		delete(idx.m, oldestKey)
	}
	idx.persistLocked()
}

func (idx *persistentIndex[T]) take(key string) (T, bool) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	idx.loadLocked()
	v, ok := idx.m[key]
	if !ok {
		var zero T
		return zero, false
	}
	delete(idx.m, key)
	idx.persistLocked()
	if time.Since(idx.savedAt(v)) >= acpSessionIndexTTL {
		var zero T
		return zero, false
	}
	return v, true
}

func (idx *persistentIndex[T]) get(key string) (T, bool) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	idx.loadLocked()
	v, ok := idx.m[key]
	if !ok {
		var zero T
		return zero, false
	}
	if time.Since(idx.savedAt(v)) >= acpSessionIndexTTL {
		delete(idx.m, key)
		idx.persistLocked()
		var zero T
		return zero, false
	}
	return v, true
}

func (idx *persistentIndex[T]) nonEmpty() bool {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	idx.loadLocked()
	return len(idx.m) > 0
}

func (idx *persistentIndex[T]) reset() {
	idx.mu.Lock()
	idx.loaded = false
	idx.m = nil
	idx.mu.Unlock()
}

func (idx *persistentIndex[T]) reload() {
	idx.mu.Lock()
	idx.loaded = false
	idx.mu.Unlock()
}

func SaveSession(key, sessionID string) {
	acpSessionIndex.put(key, savedACPSession{SessionID: sessionID, Saved: time.Now()})
}

// TakeSavedSession removes and returns the session stored under key, so two requests never
// resume the same session at once.
func TakeSavedSession(key string) string {
	v, ok := acpSessionIndex.take(key)
	if !ok {
		return ""
	}
	return v.SessionID
}

func SaveAffinity(transcriptKey, homeHash string) {
	if transcriptKey == "" || homeHash == "" {
		return
	}
	acpAffinityIndex.put(transcriptKey, savedACPAffinity{Home: homeHash, Saved: time.Now()})
}

func LookupAffinity(transcriptKey string) string {
	if transcriptKey == "" {
		return ""
	}
	v, ok := acpAffinityIndex.get(transcriptKey)
	if !ok {
		return ""
	}
	return v.Home
}

func HasAffinity() bool {
	return acpAffinityIndex.nonEmpty()
}

func ReloadSessionIndexForTest() {
	acpSessionIndex.reload()
}

func SetSavedSessionForTest(key, sessionID string) {
	acpSessionIndex.mu.Lock()
	defer acpSessionIndex.mu.Unlock()
	acpSessionIndex.loadLocked()
	if entry, ok := acpSessionIndex.m[key]; ok {
		entry.SessionID = sessionID
		acpSessionIndex.m[key] = entry
	} else {
		acpSessionIndex.m[key] = savedACPSession{SessionID: sessionID, Saved: time.Now()}
	}
}

func ResetSessionIndexForTest(dir string) {
	acpSessionIndex.mu.Lock()
	acpSessionIndex.loaded = false
	acpSessionIndex.m = nil
	acpSessionIndexDirOverride = dir
	acpSessionIndex.mu.Unlock()
	acpAffinityIndex.reset()
}
