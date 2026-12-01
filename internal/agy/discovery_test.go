package agy

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

const fakeModelsAgy = `#!/bin/sh
echo "$HOME" >> "$AGY_CALL_LOG"
sleep 0.2
case "$HOME" in
*/acct-a) printf 'model-a\tModel A\nshared\tShared\n' ;;
*/acct-b) printf 'model-b\tModel B\nshared\tShared\n' ;;
*/acct-flaky) [ -f "$HOME/ok" ] && printf 'model-flaky\tModel Flaky\n' || exit 1 ;;
*) printf 'model-process\tModel Process\n' ;;
esac
`

type discoveryEnv struct {
	authDir string
	root    string
	callLog string
	cfg     config.Config
}

func newDiscoveryEnv(t *testing.T) discoveryEnv {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the stub agy binary is a shell script")
	}
	useTempModelCache(t)
	root := t.TempDir()
	t.Setenv("HOME", filepath.Join(root, "process-home"))
	t.Setenv("USERPROFILE", filepath.Join(root, "process-home"))
	authDir := filepath.Join(root, "auth")
	if err := os.MkdirAll(authDir, 0o755); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(root, "agy")
	if err := os.WriteFile(binary, []byte(fakeModelsAgy), 0o755); err != nil {
		t.Fatal(err)
	}
	callLog := filepath.Join(root, "calls.log")
	t.Setenv("AGY_CALL_LOG", callLog)
	previousDir := CurrentAuthDir()
	SetAuthDir(authDir)
	InvalidateModels()
	t.Cleanup(func() {
		SetAuthDir(previousDir)
		InvalidateModels()
	})
	cfg := config.Default()
	cfg.BinaryPath = binary
	config.Set(cfg)
	t.Cleanup(func() { config.Set(config.Default()) })
	return discoveryEnv{authDir: authDir, root: root, callLog: callLog, cfg: cfg}
}

func (e discoveryEnv) account(t *testing.T, name string, signedIn bool) string {
	t.Helper()
	home := filepath.Join(e.root, name)
	if err := os.MkdirAll(StateDir(home), 0o755); err != nil {
		t.Fatal(err)
	}
	if signedIn {
		if err := os.WriteFile(filepath.Join(StateDir(home), "antigravity-oauth-token"), []byte(`{"email":"x"}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return home
}

func (e discoveryEnv) authFile(t *testing.T, file, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(e.authDir, file), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func modelIDs(models []pluginabi.ModelInfo) []string {
	var ids []string
	for _, m := range models {
		if !strings.HasPrefix(m.ID, "agy/default") && !strings.HasPrefix(m.ID, "gemini-3.8") {
			ids = append(ids, m.ID)
		}
	}
	return ids
}

func (e discoveryEnv) discoveryCalls(t *testing.T) int {
	t.Helper()
	data, err := os.ReadFile(e.callLog)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return len(strings.Fields(string(data)))
}

func TestEnabledAgyHomes(t *testing.T) {
	env := newDiscoveryEnv(t)
	a := env.account(t, "acct-a", true)
	b := env.account(t, "acct-b", true)
	notSignedIn := env.account(t, "acct-out", false)
	env.authFile(t, "a.json", `{"type":"agy","home":"`+a+`"}`)
	env.authFile(t, "b-disabled.json", `{"type":"agy","disabled":true,"home":"`+b+`"}`)
	env.authFile(t, "c-out.json", `{"type":"agy","disabled":false,"home":"`+notSignedIn+`"}`)
	env.authFile(t, "d-other.json", `{"type":"codex","home":"`+b+`"}`)
	env.authFile(t, "e-dup.json", `{"type":"agy","home":"`+a+`"}`)
	env.authFile(t, "f-broken.json", `{not json`)
	env.authFile(t, "g-missing.json", `{"type":"agy","home":"`+filepath.Join(env.root, "nowhere")+`"}`)
	env.authFile(t, "h-nohome.json", `{"type":"agy"}`)

	got, ok := EnabledAgyHomes(env.authDir)
	if want := []string{a}; !ok || !reflect.DeepEqual(got, want) {
		t.Fatalf("EnabledAgyHomes = (%v, %v), want (%v, true)", got, ok, want)
	}
}

func TestEnabledAgyHomesEmptyCases(t *testing.T) {
	env := newDiscoveryEnv(t)
	if got, ok := EnabledAgyHomes(""); ok || got != nil {
		t.Fatalf("empty auth dir gave (%v, %v)", got, ok)
	}
	if got, ok := EnabledAgyHomes(filepath.Join(env.root, "missing")); ok || got != nil {
		t.Fatalf("missing auth dir gave (%v, %v)", got, ok)
	}
	a := env.account(t, "acct-a", true)
	env.authFile(t, "a.json", `{"type":"agy","disabled":true,"home":"`+a+`"}`)
	if got, ok := EnabledAgyHomes(env.authDir); !ok || got != nil {
		t.Fatalf("all disabled gave (%v, %v), want (nil, true)", got, ok)
	}
}

func TestEnabledAgyHomesHomelessAuthUsesSignedInProcessHome(t *testing.T) {
	env := newDiscoveryEnv(t)
	env.authFile(t, "nohome.json", `{"type":"agy"}`)
	if got, ok := EnabledAgyHomes(env.authDir); !ok || got != nil {
		t.Fatalf("signed-out process home gave (%v, %v)", got, ok)
	}
	processHome := env.account(t, "process-home", true)
	t.Setenv("HOME", processHome)
	t.Setenv("USERPROFILE", processHome)
	if got, ok := EnabledAgyHomes(env.authDir); !ok || !reflect.DeepEqual(got, []string{""}) {
		t.Fatalf("EnabledAgyHomes = (%v, %v), want ([\"\"], true)", got, ok)
	}
}

func TestConcurrentFirstLoadsShareOneDiscovery(t *testing.T) {
	env := newDiscoveryEnv(t)
	a := env.account(t, "acct-a", true)
	cfg := env.cfg
	cfg.AccountHome = a
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if got := modelIDs(DiscoverModels(cfg)); !reflect.DeepEqual(got, []string{"agy/model-a", "agy/shared"}) {
				t.Errorf("caller saw %v", got)
			}
		}()
	}
	wg.Wait()
	if calls := env.discoveryCalls(t); calls != 1 {
		t.Fatalf("agy ran %d times for 8 concurrent first loads", calls)
	}
}

func TestDiscoveryRunsOutsideCatalogLock(t *testing.T) {
	env := newDiscoveryEnv(t)
	a := env.account(t, "acct-a", true)
	cfg := env.cfg
	cfg.AccountHome = a

	done := make(chan struct{})
	go func() {
		defer close(done)
		DiscoverModels(cfg)
	}()

	// Let the discovery start and sleep (0.2s) while running agy models.
	time.Sleep(40 * time.Millisecond)
	acquired := make(chan struct{})
	go func() {
		_ = CachedEnabledModels(env.cfg)
		close(acquired)
	}()
	select {
	case <-acquired:
	case <-time.After(100 * time.Millisecond):
		t.Fatal("CachedEnabledModels blocked on modelCatalog lock during agy models discovery")
	}
	<-done
}

func TestRequestTimeHomeDoesNotFlipAccountCatalogs(t *testing.T) {
	env := newDiscoveryEnv(t)
	a := env.account(t, "acct-a", true)
	b := env.account(t, "acct-b", true)
	cfgA, cfgB := env.cfg, env.cfg
	cfgA.AccountHome = a
	cfgB.AccountHome = b
	_ = DiscoverModels(cfgA)
	_ = DiscoverModels(cfgB)

	if native := ResolveNativeModel("agy/model-b", cfgB); native != "model-b" {
		t.Fatalf("ResolveNativeModel = %q", native)
	}
	if got := modelIDs(DiscoverModels(cfgA)); !reflect.DeepEqual(got, []string{"agy/model-a", "agy/shared"}) {
		t.Fatalf("account a flipped to %v", got)
	}
}

func TestReconcileAccountsRetiresDisabledAndLastAccount(t *testing.T) {
	env := newDiscoveryEnv(t)
	a := env.account(t, "acct-a", true)
	b := env.account(t, "acct-b", true)
	env.authFile(t, "a.json", `{"type":"agy","home":"`+a+`"}`)
	env.authFile(t, "b.json", `{"type":"agy","home":"`+b+`"}`)
	cfgA, cfgB := env.cfg, env.cfg
	cfgA.AccountHome = a
	cfgB.AccountHome = b
	_ = DiscoverModels(cfgA)
	_ = DiscoverModels(cfgB)

	// Disable b: b's catalog entry is retired while a remains.
	env.authFile(t, "b.json", `{"type":"agy","disabled":true,"home":"`+b+`"}`)
	ReconcileAccounts()
	homes := CatalogHomesForTest()
	hasA, hasB := false, false
	for _, h := range homes {
		if h == a {
			hasA = true
		}
		if h == b {
			hasB = true
		}
	}
	if !hasA || hasB {
		t.Fatalf("expected only a in catalog after disabling b: hasA=%v hasB=%v", hasA, hasB)
	}

	// Disable the last remaining account (a): catalog must be empty, not kept stale.
	env.authFile(t, "a.json", `{"type":"agy","disabled":true,"home":"`+a+`"}`)
	ReconcileAccounts()
	if remaining := len(CatalogHomesForTest()); remaining != 0 {
		t.Fatalf("expected 0 catalog entries after disabling last account, got %d", remaining)
	}
}
