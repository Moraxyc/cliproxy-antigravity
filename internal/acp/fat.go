package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agy"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/media"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/openai"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

// Extended ACP ("acp-fat") orchestration:
// - in-memory reuse + persistent disk session index (acp-sessions.json / session/resume)
// - soft account affinity (acp-affinity.json)
// - systemPrompt.append split + sensitive_* sanitization
// - oversized prompt staging under <workdir>/cpa-stage/<account>/
// - agent_thought_chunk -> reasoning_content passthrough
// - configurable tag/json tool protocol (default tag) with 20-tool cap
// - Magic Context §N§ stripping in conversation fingerprints.

// Plan carries the prompts for an acp-fat request: when a stored session matches the history,
// only follow is built up front so historical attachment URLs are only fetched on a miss/replay.
type Plan struct {
	full         []media.PromptBlock
	systemPrompt string
	fullMode     int // 0=unset, 1=inline, 2=split
	fullMedia    []string
	fullStaged   string
	follow       []media.PromptBlock
	reuse        *Conv
	// resumeID names a saved agy session to continue with session/resume when no live one matched.
	resumeID    string
	stagedPaths []string
	scope       string
	tools       []json.RawMessage
	messages    []openai.Message
	chatReq     openai.CompletionRequest
	opts        agy.Options
	cfg         config.Config
	debug       string
	mediaRefs   []string
}

// BuildBlocks renders the full replay prompt for acp-fat. stagedPath is set when the prompt went to a file.
func BuildBlocks(chatReq openai.CompletionRequest, opts agy.Options, cfg config.Config) (blocks []media.PromptBlock, mediaPaths []string, stagedPath string, err error) {
	blocks, _, mediaPaths, stagedPath, err = BuildBlocksFor(chatReq, opts, cfg, false)
	return blocks, mediaPaths, stagedPath, err
}

func BuildBlocksFor(chatReq openai.CompletionRequest, opts agy.Options, cfg config.Config, splitSystem bool) (blocks []media.PromptBlock, systemPrompt string, mediaPaths []string, stagedPath string, err error) {
	var attachments []media.PromptBlock
	var prompt string
	toolFormat := config.EffectiveToolCallFormat(cfg)
	if splitSystem {
		systemPrompt, prompt, err = openai.BuildChatPromptSplit(chatReq, cfg.Workdir, &attachments, toolFormat)
		if err == nil && systemPrompt != "" {
			systemPrompt = cfg.SanitizeSystemPrompt(systemPrompt)
		}
	} else {
		prompt, err = openai.BuildChatPromptWithAttachments(chatReq, opts.ConversationID, cfg.Workdir, false, &attachments, toolFormat)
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
			text = openai.FileHandoffPromptSystemSplit(stagedPath, len(staged), len(chatReq.Tools) > 0, toolFormat)
		} else {
			text = openai.FileHandoffPrompt(stagedPath, len(staged), len(chatReq.Tools) > 0, toolFormat)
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
	return "", openai.PromptTooLargeError(len(prompt), cfg.MaxPromptBytes, msgCount, toolCount)
}

func (p *Plan) clearFullArtifacts() {
	if len(p.fullMedia) > 0 {
		media.ReleaseRefs(p.fullMedia)
		p.fullMedia = nil
	}
	if p.fullStaged != "" {
		RemoveStagedPrompt(p.cfg, p.fullStaged)
		p.fullStaged = ""
	}
}

func (p *Plan) ensureFullFor(splitSystem bool) ([]media.PromptBlock, string, error) {
	want := 1
	if splitSystem {
		want = 2
	}
	if p.fullMode == want {
		return p.full, p.systemPrompt, nil
	}
	p.clearFullArtifacts()
	full, systemPrompt, paths, staged, err := BuildBlocksFor(p.chatReq, p.opts, p.cfg, splitSystem)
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

// Release frees the request's media references and staged prompt files once the turn is over.
func (p *Plan) Release() {
	p.clearFullArtifacts()
	if len(p.mediaRefs) > 0 {
		media.ReleaseRefs(p.mediaRefs)
		p.mediaRefs = nil
	}
	for _, path := range p.stagedPaths {
		RemoveStagedPrompt(p.cfg, path)
	}
	p.stagedPaths = nil
}

func PlanRequest(req pluginabi.ExecutorRequest, opts agy.Options, cfg config.Config) (*Plan, error) {
	chatReq, err := openai.DecodeRequest(req.Payload)
	if err != nil {
		return nil, err
	}
	plan := &Plan{
		scope:    fatConvScope(cfg, opts),
		tools:    chatReq.Tools,
		messages: chatReq.Messages,
		chatReq:  chatReq,
		opts:     opts,
		cfg:      cfg,
		debug:    cfg.ConvDebugFile,
	}
	last := openai.LastAssistantIndex(chatReq.Messages)
	preferSplit := func() bool {
		if cfg.DisableSystemPromptAppend {
			return false
		}
		if c := livePooled(cfg); c != nil {
			return c.supportsSystemPromptAppend
		}
		return true
	}
	if last < 0 || last == len(chatReq.Messages)-1 {
		convDebug(plan.debug, map[string]any{"event": "lookup", "profile": config.ModeACPFat, "skip": "no assistant turn", "n": len(chatReq.Messages), "src": req.SourceFormat})
		if _, _, err := plan.ensureFullFor(preferSplit()); err != nil {
			return nil, err
		}
		return plan, nil
	}
	key := ConvKey(plan.scope, plan.tools, chatReq.Messages[:last+1])
	conv := TakeConv(key)
	// Always take the saved entry: once this request continues the session, the old key no longer
	// describes it.
	resumeID := TakeSavedSession(key)
	if conv != nil {
		resumeID = ""
	}
	hitSize := 0
	if conv != nil {
		hitSize = len(conv.sessionID)
	}
	convDebug(plan.debug, map[string]any{
		"event": "lookup", "profile": config.ModeACPFat, "key": key[:12], "hit": conv != nil, "resume": resumeID != "",
		"n": len(chatReq.Messages), "tools": len(chatReq.Tools), "scope": plan.scope, "src": req.SourceFormat,
		"msgs": describeMessages(chatReq.Messages[:last+1], true), "cacheSize": hitSize,
	})
	if conv != nil || resumeID != "" {
		var attachments []media.PromptBlock
		following := chatReq.Messages[last+1:]
		hasTools := len(chatReq.Tools) > 0
		toolFormat := config.EffectiveToolCallFormat(cfg)
		text, err := openai.BuildFollowUpPrompt(following, hasTools, cfg.Workdir, &attachments, toolFormat)
		if err == nil && cfg.MaxPromptBytes > 0 && len(text) > cfg.MaxPromptBytes {
			staged := openai.SanitizeStagedPrompt(text)
			var path string
			if path, err = StagePrompt(cfg, opts, staged, len(following), len(chatReq.Tools)); err == nil {
				plan.stagedPaths = append(plan.stagedPaths, path)
				text = FollowUpHandoffPrompt(path, len(staged), hasTools, toolFormat)
			} else {
				media.ReleaseRefs(media.PathsFromBlocks(attachments))
			}
		}
		if err == nil {
			plan.reuse = conv
			plan.resumeID = resumeID
			plan.follow = append([]media.PromptBlock{{"type": "text", "text": text}}, attachments...)
			plan.mediaRefs = append(plan.mediaRefs, media.PathsFromBlocks(attachments)...)
			return plan, nil
		}
		if conv != nil {
			RestoreConv(key, conv)
		} else {
			SaveSession(key, resumeID)
		}
		return nil, err
	}
	if _, _, err := plan.ensureFullFor(preferSplit()); err != nil {
		return nil, err
	}
	return plan, nil
}

// retainConv keeps a finished turn's session for the request that will carry this reply as history.
func (p *Plan) retainConv(conv *Conv, reply, emittedContent string, toolCalls []openai.ToolCall, isToolCall bool) {
	if conv == nil {
		return
	}
	if !isToolCall && strings.TrimSpace(reply) == "" {
		pluginabi.SafeGo("closeConv", func() { conv.client.closeSession(conv.sessionID) })
		return
	}
	assistant := openai.Message{Role: "assistant"}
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
	history := append(append([]openai.Message(nil), p.messages...), assistant)
	key := ConvKey(p.scope, p.tools, history)
	convDebug(p.debug, map[string]any{
		"event": "store", "profile": config.ModeACPFat, "key": key[:12],
		"n": len(history), "tools": len(p.tools), "scope": p.scope, "msgs": describeMessages(history, true),
	})
	PutConv(key, conv)
	SaveSession(key, conv.sessionID)
	if home := config.SessionHome(p.cfg.AccountHome); home != "" {
		SaveAffinity(TranscriptKey(p.tools, history), home)
	}
}

// Run executes one acp-fat prompt on the resident agy for cfg's account. onDelta and onThought,
// when set, receive assistant text and thinking deltas as they stream; returning an error from
// either cancels the ACP turn.
func Run(parentCtx context.Context, cfg config.Config, opts agy.Options, plan *Plan, onDelta, onThought func(string) error, onPromptStart func(), canRetry func() bool) (agy.Result, *Conv, error) {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	ctx, cancel := context.WithTimeout(parentCtx, agy.CommandTimeout(cfg))
	defer cancel()

	emitted := false
	wrappedDelta := func(text string) error {
		emitted = true
		if onDelta == nil {
			return nil
		}
		return onDelta(text)
	}
	var wrappedThought func(string) error
	if onThought != nil {
		wrappedThought = func(text string) error {
			emitted = true
			return onThought(text)
		}
	}
	result, conv, err, retryable := runFatOnce(ctx, cfg, opts, plan, wrappedDelta, wrappedThought, onPromptStart, plan.reuse, plan.resumeID)
	// A reused session that is gone (agy restarted, session evicted) or a saved one that cannot be
	// resumed is replayed in full, as is a fresh session whose resident died; all only before any
	// chunk reached the client.
	continued := plan.reuse != nil || plan.resumeID != ""
	if err != nil && !emitted && (canRetry == nil || canRetry()) && ctx.Err() == nil &&
		(retryable || errors.Is(err, ErrResumeFailed) || (continued && sessionGone(err))) {
		result, conv, err, _ = runFatOnce(ctx, cfg, opts, plan, wrappedDelta, wrappedThought, onPromptStart, nil, "")
	}
	return result, conv, err
}

func runFatOnce(ctx context.Context, cfg config.Config, opts agy.Options, plan *Plan, onDelta, onThought func(string) error, onPromptStart func(), reuse *Conv, resumeID string) (agy.Result, *Conv, error, bool) {
	var c *acpClient
	var sessionID string
	var blocks []media.PromptBlock
	if reuse != nil {
		blocks = plan.follow
		c, sessionID = reuse.client, reuse.sessionID
		c.busy.Add(1)
		defer c.busy.Add(-1)
		if !c.alive() {
			return agy.Result{}, nil, errors.New("resident agy of the reused session exited"), true
		}
	} else {
		var err error
		if c, err = Acquire(cfg); err != nil {
			return agy.Result{}, nil, err, false
		}
		c.busy.Add(1)
		defer c.busy.Add(-1)
		var info acpSessionInfo
		if resumeID != "" {
			blocks = plan.follow
			if info, err = c.resumeSession(ctx, ResolveSessionWorkdir(cfg.Workdir), resumeID); err != nil {
				return agy.Result{}, nil, fmt.Errorf("%w: %v", ErrResumeFailed, c.wrapErr(err)), !c.alive()
			}
		} else {
			var systemPrompt string
			if blocks, systemPrompt, err = plan.ensureFullFor(!cfg.DisableSystemPromptAppend && c.supportsSystemPromptAppend); err != nil {
				return agy.Result{}, nil, err, false
			}
			if info, err = c.newSession(ctx, ResolveSessionWorkdir(cfg.Workdir), systemPrompt); err != nil {
				return agy.Result{}, nil, c.wrapErr(err), !c.alive()
			}
		}
		sessionID = info.SessionID
		models := info.modelSet()
		if resumeID != "" && len(models.Bases)+len(models.Variants) == 0 {
			c.mu.Lock()
			models = c.models
			c.mu.Unlock()
		}
		// Without a model list the effort variant cannot be resolved; a resumed session already runs the
		// model its fingerprint scope names, so it keeps it.
		canChoose := resumeID == "" || len(models.Bases)+len(models.Variants) > 0
		if err, retryable := setSessionModel(ctx, c, sessionID, opts, models, canChoose); err != nil {
			return agy.Result{}, nil, err, retryable
		}
	}

	sink := c.register(sessionID)
	if onPromptStart != nil {
		onPromptStart()
	}
	result, err, retryable := runTurn(ctx, c, sessionID, sink, blocks, onDelta, onThought, true)
	if err != nil {
		c.closeSession(sessionID)
		return result, nil, err, retryable
	}
	c.unregister(sessionID)
	return result, &Conv{client: c, sessionID: sessionID}, nil, false
}

func executeFatNonStream(req pluginabi.ExecutorRequest, cfg config.Config, opts agy.Options) (agy.Result, error) {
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
	toolCalls, isToolCall := openai.ExtractToolCallsForFormat(result.Response, len(declared) > 0, declared, openai.DeclaredToolSchemas(req.Payload), config.EffectiveToolCallFormat(cfg))
	toolCalls = openai.NormalizeToolCalls(toolCalls, declared)
	plan.retainConv(conv, result.Response, "", toolCalls, isToolCall)
	return result, nil
}

func executeFatStream(req pluginabi.ExecutorRequest, cfg config.Config, opts agy.Options) {
	streamID := req.StreamID
	plan, err := PlanRequest(req, opts, cfg)
	if err != nil {
		openai.StreamClose(streamID, err)
		return
	}
	defer plan.Release()

	toolFormat := config.EffectiveToolCallFormat(cfg)
	out := openai.NewChatStream(req, "")
	defer out.StopKeepalive()
	keepaliveInterval := config.StreamKeepaliveInterval(cfg)
	guard := &StreamGuard{}
	filter := openai.NewToolStreamFilterForFormat(opts.HasTools, toolFormat)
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
	toolCalls, isToolCall := openai.ExtractToolCallsForFormat(fullResponse, opts.HasTools, declared, openai.DeclaredToolSchemas(req.Payload), toolFormat)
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
	plan.retainConv(conv, fullResponse, retainedContent, toolCalls, isToolCall)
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
