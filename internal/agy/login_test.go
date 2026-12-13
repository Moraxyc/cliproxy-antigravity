//go:build !windows

package agy

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

// fakeAgyLogin mimics agy's sign-in screen: pick a login method, open $BROWSER, read the code.
const fakeAgyLogin = `#!/bin/sh
echo "Welcome to the Antigravity CLI. You are currently not signed in."
echo "Select login method:"
read choice
"$BROWSER" "https://accounts.google.com/o/oauth2/auth?client_id=x&redirect_uri=https%3A%2F%2Fantigravity.google%2Foauth-callback&state=Abc123State"
echo "paste the authorization code below:"
read code
if [ "$code" = "good-code" ]; then
  mkdir -p "$HOME/.gemini/antigravity-cli"
  printf '{"id_token_email":"new@example.com"}' > "$HOME/.gemini/antigravity-cli/antigravity-oauth-token-unified"
  sleep 30
else
  echo "Invalid authorization code"
fi
`

func setupFakeLogin(t *testing.T) (config.Config, string) {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "agy")
	if err := os.WriteFile(bin, []byte(fakeAgyLogin), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.BinaryPath = bin
	cfg.AccountsDir = t.TempDir()
	return cfg, t.TempDir()
}

func writeCallback(t *testing.T, authDir, state, code, errMsg string) {
	t.Helper()
	data, _ := json.Marshal(map[string]string{"code": code, "state": state, "error": errMsg})
	if err := os.WriteFile(filepath.Join(authDir, ".oauth-agy-"+state+".oauth"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func pollUntilDone(t *testing.T, state, authDir string) pluginabi.AuthLoginPollResponse {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		resp := PollLogin(state, authDir)
		if resp.Status != "pending" {
			return resp
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("login did not finish")
	return pluginabi.AuthLoginPollResponse{}
}

func TestAgyLoginFlow(t *testing.T) {
	cfg, authDir := setupFakeLogin(t)

	start, err := StartLogin(cfg)
	if err != nil {
		t.Fatalf("StartLogin: %v", err)
	}
	if start.State != "Abc123State" || !strings.HasPrefix(start.URL, "https://accounts.google.com/o/oauth2/auth?") {
		t.Fatalf("unexpected start response: %#v", start)
	}
	if resp := PollLogin(start.State, authDir); resp.Status != "pending" {
		t.Fatalf("before the code is pasted, status = %#v", resp)
	}

	writeCallback(t, authDir, start.State, "good-code", "")
	resp := pollUntilDone(t, start.State, authDir)
	if resp.Status != "success" {
		t.Fatalf("status = %#v", resp)
	}
	home, _ := resp.Auth.Metadata["home"].(string)
	if resp.Auth.Provider != "agy" || resp.Auth.FileName != "antigravity-new@example.com.json" || resp.Auth.Label != "new@example.com" {
		t.Fatalf("auth = %#v", resp.Auth)
	}
	if filepath.Dir(home) != cfg.AccountsDir || !AccountSignedIn(home) {
		t.Fatalf("account home %q is not a signed-in home under %q", home, cfg.AccountsDir)
	}
	if _, err := os.Stat(filepath.Join(authDir, ".oauth-agy-"+start.State+".oauth")); !os.IsNotExist(err) {
		t.Fatal("callback file should be consumed")
	}
	if resp := PollLogin(start.State, authDir); resp.Status != "error" {
		t.Fatalf("a finished session must not be reusable, got %#v", resp)
	}
}

func TestAgyLoginBadCodeRemovesHome(t *testing.T) {
	cfg, authDir := setupFakeLogin(t)
	start, err := StartLogin(cfg)
	if err != nil {
		t.Fatalf("StartLogin: %v", err)
	}
	writeCallback(t, authDir, start.State, "wrong", "")
	resp := pollUntilDone(t, start.State, authDir)
	if resp.Status != "error" || !strings.Contains(resp.Message, "Invalid authorization code") {
		t.Fatalf("status = %#v", resp)
	}
	if entries, _ := os.ReadDir(cfg.AccountsDir); len(entries) != 0 {
		t.Fatalf("failed sign-in should leave no account home, found %d", len(entries))
	}
}

func TestAgyLoginGoogleError(t *testing.T) {
	cfg, authDir := setupFakeLogin(t)
	start, err := StartLogin(cfg)
	if err != nil {
		t.Fatalf("StartLogin: %v", err)
	}
	writeCallback(t, authDir, start.State, "", "access_denied")
	if resp := PollLogin(start.State, authDir); resp.Status != "error" || !strings.Contains(resp.Message, "access_denied") {
		t.Fatalf("status = %#v", resp)
	}
}

func TestParseAgyAuth(t *testing.T) {
	resp := ParseAuth(pluginabi.AuthParseRequest{FileName: "antigravity-a.json", RawJSON: []byte(`{"type":"agy","email":"a@example.com","home":"/accounts/a","disabled":true}`)})
	if !resp.Handled || resp.Auth.Label != "a@example.com" || !resp.Auth.Disabled || resp.Auth.Metadata["home"] != "/accounts/a" {
		t.Fatalf("parse = %#v", resp)
	}
	if resp := ParseAuth(pluginabi.AuthParseRequest{RawJSON: []byte(`{"type":"codex"}`)}); resp.Handled {
		t.Fatal("non-agy auth files must not be handled")
	}
}

// On macOS agy ignores $BROWSER and wraps the visible link; only the OSC 8 target is complete.
func TestFindLoginURLPrefersHyperlinkTarget(t *testing.T) {
	full := "https://accounts.google.com/o/oauth2/auth?client_id=x&redirect_uri=https%3A%2F%2Fantigravity.google%2Foauth-callback&state=Abc123State"
	raw := "Your browser should open automatically. If not:\r\n" +
		"\x1b]8;id=1;" + full + "\x1b\\" + full[:78] + "\r\n" + full[78:] + "\x1b]8;;\x1b\\\r\n"
	if got := FindLoginURL([]byte(raw)); got != full {
		t.Fatalf("FindLoginURL = %q, want %q", got, full)
	}
	if got := FindLoginURL([]byte("open " + full + "\n")); got != full {
		t.Fatalf("FindLoginURL without hyperlink = %q, want %q", got, full)
	}
}

func TestStartLoginContextCancelsAndCleansUp(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "agy")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nsleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.BinaryPath = bin
	cfg.AccountsDir = t.TempDir()

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(80*time.Millisecond, cancel)

	start := time.Now()
	_, err := StartLoginContext(ctx, cfg)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("StartLoginContext err = %v, want context.Canceled", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("StartLoginContext took %s after cancel", elapsed)
	}
	if entries, err := os.ReadDir(cfg.AccountsDir); err != nil || len(entries) != 0 {
		t.Fatalf("canceled sign-in should clean up account home, got %d entries (err=%v)", len(entries), err)
	}
}
