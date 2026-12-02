package agy

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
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
