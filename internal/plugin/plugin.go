package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/acp"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/agy"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/openai"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/proc"
)

func SetConfig(cfg config.Config) {
	old := config.Set(cfg)
	if config.ACPSettingsChanged(old, cfg) {
		detached := acp.DetachGeneration()
		acp.DropAllConvs()
		if len(detached) > 0 {
			acp.CloseDetached(detached)
		}
	} else {
		if config.ACPProfileChanged(old, cfg) {
			acp.CloseAllConvs()
		}
		if cfg.ACPMaxWorkers > 0 {
			acp.TrimIdleWorkers(cfg.ACPMaxWorkers)
		}
	}
	acp.SetConvCacheSize(cfg.ACPSessionCacheSize)
	agy.InvalidateModels()
	agy.InvalidateLimits()
}

func ReconcileAccounts() {
	if enabled, ok := agy.ReconcileAccounts(); ok {
		acp.RetireExcept(enabled)
	}
}

// ResolveExecutionOptionsForRequest decides between ACP and print mode before model discovery
// so requests with a conversation_id never start or wait on a resident ACP process.
func ResolveExecutionOptionsForRequest(req pluginabi.ExecutorRequest, cfg config.Config) (agytypes.Options, bool) {
	return ResolveExecutionOptionsForRequestContext(context.Background(), req, cfg)
}

func acpDiscovererFor(cfg config.Config) agy.CatalogDiscoverFunc {
	if cfg.IsACP() {
		return acp.DiscoverModelsContext
	}
	return nil
}

func ResolveExecutionOptionsForRequestContext(ctx context.Context, req pluginabi.ExecutorRequest, cfg config.Config) (agytypes.Options, bool) {
	opts, requestedModel := agy.ParseExecutionOptions(req, cfg)
	isACP := acp.UseACP(cfg, opts)
	modelCfg := cfg
	if !isACP {
		modelCfg.Mode = config.ModePrint
	}
	opts.NativeModel = agy.ResolveNativeModelWithDiscovererContext(ctx, requestedModel, modelCfg, true, acpDiscovererFor(modelCfg))
	return opts, isACP
}

func decodeExecutorRequest(raw []byte) (pluginabi.ExecutorRequest, error) {
	var req pluginabi.ExecutorRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return req, pluginabi.NewError("invalid_request", "could not decode executor request: "+err.Error(), http.StatusBadRequest)
	}
	if acp.IsImageRequest(req) {
		return req, nil
	}
	ws, err := agytypes.RequestsWebSearch(req.OriginalRequest)
	if err != nil {
		return req, err
	}
	req.WebSearch = ws
	req.WebSearchResolved = true
	return req, nil
}

func validateExecutorAlt(alt string) error {
	if strings.EqualFold(strings.TrimSpace(alt), "responses/compact") {
		return pluginabi.NewError(
			pluginabi.ErrorCodeNotImplemented,
			"responses/compact is not supported by cliproxy-antigravity",
			http.StatusNotImplemented,
		)
	}
	return nil
}

func Shutdown() {
	proc.Active.KillAll()
	acp.CloseAll()
}

func HandleMethod(method string, request []byte) ([]byte, error) {
	switch method {
	case pluginabi.MethodPluginRegister, pluginabi.MethodPluginReconfigure:
		var req pluginabi.LifecycleRequest
		if len(request) > 0 {
			if err := json.Unmarshal(request, &req); err != nil {
				return nil, pluginabi.NewError("invalid_config", "could not decode plugin configuration: "+err.Error(), http.StatusBadRequest)
			}
		}
		cfg, err := config.Parse(req.ConfigYAML)
		if err != nil {
			return nil, pluginabi.NewError("invalid_config", err.Error(), http.StatusBadRequest)
		}
		SetConfig(cfg)
		agy.EnsureAuthFiles(cfg)
		return pluginabi.OKEnvelope(PluginRegistrationFor(negotiateSchemaVersion(req.SchemaVersion)))

	case pluginabi.MethodModelRegister:
		return pluginabi.OKEnvelope(pluginabi.ModelRegistrationResponse{
			Provider: config.ProviderID,
			Models:   acp.ImageCatalog(config.Current(), agy.CachedEnabledModels(config.Current())),
		})

	case pluginabi.MethodModelStatic:
		return pluginabi.OKEnvelope(pluginabi.ModelResponse{
			Provider: config.ProviderID,
			Models:   acp.ImageCatalog(config.Current(), agy.CachedEnabledModels(config.Current())),
		})

	case pluginabi.MethodModelForAuth:
		var req pluginabi.AuthModelRequest
		if err := json.Unmarshal(request, &req); err != nil {
			return nil, pluginabi.NewError("invalid_request", "could not decode auth model request: "+err.Error(), http.StatusBadRequest)
		}
		agy.RememberAuthDir(req.Host.AuthDir)
		config.RememberHostProxyURL(req.Host.ProxyURL)
		cfg, err := config.WithAccount(config.Current(), req.Metadata)
		if err != nil {
			return nil, err
		}
		watchCtx, stopWatch := pluginabi.WatchHostContext(context.Background(), req.HostCallbackID)
		defer stopWatch()
		models, _, ok := agy.LoadCatalogWithDiscovererContext(watchCtx, cfg, acpDiscovererFor(cfg))
		if !ok {
			if watchCtx.Err() != nil {
				return nil, agy.ClassifyError(watchCtx.Err(), "")
			}
			return nil, pluginabi.NewRetryableError("agy_model_discovery_failed", "agy listed no models for "+agytypes.NonEmpty(cfg.AccountHome, "the process home"), http.StatusServiceUnavailable)
		}
		ReconcileAccounts()
		return pluginabi.OKEnvelope(pluginabi.ModelResponse{
			Provider: config.ProviderID,
			Models:   acp.ImageCatalog(cfg, agy.CloneModels(models)),
		})

	case pluginabi.MethodModelRoute:
		return pluginabi.OKEnvelope(pluginabi.ModelRouteResponse{})

	case pluginabi.MethodSchedulerPick:
		var req pluginabi.SchedulerRequest
		if err := json.Unmarshal(request, &req); err != nil {
			return nil, pluginabi.NewError("invalid_request", "could not decode scheduler request: "+err.Error(), http.StatusBadRequest)
		}
		pick, err := PickConversationAccount(req)
		if err != nil {
			return nil, err
		}
		return pluginabi.OKEnvelope(pick)

	case pluginabi.MethodInterceptBefore:
		var req struct{ Body []byte }
		if err := json.Unmarshal(request, &req); err != nil {
			return nil, pluginabi.NewError("invalid_request", "could not decode interceptor request: "+err.Error(), http.StatusBadRequest)
		}
		return pluginabi.OKEnvelope(struct {
			Headers http.Header `json:",omitempty"`
		}{ConversationRoutingHeaders(req.Body)})

	case pluginabi.MethodInterceptAfter:
		return pluginabi.OKEnvelope(struct{}{})

	case pluginabi.MethodExecutorIdentifier:
		return pluginabi.OKEnvelope(pluginabi.IdentifierResponse{Identifier: config.ProviderID})

	case pluginabi.MethodExecutorExecute, pluginabi.MethodExecutorExecuteStream, pluginabi.MethodExecutorCountTokens:
		req, err := decodeExecutorRequest(request)
		if err != nil {
			return nil, err
		}
		if acp.IsImageRequest(req) {
			if err := acp.ValidateImageEndpoint(req, method); err != nil {
				return nil, err
			}
			resp, err := acp.ExecuteImage(req)
			if err != nil {
				return nil, err
			}
			return pluginabi.OKEnvelope(resp)
		}
		if method == pluginabi.MethodExecutorExecute {
			resp, err := ExecuteNonStream(req)
			if err != nil {
				return nil, err
			}
			return pluginabi.OKEnvelope(resp)
		}
		if method == pluginabi.MethodExecutorCountTokens {
			return countTokens(req)
		}
		if err := validateExecutorAlt(req.Alt); err != nil {
			return nil, err
		}
		if strings.TrimSpace(req.StreamID) == "" {
			return nil, pluginabi.NewError("stream_unavailable", "CLIProxyAPI did not provide a plugin stream ID", http.StatusInternalServerError)
		}
		cfg, err := config.WithAccount(config.Current(), req.AuthMetadata)
		if err != nil {
			return nil, err
		}
		if err := agy.AccountCoolingError(cfg); err != nil {
			return nil, err
		}
		watchCtx, stopWatch := pluginabi.WatchHostContext(context.Background(), req.HostCallbackID)
		handoff := false
		defer func() {
			if !handoff {
				stopWatch()
			}
		}()
		opts, isACP := ResolveExecutionOptionsForRequestContext(watchCtx, req, cfg)
		if ctxErr := pluginabi.ContextErr(watchCtx); ctxErr != nil {
			return nil, agy.ClassifyError(ctxErr, "")
		}
		if isACP {
			if err := agy.CheckModelLimits(cfg, opts.NativeModel); err != nil {
				return nil, err
			}
			if err := acp.BeginWork(); err != nil {
				return nil, err
			}
			headers := http.Header{"Content-Type": []string{"text/event-stream"}}
			agy.MergeHeaders(headers, agy.LimitHeaders(cfg, opts.NativeModel))
			streamMeasurements := agy.LimitMeasurements(cfg, opts.NativeModel)
			if cfg.IsACPFat() {
				prepared, err := acp.PrepareFatStream(req, cfg, opts)
				if err != nil {
					acp.EndWork()
					return nil, err
				}
				agy.MergeHeaders(headers, prepared.Headers())
				handoff = true
				pluginabi.SafeGo("executeStreamACP", func() {
					defer stopWatch()
					defer acp.EndWork()
					prepared.Execute(watchCtx)
				})
				return pluginabi.OKEnvelope(pluginabi.ExecutorStreamResponse{
					Headers:           headers,
					UsageMeasurements: streamMeasurements,
				})
			}
			handoff = true
			pluginabi.SafeGo("executeStreamACP", func() {
				defer stopWatch()
				defer acp.EndWork()
				acp.ExecuteStreamContext(watchCtx, req, cfg, opts)
			})
			return pluginabi.OKEnvelope(pluginabi.ExecutorStreamResponse{
				Headers:           headers,
				UsageMeasurements: streamMeasurements,
			})
		}
		run, err := PrepareAgyExecutionContext(watchCtx, req)
		if err != nil {
			return nil, err
		}
		if ctxErr := pluginabi.ContextErr(watchCtx); ctxErr != nil {
			if run.cleanup != nil {
				run.cleanup()
			}
			return nil, agy.ClassifyError(ctxErr, "")
		}
		if err := agy.CheckModelLimits(run.cfg, run.opts.NativeModel); err != nil {
			if run.cleanup != nil {
				run.cleanup()
			}
			return nil, err
		}
		run.opts.OutputFormat = "stream-json"
		handoff = true
		pluginabi.SafeGo("executeStream", func() {
			defer stopWatch()
			ExecuteStreamContext(watchCtx, req, run)
		})
		headers := http.Header{"Content-Type": []string{"text/event-stream"}}
		if run.session.NativeID != "" {
			if id := run.session.ClientID(); id != "" {
				headers.Set(agytypes.ConversationHeader, id)
			}
		}
		agy.MergeHeaders(headers, agy.LimitHeaders(run.cfg, run.opts.NativeModel))
		if run.promptBytes > 0 {
			headers.Set(agytypes.PromptBytesHeader, fmt.Sprintf("%d", run.promptBytes))
		}
		// Observable, not silent: the turn was staged to a file agy reads in full.
		if run.stagedBytes > 0 {
			headers.Set(agytypes.PromptStagedHeader, fmt.Sprintf("%d", run.stagedBytes))
		}
		return pluginabi.OKEnvelope(pluginabi.ExecutorStreamResponse{
			Headers: headers,
			UsageMeasurements: pluginabi.MergeUsageMeasurements(
				agy.LimitMeasurements(run.cfg, run.opts.NativeModel),
				agy.StagedPromptMeasurements(run.stagedBytes),
			),
		})

	case pluginabi.MethodExecutorHTTPRequest:
		body, _ := json.Marshal(map[string]any{
			"error": map[string]string{
				"message": "raw executor HTTP bridging is not supported by cliproxy-antigravity",
				"type":    "unsupported_operation",
			},
		})
		return pluginabi.OKEnvelope(pluginabi.ExecutorHTTPResponse{
			StatusCode: http.StatusNotImplemented,
			Headers:    http.Header{"Content-Type": []string{"application/json"}},
			Body:       body,
		})

	case pluginabi.MethodManagementRegister:
		return pluginabi.OKEnvelope(pluginabi.ManagementRegistrationResponse{
			Routes: []pluginabi.ManagementRoute{{
				Method:      http.MethodGet,
				Path:        LimitsManagementPath,
				Description: "Antigravity usage limits (weekly and 5-hour quota per model group). Add ?refresh=1 to bypass the cache.",
			}, {
				Method:      http.MethodGet,
				Path:        agy.AccountsManagementPath,
				Description: "Antigravity accounts with their usage limits. Add ?refresh=1 to bypass the limits cache.",
			}, {
				Method:      http.MethodPost,
				Path:        agy.AccountsResetCooldownPath,
				Description: "Clear host and plugin cooldown state for one Antigravity account without modifying token files.",
			}},
			Resources: []pluginabi.ResourceRoute{{
				Path:        agy.AccountsResourcePath,
				Menu:        "Antigravity accounts",
				Description: "Add, disable and remove Antigravity CLI accounts and see their usage limits.",
			}},
		})

	case pluginabi.MethodManagementHandle:
		var req pluginabi.ManagementRequest
		if err := json.Unmarshal(request, &req); err != nil {
			return nil, pluginabi.NewError("invalid_request", "could not decode management request: "+err.Error(), http.StatusBadRequest)
		}
		return pluginabi.OKEnvelope(HandleManagement(req))

	case pluginabi.MethodQuotaIdentifier:
		return pluginabi.OKEnvelope(pluginabi.IdentifierResponse{Identifier: config.ProviderID})

	case pluginabi.MethodQuotaDescribe:
		return pluginabi.OKEnvelope(pluginabi.QuotaDescribeResponse{
			SupportedProviders: []string{config.ProviderID, "antigravity"},
			DisplayName:        "Antigravity CLI",
			SupportsReset:      true,
		})

	case pluginabi.MethodQuotaFetch:
		var req pluginabi.QuotaFetchRequest
		if len(request) > 0 {
			if err := json.Unmarshal(request, &req); err != nil {
				return nil, pluginabi.NewError("invalid_request", "could not decode quota fetch request: "+err.Error(), http.StatusBadRequest)
			}
		}
		agy.RememberAuthDir(req.Host.AuthDir)
		config.RememberHostProxyURL(req.Host.ProxyURL)
		cfg, err := config.WithAccount(config.Current(), req.Metadata)
		if err != nil {
			return nil, err
		}
		if !cfg.LimitsTracking {
			return nil, pluginabi.NewError("limits_tracking_disabled", "limits tracking is disabled in the cliproxy-antigravity configuration", http.StatusServiceUnavailable)
		}
		watchCtx, stopWatch := pluginabi.WatchHostContext(context.Background(), req.HostCallbackID)
		defer stopWatch()
		limits, _, err := agy.CurrentLimitsContext(watchCtx, cfg)
		// A verification challenge supersedes any previously cached quota for this fetch.
		if agy.IsQuotaVerificationError(err) {
			return nil, err
		}
		if limits == nil {
			if watchCtx.Err() != nil {
				return nil, agy.ClassifyError(watchCtx.Err(), "")
			}
			if err == nil {
				err = errors.New("Antigravity usage limits are unavailable")
			}
			return nil, err
		}
		return pluginabi.OKEnvelope(agy.QuotaFetchFromLimits(limits))

	case pluginabi.MethodAuthIdentifier:
		return pluginabi.OKEnvelope(pluginabi.IdentifierResponse{Identifier: config.ProviderID})

	case pluginabi.MethodAuthParse:
		var req pluginabi.AuthParseRequest
		if err := json.Unmarshal(request, &req); err != nil {
			return nil, pluginabi.NewError("invalid_request", "could not decode auth parse request: "+err.Error(), http.StatusBadRequest)
		}
		agy.RememberAuthDir(req.Host.AuthDir)
		config.RememberHostProxyURL(req.Host.ProxyURL)
		ReconcileAccounts()
		return pluginabi.OKEnvelope(agy.ParseAuth(req))

	case pluginabi.MethodAuthLoginStart:
		var req pluginabi.AuthLoginStartRequest
		if len(request) > 0 {
			if err := json.Unmarshal(request, &req); err != nil {
				return nil, pluginabi.NewError("invalid_request", "could not decode login start request: "+err.Error(), http.StatusBadRequest)
			}
		}
		agy.RememberAuthDir(req.Host.AuthDir)
		config.RememberHostProxyURL(req.Host.ProxyURL)
		loginCfg, err := config.WithAccount(config.Current(), nil)
		if err != nil {
			return nil, err
		}
		watchCtx, stopWatch := pluginabi.WatchHostContext(context.Background(), req.HostCallbackID)
		defer stopWatch()
		resp, err := agy.StartLoginContext(watchCtx, loginCfg)
		if err != nil {
			if ctxErr := pluginabi.ContextErr(watchCtx); ctxErr != nil {
				return nil, agy.ClassifyError(ctxErr, "")
			}
			return nil, pluginabi.NewError("agy_login_failed", err.Error(), http.StatusBadGateway)
		}
		return pluginabi.OKEnvelope(resp)

	case pluginabi.MethodAuthLoginPoll:
		var req pluginabi.AuthLoginPollRequest
		if err := json.Unmarshal(request, &req); err != nil {
			return nil, pluginabi.NewError("invalid_request", "could not decode login poll request: "+err.Error(), http.StatusBadRequest)
		}
		agy.RememberAuthDir(req.Host.AuthDir)
		return pluginabi.OKEnvelope(agy.PollLogin(req.State, agy.CurrentAuthDir()))

	case pluginabi.MethodAuthRefresh:
		var req pluginabi.AuthRefreshRequest
		if len(request) > 0 {
			if err := json.Unmarshal(request, &req); err != nil {
				return nil, pluginabi.NewError("invalid_request", "could not decode auth refresh request: "+err.Error(), http.StatusBadRequest)
			}
		}
		agy.RememberAuthDir(req.Host.AuthDir)
		config.RememberHostProxyURL(req.Host.ProxyURL)
		resp, err := agy.RefreshAuth(req)
		if err != nil {
			meta := req.Metadata
			if meta == nil && len(req.StorageJSON) > 0 {
				_ = json.Unmarshal(req.StorageJSON, &meta)
			}
			if cfg, cfgErr := config.WithAccount(config.Current(), meta); cfgErr == nil {
				acp.RetireAccountOnError(cfg, err)
			}
			return nil, err
		}
		return pluginabi.OKEnvelope(resp)

	case pluginabi.MethodQuotaReset:
		var req pluginabi.QuotaResetRequest
		if len(request) > 0 {
			if err := json.Unmarshal(request, &req); err != nil {
				return nil, pluginabi.NewError("invalid_request", "could not decode quota reset request: "+err.Error(), http.StatusBadRequest)
			}
		}
		agy.RememberAuthDir(req.Host.AuthDir)
		config.RememberHostProxyURL(req.Host.ProxyURL)
		cfg, err := config.WithAccount(config.Current(), req.Metadata)
		if err != nil {
			return nil, err
		}
		cleared := agy.ResetAccountRuntimeCooldown(cfg)
		return pluginabi.OKEnvelope(pluginabi.QuotaResetResponse{
			Success: true,
			Message: fmt.Sprintf("cleared %d local runtime cooldown entry(ies) and marked Antigravity usage limits stale; remote quota still refreshes on Google's schedule", cleared),
		})

	case pluginabi.MethodPluginQuiesce:
		// CLIProxyAPI is replacing this instance (hot reload): release the resident agy processes
		// once in-flight turns finish, or they outlive the retired library.
		acp.Drain(10 * time.Minute)
		return pluginabi.OKEnvelope(struct{}{})

	case pluginabi.MethodPluginShutdown:
		proc.Active.KillAll()
		acp.RetireAll()
		return pluginabi.OKEnvelope(struct{}{})

	default:
		return nil, pluginabi.NewError("unknown_method", fmt.Sprintf("unknown plugin method %q", method), http.StatusNotFound)
	}
}

// schemaVersionFloor is declared when the host reports no schema version, so
// old hosts that omit the field keep working against a permissive registration.
const schemaVersionFloor = 12

func negotiateSchemaVersion(hostSchema uint32) uint32 {
	if hostSchema == 0 {
		return schemaVersionFloor
	}
	if hostSchema >= config.SchemaVersion {
		return config.SchemaVersion
	}
	return hostSchema
}

func PluginRegistration() pluginabi.Registration {
	return PluginRegistrationFor(config.SchemaVersion)
}

func PluginRegistrationFor(schemaVersion uint32) pluginabi.Registration {
	defaults := config.Default()
	return pluginabi.Registration{
		SchemaVersion: schemaVersion,
		Metadata: pluginabi.Metadata{
			Name:             "CLIProxy Antigravity",
			Version:          config.Version,
			Author:           "adeebahmad01 and contributors",
			GitHubRepository: "https://github.com/moraxyc/cliproxy-antigravity",
			ConfigFields: []pluginabi.ConfigField{
				{Name: "binary_path", Type: pluginabi.ConfigFieldTypeString, Default: defaults.BinaryPath, Description: "Path or command name for the official Antigravity CLI (default: agy)."},
				{Name: "workdir", Type: pluginabi.ConfigFieldTypeString, Default: defaults.Workdir, Description: "Working directory used when agy executes requests."},
				{Name: "print_timeout", Type: pluginabi.ConfigFieldTypeString, Default: defaults.PrintTimeout, Description: "Antigravity print timeout, using Go/CLI duration syntax (default: 30m)."},
				{Name: "dangerously_skip_permissions", Type: pluginabi.ConfigFieldTypeBoolean, Default: defaults.DangerouslySkipPermissions, Description: "Pass --dangerously-skip-permissions to agy. Disabled by default."},
				{Name: "sandbox", Type: pluginabi.ConfigFieldTypeBoolean, Default: defaults.Sandbox, Description: "Pass --sandbox to agy when supported by the installed CLI."},
				{Name: "deny_native_tools", Type: pluginabi.ConfigFieldTypeBoolean, Default: defaults.DenyNativeTools, Description: "Print-routed runs only, ignored with dangerously_skip_permissions: pass agy a per-run permissions.deny list for its shell, file-write, MCP and URL-fetch tools so a stray native call returns a tool error instead of cancelling the turn. Replaces settings.json deny rules for the run (default: false)."},
				{Name: "reasoning_effort", Type: pluginabi.ConfigFieldTypeEnum, Default: defaults.DefaultReasoningEffort, EnumValues: []string{"low", "medium", "high", "xhigh", "max"}, Description: "Default reasoning effort for agy sessions (low, medium, high, xhigh, max). Empty uses the per-model default."},
				{Name: "limits_tracking", Type: pluginabi.ConfigFieldTypeBoolean, Default: defaults.LimitsTracking, Description: "Track Antigravity usage limits via agy usage --json (falling back to /usage on older CLI builds; default: true)."},
				{Name: "limits_refresh_interval", Type: pluginabi.ConfigFieldTypeString, Default: defaults.LimitsRefreshInterval, Description: "How long cached usage limits stay fresh, as a duration (default: 1m, minimum 10s)."},
				{Name: "enforce_limits", Type: pluginabi.ConfigFieldTypeBoolean, Default: defaults.EnforceLimits, Description: "Reject requests with HTTP 429 when the quota group of the model is exhausted, without launching agy (default: false)."},
				{Name: "auto_disable_tos", Type: pluginabi.ConfigFieldTypeBoolean, Default: defaults.AutoDisableTOS, Description: "Disable matching agy auth via the host for a structured Terms of Service rejection. Requires an explicit account home. The host can retry another account only before the first stream chunk (including keepalives) (default: false)."},
				{Name: "auto_disable_invalid_license", Type: pluginabi.ConfigFieldTypeBoolean, Default: defaults.AutoDisableInvalidLicense, Description: "Report a recognized invalid-license banner as a non-retryable HTTP 403 without disabling auth. By default, use a 30s retryable cooldown (default: false)."},
				{Name: "model_api_max_retries", Type: pluginabi.ConfigFieldTypeInteger, Description: "Overrides AGY_CLI_MODEL_API_MAX_RETRIES when set; otherwise inherits the process environment. Setting 0 fails over to another account immediately when the upstream reports no capacity instead of retrying inside agy for minutes."},
				{Name: "max_prompt_bytes", Type: pluginabi.ConfigFieldTypeInteger, Default: defaults.MaxPromptBytes, Description: "Apply max_prompt_action to requests larger than this many bytes, instead of letting agy truncate the prompt tail (default: 150000; 0 disables)."},
				{Name: "max_prompt_action", Type: pluginabi.ConfigFieldTypeEnum, Default: defaults.MaxPromptAction, EnumValues: []string{config.PromptActionStage, config.PromptActionError, config.PromptActionTrim}, Description: "Action when a built prompt exceeds max_prompt_bytes: stage (default, write the prompt to a file that agy reads in full: a private temp file in mode: print and acp / acp-thin, <workdir>/cpa-stage/<account>/ in mode: acp-fat), error (reject with HTTP 413 request_scoped so the client can compact), or trim (in ACP modes, drop the oldest middle messages and mark the gap, staging when that cannot fit or attachments are present; print mode stages). Ignored when max_prompt_bytes is 0."},
				{Name: "stream_keepalive_interval", Type: pluginabi.ConfigFieldTypeString, Default: defaults.StreamKeepaliveInterval, Description: "Emit no-op streaming keepalive deltas at this interval (default: 15s, minimum 2s, 0s disables) after agy initializes a turn, keeping proxies from dropping silent staged turns."},
				{Name: "acp_recovery_timeout", Type: pluginabi.ConfigFieldTypeString, Default: "0s", Description: "Opt-in ACP stream recovery window from the first failure in XML tool mode (e.g. 180s). Zero disables additional recovery and mixed prose/tool confirmation, not existing repairs."},
				{Name: "acp_stream_grace_period", Type: pluginabi.ConfigFieldTypeString, Default: "0s", Description: "With deferred ACP streaming, release real reasoning after this delay from prompt start. Zero keeps full deferral. Early output ends transparent failover."},
				{Name: "acp_defer_stream_start", Type: pluginabi.ConfigFieldTypeBoolean, Default: defaults.ACPDeferStreamStart, Description: "Hold initial ACP thoughts (up to 64 KiB) and keepalives until answer text or a validated tool call so the host can retry early errors. May increase time to first byte and cause idle timeouts."},
				{Name: "acp_repair_jsx_spaces", Type: pluginabi.ConfigFieldTypeBoolean, Default: false, Description: "Try a local JSON escape correction for literal JSX spaces before model-assisted repair."},
				{Name: "acp_repair_parameter_tags", Type: pluginabi.ConfigFieldTypeBoolean, Default: false, Description: "Try local repair of damaged XML parameter tags that still name a declared argument before model-assisted repair."},
				{Name: "acp_reference_repeated_results", Type: pluginabi.ConfigFieldTypeBoolean, Default: false, Description: "Reference identical large text tool results in oversized hybrid ACP replays and within a single follow-up tool batch."},
				{Name: "acp_small_prompt_timeout", Type: pluginabi.ConfigFieldTypeString, Default: "0s", Description: "Optional shorter initial silence limit for fresh inline ACP text prompts up to 120000 bytes."},
				{Name: "acp_first_response_timeout", Type: pluginabi.ConfigFieldTypeString, Default: "0s", Description: "Maximum time without initial ACP text, reasoning or tool progress (0 disables)."},
				{Name: "acp_inactivity_timeout", Type: pluginabi.ConfigFieldTypeString, Default: "0s", Description: "Maximum gap after ACP text, reasoning or tool progress (0 disables)."},
				{Name: "acp_hybrid_staging", Type: pluginabi.ConfigFieldTypeBoolean, Default: defaults.ACPHybridStaging, Description: "Stage only the remaining messages of oversized text-only ACP replays when a complete prefix fits."},
				{Name: "acp_cache_metrics_file", Type: pluginabi.ConfigFieldTypeString, Default: defaults.ACPCacheMetricsFile, Description: "Optional privacy-preserving JSONL metrics for ACP cache reuse/full replay and prompt/cached token usage; no request content or identifiers."},
				{Name: "mode", Type: pluginabi.ConfigFieldTypeEnum, Default: defaults.Mode, EnumValues: []string{config.ModePrint, config.ModeACP, config.ModeACPThin, config.ModeACPFat}, Description: "Execution mode: print (default, runs agy -p per request), acp / acp-thin (upstream-aligned resident agy acp with in-memory session reuse and streaming thinking output), or acp-fat (resident agy acp with disk session resume, cpa-stage, systemPrompt.append, affinity, and non-streaming/streaming thinking output). Requests with conversation_id stay on print."},
				{Name: "acp_tool_protocol", Type: pluginabi.ConfigFieldTypeEnum, Default: defaults.ACPToolProtocol, EnumValues: []string{config.ToolProtocolNative, config.ToolProtocolXML}, Description: "Client tool protocol for ACP modes: native (default, eager stdio MCP) or xml (<function_calls> text protocol)."},
				{Name: "conv_debug_file", Type: pluginabi.ConfigFieldTypeString, Default: defaults.ConvDebugFile, Description: "Optional JSONL log path for ACP session reuse lookup/store troubleshooting (contains message excerpts)."},
				{Name: "acp_session_idle_ttl", Type: pluginabi.ConfigFieldTypeString, Default: "30m", Description: "How long an idle ACP session of a request declaring tools stays cached for reuse (10s to 168h, default: 30m)."},
				{Name: "acp_oneshot_session_ttl", Type: pluginabi.ConfigFieldTypeString, Default: "30m", Description: "How long an idle ACP session of a tool-less turn stays cached for reuse (10s to 168h, default: 30m)."},
				{Name: "acp_session_cache_size", Type: pluginabi.ConfigFieldTypeInteger, Default: defaults.ACPSessionCacheSize, Description: "Maximum in-memory ACP sessions kept for reuse before LRU eviction (16 to 10000, default: 256)."},
				{Name: "image_generation_enabled", Type: pluginabi.ConfigFieldTypeBoolean, Default: defaults.ImageGenerationEnabled, Description: "Enable nano-banana image generation and editing in ACP modes."},
				{Name: "image_max_concurrency", Type: pluginabi.ConfigFieldTypeInteger, Default: defaults.ImageMaxConcurrency, Description: "Concurrent image requests (1-16; 0 uses the default)."},
				{Name: "image_coordinator_model", Type: pluginabi.ConfigFieldTypeString, Default: defaults.ImageCoordinatorModel, Description: "Coordinator for image-generator. Empty prefers a lightweight session model."},
				{Name: "empty_response_repair_attempts", Type: pluginabi.ConfigFieldTypeInteger, Default: defaults.EmptyResponseRepairAttempts, Description: "Same-session continuations for empty ACP end_turn replies (0-5; 0 disables). Extra turns consume quota."},
				{Name: "tool_call_repair_attempts", Type: pluginabi.ConfigFieldTypeInteger, Default: defaults.ToolCallRepairAttempts, Description: "Extra same-session ACP turns for rejected tool calls before any answer text or calls are sent (0-5; 0 disables repair). Uses the original timeout. Additional turns can incur token charges."},
				{Name: "acp_max_workers", Type: pluginabi.ConfigFieldTypeInteger, Default: defaults.ACPMaxWorkers, Description: "Optional soft cap on resident agy acp workers across accounts; idle workers are evicted least-recently-used first (0 = unlimited, default: 0)."},
				{Name: "strip_client_metadata", Type: pluginabi.ConfigFieldTypeBoolean, Default: defaults.StripClientMetadata, Description: "Opt-in removal of standalone Anthropic transport header lines (x-anthropic-billing-header:, anthropic-version:, anthropic-beta:) from system and developer messages before they reach agy. User messages are never changed (default: false)."},
				{Name: "accounts_dir", Type: pluginabi.ConfigFieldTypeString, Default: defaults.AccountsDir, Description: "Directory with one agy home per account. Accounts added from the panel are created here (default ~/.agy-accounts), and every signed-in home in it gets its own CLIProxyAPI auth file. CLIProxyAPI rotates between the accounts."},
			},
		},
		Capabilities: pluginabi.RegistrationCapability{
			Scheduler:                       true,
			SchedulerAcrossPriorities:       true,
			RequestInterceptor:              true,
			RequestInterceptorOmitBodyAfter: schemaVersion >= 7,
			ModelRegistrar:                  true,
			ModelProvider:                   true,
			ModelRouter:                     false,
			Executor:                        true,
			ExecutorModelScope:              "oauth",
			ExecutorInputFormats:            []string{"chat-completions", acp.ImageFormat},
			ExecutorOutputFormats:           []string{"chat-completions", acp.ImageFormat},
			ManagementAPI:                   true,
			QuotaProvider:                   true,
			AuthProvider:                    true,
		},
	}
}

func countTokens(req pluginabi.ExecutorRequest) ([]byte, error) {
	// Never stage, reject on max_prompt_bytes, or discover models for count_tokens:
	// clients call this specifically to measure oversized conversations before compacting.
	run, err := PrepareAgyExecutionWithOptions(req, false, false)
	if err != nil {
		return nil, err
	}
	if run.cleanup != nil {
		defer run.cleanup()
	}
	// Token counting must reflect the conversation, not the short handoff that
	// replaced an oversized prompt.
	estimated := openai.EstimateTokens(PromptForTokenCount(req, run))
	payload, _ := json.Marshal(map[string]int{"total_tokens": estimated})
	return pluginabi.OKEnvelope(pluginabi.ExecutorResponse{
		Payload: payload,
		Headers: http.Header{"Content-Type": []string{"application/json"}},
	})

}

// PromptForTokenCount returns the full conversation prompt a request represents,
// without staged handoff wrapping or native-resume history trimming.
func PromptForTokenCount(req pluginabi.ExecutorRequest, run AgyExecution) string {
	if run.opts.ConversationID != "" {
		if chatReq, err := openai.DecodeExecutorRequestWithOptions(req, run.cfg.StripClientMetadata); err == nil {
			if full, err := openai.BuildChatPromptWithAttachments(chatReq, "", run.cfg.Workdir, false, nil); err == nil {
				return full
			}
		}
	}
	if run.fullPrompt != "" {
		return run.fullPrompt
	}
	if run.stagedBytes == 0 {
		return run.prompt
	}
	chatReq, err := openai.DecodeExecutorRequestWithOptions(req, run.cfg.StripClientMetadata)
	if err != nil {
		return run.prompt
	}
	full, err := openai.BuildChatPromptWithAttachments(chatReq, "", run.cfg.Workdir, false, nil)
	if err != nil {
		return run.prompt
	}
	return full
}
