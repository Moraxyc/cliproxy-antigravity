//go:build !windows

package agy

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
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

func TestFetchLimitsVerificationChallenge(t *testing.T) {
	const link = "https://accounts.google.com/v3/signin/continue?test=1&source=agy"
	for _, tc := range []struct {
		name, stderr, exit, wantLink string
		challenge                    bool
		writeLogLink                 bool
	}{
		{"plain", "Please verify your account in your browser to continue: " + link, "1", link, true, false},
		{"structured", `AGY_ERROR: {"reason":"VALIDATION_REQUIRED","short_error":"https:\/\/accounts.google.com\/v3\/signin\/continue?test=1\u0026source=agy"}`, "1", link, true, false},
		{"zero exit without quota", "Verify your account to continue: " + link, "0", link, true, false},
		{"lookalike", "Verify your account to continue: https://accounts.google.com.example.test/v3/signin/continue?a=mock", "1", "", true, false},
		{"other Google path", "Verify your account to continue: https://accounts.google.com/other?a=mock", "1", "", true, false},
		{"no verification URL", "Verify your account to continue", "1", "", true, false},
		{"enriched from account log", "Verify your account to continue", "1", link, true, true},
		{"generic permission error", "Permission denied: " + link, "1", "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			home := t.TempDir()
			if tc.writeLogLink {
				logDir := filepath.Join(StateDir(home), "log")
				if err := os.MkdirAll(logDir, 0o755); err != nil {
					t.Fatal(err)
				}
				logLine := `{"reason":"VALIDATION_REQUIRED","metadata":{"validation_url":"` + link + `"}}` + "\n"
				if err := os.WriteFile(filepath.Join(logDir, "cli.log"), []byte(logLine), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			binary := filepath.Join(dir, "agy")
			t.Setenv("TEST_AGY_STDERR", tc.stderr)
			redirect := " >&2"
			if tc.name == "structured" {
				redirect = "" // Some CLI versions emit the challenge on stdout.
			}
			script := "#!/bin/sh\n[ \"$*\" = 'usage --json' ] || exit 99\nprintf '%s\\n' \"$TEST_AGY_STDERR\"" + redirect + "\nexit " + tc.exit + "\n"
			if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			_, err := FetchLimits(config.Config{BinaryPath: binary, AccountHome: home, Workdir: dir})
			if err == nil || IsQuotaVerificationError(err) != tc.challenge {
				t.Fatalf("unexpected quota error: %v", err)
			}
			if !tc.challenge {
				return
			}
			var pe *pluginabi.Error
			if !errors.As(err, &pe) || pe.HTTPStatus != http.StatusForbidden || pe.Retryable || pe.CredentialScoped {
				t.Fatalf("expected a non-retryable, non-credential-scoped 403: %#v", err)
			}
			want := "Verify your account to continue"
			if tc.wantLink != "" {
				want += ": " + tc.wantLink
			}
			if pe.Message != want {
				t.Fatalf("message = %q, want %q", pe.Message, want)
			}
		})
	}
}
