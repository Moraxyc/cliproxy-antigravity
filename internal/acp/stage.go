package acp

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/openai"
)

// agy keeps only the first ~192 KB of one ACP user request and silently drops the rest, and ACP has
// no way to hand it a file. Oversized prompts are therefore written below the session workdir, the
// only place agy reads without asking for permission, and agy is told to read them with its own
// file tool. A sandboxed agy must see the same path; each account gets its own subdirectory so a
// deployment can expose only that account's dir to its agy.
const StageDirName = "cpa-stage"

// activeACPStagedDirs holds live turn directories under cpa-stage so the 1h sweep never deletes an active turn.
var activeACPStagedDirs sync.Map

func StageDir(cfg config.Config) string {
	if strings.TrimSpace(cfg.Workdir) == "" {
		return ""
	}
	account := "default"
	if cfg.AccountHome != "" {
		account = filepath.Base(filepath.Clean(cfg.AccountHome))
	}
	return filepath.Join(ResolveSessionWorkdir(cfg.Workdir), StageDirName, account)
}

// WriteStagedPrompt writes prompt to a fresh turn dir. Group read bits are kept so a
// deployment can grant a separately running agy access through the dir's default ACL.
func WriteStagedPrompt(cfg config.Config, prompt string) (string, error) {
	base := StageDir(cfg)
	if base == "" {
		return "", fmt.Errorf("no workdir configured for ACP prompt staging")
	}
	if err := os.MkdirAll(base, 0o750); err != nil {
		return "", err
	}
	info, err := os.Lstat(base)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("ACP staging path %s is not a directory", base)
	}
	if entries, readErr := os.ReadDir(base); readErr == nil {
		for _, entry := range entries {
			if !strings.HasPrefix(entry.Name(), "turn-") {
				continue
			}
			stale := filepath.Join(base, entry.Name())
			if _, active := activeACPStagedDirs.Load(stale); active {
				continue
			}
			if info, statErr := entry.Info(); statErr == nil && time.Since(info.ModTime()) > time.Hour {
				_ = os.RemoveAll(stale)
			}
		}
	}
	dir, err := os.MkdirTemp(base, "turn-")
	if err != nil {
		return "", err
	}
	if err := os.Chmod(dir, 0o750); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	path := filepath.Join(dir, "prompt.txt")
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o640)
	if err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	_, writeErr := file.WriteString(openai.SanitizeStagedPrompt(prompt))
	closeErr := file.Close()
	if writeErr != nil || closeErr != nil {
		_ = os.RemoveAll(dir)
		if writeErr != nil {
			return "", writeErr
		}
		return "", closeErr
	}
	activeACPStagedDirs.Store(dir, struct{}{})
	return path, nil
}

func RemoveStagedPrompt(cfg config.Config, path string) {
	if strings.TrimSpace(path) == "" {
		return
	}
	dir := filepath.Dir(path)
	activeACPStagedDirs.Delete(dir)
	if base := StageDir(cfg); base != "" && filepath.Dir(dir) == base && strings.HasPrefix(filepath.Base(dir), "turn-") {
		_ = os.RemoveAll(dir)
	}
}

// FollowUpHandoffPrompt is sent on a continued session, whose opening prompt may have forbidden
// file access, so it lifts that rule for exactly this file.
func FollowUpHandoffPrompt(path string, promptBytes int, hasTools bool, toolFormat string) string {
	return FollowUpHandoffPromptFor(path, promptBytes, hasTools, false, toolFormat)
}

func FollowUpHandoffPromptFor(path string, promptBytes int, hasTools, hasMedia bool, toolFormat string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "READ THIS FIRST: the client's next messages (%d bytes) are stored in the file %s .\n", promptBytes, path)
	if hasMedia {
		b.WriteString("For this turn only, you may read that file and any staged media attachments referenced inside it, overriding the earlier rule against reading files. Read the request file in full with your file-reading tool, using offset/limit until you have consumed every line. Do not read any other file.\n")
	} else {
		b.WriteString("For this turn only, you may read exactly that one file, overriding the earlier rule against reading files. Read it in full with your file-reading tool, using offset/limit until you have consumed every line. Do not read any other file.\n")
	}
	b.WriteString("This file continues this conversation: treat its messages as if they had been sent inline, then answer the latest user request.\n")
	if hasTools {
		if toolFormat == config.ToolCallFormatJSON {
			b.WriteString("The client-side tools listed earlier in this conversation are still available. To call one, reply ONLY with a ```tool_calls JSON block as instructed earlier.\n")
		} else {
			b.WriteString("The client-side tools listed earlier in this conversation are still available. To call one, reply ONLY with <tool_call> blocks as instructed earlier.\n")
		}
	}
	b.WriteString(openai.HandoffHostBoundaryFor(hasTools, hasMedia))
	return b.String()
}
