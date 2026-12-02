package acp

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

type acpStart struct {
	home   string
	done   chan struct{}
	client *acpClient
	err    error
}

var acpPool = struct {
	sync.Mutex
	generation       uint64
	retired          bool
	clients          map[string]*acpClient
	starting         map[string]*acpStart
	temps            map[*acpClient]struct{}
	sysAppendSupport map[string]bool
}{
	clients:          map[string]*acpClient{},
	starting:         map[string]*acpStart{},
	temps:            map[*acpClient]struct{}{},
	sysAppendSupport: map[string]bool{},
}

func untrackTempACP(c *acpClient) {
	if c == nil {
		return
	}
	acpPool.Lock()
	delete(acpPool.temps, c)
	acpPool.Unlock()
}

var acpQuiesceState = struct {
	sync.Mutex
	draining bool
	inFlight int64
}{}

func BeginWork() error {
	acpQuiesceState.Lock()
	defer acpQuiesceState.Unlock()
	if acpQuiesceState.draining {
		return pluginabi.NewRetryableError("plugin_quiescing", "cliproxy-antigravity plugin is shutting down", http.StatusServiceUnavailable)
	}
	acpQuiesceState.inFlight++
	return nil
}

func EndWork() {
	acpQuiesceState.Lock()
	if acpQuiesceState.inFlight > 0 {
		acpQuiesceState.inFlight--
	}
	acpQuiesceState.Unlock()
}

func ResetQuiesceForTest() {
	acpQuiesceState.Lock()
	acpQuiesceState.draining = false
	acpQuiesceState.inFlight = 0
	acpQuiesceState.Unlock()
	acpPool.Lock()
	acpPool.retired = false
	acpPool.temps = map[*acpClient]struct{}{}
	acpPool.sysAppendSupport = map[string]bool{}
	acpPool.Unlock()
}

func acpArgs(cfg config.Config) []string {
	args := []string{"acp"}
	if cfg.DangerouslySkipPermissions {
		args = append(args, "--dangerously-skip-permissions")
	}
	if cfg.Sandbox {
		args = append(args, "--sandbox")
	}
	return args
}

func acpPoolKey(cfg config.Config) string {
	return strings.Join(append([]string{config.ResolveBinaryPath(cfg.BinaryPath), cfg.AccountHome, cfg.Workdir, cfg.ProxyURL}, acpArgs(cfg)...), "\x00")
}

// ResolveSessionWorkdir ensures ACP session/new always receives an absolute cwd.
func ResolveSessionWorkdir(workdir string) string {
	if trimmed := strings.TrimSpace(workdir); trimmed != "" {
		if abs, err := filepath.Abs(trimmed); err == nil {
			return abs
		}
		return trimmed
	}
	if wd, err := os.Getwd(); err == nil && wd != "" {
		return wd
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return home
	}
	return string(filepath.Separator)
}

// Acquire returns the live resident client for cfg's account, starting one when needed.
func Acquire(cfg config.Config) (*acpClient, error) {
	key := acpPoolKey(cfg)
	acpPool.Lock()
	if acpPool.retired {
		acpPool.Unlock()
		return nil, pluginabi.NewRetryableError("plugin_quiescing", "cliproxy-antigravity plugin is shutting down", http.StatusServiceUnavailable)
	}
	if c := acpPool.clients[key]; c != nil && c.alive() {
		acpPool.Unlock()
		return c, nil
	}
	if pending := acpPool.starting[key]; pending != nil {
		acpPool.Unlock()
		<-pending.done
		return pending.client, pending.err
	}
	gen := acpPool.generation
	pending := &acpStart{home: cfg.AccountHome, done: make(chan struct{})}
	acpPool.starting[key] = pending
	acpPool.Unlock()

	client, err := startACP(cfg, key, false)

	acpPool.Lock()
	delete(acpPool.temps, client)
	stillValid := !acpPool.retired && acpPool.generation == gen && acpPool.starting[key] == pending
	if acpPool.starting[key] == pending {
		delete(acpPool.starting, key)
	}
	if err == nil && !stillValid {
		err = pluginabi.NewRetryableError("agy_acp_invalidated", "agy acp pool was invalidated during startup", http.StatusServiceUnavailable)
		if client != nil {
			go client.shutdown(err)
			client = nil
		}
	}
	if err == nil && stillValid {
		client.pooled = true
		client.generation = gen
		acpPool.clients[key] = client
	}
	pending.client, pending.err = client, err
	acpPool.Unlock()
	close(pending.done)
	return pending.client, pending.err
}

// RetireExcept closes the residents of homes outside keep once their turns finish.
func RetireExcept(keep map[string]bool) {
	var retired []*acpClient
	acpPool.Lock()
	for key, pending := range acpPool.starting {
		if !keep[pending.home] {
			delete(acpPool.starting, key)
		}
	}
	for key, c := range acpPool.clients {
		if !keep[c.home] {
			delete(acpPool.clients, key)
			retired = append(retired, c)
		}
	}
	acpPool.Unlock()
	for _, c := range retired {
		c := c
		pluginabi.SafeGo("retireACP", func() {
			for c.busy.Load() > 0 {
				time.Sleep(time.Second)
			}
			c.shutdown(errors.New("agy acp account disabled"))
		})
	}
}

// livePooled returns the running resident for cfg's account, or nil when there is none.
func livePooled(cfg config.Config) *acpClient {
	acpPool.Lock()
	defer acpPool.Unlock()
	if acpPool.retired {
		return nil
	}
	if c := acpPool.clients[acpPoolKey(cfg)]; c != nil && c.alive() {
		return c
	}
	return nil
}

// PoolGeneration returns the current resident pool generation.
func PoolGeneration() uint64 {
	acpPool.Lock()
	defer acpPool.Unlock()
	return acpPool.generation
}

func rememberBinarySystemPromptAppend(binPath string, supported bool) {
	if binPath == "" {
		return
	}
	acpPool.Lock()
	acpPool.sysAppendSupport[binPath] = supported
	acpPool.Unlock()
}

func binarySupportsSystemPromptAppend(cfg config.Config) (bool, bool) {
	binPath := config.ResolveBinaryPath(cfg.BinaryPath)
	acpPool.Lock()
	supported, ok := acpPool.sysAppendSupport[binPath]
	acpPool.Unlock()
	return supported, ok
}

// DetachGeneration increments the pool generation and returns residents from the
// previous generation so config reloads never kill residents created for the new config.
func DetachGeneration() []*acpClient {
	acpPool.Lock()
	acpPool.generation++
	clients := acpPool.clients
	acpPool.clients = map[string]*acpClient{}
	acpPool.starting = map[string]*acpStart{}
	acpPool.sysAppendSupport = map[string]bool{}
	acpPool.Unlock()
	out := make([]*acpClient, 0, len(clients))
	for _, c := range clients {
		out = append(out, c)
	}
	return out
}

func CloseDetached(clients []*acpClient) {
	for _, c := range clients {
		c.shutdown(errors.New("agy acp pool closed"))
	}
}

func retirePool() {
	acpQuiesceState.Lock()
	acpQuiesceState.draining = true
	acpQuiesceState.Unlock()

	acpPool.Lock()
	acpPool.retired = true
	acpPool.generation++
	clients := acpPool.clients
	temps := acpPool.temps
	acpPool.clients = map[string]*acpClient{}
	acpPool.starting = map[string]*acpStart{}
	acpPool.temps = map[*acpClient]struct{}{}
	acpPool.sysAppendSupport = map[string]bool{}
	acpPool.Unlock()
	for _, c := range clients {
		c.shutdown(errors.New("agy acp pool retired"))
	}
	for c := range temps {
		c.shutdown(errors.New("agy acp pool retired"))
	}
}

func beginDrain(limit time.Duration, onRetired func()) {
	acpQuiesceState.Lock()
	acpQuiesceState.draining = true
	acpQuiesceState.Unlock()

	pluginabi.SafeGo("drainACP", func() {
		deadline := time.Now().Add(limit)
		for time.Now().Before(deadline) {
			acpQuiesceState.Lock()
			inFlight := acpQuiesceState.inFlight
			acpQuiesceState.Unlock()
			if inFlight <= 0 {
				break
			}
			time.Sleep(time.Second)
		}
		retirePool()
		if onRetired != nil {
			onRetired()
		}
	})
}
