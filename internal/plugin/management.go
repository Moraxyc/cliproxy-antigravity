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
	Provider        string           `json:"provider"`
	Tracking        bool             `json:"tracking"`
	FetchedAt       string           `json:"fetched_at,omitempty"`
	Description     string           `json:"description,omitempty"`
	Groups          []agy.LimitGroup `json:"groups"`
	Error           string           `json:"error,omitempty"`
	Code            string           `json:"code,omitempty"`
	VerificationURL string           `json:"verification_url,omitempty"`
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
	refresh := queryBool(req.Query, "refresh")

	switch path {
	case LimitsManagementPath:
	case agy.AccountsManagementPath:
		probeLimits := queryBool(req.Query, "limits") || refresh
		watchCtx, stopWatch := pluginabi.WatchHostContext(context.Background(), req.HostCallbackID)
		defer stopWatch()
		resp := jsonManagementResponse(http.StatusOK, agy.ListAccountsContext(watchCtx, config.Current(), agy.CurrentAuthDir(), probeLimits, refresh))
		resp.Headers.Set("Cache-Control", "no-store")
		return resp
	default:
		return jsonManagementResponse(http.StatusNotFound, map[string]string{"error": "unknown cliproxy-antigravity management route"})
	}

	cfg := config.Current()
	watchCtx, stopWatch := pluginabi.WatchHostContext(context.Background(), req.HostCallbackID)
	defer stopWatch()
	if file := firstQueryValue(req.Query, "file"); file != "" {
		limits, fetchedAt, status, err := agy.AccountLimitsContext(watchCtx, cfg, agy.CurrentAuthDir(), file, refresh)
		if status == http.StatusBadRequest || status == http.StatusNotFound || status == http.StatusInternalServerError {
			resp := jsonManagementResponse(status, map[string]string{"error": err.Error()})
			resp.Headers.Set("Cache-Control", "no-store")
			return resp
		}
		report := LimitsReport{Provider: config.ProviderID, Tracking: cfg.LimitsTracking, Groups: []agy.LimitGroup{}}
		if agy.IsQuotaVerificationError(err) {
			applyQuotaVerificationToLimitsReport(&report, err)
			status = http.StatusOK
		} else {
			if limits != nil {
				report.Description = limits.Description
				report.Groups = limits.Groups
			}
			if !fetchedAt.IsZero() {
				report.FetchedAt = fetchedAt.UTC().Format(time.RFC3339)
			}
			if err != nil {
				report.Error = err.Error()
			}
		}
		resp := jsonManagementResponse(status, report)
		resp.Headers.Set("Cache-Control", "no-store")
		return resp
	}

	report := LimitsReport{Provider: config.ProviderID, Tracking: cfg.LimitsTracking, Groups: []agy.LimitGroup{}}
	if !cfg.LimitsTracking {
		resp := jsonManagementResponse(http.StatusOK, report)
		resp.Headers.Set("Cache-Control", "no-store")
		return resp
	}
	if refresh {
		agy.MarkAccountLimitsStale(cfg)
	}
	limits, fetchedAt, err := agy.CurrentLimitsContext(watchCtx, cfg)
	status := http.StatusOK
	if agy.IsQuotaVerificationError(err) {
		applyQuotaVerificationToLimitsReport(&report, err)
	} else {
		if limits != nil {
			report.Description = limits.Description
			report.Groups = limits.Groups
		}
		if !fetchedAt.IsZero() {
			report.FetchedAt = fetchedAt.UTC().Format(time.RFC3339)
		}
		if err != nil {
			report.Error = err.Error()
			if limits == nil {
				status = http.StatusBadGateway
			}
		}
	}
	resp := jsonManagementResponse(status, report)
	resp.Headers.Set("Cache-Control", "no-store")
	return resp
}

func applyQuotaVerificationToLimitsReport(report *LimitsReport, err error) {
	if report == nil || err == nil {
		return
	}
	report.Code = agy.QuotaVerificationCode
	report.VerificationURL = agy.ExtractVerificationURL(err.Error())
	report.Error = "Verify your account to continue."
	report.Description = ""
	report.Groups = []agy.LimitGroup{}
	report.FetchedAt = ""
}

func queryBool(query map[string][]string, key string) bool {
	v := firstQueryValue(query, key)
	return v != "" && v != "0" && !strings.EqualFold(v, "false")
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
