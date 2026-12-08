package openai

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
)

var (
	stagingDirMu       sync.RWMutex
	stagingDirOverride string
)

// SetStagingDirOverride sets the staging root override (used by tests) and returns
// the previous override value.
func SetStagingDirOverride(dir string) string {
	stagingDirMu.Lock()
	prev := stagingDirOverride
	stagingDirOverride = dir
	stagingDirMu.Unlock()
	return prev
}

// PromptStagingDir returns the staging root. Every turn gets its own directory
// inside it, so one staged prompt can never be listed, replaced, or deleted via a
// predictable name.
func PromptStagingDir() string {
	stagingDirMu.RLock()
	override := stagingDirOverride
	stagingDirMu.RUnlock()
	if override != "" {
		return override
	}
	return filepath.Join(os.TempDir(), "cliproxy-prompts")
}

// activeStagedDirs holds the turn directories still in use, which the sweep must not remove.
var activeStagedDirs sync.Map

// EnsurePrivateStagingDir creates the staging root and refuses to use one another
// local user could control. MkdirAll keeps an existing directory's mode and owner,
// so a shared /tmp entry created first by someone else would otherwise be accepted.
func EnsurePrivateStagingDir() (string, error) {
	dir := PromptStagingDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("staging path %s is not a directory", dir)
	}
	// Privacy is validated per platform: Unix has mode bits and an owner uid, while
	// Windows reports 0777 for every writable directory and relies on ACLs.
	if err := config.ValidateStagingDirPrivacy(dir, info); err != nil {
		return "", err
	}
	return dir, nil
}

func isStagedControlByte(b byte) bool {
	if b == '\t' || b == '\n' || b == '\r' {
		return false
	}
	return b < 0x20 || b == 0x7f
}

// SanitizeStagedPrompt escapes control bytes and replaces invalid UTF-8 sequences so agy's
// text-file reader never rejects a staged prompt.txt as binary.
func SanitizeStagedPrompt(s string) string {
	needsSanitize := false
	for i := 0; i < len(s); {
		b := s[i]
		if b < utf8.RuneSelf {
			if isStagedControlByte(b) {
				needsSanitize = true
				break
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			needsSanitize = true
			break
		}
		i += size
	}
	if !needsSanitize {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			if isStagedControlByte(c) {
				fmt.Fprintf(&b, "\\x%02x", c)
			} else {
				b.WriteByte(c)
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			b.WriteRune(utf8.RuneError)
			i++
			continue
		}
		b.WriteString(s[i : i+size])
		i += size
	}
	return b.String()
}

// WritePromptFile stages an oversized prompt in its own private directory and
// returns the file path. The caller removes the directory when the turn ends.
func WritePromptFile(prompt string) (string, error) {
	prompt = SanitizeStagedPrompt(prompt)
	base, err := EnsurePrivateStagingDir()
	if err != nil {
		return "", err
	}
	// Sweep directories left behind by a crashed turn. A turn can outlast the hour (print_timeout), so its directory is skipped.
	if entries, readErr := os.ReadDir(base); readErr == nil {
		for _, entry := range entries {
			stale := filepath.Join(base, entry.Name())
			if _, active := activeStagedDirs.Load(stale); active {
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
	path := filepath.Join(dir, "prompt.txt")
	// O_EXCL: never follow or reuse a file someone else placed here.
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	if _, err := file.WriteString(prompt); err != nil {
		_ = file.Close()
		_ = os.RemoveAll(dir)
		return "", err
	}
	if err := file.Close(); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	activeStagedDirs.Store(dir, struct{}{})
	return path, nil
}

// RemoveStagedPrompt deletes the staged turn directory that holds path.
func RemoveStagedPrompt(path string) {
	if strings.TrimSpace(path) == "" {
		return
	}
	dir := filepath.Dir(path)
	_, wasActive := activeStagedDirs.LoadAndDelete(dir)
	// Only clean up directories this plugin created.
	if strings.HasPrefix(filepath.Base(dir), "turn-") && (wasActive || filepath.Dir(dir) == PromptStagingDir()) {
		_ = os.RemoveAll(dir)
		return
	}
	_ = os.Remove(path)
}

// HandoffHostBoundary returns the trailing host-isolation sentence for staged
// handoff prompts, keeping client-side tool calls allowed when tools are declared.
func HandoffHostBoundary(hasTools bool) string {
	return HandoffHostBoundaryFor(hasTools, false)
}

// HandoffHostBoundaryFor returns the trailing host-isolation sentence for staged
// handoff prompts, optionally permitting attached media reads referenced inside the staged file.
func HandoffHostBoundaryFor(hasTools, hasMedia bool) string {
	return HandoffHostBoundaryWithSearch(hasTools, hasMedia, false)
}

// HandoffHostBoundaryWithSearch returns the trailing host-isolation sentence for staged
// handoff prompts, keeping media attachment reads and agy's search_web tool aligned with
// the request's policy.
func HandoffHostBoundaryWithSearch(hasTools, hasMedia, webSearch bool) string {
	if webSearch {
		if hasMedia {
			if hasTools {
				return "Do not use built-in tools to modify files, run local commands, or inspect this host beyond reading that request file and the media attachments referenced inside it (and using search_web when current or external information is needed); perform client tool tasks through the client-side tool-calling protocol.\n"
			}
			return "Do not modify files, run local commands, or inspect the machine beyond reading that request file and the media attachments referenced inside it; you may use your search_web tool when current or external information is needed.\n"
		}
		if hasTools {
			return "Do not use built-in tools to modify files, run local commands, or inspect this host beyond reading that file (and using search_web when current or external information is needed); perform client tool tasks through the client-side tool-calling protocol.\n"
		}
		return "Do not modify files, run local commands, or inspect the machine beyond reading that file; you may use your search_web tool when current or external information is needed.\n"
	}
	if hasMedia {
		if hasTools {
			return "Do not use built-in tools to modify files, run local commands, or inspect this host beyond reading that request file and the media attachments referenced inside it; perform all client tasks exclusively through the client-side tool-calling protocol.\n"
		}
		return "Do not modify files, run local commands, or inspect the machine beyond reading that request file and the media attachments referenced inside it.\n"
	}
	if hasTools {
		return "Do not use built-in tools to modify files, run local commands, or inspect this host beyond reading that file; perform all client tasks exclusively through the client-side tool-calling protocol.\n"
	}
	return "Do not modify files, run local commands, or inspect the machine beyond reading that file.\n"
}

// agy's read_file returns at most this many lines, or this many bytes of the range rendered as "N: line".
const (
	agyReadMaxLines = 800
	agyReadMaxBytes = 46080
)

// maxReadPlanCalls keeps the listed plan far below agy's inline prompt limit; it covers about 2.9 MB.
const maxReadPlanCalls = 64

type readChunk struct{ start, end, offset int }

// stagedReadChunks splits text into read_file ranges that each fit one call, so agy can read the
// whole file in one round of parallel calls. A line too long for one call is read by ByteOffset.
func stagedReadChunks(text string) []readChunk {
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	var chunks []readChunk
	start, size := 1, 0
	for i, line := range lines {
		n := i + 1
		rendered := len(strconv.Itoa(n)) + 2 + len(line) + 1
		if size > 0 && (size+rendered > agyReadMaxBytes || n-start >= agyReadMaxLines) {
			chunks = append(chunks, readChunk{start, n - 1, 0})
			start, size = n, 0
		}
		if rendered > agyReadMaxBytes {
			for off := 0; off < rendered-1; off += agyReadMaxBytes {
				chunks = append(chunks, readChunk{n, n, off})
			}
			start = n + 1
			continue
		}
		size += rendered
	}
	if size > 0 {
		chunks = append(chunks, readChunk{start, len(lines), 0})
	}
	return chunks
}

// WriteReadPlan lists every read_file call needed for the staged file and asks for all of them at once.
func WriteReadPlan(b *strings.Builder, path, text string, hasMedia bool) {
	chunks := stagedReadChunks(text)
	mediaTail := "Do not read any other file."
	if hasMedia {
		mediaTail = "You may also read any staged media attachments referenced inside it; do not read any other file."
	}
	if len(chunks) > maxReadPlanCalls {
		if hasMedia {
			b.WriteString("Read that file in full before answering (use your file-reading tool with offset/limit until you have consumed every line), and you may also read any staged media attachments referenced inside it; do not read any other file.\n")
		} else {
			b.WriteString("Read exactly that one file in full before answering: use your file-reading tool with offset/limit and keep reading until you have consumed every line. Do not read any other file.\n")
		}
		return
	}
	b.WriteString("Read exactly that one file in full before answering with the read_file calls below. Issue ALL of them together, in parallel, in your first response, then answer from the combined result. If a read still reports a partial read, continue it with the ByteOffset it names. ")
	b.WriteString(mediaTail)
	b.WriteByte('\n')
	for _, c := range chunks {
		fmt.Fprintf(b, "- read_file Path=%s StartLine=%d EndLine=%d", path, c.start, c.end)
		if c.offset > 0 {
			fmt.Fprintf(b, " ByteOffset=%d", c.offset)
		}
		b.WriteByte('\n')
	}
}

// FileHandoffPrompt is the short inline prompt sent when the request is staged.
func FileHandoffPrompt(path, staged string, hasTools bool) string {
	return FileHandoffPromptFor(path, staged, hasTools, false)
}

// FileHandoffPromptFor is the short inline prompt sent when the request is staged,
// keeping outer read guidance aligned with attached media files when hasMedia is true.
func FileHandoffPromptFor(path, staged string, hasTools, hasMedia bool) string {
	return FileHandoffPromptWithSearch(path, staged, hasTools, hasMedia, false)
}

// FileHandoffPromptWithSearch is the short inline prompt sent when the request is staged,
// preserving media attachment and web-search guidance.
func FileHandoffPromptWithSearch(path, staged string, hasTools, hasMedia, webSearch bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "READ THIS FIRST: this turn's complete client request (%d bytes) is stored in the file %s .\n", len(staged), path)
	WriteReadPlan(&b, path, staged, hasMedia)
	if hasTools {
		b.WriteString("The file begins with a [SYSTEM INSTRUCTION: CLIENT-SIDE TOOL CALLING] block that defines the client's tools, followed by the conversation transcript and the latest user request.\n")
		b.WriteString("Follow those instructions exactly: answer the latest user request, and when a client tool call is required reply ONLY with the <function_calls> block described there.\n")
	} else {
		b.WriteString("The file contains the system/developer instructions, the conversation transcript, and the latest user request.\n")
		b.WriteString("Follow those instructions and answer the latest user request directly without leaving the reply empty.\n")
	}
	b.WriteString(HandoffHostBoundaryWithSearch(hasTools, hasMedia, webSearch))
	return b.String()
}

func FileHandoffPromptSystemSplit(path, staged string, hasTools bool) string {
	return FileHandoffPromptSystemSplitWithSearch(path, staged, hasTools, false, false)
}

func FileHandoffPromptSystemSplitFor(path, staged string, hasTools, hasMedia bool) string {
	return FileHandoffPromptSystemSplitWithSearch(path, staged, hasTools, hasMedia, false)
}

func FileHandoffPromptSystemSplitWithSearch(path, staged string, hasTools, hasMedia, webSearch bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "READ THIS FIRST: this turn's conversation transcript and latest user request (%d bytes) is stored in the file %s .\n", len(staged), path)
	WriteReadPlan(&b, path, staged, hasMedia)
	if hasTools {
		b.WriteString("Follow the system instructions and client-side tool calling instructions already provided in your system prompt: answer the latest user request, and when a client tool call is required reply ONLY with the <function_calls> block described there.\n")
	} else {
		b.WriteString("Follow the system instructions already provided in your system prompt and answer the latest user request directly without leaving the reply empty.\n")
	}
	b.WriteString(HandoffHostBoundaryWithSearch(hasTools, hasMedia, webSearch))
	return b.String()
}
