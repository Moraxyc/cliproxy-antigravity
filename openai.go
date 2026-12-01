package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

type chatCompletionRequest struct {
	Model         string            `json:"model"`
	Messages      []chatMessage     `json:"messages"`
	Tools         []json.RawMessage `json:"tools,omitempty"`
	ToolChoice    any               `json:"tool_choice,omitempty"`
	Stream        bool              `json:"stream"`
	StreamOptions struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
	conversationFields
	ReplaySummary string `json:"agy_replay_summary,omitempty"`
}

type chatMessage struct {
	Role       string          `json:"role"`
	Name       string          `json:"name,omitempty"`
	Content    json.RawMessage `json:"content"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
	ToolCalls  json.RawMessage `json:"tool_calls,omitempty"`
}

type openAIToolCall struct {
	Index    int                    `json:"index,omitempty"`
	ID       string                 `json:"id"`
	Type     string                 `json:"type"`
	Function openAIFunctionCallDesc `json:"function"`
}

type openAIFunctionCallDesc struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type toolCallCandidate struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

type rawToolCallCandidate struct {
	Name       string          `json:"name"`
	Arguments  json.RawMessage `json:"arguments"`
	Args       json.RawMessage `json:"args"`
	Parameters json.RawMessage `json:"parameters"`
	Input      json.RawMessage `json:"input"`
	Function   *struct {
		Name       string          `json:"name"`
		Arguments  json.RawMessage `json:"arguments"`
		Args       json.RawMessage `json:"args"`
		Parameters json.RawMessage `json:"parameters"`
		Input      json.RawMessage `json:"input"`
	} `json:"function"`
}

func decodeChatRequest(raw []byte) (chatCompletionRequest, error) {
	var req chatCompletionRequest
	if len(raw) == 0 {
		return req, pError(errorCodeRequestScoped, "chat-completions payload is empty", http.StatusBadRequest)
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return req, pError(errorCodeRequestScoped, "invalid chat-completions JSON: "+err.Error(), http.StatusBadRequest)
	}
	if len(req.Messages) == 0 {
		return req, pError(errorCodeRequestScoped, "messages must contain at least one message", http.StatusBadRequest)
	}
	return req, nil
}

func addHandoffContext(req *chatCompletionRequest) error {
	if summary := strings.TrimSpace(req.ReplaySummary); summary != "" {
		content, _ := json.Marshal("Summary of the prior conversation:\n" + summary)
		req.Messages = append([]chatMessage{{Role: "user", Content: content}}, req.Messages...)
		return nil
	}
	for _, msg := range req.Messages[:len(req.Messages)-1] {
		if strings.EqualFold(strings.TrimSpace(msg.Role), "assistant") {
			return nil
		}
	}
	return pError(errorCodeRequestScoped, "Continuing on another account requires earlier chat messages or an agy_replay_summary, not just the latest turn.", http.StatusBadRequest)
}

// bridgeReadPolicy is the v0.3.2 "no file access" boundary. The staged variant is
// used only for the single file this plugin created for the current turn.
const (
	bridgeReadPolicy       = "You have no filesystem, shell, network, or editor tools for this request: do not read files, run commands, or inspect the environment. Answer from the conversation text alone, and never leave the reply empty.\n\n"
	bridgeReadPolicyStaged = "You have no shell, editor, or network tools for this request: do not modify files, run commands, or inspect the environment. The caller will name exactly one request file; read only that file and nothing else. Answer from it, and never leave the reply empty.\n\n"
	bridgeReadPolicyHybrid = "You have no filesystem, shell, network, or editor tools for this request: do not modify files, run commands, or inspect the environment, and do not read files unless a user turn explicitly names a single staged request file (read only that file in full and nothing else). Never leave the reply empty.\n\n"
)

func buildChatPrompt(req chatCompletionRequest, convID, workdir string) (string, error) {
	return buildChatPromptWithAttachments(req, convID, workdir, false, nil)
}

// buildChatPromptFor renders the forwarded prompt. When staged is true the
// preamble permits reading the single request file that the handoff names.
func buildChatPromptFor(req chatCompletionRequest, convID, workdir string, staged bool) (string, error) {
	return buildChatPromptWithAttachments(req, convID, workdir, staged, nil)
}

// buildChatPromptWithAttachments renders the forwarded prompt and, when attachments
// is non-nil (ACP mode), encodes image/audio/video/file blocks into *attachments.
func buildChatPromptWithAttachments(req chatCompletionRequest, convID, workdir string, staged bool, attachments *[]acpPromptBlock) (string, error) {
	return buildChatPromptWithAttachmentsFor(req, convID, workdir, staged, attachments, toolCallFormatTag)
}

func buildChatPromptWithAttachmentsFor(req chatCompletionRequest, convID, workdir string, staged bool, attachments *[]acpPromptBlock, toolFormat string) (string, error) {
	messages := req.Messages
	if convID != "" {
		// When resuming an existing conversation, only include messages after the last
		// assistant response to avoid duplicating history already stored in agy's session.
		lastAssistantIdx := -1
		for i := len(messages) - 1; i >= 0; i-- {
			if strings.EqualFold(strings.TrimSpace(messages[i].Role), "assistant") {
				lastAssistantIdx = i
				break
			}
		}
		if lastAssistantIdx >= 0 && lastAssistantIdx < len(messages)-1 {
			messages = messages[lastAssistantIdx+1:]
		}
	}

	// For a single user message in a resumed conversation without tools, pass the content directly.
	if convID != "" && len(messages) == 1 && (strings.TrimSpace(messages[0].Role) == "" || strings.EqualFold(strings.TrimSpace(messages[0].Role), "user")) && len(req.Tools) == 0 && messages[0].ToolCallID == "" && len(messages[0].ToolCalls) == 0 {
		content, err := messageContent(messages[0].Content, workdir, attachments)
		if err != nil {
			return "", pError(errorCodeRequestScoped, fmt.Sprintf("message: %v", err), http.StatusBadRequest)
		}
		return content, nil
	}

	var b strings.Builder
	if convID == "" {
		b.WriteString("You are answering a request forwarded through an OpenAI-compatible chat-completions bridge to the official Antigravity CLI.\n")
		b.WriteString("Follow the system and developer instructions in the conversation below, then answer the latest user request. Return only the assistant response.\n")
		if staged {
			b.WriteString(bridgeReadPolicyStaged)
		} else {
			b.WriteString(bridgeReadPolicy)
		}
	}

	// The client-tools contract goes first: agy caps the inline prompt and truncates
	// from the tail, so a trailing instruction block is the first thing to be lost.
	// Limit to 20 tools to prevent schema bloat; deferred tools are handled by the client.
	if len(req.Tools) > 0 {
		tools := req.Tools
		if len(tools) > 20 {
			tools = tools[:20]
		}
		writeToolInstructionFor(&b, tools, toolFormat)
	}

	for i, msg := range messages {
		role := strings.TrimSpace(strings.ToLower(msg.Role))
		if role == "" {
			role = "user"
		}
		content, err := messageContent(msg.Content, workdir, attachments)
		if err != nil {
			return "", pError(errorCodeRequestScoped, fmt.Sprintf("message %d: %v", i+1, err), http.StatusBadRequest)
		}

		b.WriteString("--- message ")
		b.WriteString(fmt.Sprintf("%d", i+1))
		b.WriteString(" role=")
		b.WriteString(role)
		if msg.Name != "" {
			b.WriteString(" name=")
			b.WriteString(msg.Name)
		}
		if msg.ToolCallID != "" {
			b.WriteString(" tool_call_id=")
			b.WriteString(msg.ToolCallID)
		}
		b.WriteString(" ---\n")
		if content != "" {
			b.WriteString(content)
			if !strings.HasSuffix(content, "\n") {
				b.WriteByte('\n')
			}
		}
		if len(msg.ToolCalls) > 0 && string(msg.ToolCalls) != "null" && string(msg.ToolCalls) != "[]" {
			b.WriteString("Prior assistant tool calls:\n")
			b.WriteString(compactJSON(string(msg.ToolCalls)))
			b.WriteByte('\n')
		}
	}

	return b.String(), nil
}

func messageHasAttachments(raw json.RawMessage) bool {
	if len(raw) == 0 || raw[0] != '[' {
		return false
	}
	var blocks []map[string]any
	if json.Unmarshal(raw, &blocks) != nil {
		return false
	}
	for _, block := range blocks {
		kind, _ := block["type"].(string)
		switch kind {
		case "image_url", "input_image", "image", "input_audio", "video_url", "input_video", "file", "input_file":
			return true
		}
	}
	return false
}

// buildChatPromptSplit separates bridge preamble, client tool declarations, and leading
// system/developer messages into systemPrompt (for ACP _meta.antigravity.systemPrompt.append)
// while keeping the conversation transcript and attachments in userPrompt.
func buildChatPromptSplit(req chatCompletionRequest, workdir string, attachments *[]acpPromptBlock) (string, string, error) {
	return buildChatPromptSplitFor(req, workdir, attachments, toolCallFormatTag)
}

func buildChatPromptSplitFor(req chatCompletionRequest, workdir string, attachments *[]acpPromptBlock, toolFormat string) (string, string, error) {
	splitIdx := 0
	for splitIdx < len(req.Messages) {
		msg := req.Messages[splitIdx]
		role := strings.TrimSpace(strings.ToLower(msg.Role))
		if role != "system" && role != "developer" {
			break
		}
		if len(msg.ToolCalls) > 0 && string(msg.ToolCalls) != "null" && string(msg.ToolCalls) != "[]" {
			break
		}
		if messageHasAttachments(msg.Content) {
			break
		}
		splitIdx++
	}
	if splitIdx >= len(req.Messages) {
		splitIdx = 0
	}

	var sysB strings.Builder
	sysB.WriteString("You are answering a request forwarded through an OpenAI-compatible chat-completions bridge to the official Antigravity CLI.\n")
	sysB.WriteString("Follow the system and developer instructions below, then answer the latest user request. Return only the assistant response.\n")
	sysB.WriteString(bridgeReadPolicyHybrid)
	if len(req.Tools) > 0 {
		tools := req.Tools
		if len(tools) > 20 {
			tools = tools[:20]
		}
		writeToolInstructionFor(&sysB, tools, toolFormat)
	}
	for i, msg := range req.Messages[:splitIdx] {
		content, err := messageContent(msg.Content, workdir, nil)
		if err != nil {
			return "", "", pError(errorCodeRequestScoped, fmt.Sprintf("message %d: %v", i+1, err), http.StatusBadRequest)
		}
		if content == "" {
			continue
		}
		if msg.Name != "" {
			sysB.WriteString("--- system name=" + msg.Name + " ---\n")
		}
		sysB.WriteString(strings.TrimRight(content, "\n"))
		sysB.WriteString("\n\n")
	}

	remaining := req.Messages[splitIdx:]
	if len(remaining) == 1 && canonRole(remaining[0].Role) == "user" && remaining[0].ToolCallID == "" && (len(remaining[0].ToolCalls) == 0 || string(remaining[0].ToolCalls) == "null" || string(remaining[0].ToolCalls) == "[]") {
		content, err := messageContent(remaining[0].Content, workdir, attachments)
		if err != nil {
			return "", "", pError(errorCodeRequestScoped, fmt.Sprintf("message %d: %v", splitIdx+1, err), http.StatusBadRequest)
		}
		if !startsWithSlash(content) {
			return strings.TrimRight(sysB.String(), "\n"), content, nil
		}
		var wrapped strings.Builder
		wrapped.WriteString("--- message 1 role=user ---\n")
		wrapped.WriteString(content)
		if !strings.HasSuffix(content, "\n") {
			wrapped.WriteByte('\n')
		}
		return strings.TrimRight(sysB.String(), "\n"), wrapped.String(), nil
	}

	var userB strings.Builder
	for i, msg := range remaining {
		role := strings.TrimSpace(strings.ToLower(msg.Role))
		if role == "" {
			role = "user"
		}
		content, err := messageContent(msg.Content, workdir, attachments)
		if err != nil {
			return "", "", pError(errorCodeRequestScoped, fmt.Sprintf("message %d: %v", splitIdx+i+1, err), http.StatusBadRequest)
		}
		userB.WriteString("--- message ")
		userB.WriteString(fmt.Sprintf("%d", i+1))
		userB.WriteString(" role=")
		userB.WriteString(role)
		if msg.Name != "" {
			userB.WriteString(" name=")
			userB.WriteString(msg.Name)
		}
		if msg.ToolCallID != "" {
			userB.WriteString(" tool_call_id=")
			userB.WriteString(msg.ToolCallID)
		}
		userB.WriteString(" ---\n")
		if content != "" {
			userB.WriteString(content)
			if !strings.HasSuffix(content, "\n") {
				userB.WriteByte('\n')
			}
		}
		if len(msg.ToolCalls) > 0 && string(msg.ToolCalls) != "null" && string(msg.ToolCalls) != "[]" {
			userB.WriteString("Prior assistant tool calls:\n")
			userB.WriteString(compactJSON(string(msg.ToolCalls)))
			userB.WriteByte('\n')
		}
	}
	return strings.TrimRight(sysB.String(), "\n"), userB.String(), nil
}

// writeToolInstruction renders the client-side tool calling contract.
func writeToolInstruction(b *strings.Builder, tools []json.RawMessage) {
	writeToolInstructionFor(b, tools, toolCallFormatTag)
}

func writeToolInstructionFor(b *strings.Builder, tools []json.RawMessage, format string) {
	if format != toolCallFormatJSON {
		writeTagToolInstruction(b, tools)
		return
	}
	b.WriteString("[SYSTEM INSTRUCTION: CLIENT-SIDE TOOL CALLING]\n")
	b.WriteString("The client application has provided the following tools:\n")
	for _, tool := range tools {
		b.WriteString(compactJSON(string(tool)))
		b.WriteByte('\n')
	}
	if names := toolNamesFromSpecs(tools); len(names) > 0 {
		b.WriteString("\nCall tools by these exact names (case-sensitive), never a paraphrase such as \"Agent\" for \"subagent\": ")
		b.WriteString(strings.Join(names, ", "))
		b.WriteString("\n")
	}
	b.WriteString("\nIf a client tool call is needed, reply ONLY with a JSON block in this exact markdown code fence (no preamble, status line, or outer wrapper fence; keep any nested backticks JSON-escaped inside string values):\n")
	b.WriteString("```tool_calls\n[\n  {\n    \"name\": \"tool_name\",\n    \"arguments\": { ... }\n  }\n]\n```\n")
	b.WriteString("If no tool call is needed, provide your regular assistant response without the ```tool_calls code block.\n")
	b.WriteString("Do not execute local commands for client tools; the client application will run them and return the result.\n\n")
}

// promptStagingDir returns the staging root. Every turn gets its own directory
// inside it, so one staged prompt can never be listed, replaced, or deleted via a
// predictable name.
func promptStagingDir() string {
	if stagingDirOverride != "" {
		return stagingDirOverride
	}
	return filepath.Join(os.TempDir(), "cliproxy-prompts")
}

// stagingDirOverride lets tests isolate the staging root.
var stagingDirOverride string

// ensurePrivateStagingDir creates the staging root and refuses to use one another
// local user could control. MkdirAll keeps an existing directory's mode and owner,
// so a shared /tmp entry created first by someone else would otherwise be accepted.
func ensurePrivateStagingDir() (string, error) {
	dir := promptStagingDir()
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
	if err := validateStagingDirPrivacy(dir, info); err != nil {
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

// sanitizeStagedPrompt escapes control bytes and replaces invalid UTF-8 sequences so agy's
// text-file reader never rejects a staged prompt.txt as binary.
func sanitizeStagedPrompt(s string) string {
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

// writePromptFile stages an oversized prompt in its own private directory and
// returns the file path. The caller removes the directory when the turn ends.
func writePromptFile(prompt string) (string, error) {
	prompt = sanitizeStagedPrompt(prompt)
	base, err := ensurePrivateStagingDir()
	if err != nil {
		return "", err
	}
	// Sweep directories left behind by a crashed turn.
	if entries, readErr := os.ReadDir(base); readErr == nil {
		for _, entry := range entries {
			if info, statErr := entry.Info(); statErr == nil && time.Since(info.ModTime()) > time.Hour {
				_ = os.RemoveAll(filepath.Join(base, entry.Name()))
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
	return path, nil
}

// removeStagedPrompt deletes the staged turn directory that holds path.
func removeStagedPrompt(path string) {
	if strings.TrimSpace(path) == "" {
		return
	}
	dir := filepath.Dir(path)
	// Only clean up directories this plugin created.
	if filepath.Dir(dir) == promptStagingDir() && strings.HasPrefix(filepath.Base(dir), "turn-") {
		_ = os.RemoveAll(dir)
		return
	}
	_ = os.Remove(path)
}

// fileHandoffPrompt is the short inline prompt sent when the request is staged.
func fileHandoffPrompt(path string, promptBytes int) string {
	return fileHandoffPromptFor(path, promptBytes, true)
}

func fileHandoffPromptFor(path string, promptBytes int, hasTools bool) string {
	return fileHandoffPromptForFormat(path, promptBytes, hasTools, toolCallFormatTag)
}

func fileHandoffPromptForFormat(path string, promptBytes int, hasTools bool, toolFormat string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "READ THIS FIRST: this turn's complete client request (%d bytes) is stored in the file %s .\n", promptBytes, path)
	b.WriteString("Read exactly that one file in full before answering: use your file-reading tool with offset/limit and keep reading until you have consumed every line. Do not read any other file.\n")
	if hasTools {
		b.WriteString("The file begins with a [SYSTEM INSTRUCTION: CLIENT-SIDE TOOL CALLING] block that defines the client's tools, followed by the conversation transcript and the latest user request.\n")
		if toolFormat == toolCallFormatJSON {
			b.WriteString("Follow those instructions exactly: answer the latest user request, and when a client tool call is required reply ONLY with the fenced tool_calls JSON block described there.\n")
		} else {
			b.WriteString("Follow those instructions exactly: answer the latest user request, and when a client tool call is required reply ONLY with the <tool_call> blocks described there.\n")
		}
	} else {
		b.WriteString("The file contains the system/developer instructions, the conversation transcript, and the latest user request.\n")
		b.WriteString("Follow those instructions and answer the latest user request directly without leaving the reply empty.\n")
	}
	b.WriteString("Do not modify files, run local commands, or inspect the machine beyond reading that file.\n")
	return b.String()
}

func fileHandoffPromptSystemSplit(path string, promptBytes int, hasTools bool) string {
	return fileHandoffPromptSystemSplitFor(path, promptBytes, hasTools, toolCallFormatTag)
}

func fileHandoffPromptSystemSplitFor(path string, promptBytes int, hasTools bool, toolFormat string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "READ THIS FIRST: this turn's conversation transcript and latest user request (%d bytes) are stored in the file %s .\n", promptBytes, path)
	b.WriteString("Read exactly that one file in full before answering: use your file-reading tool with offset/limit and keep reading until you have consumed every line. Do not read any other file.\n")
	if hasTools {
		if toolFormat == toolCallFormatJSON {
			b.WriteString("Follow the system instructions and client-side tool calling instructions already provided in your system prompt: answer the latest user request, and when a client tool call is required reply ONLY with the fenced tool_calls JSON block described there.\n")
		} else {
			b.WriteString("Follow the system instructions and client-side tool calling instructions already provided in your system prompt: answer the latest user request, and when a client tool call is required reply ONLY with the <tool_call> blocks described there.\n")
		}
	} else {
		b.WriteString("Follow the system instructions already provided in your system prompt and answer the latest user request directly without leaving the reply empty.\n")
	}
	b.WriteString("Do not modify files, run local commands, or inspect the machine beyond reading that file.\n")
	return b.String()
}

func stageImage(dataURLOrPath string, workdir string) (string, error) {
	dataURLOrPath = strings.TrimSpace(dataURLOrPath)
	if dataURLOrPath == "" {
		return "", fmt.Errorf("empty image URL or path")
	}

	if strings.HasPrefix(dataURLOrPath, "file://") {
		return strings.TrimPrefix(dataURLOrPath, "file://"), nil
	}
	if filepath.IsAbs(dataURLOrPath) {
		if _, err := os.Stat(dataURLOrPath); err == nil {
			return dataURLOrPath, nil
		}
	}

	if strings.HasPrefix(dataURLOrPath, "data:image/") {
		commaIdx := strings.IndexByte(dataURLOrPath, ',')
		if commaIdx < 0 {
			return "", fmt.Errorf("invalid data URL: missing comma")
		}
		header := dataURLOrPath[:commaIdx]
		encodedData := dataURLOrPath[commaIdx+1:]

		subtype := "png"
		if strings.Contains(header, "image/jpeg") || strings.Contains(header, "image/jpg") {
			subtype = "jpg"
		} else if strings.Contains(header, "image/webp") {
			subtype = "webp"
		} else if strings.Contains(header, "image/gif") {
			subtype = "gif"
		}

		rawBytes, err := base64.StdEncoding.DecodeString(encodedData)
		if err != nil {
			return "", fmt.Errorf("failed to decode base64 image: %w", err)
		}

		cacheDir := filepath.Join(os.TempDir(), "cliproxy_images")
		if workdir != "" {
			cacheDir = filepath.Join(workdir, ".cliproxy_cache", "images")
		}
		if err := os.MkdirAll(cacheDir, 0700); err != nil {
			return "", fmt.Errorf("failed to create image cache directory: %w", err)
		}

		hash := sha256.Sum256(rawBytes)
		filename := fmt.Sprintf("img_%s.%s", hex.EncodeToString(hash[:8]), subtype)
		targetPath := filepath.Join(cacheDir, filename)

		if _, err := os.Stat(targetPath); os.IsNotExist(err) {
			if err := os.WriteFile(targetPath, rawBytes, 0600); err != nil {
				return "", fmt.Errorf("failed to write cached image: %w", err)
			}
		}
		return targetPath, nil
	}

	return dataURLOrPath, nil
}

func messageContentText(raw json.RawMessage, workdir string) (string, error) {
	return messageContent(raw, workdir, nil)
}

func messageContent(raw json.RawMessage, workdir string, attachments *[]acpPromptBlock) (string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", nil
	}

	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s, nil
	}

	var blocks []map[string]any
	if err := json.Unmarshal(raw, &blocks); err != nil {
		releaseAndClearAttachments(attachments)
		return "", fmt.Errorf("content must be a string or an array of content blocks")
	}

	var parts []string
	for _, block := range blocks {
		kind, _ := block["type"].(string)
		switch kind {
		case "text", "input_text", "output_text", "":
			if text, ok := block["text"].(string); ok && text != "" {
				parts = append(parts, text)
			}
		case "image_url", "input_image", "image":
			imgURL := ""
			if imgMap, ok := block["image_url"].(map[string]any); ok {
				imgURL, _ = imgMap["url"].(string)
			} else if srcMap, ok := block["source"].(map[string]any); ok {
				if b64Data, ok := srcMap["data"].(string); ok {
					mediaType, _ := srcMap["media_type"].(string)
					if mediaType == "" {
						mediaType = "image/png"
					}
					imgURL = fmt.Sprintf("data:%s;base64,%s", mediaType, b64Data)
				}
			} else if strURL, ok := block["url"].(string); ok {
				imgURL = strURL
			}

			if imgURL != "" {
				if attachments != nil {
					imgBlock, err := acpImageBlock(imgURL)
					if err != nil {
						releaseAndClearAttachments(attachments)
						return "", err
					}
					*attachments = append(*attachments, imgBlock)
					parts = append(parts, "[Attached image]")
					continue
				}
				stagedPath, err := stageImage(imgURL, workdir)
				if err != nil {
					return "", fmt.Errorf("staging image: %w", err)
				}
				parts = append(parts, fmt.Sprintf("[Attached image: %s (inspect this image file to answer the request)]", stagedPath))
			}
		case "input_audio", "video_url", "input_video", "file", "input_file":
			if attachments == nil {
				continue
			}
			requestKeep := map[string]bool{}
			for _, p := range mediaPathsFromBlocks(*attachments) {
				requestKeep[p] = true
			}
			link, label, err := acpMediaBlock(block, workdir, requestKeep)
			if err != nil {
				releaseAndClearAttachments(attachments)
				return "", err
			}
			*attachments = append(*attachments, link)
			parts = append(parts, fmt.Sprintf("[Attached %s]", label))
		default:
			if text, ok := block["text"].(string); ok && text != "" {
				parts = append(parts, text)
			}
		}
	}
	return strings.Join(parts, "\n"), nil
}

// declaredToolNames lists the tool names the client advertised. Bare JSON tool
// calls are only recovered when the request actually declared tools, so ordinary
// prose that happens to start with "[" is never mistaken for a tool call.
func declaredToolNames(payload []byte) []string {
	var req struct {
		Tools []json.RawMessage `json:"tools"`
	}
	if err := json.Unmarshal(payload, &req); err != nil {
		return nil
	}
	return toolNamesFromSpecs(req.Tools)
}

// toolNamesFromSpecs extracts the advertised function names from tools[].
func toolNamesFromSpecs(tools []json.RawMessage) []string {
	names := make([]string, 0, len(tools))
	for _, raw := range tools {
		var tool struct {
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		}
		if err := json.Unmarshal(raw, &tool); err == nil && strings.TrimSpace(tool.Function.Name) != "" {
			names = append(names, tool.Function.Name)
		}
	}
	return names
}

// jsonValueEnd returns the index just past the JSON object or array that starts
// at start, honouring strings and escapes. Tool arguments often embed markdown
// fences or braces, so the first "```" after the opening fence is not a safe
// terminator.
func jsonValueEnd(s string, start int) int {
	if start < 0 || start >= len(s) {
		return -1
	}
	var open, close byte
	switch s[start] {
	case '{':
		open, close = '{', '}'
	case '[':
		open, close = '[', ']'
	default:
		return -1
	}
	depth := 0
	inString := false
	escaped := false
	for i := start; i < len(s); i++ {
		c := s[i]
		if inString {
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case open:
			depth++
		case close:
			depth--
			if depth == 0 {
				return i + 1
			}
		}
	}
	return -1
}

type markdownFence struct {
	start     int
	fenceChar byte
	fenceLen  int
	info      string
	bodyStart int
}

type fenceCandidate struct {
	payload     string
	requireArgs bool
}

func isToolCallFenceInfo(info string) bool {
	switch strings.ToLower(strings.TrimSpace(info)) {
	case "tool_calls", "tool_call", "toolcalls", "tool-calls":
		return true
	default:
		return false
	}
}

func isJSONFenceInfo(info string) bool {
	return strings.EqualFold(strings.TrimSpace(info), "json")
}

func parseFenceHeader(line string) (info string, inlineOffset int) {
	i := 0
	for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
		i++
	}
	if i >= len(line) || line[i] == '\r' {
		return "", -1
	}
	if line[i] == '[' || line[i] == '{' {
		return "", i
	}
	start := i
	for i < len(line) && line[i] != ' ' && line[i] != '\t' && line[i] != '\r' && line[i] != '[' && line[i] != '{' {
		i++
	}
	info = strings.ToLower(line[start:i])
	for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
		i++
	}
	if i < len(line) && line[i] != '\r' {
		return info, i
	}
	return info, -1
}

func scanMarkdownFences(text string) []markdownFence {
	var fences []markdownFence
	lineStart := 0
	for lineStart < len(text) {
		eol := strings.IndexByte(text[lineStart:], '\n')
		lineEnd := len(text)
		nextLine := len(text)
		if eol >= 0 {
			lineEnd = lineStart + eol
			nextLine = lineEnd + 1
		}
		p := lineStart
		for p < lineEnd && (text[p] == ' ' || text[p] == '\t') {
			p++
		}
		if p < lineEnd && (text[p] == '`' || text[p] == '~') {
			ch := text[p]
			n := 0
			for p+n < lineEnd && text[p+n] == ch {
				n++
			}
			if n >= 3 {
				info, inlineOffset := parseFenceHeader(text[p+n : lineEnd])
				bodyStart := nextLine
				if inlineOffset >= 0 {
					bodyStart = p + n + inlineOffset
				}
				fences = append(fences, markdownFence{
					start:     p,
					fenceChar: ch,
					fenceLen:  n,
					info:      info,
					bodyStart: bodyStart,
				})
			}
		}
		lineStart = nextLine
	}
	return fences
}

// payloadAfterFence returns the JSON payload that starts inside the fence whose
// body begins at start. A fence that closes before any JSON container means the
// block has no payload ("```json null```" followed by prose), so the search stops
// there instead of picking up whatever follows.
func payloadAfterFence(text string, start int) string {
	payload, _ := payloadAndTerminalAfterFence(text, start, '`', 3, true)
	return payload
}

type fencePayload struct {
	payload  string
	terminal bool
}

func isMatchingClosingFenceLine(line string, fenceChar byte, fenceLen int) bool {
	if len(line) < fenceLen {
		return false
	}
	for i := 0; i < len(line); i++ {
		if line[i] != fenceChar {
			return false
		}
	}
	return true
}

func rawFencePayload(body string, brace int, fenceChar byte, fenceLen int) (string, bool) {
	if brace < 0 || brace >= len(body) {
		return "", false
	}
	lastClose := -1
	terminalClose := -1
	pos := brace
	for pos < len(body) {
		eol := strings.IndexByte(body[pos:], '\n')
		lineEnd := len(body)
		nextLine := len(body)
		if eol >= 0 {
			lineEnd = pos + eol
			nextLine = lineEnd + 1
		}
		if isMatchingClosingFenceLine(strings.TrimSpace(body[pos:lineEnd]), fenceChar, fenceLen) {
			lastClose = pos
			after := strings.TrimSpace(body[nextLine:])
			if after == "" || isOnlyClosingFences(after) {
				terminalClose = pos
				break
			}
		}
		pos = nextLine
	}
	if terminalClose >= 0 {
		return strings.TrimSpace(body[brace:terminalClose]), true
	}
	if lastClose >= 0 {
		return strings.TrimSpace(body[brace:lastClose]), false
	}
	return strings.TrimSpace(body[brace:]), true
}

func payloadsAfterFence(text string, start int, fenceChar byte, fenceLen int, allowLeadingProse bool) []fencePayload {
	if start < 0 || start >= len(text) {
		return nil
	}
	body := text[start:]
	brace := strings.IndexAny(body, "[{")
	if fenceChar == 0 {
		fenceChar = '`'
	}
	if fenceLen < 3 {
		fenceLen = 3
	}
	minFence := strings.Repeat(string(fenceChar), 3)
	fence := strings.Index(body, minFence)
	if fence >= 0 && (brace < 0 || fence < brace) {
		return nil
	}
	if brace < 0 {
		return nil
	}
	if !allowLeadingProse && strings.TrimSpace(body[:brace]) != "" {
		return nil
	}
	var out []fencePayload
	add := func(p string, terminal bool) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		for _, existing := range out {
			if existing.payload == p && existing.terminal == terminal {
				return
			}
		}
		out = append(out, fencePayload{payload: p, terminal: terminal})
	}
	end := jsonValueEnd(body, brace)
	terminalBalanced := false
	if end > 0 {
		lastEnd := end
		if body[brace] == '{' {
			for {
				ws := lastEnd
				for ws < len(body) && unicode.IsSpace(rune(body[ws])) {
					ws++
				}
				if ws >= len(body) || body[ws] != '{' {
					break
				}
				nextEnd := jsonValueEnd(body, ws)
				if nextEnd <= 0 {
					break
				}
				lastEnd = nextEnd
			}
		}
		after := strings.TrimSpace(body[lastEnd:])
		terminalBalanced = after == "" || isOnlyClosingFences(after)
		add(body[brace:lastEnd], terminalBalanced)
	}
	if !terminalBalanced {
		if raw, rawTerminal := rawFencePayload(body, brace, fenceChar, fenceLen); raw != "" {
			add(raw, rawTerminal)
		}
	}
	return out
}

func payloadAndTerminalAfterFence(text string, start int, fenceChar byte, fenceLen int, allowLeadingProse bool) (string, bool) {
	cands := payloadsAfterFence(text, start, fenceChar, fenceLen, allowLeadingProse)
	if len(cands) == 0 {
		return "", false
	}
	return cands[0].payload, cands[0].terminal
}

func isClosingFenceLine(line string) bool {
	if len(line) < 3 || (line[0] != '`' && line[0] != '~') {
		return false
	}
	ch := line[0]
	for i := 0; i < len(line); i++ {
		if line[i] != ch {
			return false
		}
	}
	return true
}

func isOnlyClosingFences(s string) bool {
	for _, line := range strings.Split(s, "\n") {
		t := strings.TrimSpace(line)
		if t == "" {
			continue
		}
		if !isClosingFenceLine(t) {
			return false
		}
	}
	return true
}

// fencedToolCallCandidates returns fenced candidates in priority order:
// 1. A leading ```json / ```tool_calls / (when allowBare) bare ``` fence.
// 2. All explicit ```tool_calls / ```tool_call fences anywhere in text.
// 3. Any terminal ```json / bare ``` fence after prose when allowBare is true.
func fencedToolCallCandidates(text string, allowBare bool) []fenceCandidate {
	var out []fenceCandidate
	add := func(payload string, requireArgs bool) {
		payload = strings.TrimSpace(payload)
		if payload == "" {
			return
		}
		for _, existing := range out {
			if existing.payload == payload && existing.requireArgs == requireArgs {
				return
			}
		}
		out = append(out, fenceCandidate{payload: payload, requireArgs: requireArgs})
	}

	fences := scanMarkdownFences(text)
	if len(fences) > 0 && fences[0].start == 0 {
		f0 := fences[0]
		switch {
		case isJSONFenceInfo(f0.info), isToolCallFenceInfo(f0.info), allowBare && f0.info == "":
			for _, fp := range payloadsAfterFence(text, f0.bodyStart, f0.fenceChar, f0.fenceLen, isToolCallFenceInfo(f0.info)) {
				add(fp.payload, false)
			}
		}
	}
	for _, f := range fences {
		if isToolCallFenceInfo(f.info) {
			for _, fp := range payloadsAfterFence(text, f.bodyStart, f.fenceChar, f.fenceLen, true) {
				add(fp.payload, false)
			}
		}
	}
	for _, marker := range []string{"```tool_calls", "```tool_call"} {
		pos := 0
		for pos < len(text) {
			idx := strings.Index(text[pos:], marker)
			if idx < 0 {
				break
			}
			absIdx := pos + idx
			// Avoid splitting ```tool_calls when searching for ```tool_call.
			if marker == "```tool_call" && strings.HasPrefix(text[absIdx:], "```tool_calls") {
				pos = absIdx + len("```tool_calls")
				continue
			}
			for _, fp := range payloadsAfterFence(text, absIdx+len(marker), '`', 3, true) {
				add(fp.payload, false)
			}
			pos = absIdx + len(marker)
		}
	}
	if allowBare {
		for _, f := range fences {
			if f.start > 0 && (isJSONFenceInfo(f.info) || f.info == "") {
				for _, fp := range payloadsAfterFence(text, f.bodyStart, f.fenceChar, f.fenceLen, false) {
					if fp.payload != "" && fp.terminal {
						add(fp.payload, true)
					}
				}
			}
		}
	}
	return out
}

func fencedToolCallPayloads(text string) []string {
	cands := fencedToolCallCandidates(text, false)
	out := make([]string, 0, len(cands))
	for _, c := range cands {
		out = append(out, c.payload)
	}
	return out
}

// compactJSON removes insignificant whitespace from valid JSON so multi-line
// tool arguments cannot split single-line SSE frames on translated routes.
func compactJSON(s string) string {
	var out bytes.Buffer
	if json.Compact(&out, []byte(s)) == nil && out.Len() > 0 {
		return out.String()
	}
	return s
}

// normalizeArguments renders tool arguments as the single-line JSON text clients expect. Some
// models double-encode them as a JSON string ({"command":"ls"} quoted) or pretty-print newlines,
// which breaks translated SSE frames when embedded raw.
func normalizeArguments(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return "{}"
	}
	if strings.HasPrefix(trimmed, "\"") {
		var inner string
		if err := json.Unmarshal(raw, &inner); err == nil {
			unquoted := strings.TrimSpace(inner)
			if unquoted == "" || unquoted == "null" {
				return "{}"
			}
			if json.Valid([]byte(unquoted)) {
				return compactJSON(unquoted)
			}
		}
	}
	if json.Valid([]byte(trimmed)) {
		return compactJSON(trimmed)
	}
	return trimmed
}

func hasNamedToolCandidate(candidates []toolCallCandidate) bool {
	for _, c := range candidates {
		if strings.TrimSpace(c.Name) != "" {
			return true
		}
	}
	return false
}

// toolNameAliases maps the human names models reach for onto the tool names
// clients advertise. Keep this list explicit: guessing from substrings silently
// rewrites calls the model meant as something else.
var toolNameAliases = map[string]string{
	"agent":     "subagent",
	"task":      "subagent",
	"subagent":  "subagent",
	"delegate":  "subagent",
	"command":   "bash",
	"shell":     "bash",
	"terminal":  "bash",
	"readfile":  "read",
	"writefile": "write",
}

func lastToolNameSegment(name string) string {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return ""
	}
	return strings.ToLower(trimmed[strings.LastIndexAny(trimmed, ":/.")+1:])
}

// resolveToolName snaps a model-emitted name onto one of the advertised tools.
// Clients drop calls whose name they cannot resolve, so an unmatched "Agent" for
// an advertised "subagent" silently loses the turn. Matching is deliberately
// strict: exact, then case-insensitive, then an explicit alias, then an equal
// trailing namespace segment ("tools:subagent" -> "subagent").
func resolveToolName(name string, declared []string) string {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" || len(declared) == 0 {
		return trimmed
	}
	for _, candidate := range declared {
		if candidate == trimmed {
			return candidate
		}
	}
	lowered := strings.ToLower(trimmed)
	for _, candidate := range declared {
		if strings.ToLower(candidate) == lowered {
			return candidate
		}
	}
	if alias, ok := toolNameAliases[lowered]; ok {
		for _, candidate := range declared {
			if strings.ToLower(candidate) == alias {
				return candidate
			}
		}
	}
	segment := lastToolNameSegment(trimmed)
	if segment != "" {
		matched := ""
		for _, candidate := range declared {
			if lastToolNameSegment(candidate) == segment {
				if matched != "" {
					matched = "" // ambiguous, do not guess
					break
				}
				matched = candidate
			}
		}
		if matched != "" {
			return matched
		}
	}
	return trimmed
}

func normalizeToolCalls(calls []openAIToolCall, declared []string) []openAIToolCall {
	if len(declared) == 0 {
		return calls
	}
	for i := range calls {
		calls[i].Function.Name = resolveToolName(calls[i].Function.Name, declared)
	}
	return calls
}

func firstRawArg(raws ...json.RawMessage) (json.RawMessage, bool) {
	for _, r := range raws {
		if len(bytes.TrimSpace(r)) > 0 {
			return r, true
		}
	}
	return nil, false
}

func normalizeRawCandidate(r rawToolCallCandidate, requireArgs bool) (toolCallCandidate, bool) {
	if strings.TrimSpace(r.Name) != "" {
		arg, ok := firstRawArg(r.Arguments, r.Args, r.Parameters, r.Input)
		if requireArgs && !ok {
			return toolCallCandidate{}, false
		}
		return toolCallCandidate{Name: r.Name, Arguments: arg}, true
	}
	if r.Function != nil && strings.TrimSpace(r.Function.Name) != "" {
		arg, ok := firstRawArg(r.Function.Arguments, r.Function.Args, r.Function.Parameters, r.Function.Input)
		if requireArgs && !ok {
			return toolCallCandidate{}, false
		}
		return toolCallCandidate{Name: r.Function.Name, Arguments: arg}, true
	}
	return toolCallCandidate{}, false
}

func collectNormalizedCandidates(raws []rawToolCallCandidate, requireArgs bool) []toolCallCandidate {
	var out []toolCallCandidate
	for _, r := range raws {
		if c, ok := normalizeRawCandidate(r, requireArgs); ok {
			out = append(out, c)
		}
	}
	return out
}

func parseToolCallCandidatesStrict(trimmed string, requireArgs bool) []toolCallCandidate {
	var arr []rawToolCallCandidate
	if err := json.Unmarshal([]byte(trimmed), &arr); err == nil {
		if cands := collectNormalizedCandidates(arr, requireArgs); len(cands) > 0 {
			return cands
		}
	}
	var wrapper struct {
		ToolCalls []rawToolCallCandidate `json:"tool_calls"`
	}
	if err := json.Unmarshal([]byte(trimmed), &wrapper); err == nil && len(wrapper.ToolCalls) > 0 {
		if cands := collectNormalizedCandidates(wrapper.ToolCalls, requireArgs); len(cands) > 0 {
			return cands
		}
	}
	var single rawToolCallCandidate
	if err := json.Unmarshal([]byte(trimmed), &single); err == nil {
		if c, ok := normalizeRawCandidate(single, requireArgs); ok {
			return []toolCallCandidate{c}
		}
	}
	if strings.HasPrefix(trimmed, "{") {
		dec := json.NewDecoder(strings.NewReader(trimmed))
		var multi []toolCallCandidate
		valid := true
		for {
			var item rawToolCallCandidate
			err := dec.Decode(&item)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				valid = false
				break
			}
			if c, ok := normalizeRawCandidate(item, requireArgs); ok {
				multi = append(multi, c)
			}
		}
		if valid && len(multi) > 0 {
			return multi
		}
	}
	return nil
}

func isHexDigit(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

func writeJSONStringByte(b *strings.Builder, c byte) {
	switch c {
	case '\n':
		b.WriteString("\\n")
	case '\r':
		b.WriteString("\\r")
	case '\t':
		b.WriteString("\\t")
	default:
		if c < 0x20 {
			fmt.Fprintf(b, "\\u%04x", c)
		} else {
			b.WriteByte(c)
		}
	}
}

func skipJSONWS(s string, i int) int {
	for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\r' || s[i] == '\n') {
		i++
	}
	return i
}

func looksLikeJSONKeyAt(s string, pos int) bool {
	if pos >= len(s) || s[pos] != '"' {
		return false
	}
	escaped := false
	for i := pos + 1; i < len(s) && i-pos <= 129; i++ {
		c := s[i]
		if escaped {
			escaped = false
			continue
		}
		if c == '\\' {
			escaped = true
			continue
		}
		if c == '\n' || c == '\r' || c < 0x20 {
			return false
		}
		if c == '"' {
			if i == pos+1 {
				return false
			}
			next := skipJSONWS(s, i+1)
			if next >= len(s) || s[next] != ':' {
				return false
			}
			val := skipJSONWS(s, next+1)
			return val < len(s) && looksLikeJSONValueStart(s[val])
		}
	}
	return false
}

func looksLikeJSONValueStart(b byte) bool {
	return b == '"' || b == '{' || b == '[' || b == '-' || (b >= '0' && b <= '9') || b == 't' || b == 'f' || b == 'n'
}

func looksLikeCommaContinuation(s string, afterComma int, container byte) bool {
	next := skipJSONWS(s, afterComma)
	if next >= len(s) {
		return false
	}
	switch container {
	case '{':
		return s[next] == '}' || looksLikeJSONKeyAt(s, next)
	case '[':
		return s[next] == ']' || looksLikeJSONValueStart(s[next])
	default:
		return false
	}
}

func looksLikeClosingQuote(s string, quoteIdx int, stack []byte, inKey bool) bool {
	j := skipJSONWS(s, quoteIdx+1)
	if inKey {
		return j < len(s) && s[j] == ':'
	}
	if j >= len(s) {
		return len(stack) == 0
	}
	if len(stack) == 0 {
		return false
	}
	top := stack[len(stack)-1]
	if s[j] == ',' {
		return looksLikeCommaContinuation(s, j+1, top)
	}
	if s[j] != '}' && s[j] != ']' {
		return false
	}
	st := append([]byte(nil), stack...)
	k := j
	for k < len(s) {
		c := s[k]
		if c == '}' || c == ']' {
			want := byte('{')
			if c == ']' {
				want = '['
			}
			if len(st) > 0 && st[len(st)-1] == want {
				st = st[:len(st)-1]
				k = skipJSONWS(s, k+1)
				continue
			}
			if k > j && c == '}' && len(st) > 0 && st[len(st)-1] == '[' {
				k = skipJSONWS(s, k+1)
				continue
			}
			return false
		}
		if c == ',' {
			if len(st) == 0 {
				return false
			}
			return looksLikeCommaContinuation(s, k+1, st[len(st)-1])
		}
		if len(st) == 0 && c == '{' {
			return true
		}
		return false
	}
	return true
}

// repairToolCallJSON fixes common LLM JSON syntax mistakes inside fenced tool calls
// (invalid escapes such as \' or regex \d, raw control chars inside strings, trailing commas,
// stray closing braces, and optionally unescaped quotes inside string values) only after strict parsing fails.
func repairToolCallJSON(s string, fixQuotes bool) string {
	var b strings.Builder
	b.Grow(len(s) + 16)
	var stack []byte
	inString := false
	inKey := false
	expectKey := false
	escaped := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inString {
			if escaped {
				escaped = false
				switch c {
				case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
					b.WriteByte('\\')
					b.WriteByte(c)
				case 'u':
					if i+4 < len(s) && isHexDigit(s[i+1]) && isHexDigit(s[i+2]) && isHexDigit(s[i+3]) && isHexDigit(s[i+4]) {
						b.WriteString("\\u")
					} else {
						b.WriteString("\\\\u")
					}
				case '\'':
					// Models often escape single quotes in embedded Python/JS/SQL; JSON forbids \'.
					b.WriteByte('\'')
				default:
					b.WriteString("\\\\")
					writeJSONStringByte(&b, c)
				}
				continue
			}
			switch c {
			case '\\':
				escaped = true
			case '"':
				if fixQuotes && !looksLikeClosingQuote(s, i, stack, inKey) {
					b.WriteString("\\\"")
				} else {
					inString = false
					inKey = false
					b.WriteByte(c)
				}
			default:
				writeJSONStringByte(&b, c)
			}
			continue
		}
		switch c {
		case '"':
			inString = true
			inKey = expectKey
			expectKey = false
			b.WriteByte(c)
		case '{':
			stack = append(stack, '{')
			expectKey = true
			b.WriteByte(c)
		case '[':
			stack = append(stack, '[')
			expectKey = false
			b.WriteByte(c)
		case '}':
			if len(stack) > 0 && stack[len(stack)-1] == '{' {
				stack = stack[:len(stack)-1]
				expectKey = false
				b.WriteByte(c)
			}
		case ']':
			if len(stack) > 0 && stack[len(stack)-1] == '[' {
				stack = stack[:len(stack)-1]
				expectKey = false
				b.WriteByte(c)
			}
		case ':':
			expectKey = false
			b.WriteByte(c)
		case ',':
			j := skipJSONWS(s, i+1)
			if j < len(s) && (s[j] == ']' || s[j] == '}') {
				continue
			}
			expectKey = len(stack) > 0 && stack[len(stack)-1] == '{'
			b.WriteByte(c)
		default:
			b.WriteByte(c)
		}
	}
	if escaped {
		b.WriteString("\\\\")
	}
	return b.String()
}

func parseToolCallCandidates(block string, requireArgs bool) []toolCallCandidate {
	trimmed := strings.TrimSpace(block)
	if trimmed == "" {
		return nil
	}
	if cands := parseToolCallCandidatesStrict(trimmed, requireArgs); len(cands) > 0 {
		return cands
	}
	if repaired := repairToolCallJSON(trimmed, false); repaired != trimmed {
		if cands := parseToolCallCandidatesStrict(repaired, requireArgs); len(cands) > 0 {
			return cands
		}
	}
	if repaired := repairToolCallJSON(trimmed, true); repaired != trimmed {
		return parseToolCallCandidatesStrict(repaired, requireArgs)
	}
	return nil
}

func extractToolCalls(response string, allowBare bool) ([]openAIToolCall, bool) {
	return extractToolCallsWithSchemas(response, allowBare, nil, nil)
}

func extractJSONToolCalls(response string, allowBare bool) ([]openAIToolCall, bool) {
	trimmed := strings.TrimSpace(response)

	// Candidates are tried in order. A bare payload leads when tools were declared
	// and the response opens with a JSON container: its arguments may contain a
	// fence marker ("echo ```json"), which would otherwise be mistaken for the
	// payload terminator. The fenced form stays as fallback so a fenced block after
	// prose is still recovered.
	var blocks []fenceCandidate
	if allowBare && (strings.HasPrefix(trimmed, "[") || strings.HasPrefix(trimmed, "{")) {
		if end := jsonValueEnd(trimmed, 0); end > 0 {
			blocks = append(blocks, fenceCandidate{payload: strings.TrimSpace(trimmed[:end])})
			if end < len(trimmed) {
				blocks = append(blocks, fenceCandidate{payload: trimmed})
			}
		} else {
			blocks = append(blocks, fenceCandidate{payload: trimmed})
		}
	}
	blocks = append(blocks, fencedToolCallCandidates(trimmed, allowBare)...)

	var candidates []toolCallCandidate
	for _, block := range blocks {
		if parsed := parseToolCallCandidates(block.payload, block.requireArgs); len(parsed) > 0 {
			candidates = parsed
			break
		}
	}

	if len(candidates) == 0 {
		return nil, false
	}

	var calls []openAIToolCall
	for i, c := range candidates {
		if strings.TrimSpace(c.Name) == "" {
			continue
		}
		args := normalizeArguments(c.Arguments)
		calls = append(calls, openAIToolCall{
			Index: i,
			ID:    fmt.Sprintf("call_%s_%d", newCallID(), i),
			Type:  "function",
			Function: openAIFunctionCallDesc{
				Name:      c.Name,
				Arguments: args,
			},
		})
	}

	if len(calls) == 0 {
		return nil, false
	}
	return calls, true
}

// emptyResponseError marks a turn where agy finished successfully without any
// assistant text. The CLI usually spent that turn running its own built-in
// tools, so the bridge has nothing to forward and an empty completion would make
// clients retry the identical request in a loop. Retryable: a fresh attempt, or
// a fallback model, can still answer.
func emptyResponseError() error {
	return pRetryableError(
		"empty_assistant_response",
		"agy returned no assistant text: it likely executed its own tools instead of answering. Retry the request or switch models.",
		http.StatusBadGateway,
	)
}

func emptyResponseErrorForStaged(stagedBytes int) error {
	return pRetryableError(
		"empty_assistant_response",
		fmt.Sprintf("agy returned no assistant text after staging a %d-byte prompt: agy may have blocked reading the staged temp file (requires agy >= 1.5.14 auto mode or dangerously_skip_permissions: true without sandbox blocking temp reads); you can also set max_prompt_action: error or max_prompt_bytes: 0", stagedBytes),
		http.StatusBadGateway,
	)
}

// promptTooLargeError marks a request that exceeded max_prompt_bytes when
// max_prompt_action is set to error. Non-retryable at the same payload so
// clients know to compact before retrying.
func promptTooLargeError(promptBytes, limit int) error {
	return promptTooLargeErrorWithContext(promptBytes, limit, 0, 0)
}

func promptTooLargeErrorWithContext(promptBytes, limit, msgCount, toolCount int) error {
	if msgCount > 0 || toolCount > 0 {
		return pError(
			errorCodeRequestScoped,
			fmt.Sprintf("built prompt is %d bytes (%d messages, %d tools), exceeding max_prompt_bytes (%d); compact the conversation or raise max_prompt_bytes", promptBytes, msgCount, toolCount, limit),
			http.StatusRequestEntityTooLarge,
		)
	}
	return pError(
		errorCodeRequestScoped,
		fmt.Sprintf("built prompt is %d bytes, exceeding max_prompt_bytes (%d); compact the conversation or raise max_prompt_bytes", promptBytes, limit),
		http.StatusRequestEntityTooLarge,
	)
}

func newCallID() string {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err == nil {
		return hex.EncodeToString(buf)
	}
	return fmt.Sprintf("%d", time.Now().UnixNano())
}

// streamWantsUsage reports whether a stream should end with a usage chunk.
// Direct OpenAI routes honor stream_options.include_usage; translated routes
// (Gemini, Claude, Responses) always need the usage chunk so CLIProxyAPI can
// populate usageMetadata and cached-token counts even when SourceFormat is "openai".
func streamWantsUsage(req rpcExecutorRequest) bool {
	path, _ := req.Metadata["request_path"].(string)
	if path == "/v1/chat/completions" || path == "/v1/completions" {
		return requestWantsUsage(req.Payload)
	}
	if path != "" {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(req.SourceFormat)) {
	case "", "openai", "chat-completions", "openai-chat":
		return requestWantsUsage(req.Payload)
	default:
		return true
	}
}

func requestWantsUsage(raw []byte) bool {
	req, err := decodeChatRequest(raw)
	return err == nil && req.StreamOptions.IncludeUsage
}

func estimateTokens(text string) int {
	n := utf8.RuneCountInString(text)
	if n == 0 {
		return 0
	}
	return (n + 3) / 4
}

func makeChatCompletionFor(requestedModel string, payload []byte, result agyResult) ([]byte, error) {
	return makeChatCompletionWithSchemas(requestedModel, declaredToolNames(payload), declaredToolSchemas(payload), result)
}

func makeChatCompletion(requestedModel string, declared []string, result agyResult) ([]byte, error) {
	return makeChatCompletionWithSchemas(requestedModel, declared, nil, result)
}

func makeChatCompletionWithSchemas(requestedModel string, declared []string, schemas toolSchemaMap, result agyResult) ([]byte, error) {
	model := displayModel(requestedModel)
	toolCalls, isToolCall := extractToolCallsWithSchemas(result.Response, len(declared) > 0, declared, schemas)
	toolCalls = normalizeToolCalls(toolCalls, declared)
	if !isToolCall && strings.TrimSpace(result.Response) == "" {
		return nil, emptyResponseError()
	}

	var message map[string]any
	var finishReason string
	if isToolCall {
		finishReason = "tool_calls"
		message = map[string]any{
			"role":       "assistant",
			"content":    nil,
			"tool_calls": toolCalls,
		}
	} else {
		finishReason = "stop"
		message = map[string]any{
			"role":    "assistant",
			"content": result.Response,
		}
	}
	if result.Thinking != "" {
		message["reasoning_content"] = result.Thinking
	}

	payload := map[string]any{
		"id":      newCompletionID(),
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []any{map[string]any{
			"index":         0,
			"message":       message,
			"finish_reason": finishReason,
		}},
		"usage": openAIUsage(result.Usage),
	}
	if result.ConversationID != "" {
		payload["conversation_id"] = result.ConversationID
	}
	return json.Marshal(payload)
}

func openAIUsage(usage agyUsage) map[string]any {
	total := usage.TotalTokens
	if total == 0 {
		total = usage.InputTokens + usage.OutputTokens
	}
	out := map[string]any{
		"prompt_tokens":     usage.InputTokens,
		"completion_tokens": usage.OutputTokens,
		"total_tokens":      total,
	}
	if usage.ThinkingTokens > 0 {
		out["completion_tokens_details"] = map[string]any{"reasoning_tokens": usage.ThinkingTokens}
	}
	if usage.CacheReadTokens > 0 {
		out["prompt_tokens_details"] = map[string]any{"cached_tokens": usage.CacheReadTokens}
	}
	return out
}

func displayModel(model string) string {
	if strings.TrimSpace(model) == "" {
		return "agy/default"
	}
	return model
}

func newCompletionID() string {
	buf := make([]byte, 12)
	if _, err := rand.Read(buf); err == nil {
		return "chatcmpl-agy-" + hex.EncodeToString(buf)
	}
	return fmt.Sprintf("chatcmpl-agy-%d", time.Now().UnixNano())
}

func makeChatChunk(id string, created int64, model string, delta map[string]any, finishReason *string, usage map[string]any, conversationID string) []byte {
	choice := map[string]any{
		"index": 0,
		"delta": delta,
	}
	if finishReason == nil {
		choice["finish_reason"] = nil
	} else {
		choice["finish_reason"] = *finishReason
	}
	body := map[string]any{
		"id":      id,
		"object":  "chat.completion.chunk",
		"created": created,
		"model":   model,
		"choices": []any{choice},
	}
	if strings.TrimSpace(conversationID) != "" {
		body["conversation_id"] = strings.TrimSpace(conversationID)
	}
	if usage != nil {
		body["choices"] = []any{}
		body["usage"] = usage
	}
	raw, _ := json.Marshal(body)
	return raw
}

var (
	chatStreamEmitChunk = emitPluginStreamChunk
	chatStreamClose     = closePluginStream
)

// chatStream writes Chat Completions chunks to a plugin stream. The role chunk waits
// for the first real output (or keepalive tick after startup) so startup errors can
// still reach the host's retry path.
type chatStream struct {
	mu             sync.Mutex
	streamID       string
	completionID   string
	created        int64
	model          string
	conversationID string
	rawChunks      bool
	sentRole       bool
	closed         bool
	emitChunk      func(string, []byte) error
	closeStream    func(string, error)
	keepaliveStop  chan struct{}
	keepaliveErr   error
	keepaliveOnce  sync.Once
	keepaliveWG    sync.WaitGroup
}

func newChatStream(req rpcExecutorRequest, conversationID string) *chatStream {
	path, _ := req.Metadata["request_path"].(string)
	return &chatStream{
		streamID:       req.StreamID,
		completionID:   newCompletionID(),
		created:        time.Now().Unix(),
		model:          displayModel(req.Model),
		conversationID: conversationID,
		// The OpenAI HTTP handlers frame plain JSON chunks and send [DONE].
		// Other entrypoints may translate these chunks as SSE, so keep that framing.
		rawChunks:   path == "/v1/chat/completions" || path == "/v1/completions",
		emitChunk:   chatStreamEmitChunk,
		closeStream: chatStreamClose,
	}
}

func (s *chatStream) setConversationID(conversationID string) {
	s.mu.Lock()
	s.conversationID = conversationID
	s.mu.Unlock()
}

func (s *chatStream) hasSent() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sentRole
}

func (s *chatStream) sendLocked(delta map[string]any, finishReason *string, usage map[string]any) error {
	chunk := makeChatChunk(s.completionID, s.created, s.model, delta, finishReason, usage, s.conversationID)
	if !s.rawChunks {
		chunk = append(append([]byte("data: "), chunk...), '\n', '\n')
	}
	return s.emitChunk(s.streamID, chunk)
}

func (s *chatStream) emitLocked(delta map[string]any, finishReason *string, usage map[string]any) error {
	if s.closed {
		return errors.New("stream already closed")
	}
	if !s.sentRole {
		if err := s.sendLocked(map[string]any{"role": "assistant"}, nil, nil); err != nil {
			return err
		}
		s.sentRole = true
	}
	return s.sendLocked(delta, finishReason, usage)
}

func (s *chatStream) emit(delta map[string]any, finishReason *string, usage map[string]any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.emitLocked(delta, finishReason, usage)
}

func (s *chatStream) keepaliveFailure() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.keepaliveErr
}

func (s *chatStream) emitKeepalive(stop <-chan struct{}) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case <-stop:
		return nil
	default:
	}
	if s.closed {
		return nil
	}
	if err := s.emitLocked(map[string]any{"content": ""}, nil, nil); err != nil {
		s.keepaliveErr = err
		return err
	}
	return nil
}

// startKeepalive emits no-op content deltas on interval until stopKeepalive or
// terminal closure. If an emission fails, onErr runs so the caller can abort the
// upstream execution immediately. Tests can pass any positive duration; config enforces >= 15s.
func (s *chatStream) startKeepalive(interval time.Duration, onErr func(error)) {
	if interval <= 0 {
		return
	}
	s.mu.Lock()
	if s.closed || s.keepaliveStop != nil {
		s.mu.Unlock()
		return
	}
	stop := make(chan struct{})
	s.keepaliveStop = stop
	s.keepaliveWG.Add(1)
	s.mu.Unlock()

	safeGo("streamKeepalive", func() {
		defer s.keepaliveWG.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				if err := s.emitKeepalive(stop); err != nil {
					if onErr != nil {
						onErr(err)
					}
					return
				}
			}
		}
	})
}

// stopKeepalive stops the keepalive ticker and waits for any in-flight tick
// emission to finish before terminal chunks or [DONE] are written.
func (s *chatStream) stopKeepalive() {
	s.mu.Lock()
	stop := s.keepaliveStop
	s.mu.Unlock()
	if stop == nil {
		return
	}
	s.keepaliveOnce.Do(func() { close(stop) })
	s.keepaliveWG.Wait()
}

func (s *chatStream) finish() {
	s.stopKeepalive()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	streamID, rawChunks, emitChunk, closeStream := s.streamID, s.rawChunks, s.emitChunk, s.closeStream
	s.mu.Unlock()
	finishPluginStream(streamID, rawChunks, emitChunk, closeStream)
}

func (s *chatStream) closeError(err error) {
	s.stopKeepalive()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	streamID, closeStream := s.streamID, s.closeStream
	s.mu.Unlock()
	closeStream(streamID, err)
}

// isPathUnder reports whether path is base or below it, comparing cleaned paths.
func isPathUnder(path, base string) bool {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	absBase, err := filepath.Abs(base)
	if err != nil {
		return false
	}
	absPath, absBase = filepath.Clean(absPath), filepath.Clean(absBase)
	if absPath == absBase {
		return true
	}
	return strings.HasPrefix(absPath, absBase+string(filepath.Separator))
}
