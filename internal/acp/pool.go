package acp

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agy"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

type acpStart struct {
	home    string
	done    chan struct{}
	client  *acpClient
	err     error
	waiters int // acquires blocked on done; each receives a pre-reserved busy slot
}

var acpPool = struct {
	sync.Mutex
	generation       uint64
	retired          bool
	clients          map[string]*acpClient
	starting         map[string]*acpStart
	temps            map[*acpClient]struct{}
	draining         map[*acpClient]struct{} // stalled residents still serving other turns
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
	args := []string{"acp", "--disable-telemetry"}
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

func releaseFunc(c *acpClient) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			c.lastUsed.Store(time.Now().UnixNano())
			if c.busy.Add(-1) == 0 && c.pooled {
				if maxWorkers := config.Current().ACPMaxWorkers; maxWorkers > 0 {
					TrimIdleWorkers(maxWorkers)
				}
			}
		})
	}
}

func closeEvictedClients(evicted []*acpClient, reason string) {
	for _, c := range evicted {
		c := c
		pluginabi.SafeGo("evictACP", func() {
			c.shutdownSettled(errors.New(reason))
		})
	}
}

// evictIdleLocked removes dead residents and excess idle (busy == 0) residents
// beyond max, oldest first. Must be called with acpPool locked.
func evictIdleLocked(keep string, max int) []*acpClient {
	if max <= 0 {
		return nil
	}
	var evicted []*acpClient
	for key, c := range acpPool.clients {
		if !c.alive() {
			delete(acpPool.clients, key)
			evicted = append(evicted, c)
		}
	}
	overflow := len(acpPool.clients) - max
	if overflow <= 0 {
		return evicted
	}
	candidates := make([]*acpClient, 0, len(acpPool.clients))
	for key, c := range acpPool.clients {
		if key == keep || c.busy.Load() > 0 || !c.alive() {
			continue
		}
		candidates = append(candidates, c)
	}
	sort.Slice(candidates, func(i, j int) bool {
		return candidates[i].lastUsed.Load() < candidates[j].lastUsed.Load()
	})
	if overflow > len(candidates) {
		overflow = len(candidates)
	}
	workerEvictions.Add(uint64(overflow))
	for _, c := range candidates[:overflow] {
		delete(acpPool.clients, c.key)
		evicted = append(evicted, c)
	}
	return evicted
}

// TrimIdleWorkers evicts least-recently-used idle workers when the pool exceeds max.
func TrimIdleWorkers(max int) {
	if max <= 0 {
		return
	}
	acpPool.Lock()
	var evicted []*acpClient
	if len(acpPool.clients) > max {
		evicted = evictIdleLocked("", max)
	}
	acpPool.Unlock()
	closeEvictedClients(evicted, "agy acp worker evicted by acp_max_workers")
}

// reserveClient increments c.busy under acpPool.Lock so LRU eviction or retirement
// cannot select c between reservation and execution.
func reserveClient(c *acpClient) (func(), bool) {
	if c == nil {
		return nil, false
	}
	acpPool.Lock()
	if acpPool.retired || !c.alive() {
		acpPool.Unlock()
		return nil, false
	}
	if c.pooled && acpPool.clients[c.key] != c {
		acpPool.Unlock()
		return nil, false
	}
	c.busy.Add(1)
	c.lastUsed.Store(time.Now().UnixNano())
	acpPool.Unlock()
	return releaseFunc(c), true
}

// AcquireLease returns the live resident client for cfg's account with busy
// reserved under acpPool.Lock, starting one when needed.
func AcquireLease(cfg config.Config) (*acpClient, func(), error) {
	return acquireLeaseContext(context.Background(), cfg)
}

func acquireLeaseContext(ctx context.Context, cfg config.Config) (*acpClient, func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, agy.ClassifyError(err, "")
	}
	key := acpPoolKey(cfg)
	acpPool.Lock()
	if acpPool.retired {
		acpPool.Unlock()
		return nil, nil, pluginabi.NewRetryableError("plugin_quiescing", "cliproxy-antigravity plugin is shutting down", http.StatusServiceUnavailable)
	}
	if err := agy.AccountCoolingError(cfg); err != nil {
		acpPool.Unlock()
		return nil, nil, err
	}
	if c := acpPool.clients[key]; c != nil && c.alive() {
		c.busy.Add(1)
		c.lastUsed.Store(time.Now().UnixNano())
		acpPool.Unlock()
		return c, releaseFunc(c), nil
	}
	pending := acpPool.starting[key]
	if pending == nil {
		pending = &acpStart{home: cfg.AccountHome, done: make(chan struct{})}
		acpPool.starting[key] = pending
		go startPooledClient(cfg, key, pending, acpPool.generation)
	}
	pending.waiters++
	acpPool.Unlock()
	select {
	case <-pending.done:
	case <-ctx.Done():
		acpPool.Lock()
		select {
		case <-pending.done:
		default:
			pending.waiters--
			acpPool.Unlock()
			return nil, nil, agy.ClassifyError(ctx.Err(), "")
		}
		acpPool.Unlock()
	}
	if pending.err != nil {
		return nil, nil, pending.err
	}
	release := releaseFunc(pending.client)
	if err := ctx.Err(); err != nil {
		release()
		return nil, nil, agy.ClassifyError(err, "")
	}
	return pending.client, release, nil
}

// The initiating request can time out while other callers still need the worker.
func startPooledClient(cfg config.Config, key string, pending *acpStart, gen uint64) {
	client, err := startACP(cfg, key, false)

	maxWorkers := config.Current().ACPMaxWorkers
	var evicted []*acpClient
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
		// Reserve one slot for each waiter blocked on pending.done.
		client.busy.Add(int64(pending.waiters))
		client.lastUsed.Store(time.Now().UnixNano())
		acpPool.clients[key] = client
		keep := key
		if pending.waiters == 0 {
			keep = ""
		}
		evicted = evictIdleLocked(keep, maxWorkers)
	}
	pending.client, pending.err = client, err
	close(pending.done)
	acpPool.Unlock()
	closeEvictedClients(evicted, "agy acp worker evicted by acp_max_workers")
}

func sameAccountHome(a, b string) bool {
	if a == b {
		return true
	}
	sa, sb := config.SessionHome(a), config.SessionHome(b)
	return sa != "" && sa == sb
}

// RetireAccount closes the resident(s) of one account once in-flight turns finish.
func RetireAccount(home, reason string) {
	if reason == "" {
		reason = "agy acp account retired"
	}
	var retired []*acpClient
	var temporary []*acpClient
	acpPool.Lock()
	for key, pending := range acpPool.starting {
		if sameAccountHome(pending.home, home) {
			delete(acpPool.starting, key)
		}
	}
	for c := range acpPool.temps {
		if sameAccountHome(c.home, home) {
			delete(acpPool.temps, c)
			temporary = append(temporary, c)
		}
	}
	for key, c := range acpPool.clients {
		if sameAccountHome(c.home, home) {
			delete(acpPool.clients, key)
			retired = append(retired, c)
		}
	}
	acpPool.Unlock()
	for _, c := range temporary {
		c.shutdown(errors.New(reason))
	}
	for _, c := range retired {
		c := c
		pluginabi.SafeGo("retireACPAccount", func() {
			for c.busy.Load() > 0 {
				time.Sleep(50 * time.Millisecond)
			}
			c.shutdownSettled(errors.New(reason))
		})
	}
}

// RetireAccountOnError retires the account's resident ACP worker once in-flight
// turns finish when err reflects a terminal credential error, license cooldown,
// or sustained quota cooldown, reclaiming resident memory while the account is cooling.
func RetireAccountOnError(cfg config.Config, err error) {
	if err == nil {
		return
	}
	var pe *pluginabi.Error
	if !errors.As(err, &pe) {
		return
	}
	switch {
	case pe.Code == agy.ErrorCodeTOSViolation,
		pe.Code == agy.ErrorCodeTOSDisabled,
		pe.Code == agy.ErrorCodeVerificationRequired,
		pe.Code == agy.ErrorCodeAccountNotEligible,
		pe.Code == "agy_authentication_error":
		RetireAccount(cfg.AccountHome, "agy acp account unavailable: "+pe.Code)
	case pe.Code == agy.ErrorCodeLicenseUnavailable && pe.Retryable:
		RetireAccount(cfg.AccountHome, "agy acp account cooling down")
	case pe.HTTPStatus == http.StatusTooManyRequests &&
		pe.Code != pluginabi.ErrorCodeTransientRateLimit &&
		(pe.CredentialScoped || pe.RetryAfterSeconds >= 60):
		RetireAccount(cfg.AccountHome, "agy acp account cooling down")
	}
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
			c.shutdownSettled(errors.New("agy acp account disabled"))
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

// livePooledLease returns the running resident for cfg's account with busy reserved.
func livePooledLease(cfg config.Config) (*acpClient, func()) {
	acpPool.Lock()
	defer acpPool.Unlock()
	if acpPool.retired {
		return nil, nil
	}
	if c := acpPool.clients[acpPoolKey(cfg)]; c != nil && c.alive() {
		c.busy.Add(1)
		c.lastUsed.Store(time.Now().UnixNano())
		return c, releaseFunc(c)
	}
	return nil, nil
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
	draining := acpPool.draining
	acpPool.draining = nil
	acpPool.clients = map[string]*acpClient{}
	acpPool.starting = map[string]*acpStart{}
	acpPool.sysAppendSupport = map[string]bool{}
	acpPool.Unlock()
	out := make([]*acpClient, 0, len(clients)+len(draining))
	for c := range draining {
		out = append(out, c)
	}
	for _, c := range clients {
		out = append(out, c)
	}
	return out
}

func CloseDetached(clients []*acpClient) {
	shutdownSettledAll(clients, errors.New("agy acp pool closed"))
}

func retirePool() {
	acpQuiesceState.Lock()
	acpQuiesceState.draining = true
	acpQuiesceState.Unlock()

	acpPool.Lock()
	acpPool.retired = true
	acpPool.generation++
	clients := acpPool.clients
	draining := acpPool.draining
	acpPool.draining = nil
	temps := acpPool.temps
	acpPool.clients = map[string]*acpClient{}
	acpPool.starting = map[string]*acpStart{}
	acpPool.temps = map[*acpClient]struct{}{}
	acpPool.sysAppendSupport = map[string]bool{}
	acpPool.Unlock()
	all := make([]*acpClient, 0, len(clients)+len(draining))
	for _, c := range clients {
		all = append(all, c)
	}
	for c := range draining {
		all = append(all, c)
	}
	shutdownSettledAll(all, errors.New("agy acp pool retired"))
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
