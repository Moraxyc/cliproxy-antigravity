package acp

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"
	"unicode"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agy"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/media"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/openai"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

func init() {
	agy.SetACPDiscoverer(DiscoverModels)
}

const acpDiscoverTimeout = 20 * time.Second

// UseACP reports whether a request runs on the resident agy. Requests carrying a
// conversation_id stay on print mode so conversation routing handles native resumes and handoffs.
func UseACP(cfg config.Config, opts agy.Options) bool {
	return cfg.Mode == config.ModeACP && strings.TrimSpace(opts.ConversationID) == ""
}

// BuildBlocks renders the full replay prompt. stagedPath is set when the prompt went to a file.
func BuildBlocks(chatReq openai.CompletionRequest, opts agy.Options, cfg config.Config) (blocks []media.PromptBlock, mediaPaths []string, stagedPath string, err error) {
	blocks, _, mediaPaths, stagedPath, err = BuildBlocksFor(chatReq, opts, cfg, false)
	return blocks, mediaPaths, stagedPath, err
}

func BuildBlocksFor(chatReq openai.CompletionRequest, opts agy.Options, cfg config.Config, splitSystem bool) (blocks []media.PromptBlock, systemPrompt string, mediaPaths []string, stagedPath string, err error) {
	var attachments []media.PromptBlock
	var prompt string
	toolFormat := config.EffectiveToolCallFormat(cfg)
	if splitSystem {
		systemPrompt, prompt, err = openai.BuildChatPromptSplitFor(chatReq, cfg.Workdir, &attachments, toolFormat)
		if err == nil && systemPrompt != "" {
			systemPrompt = cfg.SanitizeSystemPrompt(systemPrompt)
		}
	} else {
		prompt, err = openai.BuildChatPromptWithAttachmentsFor(chatReq, opts.ConversationID, cfg.Workdir, false, &attachments, toolFormat)
	}
	if err != nil {
		return nil, "", nil, "", err
	}
	text := prompt
	if cfg.MaxPromptBytes > 0 && len(prompt) > cfg.MaxPromptBytes {
		staged := openai.SanitizeStagedPrompt(prompt)
		if !splitSystem {
			staged = openai.SanitizeStagedPrompt(strings.Replace(prompt, openai.BridgeReadPolicy, openai.BridgeReadPolicyStaged, 1))
		}
		stagedPath, err = StagePrompt(cfg, opts, staged, len(chatReq.Messages), len(chatReq.Tools))
		if err != nil {
			media.ReleaseRefs(media.PathsFromBlocks(attachments))
			return nil, "", nil, "", err
		}
		if splitSystem {
			text = openai.FileHandoffPromptSystemSplitFor(stagedPath, len(staged), len(chatReq.Tools) > 0, toolFormat)
		} else {
			text = openai.FileHandoffPromptForFormat(stagedPath, len(staged), len(chatReq.Tools) > 0, toolFormat)
		}
	}
	blocks = []media.PromptBlock{{"type": "text", "text": text}}
	return append(blocks, attachments...), systemPrompt, media.PathsFromBlocks(attachments), stagedPath, nil
}

// StagePrompt writes an oversized prompt for agy to read, or returns 413 so the client compacts
// when max_prompt_action is error or the file cannot be written.
func StagePrompt(cfg config.Config, opts agy.Options, prompt string, msgCount, toolCount int) (string, error) {
	if cfg.MaxPromptAction != config.PromptActionError {
		path, err := WriteStagedPrompt(cfg, prompt)
		if err == nil {
			log.Printf("cliproxy-antigravity: staged oversized acp prompt (%d bytes > max_prompt_bytes=%d, messages=%d, tools=%d, model=%s)", len(prompt), cfg.MaxPromptBytes, msgCount, toolCount, opts.NativeModel)
			return path, nil
		}
		log.Printf("cliproxy-antigravity: cannot stage oversized acp prompt: %v", err)
	}
	log.Printf("cliproxy-antigravity: rejecting oversized acp prompt (%d bytes > max_prompt_bytes=%d, messages=%d, tools=%d, model=%s)", len(prompt), cfg.MaxPromptBytes, msgCount, toolCount, opts.NativeModel)
	return "", openai.PromptTooLargeErrorWithContext(len(prompt), cfg.MaxPromptBytes, msgCount, toolCount)
}

const acpWarningGuardMaxBytes = 1024

// StreamGuard holds the start of an ACP turn only while it could be agy's
// "⚠ <error>" step banner so quota/auth failures close the stream with an error
// before emitting any SSE chunk.
type StreamGuard struct {
	buf     strings.Builder
	decided bool
}

func (g *StreamGuard) Feed(delta string) string {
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

func (g *StreamGuard) Flush() string {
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
		return pluginabi.NewRetryableError("agy_execution_error", banner, http.StatusBadGateway)
	}
	if strings.Contains(lower, "individual quota reached") ||
		strings.Contains(lower, "exhausted your capacity") ||
		strings.Contains(lower, "credits balance is too low") ||
		strings.Contains(lower, "authentication expired") ||
		strings.Contains(lower, " log back in") ||
		strings.Contains(lower, "resource_exhausted") {
		return agy.ClassifyError(errors.New(banner), "")
	}
	if strict {
		return nil
	}
	if agy.IsQuotaExhaustionMessage(banner) ||
		strings.Contains(lower, "rate limit") ||
		strings.Contains(lower, "rate_limit") ||
		strings.Contains(lower, "too many requests") ||
		strings.Contains(lower, "not authenticated") ||
		strings.Contains(lower, "unauthenticated") ||
		strings.Contains(lower, "permission denied") {
		return agy.ClassifyError(errors.New(banner), "")
	}
	if agy.ExtractRetryAfterSeconds(banner, time.Now()) > 0 &&
		(strings.Contains(lower, "exhausted") || strings.Contains(lower, "reached") || strings.Contains(lower, "limit") || strings.Contains(lower, "unavailable") || strings.Contains(lower, "try again")) {
		return agy.ClassifyError(errors.New(banner), "")
	}
	return nil
}

// ClassifyWarningReply detects agy acp's inline "⚠ <error>" step banners that
// arrive as normal agent_message_chunk text followed by stopReason="end_turn".
func ClassifyWarningReply(text string) error {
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

func ExecuteNonStream(req pluginabi.ExecutorRequest, cfg config.Config, opts agy.Options) (agy.Result, error) {
	plan, err := PlanRequest(req, opts, cfg)
	if err != nil {
		return agy.Result{}, err
	}
	defer plan.Release()

	result, conv, err := Run(context.Background(), cfg, opts, plan, nil, nil, nil, nil)
	if err != nil {
		return agy.Result{}, err
	}
	if acpErr := ClassifyWarningReply(result.Response); acpErr != nil {
		if conv != nil {
			pluginabi.SafeGo("closeConv", func() { conv.client.closeSession(conv.sessionID) })
		}
		return agy.Result{}, acpErr
	}
	declared := openai.DeclaredToolNames(req.Payload)
	toolCalls, isToolCall := openai.ExtractToolCallsWithSchemas(result.Response, len(declared) > 0, declared, openai.DeclaredToolSchemas(req.Payload))
	toolCalls = openai.NormalizeToolCalls(toolCalls, declared)
	plan.retainConv(conv, result.Response, toolCalls, isToolCall)
	return result, nil
}

// ExecuteStream mirrors executeStream's SSE framing, fed by ACP agent_message_chunk updates.
func ExecuteStream(req pluginabi.ExecutorRequest, cfg config.Config, opts agy.Options) {
	streamID := req.StreamID
	plan, err := PlanRequest(req, opts, cfg)
	if err != nil {
		openai.StreamClose(streamID, err)
		return
	}
	defer plan.Release()

	out := openai.NewChatStream(req, "")
	defer out.StopKeepalive()
	keepaliveInterval := config.StreamKeepaliveInterval(cfg)
	guard := &StreamGuard{}
	filter := openai.NewToolStreamFilter(opts.HasTools)
	onDelta := func(delta string) error {
		if ready := guard.Feed(delta); ready != "" {
			if pending := filter.Feed(ready); pending != "" {
				return out.Emit(map[string]any{"content": pending}, nil, nil)
			}
		}
		return nil
	}
	onThought := func(thought string) error {
		return out.Emit(map[string]any{"reasoning_content": thought}, nil, nil)
	}

	acpCtx, acpCancel := context.WithCancel(context.Background())
	defer acpCancel()
	result, conv, err := Run(
		acpCtx,
		cfg,
		opts,
		plan,
		onDelta,
		onThought,
		func() { out.StartKeepalive(keepaliveInterval, func(error) { acpCancel() }) },
		func() bool { return !out.HasSent() },
	)
	out.StopKeepalive()
	if kErr := out.KeepaliveFailure(); kErr != nil {
		if conv != nil {
			pluginabi.SafeGo("closeConv", func() { conv.client.closeSession(conv.sessionID) })
		}
		out.CloseError(kErr)
		return
	}
	if err == ErrClientGone {
		return
	}
	if err != nil {
		out.CloseError(agy.HandleExecutionError(cfg, opts.NativeModel, err))
		return
	}

	fullResponse := result.Response
	if fullResponse == "" {
		if filter.Len() > 0 {
			fullResponse = filter.Text()
		} else {
			fullResponse = guard.buf.String()
		}
	}
	if acpErr := ClassifyWarningReply(fullResponse); acpErr != nil {
		if conv != nil {
			pluginabi.SafeGo("closeConv", func() { conv.client.closeSession(conv.sessionID) })
		}
		out.CloseError(agy.HandleExecutionError(cfg, opts.NativeModel, acpErr))
		return
	}
	declared := openai.DeclaredToolNames(req.Payload)
	toolCalls, isToolCall := openai.ExtractToolCallsWithSchemas(fullResponse, opts.HasTools, declared, openai.DeclaredToolSchemas(req.Payload))
	toolCalls = openai.NormalizeToolCalls(toolCalls, declared)
	isToolCall = isToolCall && opts.HasTools
	if !isToolCall && strings.TrimSpace(fullResponse) == "" {
		if conv != nil {
			pluginabi.SafeGo("closeConv", func() { conv.client.closeSession(conv.sessionID) })
		}
		out.CloseError(openai.EmptyResponseError())
		return
	}
	if rem := guard.Flush(); rem != "" {
		if pending := filter.Feed(rem); pending != "" && !isToolCall {
			if err := out.Emit(map[string]any{"content": pending}, nil, nil); err != nil {
				out.CloseError(err)
				return
			}
		}
	}
	var retainedContent string
	if isToolCall {
		retainedContent = filter.EmittedText()
	}
	plan.retainConvWithContent(conv, fullResponse, retainedContent, toolCalls, isToolCall)
	if isToolCall {
		if err := out.Emit(map[string]any{"tool_calls": toolCalls}, nil, nil); err != nil {
			out.CloseError(err)
			return
		}
		finish := "tool_calls"
		if err := out.Emit(map[string]any{}, &finish, nil); err != nil {
			out.CloseError(err)
			return
		}
		if openai.StreamWantsUsage(req) {
			if err := out.Emit(map[string]any{}, nil, openai.OpenAIUsage(result.Usage)); err != nil {
				out.CloseError(err)
				return
			}
		}
		out.Finish()
		return
	}

	if tail := filter.Tail(); tail != "" {
		if err := out.Emit(map[string]any{"content": tail}, nil, nil); err != nil {
			out.CloseError(err)
			return
		}
	}
	finish := "stop"
	if err := out.Emit(map[string]any{}, &finish, nil); err != nil {
		out.CloseError(err)
		return
	}
	if openai.StreamWantsUsage(req) {
		if err := out.Emit(map[string]any{}, nil, openai.OpenAIUsage(result.Usage)); err != nil {
			out.CloseError(err)
			return
		}
	}
	out.Finish()
}

// DiscoverModels lists the models of cfg's account from its resident agy.
func DiscoverModels(cfg config.Config) ([]pluginabi.ModelInfo, map[string]string, error) {
	if err := BeginWork(); err != nil {
		return nil, nil, err
	}
	defer EndWork()

	c := livePooled(cfg)
	switch {
	case c != nil:
	case cfg.AccountHome != "" || processHomeServesRequests():
		var err error
		if c, err = Acquire(cfg); err != nil {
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
	cwd := ResolveSessionWorkdir(cfg.Workdir)
	set, err := c.listModels(ctx, cwd)
	if err != nil {
		return nil, nil, err
	}
	var models []pluginabi.ModelInfo
	mapping := map[string]string{}
	seen := map[string]bool{}
	add := func(o acpModelOption, description string) {
		id := "agy/" + o.ID
		if seen[id] {
			return
		}
		seen[id] = true
		label := agy.NonEmpty(o.Name, agy.HumanizeModelName(o.ID))
		models = append(models, pluginabi.ModelInfo{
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
	homes, _ := agy.EnabledAgyHomes(agy.CurrentAuthDir())
	for _, home := range homes {
		if home == "" {
			return true
		}
	}
	return false
}
