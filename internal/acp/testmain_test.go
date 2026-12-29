package acp

import (
	"fmt"
	"os"
	"runtime"
	"testing"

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
	SetSettleWindowForTest(0)
	code := m.Run()
	_ = os.RemoveAll(home)
	os.Exit(code)
}
