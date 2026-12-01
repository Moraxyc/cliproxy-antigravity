package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"
)

const (
	acpImageMaxBytes     = 20 << 20
	acpImageFetchTimeout = 30 * time.Second
	acpDiscoverTimeout   = 20 * time.Second
	acpMaxRedirects      = 5
)

// useACP reports whether a request runs on the resident agy. Requests carrying a
// conversation_id stay on print mode so conversations.go handles native resumes and handoffs.
func useACP(cfg pluginConfig, opts agyOptions) bool {
	return cfg.Mode == modeACP && strings.TrimSpace(opts.ConversationID) == ""
}

// remoteFetchClientOverride lets tests inject an HTTP client without bypassing SSRF tests.
var remoteFetchClientOverride *http.Client

func isDisallowedIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsInterfaceLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	// Carrier-grade NAT (100.64.0.0/10) and documentation/benchmark ranges.
	if ip4 := ip.To4(); ip4 != nil {
		if ip4[0] == 100 && ip4[1] >= 64 && ip4[1] <= 127 {
			return true
		}
		if (ip4[0] == 192 && ip4[1] == 0 && (ip4[2] == 0 || ip4[2] == 2)) ||
			(ip4[0] == 198 && (ip4[1] == 18 || ip4[1] == 19 || (ip4[1] == 51 && ip4[2] == 100))) ||
			(ip4[0] == 203 && ip4[1] == 0 && ip4[2] == 113) {
			return true
		}
	}
	return false
}

func validateRemoteURL(rawURL string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return nil, fmt.Errorf("invalid attachment URL: %w", err)
	}
	if u.Scheme != "https" {
		return nil, fmt.Errorf("unsupported attachment URL scheme %q", u.Scheme)
	}
	if u.User != nil {
		return nil, fmt.Errorf("attachment URLs with embedded credentials are not allowed")
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" {
		return nil, fmt.Errorf("attachment URL has no host")
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") {
		return nil, fmt.Errorf("attachment URL host %q is not allowed", host)
	}
	if ip := net.ParseIP(host); ip != nil && isDisallowedIP(ip) {
		return nil, fmt.Errorf("attachment URL IP %s is not allowed", ip)
	}
	return u, nil
}

func newSSRFSafeHTTPClient() *http.Client {
	if remoteFetchClientOverride != nil {
		return remoteFetchClientOverride
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil {
				return nil, err
			}
			var safeIPs []net.IPAddr
			for _, ipAddr := range ips {
				if isDisallowedIP(ipAddr.IP) {
					return nil, fmt.Errorf("refusing connection to non-public IP %s", ipAddr.IP)
				}
				safeIPs = append(safeIPs, ipAddr)
			}
			if len(safeIPs) == 0 {
				return nil, fmt.Errorf("no IP addresses resolved for %s", host)
			}
			var lastErr error
			for _, ipAddr := range safeIPs {
				conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ipAddr.IP.String(), port))
				if err == nil {
					return conn, nil
				}
				lastErr = err
			}
			return nil, lastErr
		},
	}
	return &http.Client{
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= acpMaxRedirects {
				return fmt.Errorf("too many redirects")
			}
			// Never forward signed query URLs across cross-origin redirects.
			req.Header.Del("Referer")
			_, err := validateRemoteURL(req.URL.String())
			return err
		},
	}
}

func fetchRemoteAttachment(rawURL string, maxBytes int64) ([]byte, string, error) {
	if _, err := validateRemoteURL(rawURL); err != nil {
		return nil, "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), acpImageFetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, "", err
	}
	client := newSSRFSafeHTTPClient()
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("fetching attachment: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("fetching attachment: HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, "", fmt.Errorf("fetching attachment: %w", err)
	}
	if int64(len(raw)) > maxBytes {
		return nil, "", fmt.Errorf("attachment larger than %d bytes", maxBytes)
	}
	mime := strings.TrimSpace(strings.SplitN(resp.Header.Get("Content-Type"), ";", 2)[0])
	return raw, mime, nil
}

// acpImageBlock turns a data URL or public http(s) URL into an ACP image block. Local paths are
// refused: in ACP mode nothing on the CLIProxyAPI host is readable through a request.
func acpImageBlock(ref string) (acpPromptBlock, error) {
	ref = strings.TrimSpace(ref)
	switch {
	case strings.HasPrefix(ref, "data:"):
		comma := strings.IndexByte(ref, ',')
		if comma < 0 || !strings.Contains(ref[:comma], ";base64") {
			return nil, fmt.Errorf("unsupported data URL: base64 encoding is required")
		}
		mime := strings.TrimPrefix(strings.SplitN(ref[:comma], ";", 2)[0], "data:")
		data := ref[comma+1:]
		if _, err := base64.StdEncoding.DecodeString(data); err != nil {
			return nil, fmt.Errorf("invalid base64 image: %w", err)
		}
		return acpPromptBlock{"type": "image", "mimeType": nonEmpty(mime, "image/png"), "data": data}, nil
	case strings.HasPrefix(ref, "http://"), strings.HasPrefix(ref, "https://"):
		raw, mime, err := fetchRemoteAttachment(ref, acpImageMaxBytes)
		if err != nil {
			return nil, err
		}
		if !strings.HasPrefix(mime, "image/") {
			mime = http.DetectContentType(raw)
		}
		return acpPromptBlock{"type": "image", "mimeType": mime, "data": base64.StdEncoding.EncodeToString(raw)}, nil
	default:
		return nil, fmt.Errorf("only data: and https image URLs are accepted in acp mode")
	}
}

// buildACPBlocks renders the full replay prompt. stagedPath is set when the prompt went to a file.
func buildACPBlocks(chatReq chatCompletionRequest, opts agyOptions, cfg pluginConfig) (blocks []acpPromptBlock, mediaPaths []string, stagedPath string, err error) {
	blocks, _, mediaPaths, stagedPath, err = buildACPBlocksFor(chatReq, opts, cfg, false)
	return blocks, mediaPaths, stagedPath, err
}

func buildACPBlocksFor(chatReq chatCompletionRequest, opts agyOptions, cfg pluginConfig, splitSystem bool) (blocks []acpPromptBlock, systemPrompt string, mediaPaths []string, stagedPath string, err error) {
	var attachments []acpPromptBlock
	var prompt string
	toolFormat := effectiveToolCallFormat(cfg)
	if splitSystem {
		systemPrompt, prompt, err = buildChatPromptSplitFor(chatReq, cfg.Workdir, &attachments, toolFormat)
		if err == nil && systemPrompt != "" {
			systemPrompt = cfg.sanitizeSystemPrompt(systemPrompt)
		}
	} else {
		prompt, err = buildChatPromptWithAttachmentsFor(chatReq, opts.ConversationID, cfg.Workdir, false, &attachments, toolFormat)
	}
	if err != nil {
		return nil, "", nil, "", err
	}
	text := prompt
	if cfg.MaxPromptBytes > 0 && len(prompt) > cfg.MaxPromptBytes {
		staged := sanitizeStagedPrompt(prompt)
		if !splitSystem {
			staged = sanitizeStagedPrompt(strings.Replace(prompt, bridgeReadPolicy, bridgeReadPolicyStaged, 1))
		}
		stagedPath, err = stageACPPrompt(cfg, opts, staged, len(chatReq.Messages), len(chatReq.Tools))
		if err != nil {
			releaseMediaRefs(mediaPathsFromBlocks(attachments))
			return nil, "", nil, "", err
		}
		if splitSystem {
			text = fileHandoffPromptSystemSplitFor(stagedPath, len(staged), len(chatReq.Tools) > 0, toolFormat)
		} else {
			text = fileHandoffPromptForFormat(stagedPath, len(staged), len(chatReq.Tools) > 0, toolFormat)
		}
	}
	blocks = []acpPromptBlock{{"type": "text", "text": text}}
	return append(blocks, attachments...), systemPrompt, mediaPathsFromBlocks(attachments), stagedPath, nil
}

// stageACPPrompt writes an oversized prompt for agy to read, or returns 413 so the client compacts
// when max_prompt_action is error or the file cannot be written.
func stageACPPrompt(cfg pluginConfig, opts agyOptions, prompt string, msgCount, toolCount int) (string, error) {
	if cfg.MaxPromptAction != promptActionError {
		path, err := writeACPStagedPrompt(cfg, prompt)
		if err == nil {
			log.Printf("cliproxy-antigravity: staged oversized acp prompt (%d bytes > max_prompt_bytes=%d, messages=%d, tools=%d, model=%s)", len(prompt), cfg.MaxPromptBytes, msgCount, toolCount, opts.NativeModel)
			return path, nil
		}
		log.Printf("cliproxy-antigravity: cannot stage oversized acp prompt: %v", err)
	}
	log.Printf("cliproxy-antigravity: rejecting oversized acp prompt (%d bytes > max_prompt_bytes=%d, messages=%d, tools=%d, model=%s)", len(prompt), cfg.MaxPromptBytes, msgCount, toolCount, opts.NativeModel)
	return "", promptTooLargeErrorWithContext(len(prompt), cfg.MaxPromptBytes, msgCount, toolCount)
}

const acpWarningGuardMaxBytes = 1024

// acpStreamGuard holds the start of an ACP turn only while it could be agy's
// "⚠ <error>" step banner so quota/auth failures close the stream with an error
// before emitting any SSE chunk.
type acpStreamGuard struct {
	buf     strings.Builder
	decided bool
}

func (g *acpStreamGuard) feed(delta string) string {
	if delta == "" {
		return ""
	}
	if g.decided {
		return delta
	}
	g.buf.WriteString(delta)
	full := g.buf.String()
	trimmed := strings.TrimLeftFunc(full, unicode.IsSpace)
	if trimmed == "" {
		if len(full) > acpWarningGuardMaxBytes {
			g.decided = true
			return full
		}
		return ""
	}
	if !strings.HasPrefix(trimmed, "⚠") {
		if len(trimmed) < len("⚠") && strings.HasPrefix("⚠", trimmed) {
			return ""
		}
		g.decided = true
		return full
	}
	if len(full) > acpWarningGuardMaxBytes {
		g.decided = true
		return full
	}
	if nl := strings.IndexByte(trimmed, '\n'); nl >= 0 && strings.TrimSpace(trimmed[nl+1:]) != "" {
		g.decided = true
		return full
	}
	return ""
}

func (g *acpStreamGuard) flush() string {
	if g.decided {
		return ""
	}
	g.decided = true
	return g.buf.String()
}

func lastNonEmptyLine(s string) string {
	lines := strings.Split(s, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if trimmed := strings.TrimSpace(lines[i]); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func classifyACPBanner(banner string, strict bool) error {
	if banner == "" {
		return nil
	}
	lower := strings.ToLower(banner)
	if strings.Contains(lower, "agent execution terminated due to error") {
		return pRetryableError("agy_execution_error", banner, http.StatusBadGateway)
	}
	if strings.Contains(lower, "individual quota reached") ||
		strings.Contains(lower, "exhausted your capacity") ||
		strings.Contains(lower, "credits balance is too low") ||
		strings.Contains(lower, "authentication expired") ||
		strings.Contains(lower, " log back in") ||
		strings.Contains(lower, "resource_exhausted") {
		return classifyAgyError(errors.New(banner), "")
	}
	if strict {
		return nil
	}
	if isQuotaExhaustionMessage(banner) ||
		strings.Contains(lower, "rate limit") ||
		strings.Contains(lower, "rate_limit") ||
		strings.Contains(lower, "too many requests") ||
		strings.Contains(lower, "not authenticated") ||
		strings.Contains(lower, "unauthenticated") ||
		strings.Contains(lower, "permission denied") {
		return classifyAgyError(errors.New(banner), "")
	}
	if extractRetryAfterSeconds(banner, time.Now()) > 0 &&
		(strings.Contains(lower, "exhausted") || strings.Contains(lower, "reached") || strings.Contains(lower, "limit") || strings.Contains(lower, "unavailable") || strings.Contains(lower, "try again")) {
		return classifyAgyError(errors.New(banner), "")
	}
	return nil
}

// classifyACPWarningReply detects agy acp's inline "⚠ <error>" step banners that
// arrive as normal agent_message_chunk text followed by stopReason="end_turn".
func classifyACPWarningReply(text string) error {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return nil
	}
	if strings.HasPrefix(trimmed, "⚠") {
		banner := strings.TrimSpace(strings.TrimPrefix(trimmed, "⚠"))
		if banner == "" {
			return nil
		}
		if strings.ContainsAny(banner, "\r\n") {
			if len(banner) > acpWarningGuardMaxBytes {
				return nil
			}
			return classifyACPBanner(banner, true)
		}
		return classifyACPBanner(banner, false)
	}
	lastLine := lastNonEmptyLine(trimmed)
	if strings.HasPrefix(lastLine, "⚠") {
		banner := strings.TrimSpace(strings.TrimPrefix(lastLine, "⚠"))
		return classifyACPBanner(banner, true)
	}
	return nil
}

func executeNonStreamACP(req rpcExecutorRequest, cfg pluginConfig, opts agyOptions) (agyResult, error) {
	plan, err := planACP(req, opts, cfg)
	if err != nil {
		return agyResult{}, err
	}
	defer plan.release()

	result, conv, err := runACP(context.Background(), cfg, opts, plan, nil, nil, nil, nil)
	if err != nil {
		return agyResult{}, err
	}
	if acpErr := classifyACPWarningReply(result.Response); acpErr != nil {
		if conv != nil {
			safeGo("closeConv", func() { conv.client.closeSession(conv.sessionID) })
		}
		return agyResult{}, acpErr
	}
	declared := declaredToolNames(req.Payload)
	toolCalls, isToolCall := extractToolCallsWithSchemas(result.Response, len(declared) > 0, declared, declaredToolSchemas(req.Payload))
	toolCalls = normalizeToolCalls(toolCalls, declared)
	plan.retainConv(conv, result.Response, toolCalls, isToolCall)
	return result, nil
}

// executeStreamACP mirrors executeStream's SSE framing, fed by ACP agent_message_chunk updates.
func executeStreamACP(req rpcExecutorRequest, cfg pluginConfig, opts agyOptions) {
	streamID := req.StreamID
	plan, err := planACP(req, opts, cfg)
	if err != nil {
		closePluginStream(streamID, err)
		return
	}
	defer plan.release()

	out := newChatStream(req, "")
	defer out.stopKeepalive()
	keepaliveInterval := streamKeepaliveInterval(cfg)
	guard := &acpStreamGuard{}
	filter := newToolStreamFilter(opts.HasTools)
	onDelta := func(delta string) error {
		if ready := guard.feed(delta); ready != "" {
			if pending := filter.feed(ready); pending != "" {
				return out.emit(map[string]any{"content": pending}, nil, nil)
			}
		}
		return nil
	}
	onThought := func(thought string) error {
		return out.emit(map[string]any{"reasoning_content": thought}, nil, nil)
	}

	acpCtx, acpCancel := context.WithCancel(context.Background())
	defer acpCancel()
	result, conv, err := runACP(
		acpCtx,
		cfg,
		opts,
		plan,
		onDelta,
		onThought,
		func() { out.startKeepalive(keepaliveInterval, func(error) { acpCancel() }) },
		func() bool { return !out.hasSent() },
	)
	out.stopKeepalive()
	if kErr := out.keepaliveFailure(); kErr != nil {
		if conv != nil {
			safeGo("closeConv", func() { conv.client.closeSession(conv.sessionID) })
		}
		out.closeError(kErr)
		return
	}
	if err == errACPClientGone {
		return
	}
	if err != nil {
		out.closeError(handleExecutionError(cfg, opts.NativeModel, err))
		return
	}

	fullResponse := result.Response
	if fullResponse == "" {
		if filter.len() > 0 {
			fullResponse = filter.text()
		} else {
			fullResponse = guard.buf.String()
		}
	}
	if acpErr := classifyACPWarningReply(fullResponse); acpErr != nil {
		if conv != nil {
			safeGo("closeConv", func() { conv.client.closeSession(conv.sessionID) })
		}
		out.closeError(handleExecutionError(cfg, opts.NativeModel, acpErr))
		return
	}
	declared := declaredToolNames(req.Payload)
	toolCalls, isToolCall := extractToolCallsWithSchemas(fullResponse, opts.HasTools, declared, declaredToolSchemas(req.Payload))
	toolCalls = normalizeToolCalls(toolCalls, declared)
	isToolCall = isToolCall && opts.HasTools
	if !isToolCall && strings.TrimSpace(fullResponse) == "" {
		if conv != nil {
			safeGo("closeConv", func() { conv.client.closeSession(conv.sessionID) })
		}
		out.closeError(emptyResponseError())
		return
	}
	if rem := guard.flush(); rem != "" {
		if pending := filter.feed(rem); pending != "" && !isToolCall {
			if err := out.emit(map[string]any{"content": pending}, nil, nil); err != nil {
				out.closeError(err)
				return
			}
		}
	}
	var retainedContent string
	if isToolCall {
		retainedContent = filter.emittedText()
	}
	plan.retainConvWithContent(conv, fullResponse, retainedContent, toolCalls, isToolCall)
	if isToolCall {
		if err := out.emit(map[string]any{"tool_calls": toolCalls}, nil, nil); err != nil {
			out.closeError(err)
			return
		}
		finish := "tool_calls"
		if err := out.emit(map[string]any{}, &finish, nil); err != nil {
			out.closeError(err)
			return
		}
		if streamWantsUsage(req) {
			if err := out.emit(map[string]any{}, nil, openAIUsage(result.Usage)); err != nil {
				out.closeError(err)
				return
			}
		}
		out.finish()
		return
	}

	if tail := filter.tail(); tail != "" {
		if err := out.emit(map[string]any{"content": tail}, nil, nil); err != nil {
			out.closeError(err)
			return
		}
	}
	finish := "stop"
	if err := out.emit(map[string]any{}, &finish, nil); err != nil {
		out.closeError(err)
		return
	}
	if streamWantsUsage(req) {
		if err := out.emit(map[string]any{}, nil, openAIUsage(result.Usage)); err != nil {
			out.closeError(err)
			return
		}
	}
	out.finish()
}

// discoverModelsACP lists the models of cfg's account from its resident agy.
func discoverModelsACP(cfg pluginConfig) ([]modelInfo, map[string]string, error) {
	if err := beginACPWork(); err != nil {
		return nil, nil, err
	}
	defer endACPWork()

	c := livePooledACP(cfg)
	switch {
	case c != nil:
	case cfg.AccountHome != "" || processHomeServesRequests():
		var err error
		if c, err = acquireACP(cfg); err != nil {
			return nil, nil, err
		}
	default:
		temp, err := startACP(cfg, "discovery", true)
		if err != nil {
			return nil, nil, err
		}
		defer func() {
			untrackTempACP(temp)
			temp.shutdown(errors.New("discovery finished"))
		}()
		c = temp
	}
	c.busy.Add(1)
	defer c.busy.Add(-1)
	ctx, cancel := context.WithTimeout(context.Background(), acpDiscoverTimeout)
	defer cancel()
	cwd := resolveSessionWorkdir(cfg.Workdir)
	set, err := c.listModels(ctx, cwd)
	if err != nil {
		return nil, nil, err
	}
	var models []modelInfo
	mapping := map[string]string{}
	seen := map[string]bool{}
	add := func(o acpModelOption, description string) {
		id := "agy/" + o.ID
		if seen[id] {
			return
		}
		seen[id] = true
		label := nonEmpty(o.Name, humanizeModelName(o.ID))
		models = append(models, modelInfo{
			ID:                         id,
			Object:                     "model",
			OwnedBy:                    "google-antigravity-cli",
			DisplayName:                label,
			Name:                       id,
			Description:                description,
			SupportedGenerationMethods: []string{"chat"},
			UserDefined:                true,
		})
		mapping[id] = o.ID
		mapping[label] = o.ID
	}
	for _, o := range set.Bases {
		add(o, "Discovered from the resident agy acp session with configurable reasoning effort.")
	}
	for _, o := range set.Variants {
		add(o, "Discovered from the resident agy acp session.")
	}
	if len(models) == 0 {
		return nil, nil, fmt.Errorf("agy acp reported no models")
	}
	return models, mapping, nil
}

func processHomeServesRequests() bool {
	homes, _ := enabledAgyHomes(currentAuthDir())
	for _, home := range homes {
		if home == "" {
			return true
		}
	}
	return false
}

// safeGo runs fn on a goroutine that can never take the CLIProxyAPI process down with a panic.
func safeGo(name string, fn func()) {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("cliproxy-antigravity: %s panic: %v", name, r)
			}
		}()
		fn()
	}()
}
