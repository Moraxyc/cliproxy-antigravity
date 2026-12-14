package agy

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

func TestSanitizeEmailForFilename(t *testing.T) {
	cases := []struct {
		input    string
		expected string
	}{
		{"alice@example.com", "alice@example.com"},
		{"alice/bob@example.com", "alice_bob@example.com"},
		{"user+tag@example.com", "user_tag@example.com"},
		{"", "account"},
	}
	for _, tc := range cases {
		got := SanitizeEmailForFilename(tc.input)
		if got != tc.expected {
			t.Errorf("SanitizeEmailForFilename(%q) = %q, want %q", tc.input, got, tc.expected)
		}
	}
}

func TestEnsureAuthFilesInDirCreatesFile(t *testing.T) {
	tmpDir := t.TempDir()

	t.Setenv("ANTIGRAVITY_EMAIL", "test-user@example.com")
	EnsureAuthFilesInDir(tmpDir, config.Default())

	expectedPath := filepath.Join(tmpDir, "antigravity-test-user@example.com.json")
	data, err := os.ReadFile(expectedPath)
	if err != nil {
		t.Fatalf("failed to read created auth file: %v", err)
	}

	var meta map[string]any
	if err := json.Unmarshal(data, &meta); err != nil {
		t.Fatalf("failed to unmarshal created auth file: %v", err)
	}
	if meta["type"] != "agy" {
		t.Errorf("expected type agy, got %v", meta["type"])
	}
	if meta["email"] != "test-user@example.com" {
		t.Errorf("expected email test-user@example.com, got %v", meta["email"])
	}
}

func TestEnsureAuthFilesInDirSkipsWhenValidExists(t *testing.T) {
	tmpDir := t.TempDir()
	existingFile := filepath.Join(tmpDir, "antigravity-existing.json")
	initialContent := []byte(`{"type":"agy","email":"keep-me@example.com","disabled":false}`)
	if err := os.WriteFile(existingFile, initialContent, 0o600); err != nil {
		t.Fatalf("failed to write existing file: %v", err)
	}

	t.Setenv("ANTIGRAVITY_EMAIL", "different@example.com")
	EnsureAuthFilesInDir(tmpDir, config.Default())

	data, err := os.ReadFile(existingFile)
	if err != nil {
		t.Fatalf("failed to read existing file: %v", err)
	}
	if string(data) != string(initialContent) {
		t.Errorf("expected existing file to be untouched, got %s", string(data))
	}

	files, _ := os.ReadDir(tmpDir)
	if len(files) != 1 {
		t.Errorf("expected exactly 1 file in authDir, found %d", len(files))
	}
}

func TestParseAndRefreshAuthPreservesAuthKindAndMetadata(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(StateDir(home), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(StateDir(home), "antigravity-oauth-token-unified"), []byte(`{"email":"a@example.com"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	raw := []byte(`{"type":"agy","auth_kind":"setup_token","email":"a@example.com","label":"Team A","home":` + mustJSONString(t, home) + `,"prefix":"team-a","proxy_url":"http://127.0.0.1:8080","weight":2.5,"priority":10,"headers":{"X-Custom":"v1"},"disabled":false}`)
	parsed := ParseAuth(pluginabi.AuthParseRequest{FileName: "antigravity-a.json", RawJSON: raw})
	if !parsed.Handled {
		t.Fatal("expected ParseAuth to handle agy record")
	}
	if parsed.Auth.Metadata["auth_kind"] != "setup_token" || parsed.Auth.Prefix != "team-a" || parsed.Auth.ProxyURL != "http://127.0.0.1:8080" || parsed.Auth.Label != "Team A" {
		t.Fatalf("unexpected parsed auth fields: %#v", parsed.Auth)
	}

	var storage map[string]any
	if err := json.Unmarshal(parsed.Auth.StorageJSON, &storage); err != nil {
		t.Fatalf("unmarshal StorageJSON: %v", err)
	}
	if storage["auth_kind"] != "setup_token" || storage["weight"] != 2.5 || storage["priority"] != float64(10) {
		t.Fatalf("StorageJSON lost metadata fields: %#v", storage)
	}
	headers, _ := storage["headers"].(map[string]any)
	if headers["X-Custom"] != "v1" {
		t.Fatalf("StorageJSON lost nested headers: %#v", storage)
	}

	refreshed, err := RefreshAuth(pluginabi.AuthRefreshRequest{
		Metadata:    parsed.Auth.Metadata,
		StorageJSON: parsed.Auth.StorageJSON,
	})
	if err != nil {
		t.Fatalf("RefreshAuth: %v", err)
	}
	if refreshed.Auth.Metadata["auth_kind"] != "setup_token" || refreshed.Auth.Prefix != "team-a" || refreshed.Auth.ProxyURL != "http://127.0.0.1:8080" {
		t.Fatalf("RefreshAuth dropped fields: %#v", refreshed.Auth)
	}

	// StorageJSON-only refresh fallback must preserve explicit auth_kind and nested fields too.
	fromStorage, err := RefreshAuth(pluginabi.AuthRefreshRequest{
		StorageJSON: parsed.Auth.StorageJSON,
	})
	if err != nil {
		t.Fatalf("RefreshAuth from StorageJSON: %v", err)
	}
	if fromStorage.Auth.Metadata["auth_kind"] != "setup_token" || fromStorage.Auth.Metadata["weight"] != 2.5 {
		t.Fatalf("RefreshAuth StorageJSON fallback lost fields: %#v", fromStorage.Auth)
	}

	// Omitting auth_kind leaves it unset so host defaults apply without synthetic writes.
	omitted := ParseAuth(pluginabi.AuthParseRequest{FileName: "antigravity-plain.json", RawJSON: []byte(`{"type":"agy","email":"plain@example.com"}`)})
	if _, exists := omitted.Auth.Metadata["auth_kind"]; exists {
		t.Fatalf("expected omitted auth_kind to stay absent, got %#v", omitted.Auth.Metadata)
	}
}

func mustJSONString(t *testing.T, v string) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
