package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// agy keeps only the first ~192 KB of one ACP user request and silently drops the rest, and ACP has
// no way to hand it a file. Oversized prompts are therefore written below the session workdir, the
// only place agy reads without asking for permission, and agy is told to read them with its own
// file tool. A sandboxed agy must see the same path; each account gets its own subdirectory so a
// deployment can expose only that account's dir to its agy.
const acpStageDirName = "cpa-stage"

func acpStageDir(cfg pluginConfig) string {
	if strings.TrimSpace(cfg.Workdir) == "" {
		return ""
	}
	account := "default"
	if cfg.AccountHome != "" {
		account = filepath.Base(filepath.Clean(cfg.AccountHome))
	}
	return filepath.Join(resolveSessionWorkdir(cfg.Workdir), acpStageDirName, account)
}

// writeACPStagedPrompt writes prompt to a fresh turn dir. Group read bits are kept so a
// deployment can grant a separately running agy access through the dir's default ACL.
func writeACPStagedPrompt(cfg pluginConfig, prompt string) (string, error) {
	base := acpStageDir(cfg)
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
			if info, statErr := entry.Info(); statErr == nil && strings.HasPrefix(entry.Name(), "turn-") && time.Since(info.ModTime()) > time.Hour {
				_ = os.RemoveAll(filepath.Join(base, entry.Name()))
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
	_, writeErr := file.WriteString(sanitizeStagedPrompt(prompt))
	closeErr := file.Close()
	if writeErr != nil || closeErr != nil {
		_ = os.RemoveAll(dir)
		if writeErr != nil {
			return "", writeErr
		}
		return "", closeErr
	}
	return path, nil
}

func removeACPStagedPrompt(cfg pluginConfig, path string) {
	dir := filepath.Dir(path)
	if base := acpStageDir(cfg); base != "" && filepath.Dir(dir) == base && strings.HasPrefix(filepath.Base(dir), "turn-") {
		_ = os.RemoveAll(dir)
	}
}

// followUpHandoffPrompt is sent on a continued session, whose opening prompt may have forbidden
// file access, so it lifts that rule for exactly this file.
func followUpHandoffPrompt(path string, promptBytes int, hasTools bool) string {
	return followUpHandoffPromptFor(path, promptBytes, hasTools, toolCallFormatTag)
}

func followUpHandoffPromptFor(path string, promptBytes int, hasTools bool, toolFormat string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "READ THIS FIRST: the client's next messages (%d bytes) are stored in the file %s .\n", promptBytes, path)
	b.WriteString("For this turn only, you may read exactly that one file, overriding the earlier rule against reading files. Read it in full with your file-reading tool, using offset/limit until you have consumed every line. Do not read any other file.\n")
	b.WriteString("This file continues this conversation: treat its messages as if they had been sent inline, then answer the latest user request.\n")
	if hasTools {
		if toolFormat == toolCallFormatJSON {
			b.WriteString("The client-side tools listed earlier in this conversation are still available. To call one, reply ONLY with a ```tool_calls JSON block as instructed earlier.\n")
		} else {
			b.WriteString("The client-side tools listed earlier in this conversation are still available. To call one, reply ONLY with <tool_call> blocks as instructed earlier.\n")
		}
	}
	b.WriteString("Do not modify files, run local commands, or inspect the machine beyond reading that file.\n")
	return b.String()
}
