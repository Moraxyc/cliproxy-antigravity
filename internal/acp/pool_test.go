package acp

import (
	"net/http"
	"os/exec"
	"sync"
	"testing"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agy"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

func newFakePooledResident(key, home string, lastUsed time.Time) *acpClient {
	c := &acpClient{
		key:    key,
		home:   home,
		pooled: true,
		cmd:    &exec.Cmd{},
		in:     nopWriteCloser{},
		dead:   make(chan struct{}),
	}
	c.lastUsed.Store(lastUsed.UnixNano())
	return c
}

func waitClientDead(t *testing.T, c *acpClient, label string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for c.alive() && time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
	}
	if c.alive() {
		t.Fatalf("%s was not shut down", label)
	}
}

func TestACPMaxWorkersEvictsIdleLRU(t *testing.T) {
	prevCfg := config.Current()
	t.Cleanup(func() {
		config.Set(prevCfg)
		acpPool.Lock()
		acpPool.clients = map[string]*acpClient{}
		acpPool.Unlock()
	})

	now := time.Now()
	oldest := newFakePooledResident("k-old", t.TempDir(), now.Add(-3*time.Minute))
	middle := newFakePooledResident("k-mid", t.TempDir(), now.Add(-2*time.Minute))
	newest := newFakePooledResident("k-new", t.TempDir(), now.Add(-1*time.Minute))

	acpPool.Lock()
	acpPool.clients = map[string]*acpClient{
		oldest.key: oldest,
		middle.key: middle,
		newest.key: newest,
	}
	acpPool.Unlock()

	TrimIdleWorkers(2)
	waitClientDead(t, oldest, "oldest idle worker")
	if !middle.alive() || !newest.alive() {
		t.Fatal("newer workers should stay alive")
	}
}

func TestACPMaxWorkersNeverEvictsBusyAndReclaimsOnRelease(t *testing.T) {
	prevCfg := config.Current()
	cfg := config.Default()
	cfg.ACPMaxWorkers = 1
	config.Set(cfg)
	t.Cleanup(func() {
		config.Set(prevCfg)
		acpPool.Lock()
		acpPool.clients = map[string]*acpClient{}
		acpPool.Unlock()
	})

	now := time.Now()
	a := newFakePooledResident("k-a", t.TempDir(), now.Add(-2*time.Minute))
	b := newFakePooledResident("k-b", t.TempDir(), now.Add(-1*time.Minute))

	acpPool.Lock()
	acpPool.clients = map[string]*acpClient{a.key: a, b.key: b}
	acpPool.Unlock()

	relA, okA := reserveClient(a)
	relB, okB := reserveClient(b)
	if !okA || !okB {
		t.Fatalf("expected both reservations to succeed: okA=%v okB=%v", okA, okB)
	}

	TrimIdleWorkers(1)
	time.Sleep(50 * time.Millisecond)
	if !a.alive() || !b.alive() {
		t.Fatal("busy workers must never be evicted")
	}

	// Releasing a makes it idle while b is still busy; a should be reclaimed immediately.
	relA()
	waitClientDead(t, a, "released surplus worker a")
	if !b.alive() {
		t.Fatal("busy worker b should remain alive")
	}
	relB()
	time.Sleep(30 * time.Millisecond)
	if !b.alive() {
		t.Fatal("last remaining worker b within cap=1 should stay alive")
	}
}

func TestACPMaxWorkersZeroKeepsUnlimited(t *testing.T) {
	t.Cleanup(func() {
		acpPool.Lock()
		acpPool.clients = map[string]*acpClient{}
		acpPool.Unlock()
	})

	now := time.Now()
	a := newFakePooledResident("k-a", t.TempDir(), now.Add(-2*time.Minute))
	b := newFakePooledResident("k-b", t.TempDir(), now.Add(-1*time.Minute))
	acpPool.Lock()
	acpPool.clients = map[string]*acpClient{a.key: a, b.key: b}
	acpPool.Unlock()

	TrimIdleWorkers(0)
	time.Sleep(30 * time.Millisecond)
	if !a.alive() || !b.alive() {
		t.Fatal("cap=0 must not evict any idle workers")
	}
}

func TestReserveClientPreventsEvictionRace(t *testing.T) {
	prevCfg := config.Current()
	cfg := config.Default()
	cfg.ACPMaxWorkers = 1
	config.Set(cfg)
	t.Cleanup(func() {
		config.Set(prevCfg)
		acpPool.Lock()
		acpPool.clients = map[string]*acpClient{}
		acpPool.Unlock()
	})

	now := time.Now()
	anchor := newFakePooledResident("k-anchor", t.TempDir(), now.Add(time.Hour))
	victim := newFakePooledResident("k-victim", t.TempDir(), now.Add(-time.Hour))
	acpPool.Lock()
	acpPool.clients = map[string]*acpClient{anchor.key: anchor, victim.key: victim}
	acpPool.Unlock()

	// Keep anchor busy so victim is the only eviction candidate under cap=1.
	relAnchor, ok := reserveClient(anchor)
	if !ok {
		t.Fatal("expected anchor reservation")
	}
	defer relAnchor()

	var wg sync.WaitGroup
	var reservedAliveViolation bool
	var mu sync.Mutex

	// Race reserveClient against TrimIdleWorkers: if reservation succeeds, the worker
	// must stay alive for the entire duration of the lease.
	for range 16 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			if release, ok := reserveClient(victim); ok {
				time.Sleep(5 * time.Millisecond)
				if !victim.alive() {
					mu.Lock()
					reservedAliveViolation = true
					mu.Unlock()
				}
				release()
			}
		}()
		go func() {
			defer wg.Done()
			TrimIdleWorkers(1)
		}()
	}
	wg.Wait()
	if reservedAliveViolation {
		t.Fatal("reserved worker was shut down while lease was held")
	}
	waitClientDead(t, victim, "evicted victim worker")
	if _, ok := reserveClient(victim); ok {
		t.Fatal("evicted pooled worker must not be reservable")
	}
}

func TestRetireAccountOnError(t *testing.T) {
	t.Cleanup(func() {
		acpPool.Lock()
		acpPool.clients = map[string]*acpClient{}
		acpPool.Unlock()
	})

	homeA := t.TempDir()
	homeB := t.TempDir()
	cfgA := config.Default()
	cfgA.AccountHome = homeA
	cfgB := config.Default()
	cfgB.AccountHome = homeB

	now := time.Now()
	resA := newFakePooledResident("k-a", homeA, now)
	resB := newFakePooledResident("k-b", homeB, now)
	acpPool.Lock()
	acpPool.clients = map[string]*acpClient{resA.key: resA, resB.key: resB}
	acpPool.Unlock()

	// Transient 503 and short 429 must not retire residents.
	RetireAccountOnError(cfgA, pluginabi.NewRetryableError("agy_service_unavailable", "busy", http.StatusServiceUnavailable))
	RetireAccountOnError(cfgA, &pluginabi.Error{Code: "agy_rate_limit", HTTPStatus: http.StatusTooManyRequests, Retryable: true, RetryAfterSeconds: 15})
	RetireAccountOnError(cfgA, &pluginabi.Error{Code: pluginabi.ErrorCodeTransientRateLimit, HTTPStatus: http.StatusTooManyRequests, Retryable: true, RetryAfterSeconds: 120})
	time.Sleep(60 * time.Millisecond)
	if !resA.alive() || !resB.alive() {
		t.Fatal("transient errors must not retire account residents")
	}

	// Hold a busy lease on A while sustained 429 arrives: A retires only after lease release.
	relA, ok := reserveClient(resA)
	if !ok {
		t.Fatal("expected resA reservation")
	}
	RetireAccountOnError(cfgA, &pluginabi.Error{Code: "agy_quota_exhausted", HTTPStatus: http.StatusTooManyRequests, Retryable: true, RetryAfterSeconds: 600})
	time.Sleep(100 * time.Millisecond)
	if !resA.alive() {
		t.Fatal("busy worker A must not be shut down mid-turn")
	}
	if !resB.alive() {
		t.Fatal("unrelated account B must stay alive")
	}
	relA()
	waitClientDead(t, resA, "cooling account A worker")

	// Terminal verification/ToS error retires B immediately when idle.
	RetireAccountOnError(cfgB, &pluginabi.Error{Code: agy.ErrorCodeVerificationRequired, HTTPStatus: http.StatusForbidden, Retryable: true, CredentialScoped: true})
	waitClientDead(t, resB, "verification-blocked account B worker")
}

func TestACPArgsDisablesTelemetry(t *testing.T) {
	args := acpArgs(config.Default())
	if len(args) < 2 || args[0] != "acp" || args[1] != "--disable-telemetry" {
		t.Fatalf("acpArgs = %v, want acp --disable-telemetry ...", args)
	}
}

func TestListModelsUsesWarmCacheFromResumeWithoutThrowawaySession(t *testing.T) {
	c := &acpClient{
		dead: make(chan struct{}),
		models: acpModelSet{
			Bases:   []acpModelOption{{ID: "gemini-4-neon", Name: "Gemini 4 Neon"}},
			Fetched: time.Now().Add(-30 * time.Minute),
		},
	}
	t.Cleanup(func() { close(c.dead) })
	got, err := c.listModels(t.Context(), "/tmp")
	if err != nil {
		t.Fatalf("listModels returned error instead of using 1h cache: %v", err)
	}
	if len(got.Bases) != 1 || got.Bases[0].ID != "gemini-4-neon" {
		t.Fatalf("unexpected cached models: %+v", got)
	}
}
