package agy

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

func signInAccount(t *testing.T, home, email string) {
	t.Helper()
	dir := StateDir(home)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	token, _ := json.Marshal(map[string]string{"id_token_email": email})
	if err := os.WriteFile(filepath.Join(dir, "antigravity-oauth-token"), token, 0o600); err != nil {
		t.Fatal(err)
	}
}

func readAgyAuthFiles(t *testing.T, authDir string) map[string]map[string]any {
	t.Helper()
	entries, err := os.ReadDir(authDir)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]map[string]any{}
	for _, e := range entries {
		data, _ := os.ReadFile(filepath.Join(authDir, e.Name()))
		var meta map[string]any
		if json.Unmarshal(data, &meta) == nil {
			out[e.Name()] = meta
		}
	}
	return out
}

func TestWithAccount(t *testing.T) {
	base := config.Default()

	cfg, err := config.WithAccount(base, nil)
	if err != nil || cfg.AccountHome != "" {
		t.Fatalf("no metadata: cfg.AccountHome=%q err=%v", cfg.AccountHome, err)
	}

	home := t.TempDir()
	cfg, err = config.WithAccount(base, map[string]any{"home": home})
	if err != nil || cfg.AccountHome != home {
		t.Fatalf("home metadata: cfg.AccountHome=%q err=%v", cfg.AccountHome, err)
	}

	_, err = config.WithAccount(base, map[string]any{"home": filepath.Join(home, "missing")})
	if pe := pluginabi.AsError(err); err == nil || pe.Code != "agy_account_home_missing" || pe.HTTPStatus != 503 {
		t.Fatalf("missing home: err=%v", err)
	}

	config.RememberHostProxyURL("http://127.0.0.1:8080")
	t.Cleanup(func() { config.RememberHostProxyURL("") })
	cfg, err = config.WithAccount(base, nil)
	if err != nil || cfg.ProxyURL != "http://127.0.0.1:8080" {
		t.Fatalf("host proxy fallback: cfg.ProxyURL=%q err=%v", cfg.ProxyURL, err)
	}
	cfg, err = config.WithAccount(base, map[string]any{"proxy_url": "socks5://127.0.0.1:1080"})
	if err != nil || cfg.ProxyURL != "socks5://127.0.0.1:1080" {
		t.Fatalf("per-auth proxy override: cfg.ProxyURL=%q err=%v", cfg.ProxyURL, err)
	}
	_, err = config.WithAccount(base, map[string]any{"proxy_url": "ftp://127.0.0.1:21"})
	if pe := pluginabi.AsError(err); err == nil || pe.Code != "agy_proxy_url_invalid" || pe.HTTPStatus != 503 {
		t.Fatalf("invalid proxy_url: err=%v", err)
	}
}

func TestApplyAccountEnv(t *testing.T) {
	cmd := exec.Command("agy")
	config.ApplyAccountEnv(cmd, config.Default())
	if cmd.Env != nil {
		t.Fatalf("default account should inherit the environment, got %v", cmd.Env)
	}

	cfg := config.Default()
	cfg.AccountHome = "/accounts/work"
	config.ApplyAccountEnv(cmd, cfg)
	var home, dbusAddr, sshConn string
	for _, kv := range cmd.Env {
		if v, ok := strings.CutPrefix(kv, "HOME="); ok {
			home = v // last one wins, as in exec.Cmd
		}
		if v, ok := strings.CutPrefix(kv, "DBUS_SESSION_BUS_ADDRESS="); ok {
			dbusAddr = v
		}
		if v, ok := strings.CutPrefix(kv, "SSH_CONNECTION="); ok {
			sshConn = v
		}
	}
	if home != "/accounts/work" {
		t.Fatalf("HOME = %q", home)
	}
	if runtime.GOOS == "linux" {
		if dbusAddr != "/dev/null" {
			t.Fatalf("DBUS_SESSION_BUS_ADDRESS = %q, want /dev/null", dbusAddr)
		}
		if sshConn == "" {
			t.Fatal("expected SSH_CONNECTION to be set on Linux for file-based token isolation")
		}
	}

	proxyCmd := exec.Command("agy")
	proxyCfg := config.Default()
	proxyCfg.ProxyURL = "http://127.0.0.1:8888"
	config.ApplyAccountEnv(proxyCmd, proxyCfg)
	var httpsProxy, allProxyLower string
	for _, kv := range proxyCmd.Env {
		if v, ok := strings.CutPrefix(kv, "HTTPS_PROXY="); ok {
			httpsProxy = v
		}
		if v, ok := strings.CutPrefix(kv, "all_proxy="); ok {
			allProxyLower = v
		}
	}
	if httpsProxy != "http://127.0.0.1:8888" || allProxyLower != "http://127.0.0.1:8888" {
		t.Fatalf("proxy env = (%q, %q), want http://127.0.0.1:8888", httpsProxy, allProxyLower)
	}
}

type agyStubHostCaller func(method string, payload any) (json.RawMessage, error)

func (f agyStubHostCaller) Call(method string, payload any) (json.RawMessage, error) {
	return f(method, payload)
}

func TestEnsureAuthFilesUsesHostAuthSaveAndList(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", os.Getenv("HOME"))
	accountsDir := t.TempDir()
	workHome := filepath.Join(accountsDir, "work")
	personalHome := filepath.Join(accountsDir, "personal")
	signInAccount(t, workHome, "work@example.com")
	signInAccount(t, personalHome, "me@example.com")

	saved := map[string]json.RawMessage{}
	pluginabi.RegisterHostCaller(agyStubHostCaller(func(method string, payload any) (json.RawMessage, error) {
		switch method {
		case pluginabi.MethodHostAuthList:
			return json.Marshal(pluginabi.HostAuthListResponse{Files: []pluginabi.HostAuthFileEntry{{
				AuthIndex: "idx-work",
				Name:      "antigravity-work@example.com.json",
				Provider:  "agy",
			}}})
		case pluginabi.MethodHostAuthGet:
			raw, _ := json.Marshal(map[string]any{"type": "agy", "home": workHome, "email": "work@example.com"})
			return json.Marshal(pluginabi.HostAuthGetResponse{AuthIndex: "idx-work", JSON: raw})
		case pluginabi.MethodHostAuthSave:
			req := payload.(pluginabi.HostAuthSaveRequest)
			saved[req.Name] = req.JSON
			return json.Marshal(pluginabi.HostAuthSaveResponse{Name: req.Name, Path: "/host-auth/" + req.Name})
		default:
			return json.RawMessage(`{}`), nil
		}
	}))
	t.Cleanup(func() { pluginabi.RegisterHostCaller(nil) })

	cfg := config.Default()
	cfg.AccountsDir = accountsDir
	EnsureAuthFiles(cfg)

	if len(saved) != 1 || saved["antigravity-me@example.com.json"] == nil {
		t.Fatalf("expected only missing personal account saved via host.auth.save, got %#v", saved)
	}
	if !AuthFileIssued(workHome) || !AuthFileIssued(personalHome) {
		t.Fatal("expected issued markers for both host-known and saved accounts")
	}
}

func TestEnabledAgyHomesUsesHostAuthList(t *testing.T) {
	homeA := t.TempDir()
	homeB := t.TempDir()
	signInAccount(t, homeA, "a@example.com")
	signInAccount(t, homeB, "b@example.com")
	pluginabi.RegisterHostCaller(agyStubHostCaller(func(method string, payload any) (json.RawMessage, error) {
		switch method {
		case pluginabi.MethodHostAuthList:
			return json.Marshal(pluginabi.HostAuthListResponse{Files: []pluginabi.HostAuthFileEntry{
				{AuthIndex: "idx-a", Name: "a.json", Provider: "agy", Disabled: false},
				{AuthIndex: "idx-b", Name: "b.json", Provider: "agy", Disabled: true},
			}})
		case pluginabi.MethodHostAuthGet:
			req := payload.(pluginabi.HostAuthGetRequest)
			h := homeA
			if req.AuthIndex == "idx-b" {
				h = homeB
			}
			raw, _ := json.Marshal(map[string]any{"type": "agy", "home": h})
			return json.Marshal(pluginabi.HostAuthGetResponse{AuthIndex: req.AuthIndex, JSON: raw})
		default:
			return json.RawMessage(`{}`), nil
		}
	}))
	t.Cleanup(func() { pluginabi.RegisterHostCaller(nil) })

	homes, ok := EnabledAgyHomes("")
	if !ok || len(homes) != 1 || homes[0] != homeA {
		t.Fatalf("EnabledAgyHomes = (%v, %v), want [%s]", homes, ok, homeA)
	}
}

func TestAgyAccountTokenSelection(t *testing.T) {
	home := t.TempDir()
	dir := StateDir(home)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(name, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	check := func(signedIn bool, email string) {
		t.Helper()
		if got := AccountSignedIn(home); got != signedIn {
			t.Errorf("AccountSignedIn = %v, want %v", got, signedIn)
		}
		if got := EmailFromHome(home); got != email {
			t.Errorf("EmailFromHome = %q, want %q", got, email)
		}
	}

	write("antigravity-oauth-token-unified-session", "{}")
	write("antigravity-oauth-token-unified", "")
	write("settings.json", `{"email":"settings@example.com"}`)
	check(false, "settings@example.com")

	signInAccount(t, home, "legacy@example.com")
	check(true, "legacy@example.com")

	write("antigravity-oauth-token-unified", `{"email":"current@example.com"}`)
	check(true, "current@example.com")

	write("antigravity-oauth-token-unified", "{}")
	check(true, "settings@example.com")
}

func TestEnsureAuthFilesInDirSyncsAccountsDir(t *testing.T) {
	t.Setenv("HOME", t.TempDir()) // default home is not signed in
	t.Setenv("USERPROFILE", os.Getenv("HOME"))
	authDir := t.TempDir()
	accountsDir := t.TempDir()
	signInAccount(t, filepath.Join(accountsDir, "work"), "work@example.com")
	manualHome := filepath.Join(accountsDir, "account-manual.test")
	if err := os.MkdirAll(StateDir(manualHome), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(StateDir(manualHome), "antigravity-oauth-token-unified"), []byte(`{"id_token_email":"me@example.com"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.MkdirAll(filepath.Join(accountsDir, "not-signed-in"), 0o755)

	cfg := config.Default()
	cfg.AccountsDir = accountsDir
	EnsureAuthFilesInDir(authDir, cfg)

	files := readAgyAuthFiles(t, authDir)
	if len(files) != 2 {
		t.Fatalf("expected 2 auth files (no default, no unsigned account), got %v", files)
	}
	work := files["antigravity-work@example.com.json"]
	if work == nil || work["type"] != "agy" || work["home"] != filepath.Join(accountsDir, "work") {
		t.Fatalf("work auth file = %#v", work)
	}

	manual := files["antigravity-me@example.com.json"]
	if manual["email"] != "me@example.com" || manual["label"] != "me@example.com" || manual["home"] != manualHome {
		t.Fatalf("antigravity-me@example.com.json = %#v", manual)
	}

	// A second sync must not duplicate accounts that already have an auth file.
	EnsureAuthFilesInDir(authDir, cfg)
	if got := len(readAgyAuthFiles(t, authDir)); got != 2 {
		t.Fatalf("resync created duplicates: %d files", got)
	}

	// Deleting a synced auth file must not recreate it on the next sync while its home stays marked.
	if err := os.Remove(filepath.Join(authDir, "antigravity-work@example.com.json")); err != nil {
		t.Fatal(err)
	}
	EnsureAuthFilesInDir(authDir, cfg)
	files = readAgyAuthFiles(t, authDir)
	if len(files) != 1 || files["antigravity-work@example.com.json"] != nil {
		t.Fatalf("deleted auth file was recreated: %v", files)
	}
	if !AuthFileIssued(filepath.Join(accountsDir, "work")) {
		t.Fatal("expected issued marker to remain in account home")
	}
}

func TestEnsureAuthFilesSkipsWhenMarkerCannotBeWritten(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory write permissions")
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", os.Getenv("HOME"))
	authDir := t.TempDir()
	accountsDir := t.TempDir()
	roHome := filepath.Join(accountsDir, "readonly")
	signInAccount(t, roHome, "ro@example.com")
	if err := os.Chmod(roHome, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(roHome, 0o755) })

	cfg := config.Default()
	cfg.AccountsDir = accountsDir
	EnsureAuthFilesInDir(authDir, cfg)

	if files := readAgyAuthFiles(t, authDir); len(files) != 0 {
		t.Fatalf("expected no auth file issued when marker cannot be written, got %v", files)
	}
}

func TestEnsureAuthFilesInDirKeepsSignedInDefault(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("ANTIGRAVITY_EMAIL", "")
	t.Setenv("AGY_EMAIL", "")
	signInAccount(t, home, "default@example.com")
	authDir := t.TempDir()
	accountsDir := t.TempDir()
	signInAccount(t, filepath.Join(accountsDir, "work"), "work@example.com")

	cfg := config.Default()
	cfg.AccountsDir = accountsDir
	EnsureAuthFilesInDir(authDir, cfg)

	files := readAgyAuthFiles(t, authDir)
	def := files["antigravity-default@example.com.json"]
	if def == nil || def["home"] != nil {
		t.Fatalf("expected a default auth file without home, got %v", files)
	}
	if files["antigravity-work@example.com.json"] == nil {
		t.Fatalf("expected the work account auth file, got %v", files)
	}
}

func TestLimitsCachedPerAccount(t *testing.T) {
	var homes []string
	prev := FetchLimitsFunc
	FetchLimitsFunc = func(cfg config.Config) (Limits, error) {
		homes = append(homes, cfg.AccountHome)
		return fixtureLimits(t), nil
	}
	InvalidateLimits()
	t.Cleanup(func() {
		FetchLimitsFunc = prev
		InvalidateLimits()
	})

	a, b := config.Default(), config.Default()
	a.AccountHome, b.AccountHome = "/accounts/a", "/accounts/b"
	_, _, _ = CurrentLimits(a)
	_, _, _ = CurrentLimits(b)
	_, _, _ = CurrentLimits(a)
	if len(homes) != 2 || homes[0] != "/accounts/a" || homes[1] != "/accounts/b" {
		t.Fatalf("expected one fetch per account, got %v", homes)
	}
}

func TestHealthyAgyHomesAndCachedEnabledModelsExcludeUnavailable(t *testing.T) {
	homeOK := t.TempDir()
	homeBad := t.TempDir()
	signInAccount(t, homeOK, "ok@example.com")
	signInAccount(t, homeBad, "bad@example.com")
	pluginabi.RegisterHostCaller(agyStubHostCaller(func(method string, payload any) (json.RawMessage, error) {
		switch method {
		case pluginabi.MethodHostAuthList:
			return json.Marshal(pluginabi.HostAuthListResponse{Files: []pluginabi.HostAuthFileEntry{
				{AuthIndex: "idx-ok", Name: "ok.json", Provider: "agy", Status: "active", Unavailable: false},
				{AuthIndex: "idx-bad", Name: "bad.json", Provider: "agy", Status: "error", Unavailable: true},
			}})
		case pluginabi.MethodHostAuthGet:
			req := payload.(pluginabi.HostAuthGetRequest)
			h := homeOK
			if req.AuthIndex == "idx-bad" {
				h = homeBad
			}
			raw, _ := json.Marshal(map[string]any{"type": "agy", "home": h})
			return json.Marshal(pluginabi.HostAuthGetResponse{AuthIndex: req.AuthIndex, JSON: raw})
		default:
			return json.RawMessage("{}"), nil
		}
	}))
	t.Cleanup(func() { pluginabi.RegisterHostCaller(nil) })

	homes, hasRecords, ok := HealthyAgyHomes("")
	if !ok || !hasRecords || len(homes) != 1 || homes[0] != homeOK {
		t.Fatalf("HealthyAgyHomes = (%v, %v, %v), want ([%s], true, true)", homes, hasRecords, ok, homeOK)
	}

	InvalidateModels()
	t.Cleanup(InvalidateModels)
	cfg := config.Default()
	cfgOK := cfg
	cfgOK.AccountHome = homeOK
	cfgBad := cfg
	cfgBad.AccountHome = homeBad
	modelCatalog.Lock()
	modelCatalog.entries[CatalogKey(cfgOK)] = &catalogEntry{
		home:      homeOK,
		fetchedAt: time.Now(),
		models:    []pluginabi.ModelInfo{{ID: "agy/model-ok", Name: "agy/model-ok"}},
	}
	modelCatalog.entries[CatalogKey(cfgBad)] = &catalogEntry{
		home:      homeBad,
		fetchedAt: time.Now(),
		models:    []pluginabi.ModelInfo{{ID: "agy/model-bad", Name: "agy/model-bad"}},
	}
	modelCatalog.Unlock()

	got := CachedEnabledModels(cfg)
	var foundOK, foundBad bool
	for _, m := range got {
		if m.ID == "agy/model-ok" {
			foundOK = true
		}
		if m.ID == "agy/model-bad" {
			foundBad = true
		}
	}
	if !foundOK || foundBad {
		t.Fatalf("CachedEnabledModels should include healthy and exclude unavailable/error account: %#v", got)
	}
}
