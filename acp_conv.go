package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
)

// Session reuse: Antigravity only hits its prompt cache inside one session, so a finished turn stays
// open under a fingerprint of the transcript the client will resend and the next turn continues it.

const (
	acpConvIdleTTL = 30 * time.Minute
	acpConvMax     = 256
)

type acpConv struct {
	client    *acpClient
	sessionID string
	lastUsed  time.Time
}

var acpConvs = struct {
	sync.Mutex
	m map[string]*acpConv
}{m: map[string]*acpConv{}}

// takeConv removes the conversation stored under key, so two requests never share a live turn.
func takeConv(key string) *acpConv {
	acpConvs.Lock()
	c := acpConvs.m[key]
	delete(acpConvs.m, key)
	acpConvs.Unlock()
	if c == nil || !c.client.alive() {
		return nil
	}
	return c
}

func putConv(key string, c *acpConv) {
	c.lastUsed = time.Now()
	var evict []*acpConv
	acpConvs.Lock()
	if old := acpConvs.m[key]; old != nil && old != c {
		evict = append(evict, old)
	}
	acpConvs.m[key] = c
	for k, v := range acpConvs.m {
		if v != c && (time.Since(v.lastUsed) > acpConvIdleTTL || !v.client.alive()) {
			evict = append(evict, v)
			delete(acpConvs.m, k)
		}
	}
	for len(acpConvs.m) > acpConvMax {
		oldestKey := ""
		var oldest *acpConv
		for k, v := range acpConvs.m {
			if oldest == nil || v.lastUsed.Before(oldest.lastUsed) {
				oldestKey, oldest = k, v
			}
		}
		delete(acpConvs.m, oldestKey)
		evict = append(evict, oldest)
	}
	acpConvs.Unlock()
	for _, v := range evict {
		v := v
		safeGo("closeConv", func() { v.client.closeSession(v.sessionID) })
	}
}

// restoreConv puts an unused conversation back unless a newer entry already replaced key.
func restoreConv(key string, c *acpConv) {
	if c == nil || !c.client.alive() {
		return
	}
	closeUnused := false
	acpConvs.Lock()
	if existing := acpConvs.m[key]; existing == nil {
		c.lastUsed = time.Now()
		acpConvs.m[key] = c
	} else if existing != c {
		closeUnused = true
	}
	acpConvs.Unlock()
	if closeUnused {
		safeGo("closeConv", func() { c.client.closeSession(c.sessionID) })
	}
}

func dropAllConvs() {
	acpConvs.Lock()
	acpConvs.m = map[string]*acpConv{}
	acpConvs.Unlock()
}

// acpPlan carries the prompts for a request: when a stored session matches the history, only
// follow is built up front so historical attachment URLs are only fetched on a cache miss/replay.
type acpPlan struct {
	full         []acpPromptBlock
	systemPrompt string
	fullMode     int // 0=unset, 1=inline, 2=split
	fullMedia    []string
	fullStaged   string
	follow       []acpPromptBlock
	reuse        *acpConv
	// resumeID names a saved agy session to continue with session/resume when no live one matched.
	resumeID    string
	stagedPaths []string
	scope       string
	tools       []json.RawMessage
	messages    []chatMessage
	chatReq     chatCompletionRequest
	opts        agyOptions
	cfg         pluginConfig
	debug       string
	mediaRefs   []string
}

func (p *acpPlan) clearFullArtifacts() {
	if len(p.fullMedia) > 0 {
		releaseMediaRefs(p.fullMedia)
		p.fullMedia = nil
	}
	if p.fullStaged != "" {
		removeACPStagedPrompt(p.cfg, p.fullStaged)
		p.fullStaged = ""
	}
}

func (p *acpPlan) ensureFullFor(splitSystem bool) ([]acpPromptBlock, string, error) {
	want := 1
	if splitSystem {
		want = 2
	}
	if p.fullMode == want {
		return p.full, p.systemPrompt, nil
	}
	p.clearFullArtifacts()
	full, systemPrompt, paths, staged, err := buildACPBlocksFor(p.chatReq, p.opts, p.cfg, splitSystem)
	if err != nil {
		p.fullMode = 0
		p.full = nil
		p.systemPrompt = ""
		return nil, "", err
	}
	p.full = full
	p.systemPrompt = systemPrompt
	p.fullMode = want
	p.fullMedia = paths
	p.fullStaged = staged
	return p.full, p.systemPrompt, nil
}

func (p *acpPlan) ensureFull() ([]acpPromptBlock, error) {
	blocks, _, err := p.ensureFullFor(false)
	return blocks, err
}

// release frees the request's media references and staged prompt files once the turn is over.
func (p *acpPlan) release() {
	p.clearFullArtifacts()
	if len(p.mediaRefs) > 0 {
		releaseMediaRefs(p.mediaRefs)
		p.mediaRefs = nil
	}
	for _, path := range p.stagedPaths {
		removeACPStagedPrompt(p.cfg, path)
	}
	p.stagedPaths = nil
}

func convScope(cfg pluginConfig, opts agyOptions) string {
	scope := cfg.AccountHome + "\x00" + cfg.Workdir + "\x00" + opts.NativeModel + "\x00" + opts.ReasoningEffort
	if cfg.DisableSystemPromptAppend {
		scope += "\x00sys=inline"
	}
	if sk := cfg.sensitiveConfigKey(); sk != "" {
		scope += "\x00sens=" + sk
	}
	scope += "\x00tools=" + effectiveToolCallFormat(cfg)
	return scope
}

func planACP(req rpcExecutorRequest, opts agyOptions, cfg pluginConfig) (*acpPlan, error) {
	chatReq, err := decodeChatRequest(req.Payload)
	if err != nil {
		return nil, err
	}
	plan := &acpPlan{
		scope:    convScope(cfg, opts),
		tools:    chatReq.Tools,
		messages: chatReq.Messages,
		chatReq:  chatReq,
		opts:     opts,
		cfg:      cfg,
		debug:    cfg.ConvDebugFile,
	}
	last := lastAssistantIndex(chatReq.Messages)
	preferSplit := func() bool {
		if cfg.DisableSystemPromptAppend {
			return false
		}
		if c := livePooledACP(cfg); c != nil {
			return c.supportsSystemPromptAppend
		}
		return true
	}
	if last < 0 || last == len(chatReq.Messages)-1 {
		convDebug(plan.debug, map[string]any{"event": "lookup", "skip": "no assistant turn", "n": len(chatReq.Messages), "src": req.SourceFormat})
		if _, _, err := plan.ensureFullFor(preferSplit()); err != nil {
			return nil, err
		}
		return plan, nil
	}
	key := convKey(plan.scope, plan.tools, chatReq.Messages[:last+1])
	conv := takeConv(key)
	// Always take the saved entry: once this request continues the session, the old key no longer
	// describes it.
	resumeID := takeSavedACPSession(key)
	if conv != nil {
		resumeID = ""
	}
	hitSize := 0
	if conv != nil {
		hitSize = len(conv.sessionID) // rough size marker: session exists
	}
	convDebug(plan.debug, map[string]any{"event": "lookup", "key": key[:12], "hit": conv != nil, "resume": resumeID != "", "n": len(chatReq.Messages),
		"tools": len(chatReq.Tools), "scope": plan.scope, "src": req.SourceFormat, "msgs": describeMessages(chatReq.Messages[:last+1]), "cacheSize": hitSize})
	if conv != nil || resumeID != "" {
		var attachments []acpPromptBlock
		following := chatReq.Messages[last+1:]
		hasTools := len(chatReq.Tools) > 0
		toolFormat := effectiveToolCallFormat(cfg)
		text, err := buildFollowUpPromptFor(following, hasTools, cfg.Workdir, &attachments, toolFormat)
		if err == nil && cfg.MaxPromptBytes > 0 && len(text) > cfg.MaxPromptBytes {
			staged := sanitizeStagedPrompt(text)
			var path string
			if path, err = stageACPPrompt(cfg, opts, staged, len(following), len(chatReq.Tools)); err == nil {
				plan.stagedPaths = append(plan.stagedPaths, path)
				text = followUpHandoffPromptFor(path, len(staged), hasTools, toolFormat)
			} else {
				releaseMediaRefs(mediaPathsFromBlocks(attachments))
			}
		}
		if err == nil {
			plan.reuse = conv
			plan.resumeID = resumeID
			plan.follow = append([]acpPromptBlock{{"type": "text", "text": text}}, attachments...)
			plan.mediaRefs = append(plan.mediaRefs, mediaPathsFromBlocks(attachments)...)
			return plan, nil
		}
		if conv != nil {
			restoreConv(key, conv)
		} else {
			saveACPSession(key, resumeID)
		}
		return nil, err
	}
	if _, _, err := plan.ensureFullFor(preferSplit()); err != nil {
		return nil, err
	}
	return plan, nil
}

// retainConv keeps a finished turn's session for the request that will carry this reply as history.
func (p *acpPlan) retainConv(conv *acpConv, reply string, toolCalls []openAIToolCall, isToolCall bool) {
	p.retainConvWithContent(conv, reply, "", toolCalls, isToolCall)
}

func (p *acpPlan) retainConvWithContent(conv *acpConv, reply, emittedContent string, toolCalls []openAIToolCall, isToolCall bool) {
	if conv == nil {
		return
	}
	if !isToolCall && strings.TrimSpace(reply) == "" {
		safeGo("closeConv", func() { conv.client.closeSession(conv.sessionID) })
		return
	}
	assistant := chatMessage{Role: "assistant"}
	if isToolCall {
		if emittedContent != "" {
			assistant.Content, _ = json.Marshal(emittedContent)
		} else {
			assistant.Content = json.RawMessage("null")
		}
		assistant.ToolCalls, _ = json.Marshal(toolCalls)
	} else {
		assistant.Content, _ = json.Marshal(reply)
	}
	history := append(append([]chatMessage(nil), p.messages...), assistant)
	key := convKey(p.scope, p.tools, history)
	convDebug(p.debug, map[string]any{"event": "store", "key": key[:12], "n": len(history), "tools": len(p.tools),
		"scope": p.scope, "msgs": describeMessages(history)})
	putConv(key, conv)
	saveACPSession(key, conv.sessionID)
	if home := sessionHome(p.cfg.AccountHome); home != "" {
		saveACPAffinity(acpTranscriptKey(p.tools, history), home)
	}
}

// acpTranscriptKey fingerprints a conversation independent of account/model scope so the
// scheduler can softly pin follow-up turns to the account holding the warm ACP session.
func acpTranscriptKey(tools []json.RawMessage, messages []chatMessage) string {
	return convKey("", tools, messages)
}

func lastAssistantIndex(messages []chatMessage) int {
	for i := len(messages) - 1; i >= 0; i-- {
		if strings.EqualFold(strings.TrimSpace(messages[i].Role), "assistant") {
			return i
		}
	}
	return -1
}

func startsWithSlash(text string) bool {
	return strings.HasPrefix(strings.TrimLeftFunc(text, unicode.IsSpace), "/")
}

func buildFollowUpPrompt(messages []chatMessage, hasTools bool, workdir string, attachments *[]acpPromptBlock) (string, error) {
	return buildFollowUpPromptFor(messages, hasTools, workdir, attachments, toolCallFormatTag)
}

func buildFollowUpPromptFor(messages []chatMessage, hasTools bool, workdir string, attachments *[]acpPromptBlock, toolFormat string) (string, error) {
	if !hasTools && len(messages) == 1 && canonRole(messages[0].Role) == "user" {
		content, err := messageContent(messages[0].Content, workdir, attachments)
		if err != nil {
			return "", err
		}
		// Never pass a bare "/" message to agy acp, which has no --disable-slash-commands flag.
		if !startsWithSlash(content) {
			return content, nil
		}
	}
	var b strings.Builder
	for i, msg := range messages {
		content, err := messageContent(msg.Content, workdir, attachments)
		if err != nil {
			return "", fmt.Errorf("message %d: %w", i+1, err)
		}
		b.WriteString("--- message role=" + canonRole(msg.Role))
		if msg.Name != "" {
			b.WriteString(" name=" + msg.Name)
		}
		if msg.ToolCallID != "" {
			b.WriteString(" tool_call_id=" + msg.ToolCallID)
		}
		b.WriteString(" ---\n")
		if content != "" {
			b.WriteString(strings.TrimRight(content, "\n") + "\n")
		}
	}
	if hasTools {
		if toolFormat == toolCallFormatJSON {
			b.WriteString("\n[The client-side tools listed earlier in this conversation are still available. To call one, reply ONLY with a ```tool_calls JSON block (no preamble, status line, or outer wrapper fence) as instructed earlier.]\n")
		} else {
			b.WriteString("\n[The client-side tools listed earlier in this conversation are still available. To call one, reply ONLY with <tool_call name=\"...\"><arg name=\"...\">...</arg></tool_call> blocks (no markdown fence, preamble, or status line) as instructed earlier.]\n")
		}
	}
	return b.String(), nil
}

// convKey fingerprints a transcript. It ignores what proxies rewrite on the way back (tool call IDs,
// whitespace, argument key order, text-vs-block content) so a client's echo matches what was sent.
func convKey(scope string, tools []json.RawMessage, messages []chatMessage) string {
	h := sha256.New()
	write := func(s string) {
		h.Write([]byte(s))
		h.Write([]byte{0})
	}
	write(scope)
	for _, t := range tools {
		write(canonJSON(t))
	}
	write("\x1e")
	for _, m := range messages {
		write(canonRole(m.Role))
		write(canonText(m.Content))
		for _, call := range canonToolCalls(m.ToolCalls) {
			write(call)
		}
		write("\x1e")
	}
	return hex.EncodeToString(h.Sum(nil))
}

func canonRole(role string) string {
	switch r := strings.ToLower(strings.TrimSpace(role)); r {
	case "", "user":
		return "user"
	case "developer":
		return "system"
	default:
		return r
	}
}

func canonContent(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []map[string]any
	if json.Unmarshal(raw, &blocks) != nil {
		return string(raw)
	}
	var parts []string
	for _, block := range blocks {
		if text, ok := block["text"].(string); ok {
			parts = append(parts, text)
			continue
		}
		encoded, _ := json.Marshal(block)
		sum := sha256.Sum256(encoded)
		parts = append(parts, "[block "+hex.EncodeToString(sum[:8])+"]")
	}
	return strings.Join(parts, "")
}

// canonText drops all whitespace: streamed replies come back split into parts at arbitrary points,
// sometimes mid-word, so only the non-space characters are stable.
// Magic Context prefixes echoed history with "§N§ " tags (sometimes mangled as `§N">§`) that were
// never in the reply agy produced, so they are dropped before fingerprinting.
func canonText(raw json.RawMessage) string {
	return strings.Join(strings.Fields(magicContextTagRe.ReplaceAllString(canonContent(raw), "")), "")
}

var magicContextTagRe = regexp.MustCompile(`§\d+(?:">)?§`)

func canonToolCalls(raw json.RawMessage) []string {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var calls []struct {
		Function struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		} `json:"function"`
	}
	if json.Unmarshal(raw, &calls) != nil {
		return []string{canonJSON(raw)}
	}
	out := make([]string, 0, len(calls))
	for _, c := range calls {
		out = append(out, c.Function.Name+"("+canonJSON(json.RawMessage(normalizeArguments(c.Function.Arguments)))+")")
	}
	sort.Strings(out)
	return out
}

// canonJSON re-encodes JSON with sorted object keys; invalid JSON is returned trimmed.
func canonJSON(raw json.RawMessage) string {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return strings.TrimSpace(string(raw))
	}
	out, _ := json.Marshal(v)
	return string(out)
}

var convDebugMu sync.Mutex

// convDebug appends one JSON line when conv_debug_file is set; it holds message excerpts, so it is
// meant for short troubleshooting sessions only.
func convDebug(path string, event map[string]any) {
	if path == "" {
		return
	}
	event["time"] = time.Now().Format(time.RFC3339Nano)
	line, err := json.Marshal(event)
	if err != nil {
		return
	}
	convDebugMu.Lock()
	defer convDebugMu.Unlock()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(line, '\n'))
}

func describeMessages(messages []chatMessage) []map[string]any {
	out := make([]map[string]any, 0, len(messages))
	for _, m := range messages {
		text := canonText(m.Content)
		calls := strings.Join(canonToolCalls(m.ToolCalls), ";")
		sum := sha256.Sum256([]byte(canonRole(m.Role) + "\x00" + text + "\x00" + calls))
		head, tail := text, ""
		if len(text) > 80 {
			head, tail = text[:80], text[len(text)-40:]
		}
		entry := map[string]any{"role": canonRole(m.Role), "sha": hex.EncodeToString(sum[:6]), "len": len(text), "head": head}
		if tail != "" {
			entry["tail"] = tail
		}
		if calls != "" {
			if len(calls) > 160 {
				calls = calls[:160]
			}
			entry["calls"] = calls
		}
		if len(m.Content) > 0 && m.Content[0] == '[' {
			entry["blocks"] = true
		}
		out = append(out, entry)
	}
	return out
}
