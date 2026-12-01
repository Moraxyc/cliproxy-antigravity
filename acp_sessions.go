package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"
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

var acpSessionIndex = struct {
	sync.Mutex
	loaded bool
	m      map[string]savedACPSession
}{}

// acpSessionIndexDirOverride lets tests isolate the index file.
var acpSessionIndexDirOverride string

func acpSessionIndexPath() string {
	dir := acpSessionIndexDirOverride
	if dir == "" {
		cache, err := os.UserCacheDir()
		if err != nil || cache == "" {
			return ""
		}
		dir = filepath.Join(cache, pluginID)
	}
	return filepath.Join(dir, "acp-sessions.json")
}

// loadSessionIndexLocked reads the index once; a missing or corrupt file starts empty.
func loadSessionIndexLocked() {
	if acpSessionIndex.loaded {
		return
	}
	acpSessionIndex.loaded = true
	acpSessionIndex.m = map[string]savedACPSession{}
	path := acpSessionIndexPath()
	if path == "" {
		return
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var m map[string]savedACPSession
	if json.Unmarshal(raw, &m) == nil {
		for k, v := range m {
			if v.SessionID != "" && time.Since(v.Saved) < acpSessionIndexTTL {
				acpSessionIndex.m[k] = v
			}
		}
	}
}

func persistSessionIndexLocked() {
	path := acpSessionIndexPath()
	if path == "" {
		return
	}
	raw, err := json.Marshal(acpSessionIndex.m)
	if err != nil {
		return
	}
	if os.MkdirAll(filepath.Dir(path), 0o700) != nil {
		return
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".acp-sessions-*")
	if err != nil {
		return
	}
	_, writeErr := tmp.Write(raw)
	closeErr := tmp.Close()
	if writeErr != nil || closeErr != nil || os.Rename(tmp.Name(), path) != nil {
		_ = os.Remove(tmp.Name())
	}
}

func saveACPSession(key, sessionID string) {
	acpSessionIndex.Lock()
	defer acpSessionIndex.Unlock()
	loadSessionIndexLocked()
	acpSessionIndex.m[key] = savedACPSession{SessionID: sessionID, Saved: time.Now()}
	for k, v := range acpSessionIndex.m {
		if time.Since(v.Saved) >= acpSessionIndexTTL {
			delete(acpSessionIndex.m, k)
		}
	}
	for len(acpSessionIndex.m) > acpSessionIndexMax {
		oldestKey := ""
		var oldest time.Time
		for k, v := range acpSessionIndex.m {
			if oldestKey == "" || v.Saved.Before(oldest) {
				oldestKey, oldest = k, v.Saved
			}
		}
		delete(acpSessionIndex.m, oldestKey)
	}
	persistSessionIndexLocked()
}

// takeSavedACPSession removes and returns the session stored under key, so two requests never
// resume the same session at once.
func takeSavedACPSession(key string) string {
	acpSessionIndex.Lock()
	defer acpSessionIndex.Unlock()
	loadSessionIndexLocked()
	v, ok := acpSessionIndex.m[key]
	if !ok {
		return ""
	}
	delete(acpSessionIndex.m, key)
	persistSessionIndexLocked()
	if time.Since(v.Saved) >= acpSessionIndexTTL {
		return ""
	}
	return v.SessionID
}

func resetACPSessionIndexForTest(dir string) {
	acpSessionIndex.Lock()
	acpSessionIndex.loaded = false
	acpSessionIndex.m = nil
	acpSessionIndexDirOverride = dir
	acpSessionIndex.Unlock()
}
