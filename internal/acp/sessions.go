package acp

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/hashicorp/golang-lru/v2/simplelru"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agy"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

// agy keeps every conversation on disk, so a session that left the in-memory cache (idle eviction,
// restarted agy, or restarted CLIProxyAPI) can still be continued with session/resume instead of
// replaying the whole transcript in one oversized prompt. The index maps the same transcript
// fingerprint as acpConvs to the agy session ID and survives restarts in the user cache dir.

const (
	acpSessionIndexTTL = 7 * 24 * time.Hour
	acpSessionIndexMax = 2048
	acpIndexFlushDelay = time.Second
)

type savedACPSession struct {
	SessionID string    `json:"session_id"`
	Saved     time.Time `json:"saved"`
	// Active marks a checkpoint written while a turn is in progress so a restart
	// mid-turn can still resume the session (bounded by acpSessionIndexTTL).
	Active bool `json:"active,omitempty"`
}

type savedACPAffinity struct {
	Home  string    `json:"home"`
	Saved time.Time `json:"saved"`
}

// acpSessionIndexDirOverride lets tests isolate the index files.
var acpSessionIndexDirOverride string

type persistentIndex[T any] struct {
	mu         sync.Mutex
	loaded     bool
	dirty      bool
	generation uint64
	timer      *time.Timer
	lru        *simplelru.LRU[string, T]
	file       string
	tmpPref    string
	valid      func(T) bool
	savedAt    func(T) time.Time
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
	idx.lru, _ = simplelru.NewLRU[string, T](acpSessionIndexMax, nil)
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
		type entry struct {
			key string
			val T
		}
		valid := make([]entry, 0, len(m))
		for k, v := range m {
			if idx.valid(v) && time.Since(idx.savedAt(v)) < acpSessionIndexTTL {
				valid = append(valid, entry{key: k, val: v})
			}
		}
		sort.Slice(valid, func(i, j int) bool {
			return idx.savedAt(valid[i].val).Before(idx.savedAt(valid[j].val))
		})
		for _, item := range valid {
			idx.lru.Add(item.key, item.val)
		}
	}
}

func (idx *persistentIndex[T]) persistLocked() {
	path := idx.path()
	if path == "" {
		return
	}
	m := make(map[string]T, idx.lru.Len())
	for _, k := range idx.lru.Keys() {
		if v, ok := idx.lru.Peek(k); ok {
			m[k] = v
		}
	}
	raw, err := json.Marshal(m)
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

func (idx *persistentIndex[T]) markDirtyLocked() {
	idx.dirty = true
	if idx.timer != nil {
		return
	}
	gen := idx.generation
	idx.timer = time.AfterFunc(acpIndexFlushDelay, func() {
		idx.flushGeneration(gen)
	})
}

func (idx *persistentIndex[T]) flushLocked() {
	if idx.timer != nil {
		idx.timer.Stop()
		idx.timer = nil
	}
	if !idx.dirty || !idx.loaded || idx.lru == nil {
		idx.dirty = false
		return
	}
	idx.dirty = false
	idx.persistLocked()
}

func (idx *persistentIndex[T]) flushGeneration(gen uint64) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if idx.generation != gen {
		return
	}
	idx.timer = nil
	if idx.dirty && idx.loaded && idx.lru != nil {
		idx.dirty = false
		idx.persistLocked()
	}
}

func (idx *persistentIndex[T]) flush() {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	idx.flushLocked()
}

func (idx *persistentIndex[T]) put(key string, val T) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	idx.loadLocked()
	for _, k := range idx.lru.Keys() {
		if v, ok := idx.lru.Peek(k); ok && time.Since(idx.savedAt(v)) >= acpSessionIndexTTL {
			idx.lru.Remove(k)
		}
	}
	idx.lru.Add(key, val)
	idx.markDirtyLocked()
}

func (idx *persistentIndex[T]) take(key string) (T, bool) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	idx.loadLocked()
	v, ok := idx.lru.Peek(key)
	if !ok {
		var zero T
		return zero, false
	}
	idx.lru.Remove(key)
	idx.markDirtyLocked()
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
	v, ok := idx.lru.Get(key)
	if !ok {
		var zero T
		return zero, false
	}
	if time.Since(idx.savedAt(v)) >= acpSessionIndexTTL {
		idx.lru.Remove(key)
		idx.markDirtyLocked()
		var zero T
		return zero, false
	}
	return v, true
}

func (idx *persistentIndex[T]) removeWhere(match func(T) bool) int {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	idx.loadLocked()
	removed := 0
	for _, k := range idx.lru.Keys() {
		if v, ok := idx.lru.Peek(k); ok && match(v) {
			idx.lru.Remove(k)
			removed++
		}
	}
	if removed > 0 {
		idx.markDirtyLocked()
	}
	return removed
}

func (idx *persistentIndex[T]) nonEmpty() bool {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	idx.loadLocked()
	return idx.lru.Len() > 0
}

func (idx *persistentIndex[T]) reset() {
	idx.mu.Lock()
	idx.generation++
	idx.dirty = false
	if idx.timer != nil {
		idx.timer.Stop()
		idx.timer = nil
	}
	idx.loaded = false
	idx.lru = nil
	idx.mu.Unlock()
}

func (idx *persistentIndex[T]) reload() {
	idx.mu.Lock()
	idx.flushLocked()
	idx.loaded = false
	idx.mu.Unlock()
}

func SaveSession(key, sessionID string) {
	acpSessionIndex.put(key, savedACPSession{SessionID: sessionID, Saved: time.Now(), Active: false})
}

// SaveActiveSession checkpoints an in-flight session so a plugin restart during
// a turn can still recover it through session/resume.
func SaveActiveSession(key, sessionID string) {
	if key == "" || sessionID == "" {
		return
	}
	acpSessionIndex.put(key, savedACPSession{SessionID: sessionID, Saved: time.Now(), Active: true})
}

// ClearActiveSession removes any in-flight active checkpoint for sessionID once
// a turn fails terminally and the session is closed.
func ClearActiveSession(sessionID string) {
	if sessionID == "" {
		return
	}
	acpSessionIndex.removeWhere(func(v savedACPSession) bool {
		return v.Active && v.SessionID == sessionID
	})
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

// ClearAffinityForHome removes all transcript affinity entries pinned to homeHash.
func ClearAffinityForHome(homeHash string) int {
	if homeHash == "" {
		return 0
	}
	return acpAffinityIndex.removeWhere(func(v savedACPAffinity) bool {
		return v.Home == homeHash
	})
}

// ClearAffinityOnFatalError evicts ACP transcript affinity pinned to cfg's account
// when execution hits a credential-scoped fatal error such as tos_violation or
// account-level credit exhaustion.
func ClearAffinityOnFatalError(cfg config.Config, err error) bool {
	if err == nil {
		return false
	}
	var pe *pluginabi.Error
	if !errors.As(err, &pe) || pe == nil {
		return false
	}
	if pe.Code != agy.ErrorCodeTOSViolation &&
		pe.Code != agy.ErrorCodeTOSDisabled &&
		pe.Code != agy.ErrorCodeLicenseUnavailable &&
		!pe.CredentialScoped {
		return false
	}
	return ClearAffinityForHome(config.SessionHome(cfg.AccountHome)) > 0
}

// FlushSessionIndexes persists any dirty ACP session or affinity entries to disk.
func FlushSessionIndexes() {
	acpSessionIndex.flush()
	acpAffinityIndex.flush()
}

func ReloadSessionIndexForTest() {
	FlushSessionIndexes()
	acpSessionIndex.reload()
}

func SetSavedSessionForTest(key, sessionID string) {
	acpSessionIndex.mu.Lock()
	defer acpSessionIndex.mu.Unlock()
	acpSessionIndex.loadLocked()
	if entry, ok := acpSessionIndex.lru.Peek(key); ok {
		entry.SessionID = sessionID
		acpSessionIndex.lru.Add(key, entry)
	} else {
		acpSessionIndex.lru.Add(key, savedACPSession{SessionID: sessionID, Saved: time.Now()})
	}
	acpSessionIndex.markDirtyLocked()
}

func ResetSessionIndexForTest(dir string) {
	if dir != "" && dir == acpSessionIndexDirOverride {
		FlushSessionIndexes()
	}
	acpSessionIndex.mu.Lock()
	acpSessionIndex.generation++
	acpSessionIndex.dirty = false
	if acpSessionIndex.timer != nil {
		acpSessionIndex.timer.Stop()
		acpSessionIndex.timer = nil
	}
	acpSessionIndex.loaded = false
	acpSessionIndex.lru = nil
	acpSessionIndexDirOverride = dir
	acpSessionIndex.mu.Unlock()
	acpAffinityIndex.reset()
}
