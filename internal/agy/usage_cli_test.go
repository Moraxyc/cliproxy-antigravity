//go:build !windows

package agy

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
)

func TestFetchLimitsDirectAndLegacy(t *testing.T) {
	for _, tc := range []struct {
		name, behavior string
		wantError      bool
	}{
		{"direct", "", false},
		{"legacy", `echo 'Error: unexpected argument "usage".' >&2; exit 2`, false},
		{"no fallback on auth failure", `echo 'not logged in' >&2; exit 1`, true},
		{"no fallback on malformed output", `echo garbage; exit 0`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			home := t.TempDir()
			t.Setenv("TEST_AGY_HOME", home)
			t.Setenv("TEST_AGY_WORKDIR", dir)
			binary := filepath.Join(dir, "agy")
			fixture := strings.ReplaceAll(strings.ReplaceAll(usageFixture, `"response":"..."`, `"response":"0%"`), "0.925955057144165", "0.00139")
			script := "#!/bin/sh\n" +
				"set -eu\n" +
				"[ \"$HOME\" = \"$TEST_AGY_HOME\" ]\n" +
				"[ . -ef \"$TEST_AGY_WORKDIR\" ]\n" +
				"case \"$*\" in\n" +
				"  'usage --json')\n" +
				"    [ \"$#\" -eq 2 ]\n" +
				"    if read -r unexpected; then exit 3; fi\n" +
				"    " + tc.behavior + "\n" +
				"    ;;\n" +
				"  '--output-format json --print-timeout 30s')\n" +
				"    read -r prompt\n" +
				"    [ \"$prompt\" = /usage ]\n" +
				"    touch legacy-called\n" +
				"    ;;\n" +
				"  *) exit 4 ;;\n" +
				"esac\n" +
				"cat <<'JSON'\n" +
				fixture + "\n" +
				"JSON\n"
			if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			limits, err := FetchLimits(config.Config{BinaryPath: binary, AccountHome: home, Workdir: dir})
			if (err != nil) != tc.wantError {
				t.Fatalf("FetchLimits error = %v, want error: %v", err, tc.wantError)
			}
			if !tc.wantError {
				if len(limits.Groups) == 0 {
					t.Fatal("missing quota groups")
				}
				f := limits.Groups[0].Buckets[0].RemainingFraction
				if f == nil || *f != 0.00139 {
					t.Fatalf("lost precise quota fraction: %v", f)
				}
			}
			_, err = os.Stat(filepath.Join(dir, "legacy-called"))
			if tc.name == "legacy" && err != nil || tc.name != "legacy" && !os.IsNotExist(err) {
				t.Fatalf("unexpected legacy invocation state: %v", err)
			}
		})
	}
}
