package plugin

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/acp"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/agy"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/media"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/openai"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/proc"
)

type AgyExecution struct {
	cfg    config.Config
	opts   agytypes.Options
	prompt string
	// fullPrompt retains the un-staged prompt when prompt was replaced by
	// FileHandoffPrompt, so count_tokens measures the real conversation even on
	// resumes and explicit handoffs.
	fullPrompt  string
	promptBytes int
	session     ConversationRef
	// stagedBytes is non-zero when the request was staged to a temp file.
	stagedBytes int
	// cleanup removes the staged file; it runs after agy exits, on cancel, and on
	// the process-kill paths.
	cleanup func()
}

func PrepareAgyExecution(req pluginabi.ExecutorRequest) (AgyExecution, error) {
	return PrepareAgyExecutionWithContext(context.Background(), req, true, true)
}

func PrepareAgyExecutionContext(ctx context.Context, req pluginabi.ExecutorRequest) (AgyExecution, error) {
	return PrepareAgyExecutionWithContext(ctx, req, true, true)
}

func PrepareAgyExecutionWithOptions(req pluginabi.ExecutorRequest, discover, applyPromptLimit bool) (AgyExecution, error) {
	return PrepareAgyExecutionWithContext(context.Background(), req, discover, applyPromptLimit)
}

func PrepareAgyExecutionWithContext(ctx context.Context, req pluginabi.ExecutorRequest, discover, applyPromptLimit bool) (AgyExecution, error) {
	cfg, err := config.WithAccount(config.Current(), req.AuthMetadata)
	if err != nil {
		return AgyExecution{}, err
	}
	if applyPromptLimit && len(openai.EffectiveTools(req.Payload)) > 0 {
		return AgyExecution{}, pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, "client tools require ACP mode", http.StatusBadRequest)
	}
	// Print execution and count_tokens never need an ACP resident for model resolution.
	cfg.Mode = config.ModePrint
	opts := agy.ResolveExecutionOptionsWithContext(ctx, req, cfg, discover)
	session := ConversationRef{Home: config.SessionHome(cfg.AccountHome), Managed: req.AuthID != ""}
	nativeID, handoff, err := ResolveConversation(opts.ConversationID, req.Headers, session)
	if err != nil {
		return AgyExecution{}, err
	}
	opts.ConversationID = nativeID
	session.NativeID = nativeID
	chatReq, err := openai.DecodeExecutorRequestWithOptions(req, cfg.StripClientMetadata)
	if err != nil {
		return AgyExecution{}, err
	}
	if handoff {
		if err := openai.AddHandoffContext(&chatReq); err != nil {
			return AgyExecution{}, err
		}
	}
	var mediaRefs []string
	var prompt string
	if applyPromptLimit {
		prompt, err = openai.BuildChatPromptWithAttachmentsTracked(chatReq, nativeID, cfg.Workdir, false, nil, &mediaRefs)
	} else {
		prompt, err = openai.BuildChatPromptWithAttachments(chatReq, nativeID, cfg.Workdir, false, nil)
	}
	if err != nil {
		media.ReleaseRefs(mediaRefs)
		return AgyExecution{}, err
	}
	run := AgyExecution{cfg: cfg, opts: opts, prompt: prompt, fullPrompt: prompt, promptBytes: len(prompt), session: session}
	cleanupSteps := make([]func(), 0, 2)
	if len(mediaRefs) > 0 {
		cleanupSteps = append(cleanupSteps, func() { media.ReleaseRefs(mediaRefs) })
	}
	releaseAll := func() {
		for i := len(cleanupSteps) - 1; i >= 0; i-- {
			cleanupSteps[i]()
		}
	}
	if applyPromptLimit && cfg.MaxPromptBytes > 0 && len(prompt) > cfg.MaxPromptBytes {
		if cfg.MaxPromptAction == config.PromptActionError {
			releaseAll()
			pluginabi.HostLog(req.HostCallbackID, "warn", fmt.Sprintf("rejecting oversized prompt (%d bytes > max_prompt_bytes=%d, messages=%d, tools=%d, model=%s)", len(prompt), cfg.MaxPromptBytes, len(chatReq.Messages), len(chatReq.Tools), opts.NativeModel), map[string]any{"mode": config.ModePrint, "prompt_bytes": len(prompt), "max_prompt_bytes": cfg.MaxPromptBytes, "model": opts.NativeModel})
			return AgyExecution{}, openai.PromptTooLargeError(len(prompt), cfg.MaxPromptBytes, len(chatReq.Messages), len(chatReq.Tools))
		}
		// Reuse the already-rendered prompt so remote attachments are never fetched twice.
		hasTools := opts.HasTools
		staged := openai.SanitizeStagedPrompt(openai.WithStagedReadPolicy(prompt))
		path, writeErr := openai.WritePromptFile(staged)
		if writeErr != nil {
			releaseAll()
			return AgyExecution{}, pluginabi.NewError("prompt_staging_failed", "failed to stage the oversized prompt: "+writeErr.Error(), http.StatusInternalServerError)
		}
		pluginabi.HostLog(req.HostCallbackID, "info", fmt.Sprintf("staged oversized prompt (%d bytes > max_prompt_bytes=%d, messages=%d, tools=%d, model=%s)", len(staged), cfg.MaxPromptBytes, len(chatReq.Messages), len(chatReq.Tools), opts.NativeModel), map[string]any{"mode": config.ModePrint, "prompt_bytes": len(staged), "max_prompt_bytes": cfg.MaxPromptBytes, "model": opts.NativeModel})
		run.prompt = openai.FileHandoffPromptWithSearch(path, staged, hasTools, chatReq.WebSearch, mediaRefs...)
		run.stagedBytes = len(staged)
		cleanupSteps = append(cleanupSteps, func() { openai.RemoveStagedPrompt(path) })
	} else if applyPromptLimit && cfg.MaxPromptBytes == 0 && len(prompt) >= config.DefaultMaxPromptBytes {
		pluginabi.HostLog(req.HostCallbackID, "warn", fmt.Sprintf("warning: inline prompt is %d bytes (messages=%d, tools=%d, model=%s) with max_prompt_bytes=0; agy may truncate the tail", len(prompt), len(chatReq.Messages), len(chatReq.Tools), opts.NativeModel), map[string]any{"mode": config.ModePrint, "prompt_bytes": len(prompt), "model": opts.NativeModel})
	}
	if len(cleanupSteps) > 0 {
		run.cleanup = releaseAll
	}
	return run, nil
}

func handleExecutionError(cfg config.Config, nativeModel string, err error) error {
	handled := agy.HandleExecutionError(cfg, nativeModel, err)
	acp.ClearAffinityOnFatalError(cfg, handled)
	acp.RetireAccountOnError(cfg, handled)
	return handled
}

func ExecuteNonStream(req pluginabi.ExecutorRequest) (pluginabi.ExecutorResponse, error) {
	if err := validateExecutorAlt(req.Alt); err != nil {
		return pluginabi.ExecutorResponse{}, err
	}
	watchCtx, stopWatch := pluginabi.WatchHostContext(context.Background(), req.HostCallbackID)
	defer stopWatch()

	cfg, err := config.WithAccount(config.Current(), req.AuthMetadata)
	if err != nil {
		return pluginabi.ExecutorResponse{}, err
	}
	if err := agy.AccountCoolingError(cfg); err != nil {
		return pluginabi.ExecutorResponse{}, err
	}
	opts, isACP := ResolveExecutionOptionsForRequestContext(watchCtx, req, cfg)
	if isACP {
		if err := acp.BeginWork(); err != nil {
			return pluginabi.ExecutorResponse{}, err
		}
		defer acp.EndWork()
		if err := agy.CheckModelLimits(cfg, opts.NativeModel); err != nil {
			return pluginabi.ExecutorResponse{}, err
		}
		result, err := acp.ExecuteNonStreamContext(watchCtx, req, cfg, opts)
		if err != nil {
			return pluginabi.ExecutorResponse{}, handleExecutionError(cfg, opts.NativeModel, err)
		}
		// Never expose a raw ACP session ID as conversation_id, or the next turn drops into print mode.
		result.ConversationID = ""
		payload, err := openai.MakeChatCompletionForPayload(req.Model, req.Payload, result)
		if err != nil {
			var pe *pluginabi.Error
			if result.StagedBytes > 0 && errors.As(err, &pe) && pe.Code == "empty_assistant_response" {
				return pluginabi.ExecutorResponse{}, openai.EmptyResponseErrorForStaged(result.StagedBytes)
			}
			return pluginabi.ExecutorResponse{}, err
		}
		headers := http.Header{"Content-Type": []string{"application/json"}}
		agy.MergeHeaders(headers, agy.LimitHeaders(cfg, opts.NativeModel))
		metadata := map[string]any{
			"agy_status": result.Status,
			"agy_mode":   cfg.EffectiveMode(),
		}
		if result.PromptBytes > 0 {
			headers.Set(agytypes.PromptBytesHeader, fmt.Sprintf("%d", result.PromptBytes))
			metadata["agy_prompt_bytes"] = result.PromptBytes
		}
		if result.StagedBytes > 0 {
			headers.Set(agytypes.PromptStagedHeader, fmt.Sprintf("%d", result.StagedBytes))
			metadata["agy_prompt_staged_bytes"] = result.StagedBytes
		}
		if result.SessionPath != "" {
			headers.Set(agytypes.ACPSessionHeader, result.SessionPath)
			metadata["agy_acp_session"] = result.SessionPath
		}
		return pluginabi.ExecutorResponse{
			Payload:  payload,
			Headers:  headers,
			Metadata: metadata,
			UsageMeasurements: pluginabi.MergeUsageMeasurements(
				agy.LimitMeasurements(cfg, opts.NativeModel),
				agy.StagedPromptMeasurements(result.StagedBytes),
			),
		}, nil
	}

	run, err := PrepareAgyExecutionContext(watchCtx, req)
	if err != nil {
		return pluginabi.ExecutorResponse{}, err
	}
	cfg, opts = run.cfg, run.opts
	if err := agy.CheckModelLimits(cfg, opts.NativeModel); err != nil {
		if run.cleanup != nil {
			run.cleanup()
		}
		return pluginabi.ExecutorResponse{}, err
	}
	result, _, err := agy.RunJSONContext(watchCtx, cfg, opts, run.prompt)
	if run.cleanup != nil {
		run.cleanup()
	}
	if err != nil {
		return pluginabi.ExecutorResponse{}, handleExecutionError(cfg, opts.NativeModel, err)
	}
	run.session.NativeID = agytypes.NonEmpty(result.ConversationID, run.session.NativeID)
	result.ConversationID = run.session.ClientID()

	payload, err := openai.MakeChatCompletionForPayload(req.Model, req.Payload, result)
	if err != nil {
		var pe *pluginabi.Error
		if errors.As(err, &pe) && pe.Code == "empty_assistant_response" {
			return pluginabi.ExecutorResponse{}, openai.EmptyPrintResponseError(run.stagedBytes, result.DeniedActions, agy.DeniesNativeTools(cfg))
		}
		return pluginabi.ExecutorResponse{}, err
	}
	headers := http.Header{"Content-Type": []string{"application/json"}}
	if result.ConversationID != "" {
		headers.Set(agytypes.ConversationHeader, result.ConversationID)
	}
	agy.MergeHeaders(headers, agy.LimitHeaders(cfg, opts.NativeModel))
	if run.promptBytes > 0 {
		headers.Set(agytypes.PromptBytesHeader, fmt.Sprintf("%d", run.promptBytes))
	}
	metadata := map[string]any{
		"agy_conversation_id": result.ConversationID,
		"agy_status":          result.Status,
	}
	if run.promptBytes > 0 {
		metadata["agy_prompt_bytes"] = run.promptBytes
	}
	// Observable, not silent: clients can see that the turn was staged.
	if run.stagedBytes > 0 {
		headers.Set(agytypes.PromptStagedHeader, fmt.Sprintf("%d", run.stagedBytes))
		metadata["agy_prompt_staged_bytes"] = run.stagedBytes
	}
	return pluginabi.ExecutorResponse{
		Payload:  payload,
		Headers:  headers,
		Metadata: metadata,
		UsageMeasurements: pluginabi.MergeUsageMeasurements(
			agy.LimitMeasurements(cfg, opts.NativeModel),
			agy.StagedPromptMeasurements(run.stagedBytes),
		),
	}, nil
}

func ExecuteStream(req pluginabi.ExecutorRequest, run AgyExecution) {
	watchCtx, stopWatch := pluginabi.WatchHostContext(context.Background(), req.HostCallbackID)
	defer stopWatch()
	ExecuteStreamContext(watchCtx, req, run)
}

func ExecuteStreamContext(parentCtx context.Context, req pluginabi.ExecutorRequest, run AgyExecution) {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	cleanup := func() {
		if run.cleanup != nil {
			fn := run.cleanup
			run.cleanup = nil
			fn()
		}
	}
	defer cleanup()
	streamID := req.StreamID
	cfg, opts := run.cfg, run.opts

	ctx, cancel := context.WithTimeout(parentCtx, agy.CommandTimeout(cfg))
	defer cancel()
	cmd, err := agy.NewCommand(ctx, cfg, opts, run.prompt)
	if err != nil {
		cleanup()
		openai.StreamClose(streamID, err)
		return
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cleanup()
		openai.StreamClose(streamID, err)
		return
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		cleanup()
		openai.StreamClose(streamID, handleExecutionError(cfg, opts.NativeModel, agy.ClassifyErrorForAccount(cfg, err, stderr.String())))
		return
	}
	proc.Active.Add(cmd)
	defer proc.Active.Remove(cmd)

	session := run.session
	out := openai.NewChatStream(req, session.ClientID())
	defer out.StopKeepalive()
	updateConversationID := func(nativeID string) {
		if nativeID = strings.TrimSpace(nativeID); nativeID != "" && nativeID != session.NativeID {
			session.NativeID = nativeID
			out.SetConversationID(session.ClientID())
		}
	}

	emit := out.Emit
	finishStream := out.Finish
	keepaliveInterval := config.StreamKeepaliveInterval(cfg)

	scanner := bufio.NewScanner(stdout)
	// One NDJSON event carries a whole assistant turn, and a turn holding several
	// large tool calls easily exceeds the 64KB default. 32MB keeps those events
	// intact; bufio.Scanner drops lines beyond the limit instead of erroring.
	scanner.Buffer(make([]byte, 64*1024), 32*1024*1024)
	var terminal *agytypes.Result
	var streamError string
	var entitlementErr error
	rememberEntitlement := func(messages ...string) {
		for _, message := range messages {
			if entitlementErr == nil {
				entitlementErr = agy.EntitlementError(message)
			}
		}
	}
	effectiveTools := openai.EffectiveTools(req.Payload)
	if !opts.HasTools {
		effectiveTools = nil
	}
	// Hold leading ⚠ error banners and potential <function_calls> prefixes before emitting.
	guard := &acp.StreamGuard{}
	filter := openai.NewToolStreamFilter(len(effectiveTools) > 0)

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var event agytypes.StreamEvent
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			continue
		}

		switch event.Event {
		case "init":
			updateConversationID(event.ConversationID)
			out.StartKeepalive(keepaliveInterval, func(error) {
				proc.KillProcessTree(cmd)
				cancel()
			})
		case "step_update":
			if event.StepUpdate.StepType == "agent_response" && event.StepUpdate.TextDelta != "" {
				if ready := guard.Feed(event.StepUpdate.TextDelta); ready != "" {
					if pending := filter.Feed(ready); pending != "" {
						if err := emit(map[string]any{"content": pending}, nil, nil); err != nil {
							proc.KillProcessTree(cmd)
							_ = cmd.Wait()
							cleanup()
							out.CloseError(err)
							return
						}
					}
				}
			}
		case "result":
			if event.Result != nil {
				copyResult := *event.Result
				rememberEntitlement(copyResult.Error, copyResult.Response)
				terminal = &copyResult
				updateConversationID(copyResult.ConversationID)
			}
		case "error":
			rememberEntitlement(event.Message)
			streamError = strings.TrimSpace(event.Message)
			if streamError == "" {
				streamError = "Antigravity stream failed"
			}
		default:
			if event.Status != "" {
				rememberEntitlement(event.Error, event.Response)
				terminal = &agytypes.Result{Status: event.Status, Response: event.Response, Error: event.Error, Usage: event.Usage, ConversationID: event.ConversationID, DeniedActions: event.DeniedActions}
				updateConversationID(event.ConversationID)
			}
		}
	}

	out.StopKeepalive()
	scanErr := scanner.Err()
	waitErr := cmd.Wait()
	cleanup()
	if kErr := out.KeepaliveFailure(); kErr != nil {
		out.CloseError(kErr)
		return
	}
	if ctxErr := pluginabi.ContextErr(ctx); errors.Is(ctxErr, context.Canceled) || errors.Is(ctxErr, context.DeadlineExceeded) {
		out.CloseError(agy.ClassifyErrorForAccount(cfg, ctxErr, stderr.String()))
		return
	}
	if scanErr != nil {
		out.CloseError(pluginabi.NewRetryableError("agy_stream_error", "reading agy stream: "+scanErr.Error(), http.StatusBadGateway))
		return
	}
	enrichAndHandle := func(classified error) error {
		classified = agy.ApplyAccountError(cfg.AccountHome, classified)
		enriched := agy.EnrichVerificationError(cfg, session.NativeID, stderr.String(), classified)
		return handleExecutionError(cfg, opts.NativeModel, enriched)
	}
	streamedCheck := filter.Text()
	if streamedCheck == "" {
		streamedCheck = guard.Text()
	}
	rememberEntitlement(streamedCheck)
	if entitlementErr != nil {
		out.CloseError(enrichAndHandle(entitlementErr))
		return
	}
	bannerCheck := streamedCheck
	if terminal != nil && strings.TrimSpace(terminal.Response) != "" {
		bannerCheck = terminal.Response
	}
	if resErr := agy.PrintResultError(bannerCheck, stderr.String()); resErr != nil {
		out.CloseError(enrichAndHandle(resErr))
		return
	}
	if streamError != "" {
		out.CloseError(enrichAndHandle(agy.ClassifyError(errors.New(streamError), stderr.String())))
		return
	}
	if terminal == nil {
		if waitErr != nil {
			out.CloseError(enrichAndHandle(agy.ClassifyError(waitErr, stderr.String())))
		} else if out.HasSent() {
			out.CloseError(pluginabi.NewError(pluginabi.ErrorCodeStreamTruncated, "agy stream ended without a result event", http.StatusBadGateway))
		} else {
			out.CloseError(pluginabi.NewError("invalid_upstream_response", "agy stream ended without a result event", http.StatusBadGateway))
		}
		return
	}
	terminal.Usage.IncludePrintCache()
	if !strings.EqualFold(terminal.Status, "SUCCESS") {
		msg := agytypes.NonEmpty(terminal.Error, "Antigravity CLI ended with status "+terminal.Status)
		out.CloseError(enrichAndHandle(agy.ClassifyError(errors.New(msg), stderr.String())))
		return
	}
	if waitErr != nil {
		out.CloseError(enrichAndHandle(agy.ClassifyError(waitErr, stderr.String())))
		return
	}
	if rem := guard.Flush(); rem != "" {
		if pending := filter.Feed(rem); pending != "" {
			if err := emit(map[string]any{"content": pending}, nil, nil); err != nil {
				out.CloseError(err)
				return
			}
		}
	}

	fullResponse, toolCalls, isToolCall, pendingContent, toolErr := filter.ReconcileTerminal(terminal.Response, effectiveTools)
	if toolErr != nil {
		out.CloseError(toolErr)
		return
	}
	if strings.TrimSpace(fullResponse) == "" {
		// agy finished without text: it burned the turn on its own built-in tools.
		// Failing here lets the client walk its fallback chain instead of retrying
		// an identical empty completion.
		out.CloseError(openai.EmptyPrintResponseError(run.stagedBytes, terminal.DeniedActions, agy.DeniesNativeTools(cfg)))
		return
	}
	if isToolCall {
		if err := emit(map[string]any{
			"tool_calls": toolCalls,
		}, nil, nil); err != nil {
			out.CloseError(err)
			return
		}

		// The finish chunk and the usage chunk must stay separate: a usage chunk has empty choices.
		finishReason := "tool_calls"
		if err := emit(map[string]any{}, &finishReason, nil); err != nil {
			out.CloseError(err)
			return
		}
		if openai.StreamWantsUsage(req) {
			if err := emit(map[string]any{}, nil, openai.OpenAIUsage(terminal.Usage)); err != nil {
				out.CloseError(err)
				return
			}
		}
		finishStream()
		return
	}

	// Flush the full result if held, or only its unsent suffix if it extends
	// text already delivered. An inconsistent final cannot retract that text.
	if pendingContent != "" {
		if err := emit(map[string]any{"content": pendingContent}, nil, nil); err != nil {
			out.CloseError(err)
			return
		}
	}

	finish := "stop"
	if err := emit(map[string]any{}, &finish, nil); err != nil {
		out.CloseError(err)
		return
	}
	if openai.StreamWantsUsage(req) {
		if err := emit(map[string]any{}, nil, openai.OpenAIUsage(terminal.Usage)); err != nil {
			out.CloseError(err)
			return
		}
	}
	finishStream()
}
