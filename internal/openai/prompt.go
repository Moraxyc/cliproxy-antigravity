package openai

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/media"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

// BridgeReadPolicy is the v0.3.2 "no file access" boundary. The staged variant is
// used only for the single file this plugin created for the current turn. The
// *WithTools variants scope that boundary to agy's built-in host tools so
// client-side tool declarations remain usable without contradiction.
const (
	BridgeReadPolicy            = "You have no filesystem, shell, network, or editor tools for this request: do not read files, run commands, or inspect the environment. Answer from the conversation text alone, and never leave the reply empty.\n\n"
	BridgeReadPolicyStaged      = "You have no shell, editor, or network tools for this request: do not modify files, run commands, or inspect the environment. The caller will name exactly one request file; read only that file and nothing else. Answer from it, and never leave the reply empty.\n\n"
	BridgeReadPolicyHybrid      = "You have no filesystem, shell, network, or editor tools for this request: do not modify files, run commands, or inspect the environment, and do not read files unless a user turn explicitly names a single staged request file (read only that file in full and nothing else). Never leave the reply empty.\n\n"
	BridgeReadPolicyMedia       = "You have no shell, editor, or network tools for this request: do not modify files, run commands, or inspect the environment. The caller attached one or more media files; read only the attachment paths named in the [Attached ...] markers or linked attachments and nothing else. Answer from their contents, and never leave the reply empty.\n\n"
	BridgeReadPolicyStagedMedia = "You have no shell, editor, or network tools for this request: do not modify files, run commands, or inspect the environment. The caller will name exactly one request file; read only that file, and then any attachment paths named inside it, and nothing else. Answer from them, and never leave the reply empty.\n\n"
	BridgeReadPolicyHybridMedia = "You have no shell, editor, or network tools for this request: do not modify files, run commands, or inspect the environment, and do not read files except for the staged attachment paths attached to this conversation or a single staged request file named by a user turn. Never leave the reply empty.\n\n"

	BridgeReadPolicyWithTools            = "You have no built-in filesystem, shell, network, or editor tools on this host: do not use built-in tools to read or modify files, run local commands, or inspect this host. Perform all client tasks exclusively through the client-side tools declared below, and never leave the reply empty.\n\n"
	BridgeReadPolicyStagedWithTools      = "You have no built-in shell, editor, or network tools on this host: do not use built-in tools to modify files, run local commands, or inspect this host. The caller will name exactly one staged request file; use your built-in file-reading tool to read only that file in full and nothing else. Perform all client tasks exclusively through the client-side tools declared below, and never leave the reply empty.\n\n"
	BridgeReadPolicyHybridWithTools      = "You have no built-in filesystem, shell, network, or editor tools on this host: do not use built-in tools to modify files, run local commands, or inspect this host, and do not use built-in file-reading tools unless a user turn explicitly names a single staged request file (read only that file in full and nothing else). Perform all client tasks exclusively through the client-side tools declared below, and never leave the reply empty.\n\n"
	BridgeReadPolicyMediaWithTools       = "You have no built-in shell, editor, or network tools on this host: do not use built-in tools to modify files, run local commands, or inspect this host. The caller attached one or more media files; use your built-in file-reading tool only for the attachment paths named in the [Attached ...] markers or linked attachments and nothing else. Perform all client tasks exclusively through the client-side tools declared below, and never leave the reply empty.\n\n"
	BridgeReadPolicyStagedMediaWithTools = "You have no built-in shell, editor, or network tools on this host: do not use built-in tools to modify files, run local commands, or inspect this host. The caller will name exactly one staged request file; use your built-in file-reading tool to read only that file in full and any attachment paths named inside it, and nothing else. Perform all client tasks exclusively through the client-side tools declared below, and never leave the reply empty.\n\n"
	BridgeReadPolicyHybridMediaWithTools = "You have no built-in shell, editor, or network tools on this host: do not use built-in tools to modify files, run local commands, or inspect this host, and do not use built-in file-reading tools except for the staged attachment paths attached to this conversation or a single staged request file named by a user turn. Perform all client tasks exclusively through the client-side tools declared below, and never leave the reply empty.\n\n"

	WebSearchAllowance = "Web search is enabled: use your search_web tool when the answer needs current or external information, and cite the source URLs you rely on. "
	WebSearchTurnNote  = "Web search is enabled for this turn: use your search_web tool when the answer needs current or external information, and cite the source URLs you rely on.\n\n"

	BridgeSearchPolicy            = "You have no filesystem, shell, editor, browser, or URL-fetching tools for this request: do not read files, run commands, or inspect the environment. " + WebSearchAllowance + "Answer from the conversation text and those search results, and never leave the reply empty.\n\n"
	BridgeSearchPolicyStaged      = "You have no shell, editor, browser, or URL-fetching tools for this request: do not modify files, run commands, or inspect the environment. The caller will name exactly one request file; read only that file and nothing else. " + WebSearchAllowance + "Never leave the reply empty.\n\n"
	BridgeSearchPolicyHybrid      = "You have no filesystem, shell, editor, browser, or URL-fetching tools for this request: do not modify files, run commands, or inspect the environment, and do not read files unless a user turn explicitly names a single staged request file (read only that file in full and nothing else). " + WebSearchAllowance + "Never leave the reply empty.\n\n"
	BridgeSearchPolicyMedia       = "You have no shell, editor, browser, or URL-fetching tools for this request: do not modify files, run commands, or inspect the environment. The caller attached one or more media files; read only the attachment paths named in the [Attached ...] markers or linked attachments and nothing else. " + WebSearchAllowance + "Never leave the reply empty.\n\n"
	BridgeSearchPolicyStagedMedia = "You have no shell, editor, browser, or URL-fetching tools for this request: do not modify files, run commands, or inspect the environment. The caller will name exactly one request file; read only that file, and then any attachment paths named inside it, and nothing else. " + WebSearchAllowance + "Never leave the reply empty.\n\n"
	BridgeSearchPolicyHybridMedia = "You have no shell, editor, browser, or URL-fetching tools for this request: do not modify files, run commands, or inspect the environment, and do not read files except for the staged attachment paths attached to this conversation or a single staged request file named by a user turn. " + WebSearchAllowance + "Never leave the reply empty.\n\n"

	BridgeSearchPolicyWithTools            = "You have no built-in filesystem, shell, editor, browser, or URL-fetching tools on this host: do not use built-in tools to read or modify files, run local commands, or inspect this host. " + WebSearchAllowance + "Perform all client tool tasks through the client-side tools declared below, and never leave the reply empty.\n\n"
	BridgeSearchPolicyStagedWithTools      = "You have no built-in shell, editor, browser, or URL-fetching tools on this host: do not use built-in tools to modify files, run local commands, or inspect this host. The caller will name exactly one staged request file; use your built-in file-reading tool to read only that file in full and nothing else. " + WebSearchAllowance + "Perform all client tool tasks through the client-side tools declared below, and never leave the reply empty.\n\n"
	BridgeSearchPolicyHybridWithTools      = "You have no built-in filesystem, shell, editor, browser, or URL-fetching tools on this host: do not use built-in tools to modify files, run local commands, or inspect this host, and do not use built-in file-reading tools unless a user turn explicitly names a single staged request file (read only that file in full and nothing else). " + WebSearchAllowance + "Perform all client tool tasks through the client-side tools declared below, and never leave the reply empty.\n\n"
	BridgeSearchPolicyMediaWithTools       = "You have no built-in shell, editor, browser, or URL-fetching tools on this host: do not use built-in tools to modify files, run local commands, or inspect this host. The caller attached one or more media files; use your built-in file-reading tool only for the attachment paths named in the [Attached ...] markers or linked attachments and nothing else. " + WebSearchAllowance + "Perform all client tool tasks through the client-side tools declared below, and never leave the reply empty.\n\n"
	BridgeSearchPolicyStagedMediaWithTools = "You have no built-in shell, editor, browser, or URL-fetching tools on this host: do not use built-in tools to modify files, run local commands, or inspect this host. The caller will name exactly one staged request file; use your built-in file-reading tool to read only that file in full and any attachment paths named inside it, and nothing else. " + WebSearchAllowance + "Perform all client tool tasks through the client-side tools declared below, and never leave the reply empty.\n\n"
	BridgeSearchPolicyHybridMediaWithTools = "You have no built-in shell, editor, browser, or URL-fetching tools on this host: do not use built-in tools to modify files, run local commands, or inspect this host, and do not use built-in file-reading tools except for the staged attachment paths attached to this conversation or a single staged request file named by a user turn. " + WebSearchAllowance + "Perform all client tool tasks through the client-side tools declared below, and never leave the reply empty.\n\n"
)

// ReadPolicy returns the bridge host-tool boundary for inline or staged prompts without media.
func ReadPolicy(staged, hasTools bool) string {
	return ReadPolicyWithSearch(staged, hasTools, false, false)
}

// ReadPolicyFor returns the bridge host-tool boundary for inline, staged, and media prompts.
func ReadPolicyFor(staged, hasTools, hasMedia bool) string {
	return ReadPolicyWithSearch(staged, hasTools, hasMedia, false)
}

// ReadPolicyWithSearch returns the bridge host-tool boundary for inline, staged, media, and web-search prompts.
func ReadPolicyWithSearch(staged, hasTools, hasMedia, webSearch bool) string {
	if webSearch {
		switch {
		case staged && hasMedia && hasTools:
			return BridgeSearchPolicyStagedMediaWithTools
		case staged && hasMedia:
			return BridgeSearchPolicyStagedMedia
		case staged && hasTools:
			return BridgeSearchPolicyStagedWithTools
		case staged:
			return BridgeSearchPolicyStaged
		case hasMedia && hasTools:
			return BridgeSearchPolicyMediaWithTools
		case hasMedia:
			return BridgeSearchPolicyMedia
		case hasTools:
			return BridgeSearchPolicyWithTools
		default:
			return BridgeSearchPolicy
		}
	}
	switch {
	case staged && hasMedia && hasTools:
		return BridgeReadPolicyStagedMediaWithTools
	case staged && hasMedia:
		return BridgeReadPolicyStagedMedia
	case staged && hasTools:
		return BridgeReadPolicyStagedWithTools
	case staged:
		return BridgeReadPolicyStaged
	case hasMedia && hasTools:
		return BridgeReadPolicyMediaWithTools
	case hasMedia:
		return BridgeReadPolicyMedia
	case hasTools:
		return BridgeReadPolicyWithTools
	default:
		return BridgeReadPolicy
	}
}

// HybridReadPolicy returns the bridge host-tool boundary for split system prompts.
func HybridReadPolicy(hasTools bool) string {
	return HybridReadPolicyWithSearch(hasTools, false, false)
}

// HybridReadPolicyFor returns the split system prompt boundary, permitting
// attached media reads when hasMedia is true.
func HybridReadPolicyFor(hasTools, hasMedia bool) string {
	return HybridReadPolicyWithSearch(hasTools, hasMedia, false)
}

// HybridReadPolicyWithSearch returns the split system prompt boundary, permitting
// attached media reads when hasMedia is true and agy's search_web tool when webSearch is true.
func HybridReadPolicyWithSearch(hasTools, hasMedia, webSearch bool) string {
	if webSearch {
		switch {
		case hasMedia && hasTools:
			return BridgeSearchPolicyHybridMediaWithTools
		case hasMedia:
			return BridgeSearchPolicyHybridMedia
		case hasTools:
			return BridgeSearchPolicyHybridWithTools
		default:
			return BridgeSearchPolicyHybrid
		}
	}
	switch {
	case hasMedia && hasTools:
		return BridgeReadPolicyHybridMediaWithTools
	case hasMedia:
		return BridgeReadPolicyHybridMedia
	case hasTools:
		return BridgeReadPolicyHybridWithTools
	default:
		return BridgeReadPolicyHybrid
	}
}

// WithStagedReadPolicy swaps whichever inline read or web-search policy is present
// in prompt to its staged counterpart.
func WithStagedReadPolicy(prompt string) string {
	for _, webSearch := range []bool{false, true} {
		for _, hasMedia := range []bool{false, true} {
			for _, hasTools := range []bool{false, true} {
				inline := ReadPolicyWithSearch(false, hasTools, hasMedia, webSearch)
				if strings.Contains(prompt, inline) {
					return strings.Replace(prompt, inline, ReadPolicyWithSearch(true, hasTools, hasMedia, webSearch), 1)
				}
			}
		}
	}
	return prompt
}

// ApplyStagedReadPolicy swaps an inline prompt's read policy to its staged counterpart.
func ApplyStagedReadPolicy(prompt string, hasTools bool) string {
	return ApplyStagedReadPolicyFor(prompt, hasTools, false)
}

// ApplyStagedReadPolicyFor swaps an inline prompt's read policy to its staged counterpart,
// preserving media attachment and web-search guidance.
func ApplyStagedReadPolicyFor(prompt string, hasTools, hasMedia bool) string {
	if replaced := strings.Replace(prompt, ReadPolicyFor(false, hasTools, hasMedia), ReadPolicyFor(true, hasTools, hasMedia), 1); replaced != prompt {
		return replaced
	}
	return WithStagedReadPolicy(prompt)
}

func messageHasMediaBlocks(raw json.RawMessage) bool {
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
		case "input_audio", "video_url", "input_video", "file", "input_file":
			return true
		}
	}
	return false
}

// MessagesHaveMedia reports whether any message carries an audio, video, or file block.
func MessagesHaveMedia(messages []Message) bool {
	for _, msg := range messages {
		if messageHasMediaBlocks(msg.Content) {
			return true
		}
	}
	return false
}

// RequestHasMedia reports whether the request carries an audio, video, or file block.
func RequestHasMedia(req CompletionRequest) bool {
	return MessagesHaveMedia(req.Messages)
}

// BuildChatPromptWithAttachments renders the forwarded prompt and, when attachments
// is non-nil (ACP mode), encodes image/audio/video/file blocks into *attachments.
// Auxiliary print-mode builds do not keep staged media refs pinned.
func BuildChatPromptWithAttachments(req CompletionRequest, convID, workdir string, staged bool, attachments *[]media.PromptBlock) (string, error) {
	return BuildChatPromptWithAttachmentsTracked(req, convID, workdir, staged, attachments, nil)
}

// BuildChatPromptWithAttachmentsTracked renders the forwarded prompt and, when
// attachments is nil (print mode) and mediaRefs is non-nil, records staged media
// paths whose cache references remain held until the caller releases them.
func BuildChatPromptWithAttachmentsTracked(req CompletionRequest, convID, workdir string, staged bool, attachments *[]media.PromptBlock, mediaRefs *[]string) (string, error) {
	messages := req.Messages
	if convID != "" {
		// When resuming an existing conversation, only include messages after the last
		// assistant response to avoid duplicating history already stored in agy's session.
		if lastAssistantIdx := LastAssistantIndex(messages); lastAssistantIdx >= 0 && lastAssistantIdx < len(messages)-1 {
			messages = messages[lastAssistantIdx+1:]
		}
	}

	hasMedia := MessagesHaveMedia(messages)

	// For a single user message in a resumed conversation without tools or web search, pass the content directly.
	if convID != "" && len(messages) == 1 && (strings.TrimSpace(messages[0].Role) == "" || strings.EqualFold(strings.TrimSpace(messages[0].Role), "user")) && len(req.Tools) == 0 && !req.WebSearch && messages[0].ToolCallID == "" && len(messages[0].ToolCalls) == 0 {
		content, err := messageContentWithMediaRefs(messages[0].Content, workdir, attachments, mediaRefs)
		if err != nil {
			return "", pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, fmt.Sprintf("message: %v", err), http.StatusBadRequest)
		}
		if hasMedia {
			content = ReadPolicyFor(staged, false, true) + content
		}
		return content, nil
	}

	tc, err := ParseToolChoice(req.ToolChoice, req.Tools)
	if err != nil {
		return "", err
	}
	tools := req.Tools
	if tc.Mode == "none" {
		tools = nil
	}
	hasTools := len(tools) > 0
	var b strings.Builder
	if convID == "" {
		b.WriteString("You are answering a request forwarded through an OpenAI-compatible chat-completions bridge to the official Antigravity CLI.\n")
		b.WriteString("Follow the system and developer instructions in the conversation below, then answer the latest user request. Return only the assistant response.\n")
		b.WriteString(ReadPolicyWithSearch(staged, hasTools, hasMedia, req.WebSearch))
	} else if hasMedia {
		// Override an earlier turn's no-read policy so agy can read newly attached media.
		b.WriteString(ReadPolicyWithSearch(staged, hasTools, true, req.WebSearch))
	} else if req.WebSearch {
		b.WriteString(WebSearchTurnNote)
	}

	// The client-tools contract goes first: agy caps the inline prompt and truncates
	// from the tail, so a trailing instruction block is the first thing to be lost.
	if len(tools) > 0 {
		WriteToolInstruction(&b, tools)
	}

	for i, msg := range messages {
		role := strings.TrimSpace(strings.ToLower(msg.Role))
		if role == "" {
			role = "user"
		}
		content, err := messageContentWithMediaRefs(msg.Content, workdir, attachments, mediaRefs)
		if err != nil {
			return "", pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, fmt.Sprintf("message %d: %v", i+1, err), http.StatusBadRequest)
		}

		b.WriteString("--- message ")
		b.WriteString(fmt.Sprintf("%d", i+1))
		b.WriteString(" role=")
		b.WriteString(role)
		if msg.Name != "" {
			b.WriteString(" name=")
			b.WriteString(msg.Name)
		}
		callID := msg.ToolCallID
		if callID == "" && i > 0 {
			callID = precedingToolCallID(messages[:i])
		}
		if callID != "" {
			b.WriteString(" tool_call_id=")
			b.WriteString(callID)
		}
		b.WriteString(" ---\n")
		if content != "" {
			b.WriteString(content)
			if !strings.HasSuffix(content, "\n") {
				b.WriteByte('\n')
			}
		}
		writePriorToolCalls(&b, msg.ToolCalls)
	}
	if directive := ToolChoiceInstruction(tc, hasTools); directive != "" {
		b.WriteByte('\n')
		b.WriteString(directive)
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

// BuildChatPromptSplit separates bridge preamble, client tool declarations, and leading
// system/developer messages into systemPrompt (for ACP _meta.antigravity.systemPrompt.append)
// while keeping the conversation transcript and attachments in userPrompt.
func BuildChatPromptSplit(req CompletionRequest, workdir string, attachments *[]media.PromptBlock) (string, string, error) {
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

	tc, err := ParseToolChoice(req.ToolChoice, req.Tools)
	if err != nil {
		return "", "", err
	}
	tools := req.Tools
	if tc.Mode == "none" {
		tools = nil
	}
	hasTools := len(tools) > 0
	var sysB strings.Builder
	sysB.WriteString("You are answering a request forwarded through an OpenAI-compatible chat-completions bridge to the official Antigravity CLI.\n")
	sysB.WriteString("Follow the system and developer instructions below, then answer the latest user request. Return only the assistant response.\n")
	sysB.WriteString(HybridReadPolicyWithSearch(hasTools, RequestHasMedia(req), req.WebSearch))
	if hasTools {
		WriteToolInstruction(&sysB, tools)
	}
	for i, msg := range req.Messages[:splitIdx] {
		content, err := MessageContent(msg.Content, workdir, nil)
		if err != nil {
			return "", "", pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, fmt.Sprintf("message %d: %v", i+1, err), http.StatusBadRequest)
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
	directive := ToolChoiceInstruction(tc, hasTools)
	if len(remaining) == 1 && CanonRole(remaining[0].Role) == "user" && remaining[0].ToolCallID == "" && (len(remaining[0].ToolCalls) == 0 || string(remaining[0].ToolCalls) == "null" || string(remaining[0].ToolCalls) == "[]") {
		content, err := MessageContent(remaining[0].Content, workdir, attachments)
		if err != nil {
			return "", "", pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, fmt.Sprintf("message %d: %v", splitIdx+1, err), http.StatusBadRequest)
		}
		if !StartsWithSlash(content) {
			if directive != "" {
				content = strings.TrimRight(content, "\n") + "\n\n" + directive
			}
			return strings.TrimRight(sysB.String(), "\n"), content, nil
		}
		var wrapped strings.Builder
		wrapped.WriteString("--- message 1 role=user ---\n")
		wrapped.WriteString(content)
		if !strings.HasSuffix(content, "\n") {
			wrapped.WriteByte('\n')
		}
		if directive != "" {
			wrapped.WriteByte('\n')
			wrapped.WriteString(directive)
		}
		return strings.TrimRight(sysB.String(), "\n"), wrapped.String(), nil
	}

	var userB strings.Builder
	for i, msg := range remaining {
		role := strings.TrimSpace(strings.ToLower(msg.Role))
		if role == "" {
			role = "user"
		}
		content, err := MessageContent(msg.Content, workdir, attachments)
		if err != nil {
			return "", "", pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, fmt.Sprintf("message %d: %v", splitIdx+i+1, err), http.StatusBadRequest)
		}
		userB.WriteString("--- message ")
		userB.WriteString(fmt.Sprintf("%d", i+1))
		userB.WriteString(" role=")
		userB.WriteString(role)
		if msg.Name != "" {
			userB.WriteString(" name=")
			userB.WriteString(msg.Name)
		}
		callID := msg.ToolCallID
		if callID == "" && i > 0 {
			callID = precedingToolCallID(remaining[:i])
		}
		if callID != "" {
			userB.WriteString(" tool_call_id=")
			userB.WriteString(callID)
		}
		userB.WriteString(" ---\n")
		if content != "" {
			userB.WriteString(content)
			if !strings.HasSuffix(content, "\n") {
				userB.WriteByte('\n')
			}
		}
		writePriorToolCalls(&userB, msg.ToolCalls)
	}
	if directive != "" {
		userB.WriteByte('\n')
		userB.WriteString(directive)
	}
	return strings.TrimRight(sysB.String(), "\n"), userB.String(), nil
}

// precedingToolCallID resolves the id an id-less tool message answers: the
// synthetic or declared id of the most recent prior tool call, in order.
// Tool results arrive one per call in turn order, so the k-th id-less tool
// message answers the k-th call of the preceding assistant turn.
func precedingToolCallID(prior []Message) string {
	toolOrdinal := 0
	for _, m := range prior {
		if CanonRole(m.Role) == "tool" && strings.TrimSpace(m.ToolCallID) == "" {
			toolOrdinal++
		}
	}
	for i := len(prior) - 1; i >= 0; i-- {
		m := prior[i]
		if CanonRole(m.Role) != "assistant" || len(m.ToolCalls) == 0 {
			continue
		}
		var calls []ToolCall
		if json.Unmarshal(m.ToolCalls, &calls) != nil {
			return ""
		}
		if toolOrdinal < len(calls) {
			return priorToolCallID(calls[toolOrdinal], toolOrdinal)
		}
		return ""
	}
	return ""
}

func BuildFollowUpPrompt(messages []Message, hasTools bool, workdir string, attachments *[]media.PromptBlock) (string, error) {
	return BuildFollowUpPromptWithChoice(messages, hasTools, workdir, attachments, ToolChoiceDirective{})
}

func BuildFollowUpPromptWithChoice(messages []Message, hasTools bool, workdir string, attachments *[]media.PromptBlock, tc ToolChoiceDirective) (string, error) {
	return BuildFollowUpPromptWithSearch(messages, hasTools, false, workdir, attachments, tc)
}

func BuildFollowUpPromptWithSearch(messages []Message, hasTools, webSearch bool, workdir string, attachments *[]media.PromptBlock, tc ToolChoiceDirective) (string, error) {
	directive := ToolChoiceInstruction(tc, hasTools)
	allowToolsThisTurn := hasTools && tc.Mode != "none"
	hasMedia := MessagesHaveMedia(messages)
	if !hasTools && directive == "" && len(messages) == 1 && CanonRole(messages[0].Role) == "user" {
		content, err := MessageContent(messages[0].Content, workdir, attachments)
		if err != nil {
			return "", err
		}
		if hasMedia {
			content = ReadPolicyWithSearch(false, false, true, webSearch) + content
		}
		// Never pass a bare "/" message to agy acp, which has no --disable-slash-commands flag.
		if !StartsWithSlash(content) {
			return content, nil
		}
	}
	var b strings.Builder
	if hasMedia {
		b.WriteString(ReadPolicyWithSearch(false, allowToolsThisTurn, true, webSearch))
	}
	for i, msg := range messages {
		content, err := MessageContent(msg.Content, workdir, attachments)
		if err != nil {
			return "", fmt.Errorf("message %d: %w", i+1, err)
		}
		b.WriteString("--- message role=" + CanonRole(msg.Role))
		if msg.Name != "" {
			b.WriteString(" name=" + msg.Name)
		}
		callID := msg.ToolCallID
		if callID == "" && i > 0 {
			callID = precedingToolCallID(messages[:i])
		}
		if callID != "" {
			b.WriteString(" tool_call_id=" + callID)
		}
		b.WriteString(" ---\n")
		if content != "" {
			b.WriteString(strings.TrimRight(content, "\n") + "\n")
		}
		writePriorToolCalls(&b, msg.ToolCalls)
	}
	if allowToolsThisTurn {
		b.WriteString("\n[The client-side tools listed earlier in this conversation are still available. To call one, reply ONLY with a <function_calls> block as instructed earlier.]\n")
	}
	if directive != "" {
		if !allowToolsThisTurn {
			b.WriteByte('\n')
		}
		b.WriteString(directive)
	}
	return b.String(), nil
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

func MessageContent(raw json.RawMessage, workdir string, attachments *[]media.PromptBlock) (string, error) {
	return messageContentWithMediaRefs(raw, workdir, attachments, nil)
}

func messageContentWithMediaRefs(raw json.RawMessage, workdir string, attachments *[]media.PromptBlock, mediaRefs *[]string) (string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", nil
	}

	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s, nil
	}

	var blocks []map[string]any
	if err := json.Unmarshal(raw, &blocks); err != nil {
		media.ReleaseAndClearAttachments(attachments)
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
					imgBlock, err := media.ImageBlock(imgURL)
					if err != nil {
						media.ReleaseAndClearAttachments(attachments)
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
				mention, label, err := media.PrintMediaMention(block, workdir, mediaRefs)
				if err != nil {
					return "", fmt.Errorf("staging %s attachment: %w", kind, err)
				}
				parts = append(parts, fmt.Sprintf("[Attached %s]\n%s", label, mention))
				continue
			}
			requestKeep := map[string]bool{}
			for _, p := range media.PathsFromBlocks(*attachments) {
				requestKeep[p] = true
			}
			link, label, err := media.MediaBlock(block, workdir, requestKeep)
			if err != nil {
				media.ReleaseAndClearAttachments(attachments)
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
