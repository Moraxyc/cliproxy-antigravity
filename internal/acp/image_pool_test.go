package acp

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

func TestAcquireACPContextRespectsCanceledCtx(t *testing.T) {
	ResetQuiesceForTest()
	t.Cleanup(func() {
		CloseAll()
		ResetQuiesceForTest()
	})

	cfg := config.Default()
	cfg.BinaryPath = "/nonexistent/agy"
	cfg.AccountHome = t.TempDir()

	// 1. Pre-canceled context returns immediately before starting.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := acquireLeaseContext(canceledCtx, cfg); pluginabi.AsError(err).HTTPStatus != 499 {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	// 2. Waiter on pending startup respects ctx cancellation without leaking pending.waiters.
	key := acpPoolKey(cfg)
	pending := &acpStart{home: cfg.AccountHome, done: make(chan struct{})}
	acpPool.Lock()
	acpPool.starting[key] = pending
	acpPool.Unlock()
	t.Cleanup(func() {
		acpPool.Lock()
		if acpPool.starting[key] == pending {
			delete(acpPool.starting, key)
		}
		acpPool.Unlock()
		close(pending.done)
	})

	waitCtx, waitCancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	var waitErr error
	go func() {
		defer wg.Done()
		_, _, waitErr = acquireLeaseContext(waitCtx, cfg)
	}()

	// Wait until the waiter registers on pending.waiters.
	observedWaiter := false
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		acpPool.Lock()
		w := pending.waiters
		acpPool.Unlock()
		if w == 1 {
			observedWaiter = true
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	waitCancel()
	wg.Wait()
	if !observedWaiter {
		t.Fatal("timed out waiting for waiter to register on pending.waiters")
	}

	if pluginabi.AsError(waitErr).HTTPStatus != 499 {
		t.Fatalf("expected waiter to return context.Canceled, got %v", waitErr)
	}
	acpPool.Lock()
	remaining := pending.waiters
	acpPool.Unlock()
	if remaining != 0 {
		t.Fatalf("pending.waiters = %d after waiter canceled, want 0", remaining)
	}
}

func TestAcquireACPContextInitiatorTimeoutDoesNotFailWaiter(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stub agy acp is a shell script")
	}
	ResetQuiesceForTest()
	t.Cleanup(func() {
		CloseAll()
		ResetQuiesceForTest()
	})

	dir := t.TempDir()
	gateFile := filepath.Join(dir, "init-gate")
	if err := os.WriteFile(gateFile, []byte("wait"), 0o600); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(gateFile)

	bin := filepath.Join(dir, "agy")
	script := fmt.Sprintf(`#!/bin/sh
while IFS= read -r line; do
  id=$(printf '%%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  method=$(printf '%%s' "$line" | sed -n 's/.*"method":"\([^"]*\)".*/\1/p')
  if [ "$method" = "initialize" ]; then
    while [ -f %q ]; do
      sleep 0.01
    done
    printf '{"jsonrpc":"2.0","id":%%s,"result":{"protocolVersion":1}}\n' "$id"
  fi
done
`, gateFile)
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.BinaryPath = bin
	cfg.Mode = config.ModeACP
	cfg.AccountHome = filepath.Join(dir, "home")
	if err := os.MkdirAll(cfg.AccountHome, 0o700); err != nil {
		t.Fatal(err)
	}

	key := acpPoolKey(cfg)
	initCtx, initCancel := context.WithCancel(context.Background())
	defer initCancel()

	initDone := make(chan error, 1)
	go func() {
		_, _, err := acquireLeaseContext(initCtx, cfg)
		initDone <- err
	}()

	var pending *acpStart
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		acpPool.Lock()
		pending = acpPool.starting[key]
		acpPool.Unlock()
		if pending != nil {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	if pending == nil {
		t.Fatal("initiator did not register pending startup")
	}

	type waitResult struct {
		release func()
		client  *acpClient
		err     error
	}
	waitDone := make(chan waitResult, 1)
	waitCtx, waitCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer waitCancel()
	go func() {
		c, release, err := acquireLeaseContext(waitCtx, cfg)
		waitDone <- waitResult{release: release, client: c, err: err}
	}()

	joined := false
	joinDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(joinDeadline) {
		acpPool.Lock()
		if acpPool.starting[key] == pending && pending.waiters == 2 {
			joined = true
		}
		acpPool.Unlock()
		if joined {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	if !joined {
		t.Fatal("concurrent waiter did not join pending startup")
	}

	initCancel()
	initErr := <-initDone
	if pluginabi.AsError(initErr).HTTPStatus != 499 {
		t.Fatalf("initiator error = %v, want context.Canceled", initErr)
	}

	if err := os.Remove(gateFile); err != nil {
		t.Fatal(err)
	}

	res := <-waitDone
	if res.err != nil {
		t.Fatalf("concurrent waiter failed when initiator canceled: %v", res.err)
	}
	if res.client == nil || !res.client.alive() {
		t.Fatal("concurrent waiter received nil or dead client")
	}
	defer res.release()
	if busy := res.client.busy.Load(); busy != 1 {
		t.Fatalf("client.busy = %d, want 1 (only waiter should hold a reservation)", busy)
	}
}
