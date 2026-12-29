package acp

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/media"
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
	return writeStage(cfg, "prompt.txt", openai.SanitizeStagedPrompt(prompt))
}
func newStageDir(cfg config.Config) (string, error) {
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
	return dir, nil
}

func writeStage(cfg config.Config, name, data string) (string, error) {
	dir, err := newStageDir(cfg)
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, name)
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o640)
	if err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	_, writeErr := file.WriteString(data)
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

func FollowUpHandoffPromptWithSearch(path, staged string, hasTools, webSearch bool, mediaPaths ...string) string {
	return FollowUpHandoffPromptForProtocol(path, staged, hasTools, true, webSearch, mediaPaths...)
}

func FollowUpHandoffPromptForProtocol(path, staged string, hasTools, nativeTools, webSearch bool, mediaPaths ...string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "READ THIS FIRST: the client's next messages (%d bytes) are stored in the file %s .\n", len(staged), path)
	b.WriteString("For this turn only, the bridge wrote this file, overriding the earlier rule against reading files.\n")
	openai.WriteReadPlanWithMedia(&b, path, staged, mediaPaths)
	if len(mediaPaths) > 0 {
		openai.WriteAttachmentPaths(&b, "Allowed attachment paths (and no others):", mediaPaths)
	}
	b.WriteString("This file continues this conversation: treat its messages as if they had been sent inline, then answer the latest user request.\n")
	if hasTools {
		if nativeTools {
			b.WriteString(openai.NativeReminder)
		} else {
			b.WriteString("When a client tool call is required, reply ONLY with the <function_calls> block instructed earlier.\n")
		}
	}
	b.WriteString(openai.HandoffHostBoundaryWithSearch(hasTools, len(mediaPaths) > 0, webSearch))
	return b.String()
}

// trimMiddleForACP fits a full ACP prompt under limit by dropping the oldest messages after the
// leading system/developer messages and the first user message (usually the task), and inserting one
// note at the gap. The newest messages stay complete. It returns ("", "", 0, nil) when no amount
// of dropping fits, so the caller can stage the untrimmed prompt instead.
func trimMiddleForACP(chatReq openai.CompletionRequest, opts agytypes.Options, cfg config.Config, limit int, splitSystem bool) (systemPrompt, userPrompt string, dropped int, err error) {
	msgs := chatReq.Messages
	turnStart := openai.CurrentTurnStart(msgs)
	head := 0
	for head < len(msgs) && openai.CanonRole(msgs[head].Role) == "system" {
		head++
	}
	if head < len(msgs) {
		head++
	}
	droppable := len(msgs) - head - 1 // always keep the newest message
	if droppable < 1 {
		return "", "", 0, nil
	}
	build := func(drop int) (string, string, int, error) {
		// Never start the kept tail on tool results whose tool call was dropped; drop them too.
		for head+drop < len(msgs)-1 && openai.CanonRole(msgs[head+drop].Role) == "tool" {
			drop++
		}
		note, err := json.Marshal(fmt.Sprintf("[%d earlier messages were omitted here to fit the agy input limit. The newest messages follow in full.]", drop))
		if err != nil {
			return "", "", 0, err
		}
		trimmed := chatReq
		trimmed.Messages = append(append(append([]openai.Message(nil), msgs[:head]...), openai.Message{Role: "user", Content: note}), msgs[head+drop:]...)
		// Keep the original media boundary if trimming drops the separating assistant reply.
		trimmedTurnStart := turnStart
		if turnStart > head {
			trimmedTurnStart = head + 1 + max(0, turnStart-head-drop)
		}
		var none []media.PromptBlock
		defer media.ReleaseAndClearAttachments(&none)
		if splitSystem {
			sysP, usrP, err := openai.RenderChatPromptSplitWithTurnStart(trimmed, cfg.Workdir, &none, trimmedTurnStart)
			if err == nil && sysP != "" {
				sysP = cfg.SanitizeSystemPrompt(sysP)
			}
			return sysP, usrP, drop, err
		}
		text, err := openai.RenderChatPromptWithTurnStart(trimmed, opts.ConversationID, cfg.Workdir, false, &none, nil, trimmedTurnStart)
		return "", text, drop, err
	}
	// Binary search for the fewest dropped messages that fit.
	bestSys, bestUsr, bestDrop := "", "", 0
	for lo, hi := 1, droppable; lo <= hi; {
		mid := (lo + hi) / 2
		sysP, usrP, dropped, err := build(mid)
		if err != nil {
			return "", "", 0, err
		}
		if len(usrP) <= limit {
			bestSys, bestUsr, bestDrop, hi = sysP, usrP, dropped, mid-1
		} else {
			lo = mid + 1
		}
	}
	return bestSys, bestUsr, bestDrop, nil
}
