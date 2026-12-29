package plugin

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/acp"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/agy"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
)

func TestMain(m *testing.M) {
	home, err := os.MkdirTemp("", "agy-test-home")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Setenv("HOME", home)
	os.Setenv("USERPROFILE", home)
	if runtime.GOOS != "windows" {
		os.Setenv("PATH", home+":"+os.Getenv("PATH"))
	}
	config.BinarySearchDirectories = func() []string { return nil }
	if found := config.ResolveBinaryPath("agy"); config.IsExecutableFile(found) {
		fmt.Fprintf(os.Stderr, "a real agy is reachable at %s; tests must use a fake binary\n", found)
		os.Exit(1)
	}
	acp.SetSettleWindowForTest(0)
	code := m.Run()
	_ = os.RemoveAll(home)
	os.Exit(code)
}

func useTempModelCache(t *testing.T) {
	t.Helper()
	previous := agy.ModelCacheDirOverride
	agy.ModelCacheDirOverride = t.TempDir()
	t.Cleanup(func() { agy.ModelCacheDirOverride = previous })
}

func signInAccount(t *testing.T, home, email string) {
	t.Helper()
	dir := agy.StateDir(home)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	token, _ := json.Marshal(map[string]string{"id_token_email": email})
	if err := os.WriteFile(filepath.Join(dir, "antigravity-oauth-token"), token, 0o600); err != nil {
		t.Fatal(err)
	}
}

func float64Ptr(v float64) *float64 { return &v }
