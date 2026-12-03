package plugin

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agy"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

const LimitsManagementPath = "/agy/limits"

type LimitsReport struct {
	Provider    string           `json:"provider"`
	Tracking    bool             `json:"tracking"`
	FetchedAt   string           `json:"fetched_at,omitempty"`
	Description string           `json:"description,omitempty"`
	Groups      []agy.LimitGroup `json:"groups"`
	Error       string           `json:"error,omitempty"`
}

func HandleManagement(req pluginabi.ManagementRequest) pluginabi.ManagementResponse {
	path := strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(req.Path), "/v0/management"), "/")
	// Resource pages are served without management auth: only the static page lives there.
	if page, ok := strings.CutPrefix(path, "/v0/resource/plugins/"+config.PluginID); ok {
		if page != agy.AccountsResourcePath {
			return jsonManagementResponse(http.StatusNotFound, map[string]string{"error": "unknown cliproxy-antigravity resource"})
		}
		return agy.AccountsPageResponse()
	}
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	if path == agy.AccountsResetCooldownPath {
		if method != http.MethodPost {
			return jsonManagementResponse(http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		}
		var body agy.AccountResetCooldownRequest
		if len(req.Body) > 0 {
			if err := json.Unmarshal(req.Body, &body); err != nil {
				return jsonManagementResponse(http.StatusBadRequest, map[string]string{"error": "invalid request body: " + err.Error()})
			}
		}
		res, status, err := agy.ResetAccountCooldown(config.Current(), agy.CurrentAuthDir(), body.AuthIndex, body.File)
		var resp pluginabi.ManagementResponse
		if err != nil {
			resp = jsonManagementResponse(status, map[string]string{"error": err.Error()})
		} else {
			resp = jsonManagementResponse(status, res)
		}
		resp.Headers.Set("Cache-Control", "no-store")
		return resp
	}
	if method != "" && method != http.MethodGet {
		return jsonManagementResponse(http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
	}
	refresh := false
	if v := firstQueryValue(req.Query, "refresh"); v != "" && v != "0" && !strings.EqualFold(v, "false") {
		refresh = true
	}

	switch path {
	case LimitsManagementPath:
	case agy.AccountsManagementPath:
		watchCtx, stopWatch := pluginabi.WatchHostContext(context.Background(), req.HostCallbackID)
		defer stopWatch()
		resp := jsonManagementResponse(http.StatusOK, agy.ListAccountsContext(watchCtx, config.Current(), agy.CurrentAuthDir(), refresh))
		resp.Headers.Set("Cache-Control", "no-store")
		return resp
	default:
		return jsonManagementResponse(http.StatusNotFound, map[string]string{"error": "unknown cliproxy-antigravity management route"})
	}

	cfg := config.Current()
	report := LimitsReport{Provider: config.ProviderID, Tracking: cfg.LimitsTracking, Groups: []agy.LimitGroup{}}
	if !cfg.LimitsTracking {
		return jsonManagementResponse(http.StatusOK, report)
	}
	if refresh {
		agy.MarkAccountLimitsStale(cfg)
	}
	watchCtx, stopWatch := pluginabi.WatchHostContext(context.Background(), req.HostCallbackID)
	defer stopWatch()
	limits, fetchedAt, err := agy.CurrentLimitsContext(watchCtx, cfg)
	if limits != nil {
		report.Description = limits.Description
		report.Groups = limits.Groups
	}
	if !fetchedAt.IsZero() {
		report.FetchedAt = fetchedAt.UTC().Format(time.RFC3339)
	}
	status := http.StatusOK
	if err != nil {
		report.Error = err.Error()
		if limits == nil {
			status = http.StatusBadGateway
		}
	}
	return jsonManagementResponse(status, report)
}

func firstQueryValue(query map[string][]string, key string) string {
	if values := query[key]; len(values) > 0 {
		return strings.TrimSpace(values[0])
	}
	return ""
}

func jsonManagementResponse(status int, body any) pluginabi.ManagementResponse {
	raw, _ := json.Marshal(body)
	return pluginabi.ManagementResponse{
		StatusCode: status,
		Headers:    http.Header{"Content-Type": []string{"application/json"}},
		Body:       raw,
	}
}
