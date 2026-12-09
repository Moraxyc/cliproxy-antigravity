package agy

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

//go:embed assets/accounts_page.html
var accountsPageHTML []byte

const (
	AccountsManagementPath    = "/agy/accounts"
	AccountsResetCooldownPath = "/agy/accounts/reset-cooldown"
	AccountsResourcePath      = "/accounts"

	maxConcurrentLimitsProbes = 4
)

type AccountReport struct {
	AuthIndex       string       `json:"auth_index,omitempty"`
	File            string       `json:"file"`
	Email           string       `json:"email"`
	Home            string       `json:"home,omitempty"`
	Disabled        bool         `json:"disabled"`
	Status          string       `json:"status,omitempty"`
	StatusMessage   string       `json:"status_message,omitempty"`
	Unavailable     bool         `json:"unavailable,omitempty"`
	NextRetryAfter  string       `json:"next_retry_after,omitempty"`
	Models          []string     `json:"models,omitempty"`
	SignedIn        bool         `json:"signed_in"`
	FetchedAt       string       `json:"fetched_at,omitempty"`
	Groups          []LimitGroup `json:"groups"`
	Error           string       `json:"error,omitempty"`
	Code            string       `json:"code,omitempty"`
	VerificationURL string       `json:"verification_url,omitempty"`
}

type AccountResetCooldownRequest struct {
	AuthIndex string `json:"auth_index,omitempty"`
	File      string `json:"file,omitempty"`
}

type AccountResetCooldownResult struct {
	Status         string   `json:"status"`
	AuthIndex      string   `json:"auth_index,omitempty"`
	File           string   `json:"file"`
	HostReset      bool     `json:"host_reset"`
	LocalCleared   int      `json:"local_cleared"`
	Models         []string `json:"models,omitempty"`
	RuntimeStatus  string   `json:"runtime_status,omitempty"`
	StatusMessage  string   `json:"status_message,omitempty"`
	Unavailable    bool     `json:"unavailable,omitempty"`
	NextRetryAfter string   `json:"next_retry_after,omitempty"`
}

type AccountsReport struct {
	AccountsDir string          `json:"accounts_dir"`
	Tracking    bool            `json:"tracking"`
	Accounts    []AccountReport `json:"accounts"`
}

func ListAccounts(cfg config.Config, authDir string, probeLimits, refresh bool) AccountsReport {
	return ListAccountsContext(context.Background(), cfg, authDir, probeLimits, refresh)
}

func ListAccountsContext(ctx context.Context, cfg config.Config, authDir string, probeLimits, refresh bool) AccountsReport {
	report := AccountsReport{Tracking: cfg.LimitsTracking, Accounts: []AccountReport{}}
	report.AccountsDir, _ = AccountsDirFor(cfg)
	records, _, _ := listAgyAuthRecords(authDir)
	var modelsByIndex, modelsByID map[string][]string
	if pluginabi.HasHostCaller() {
		if creds, err := pluginabi.HostAuthModels(""); err == nil && len(creds) > 0 {
			modelsByIndex = make(map[string][]string, len(creds))
			modelsByID = make(map[string][]string, len(creds))
			for _, c := range creds {
				if len(c.Models) == 0 {
					continue
				}
				if c.AuthIndex != "" {
					modelsByIndex[c.AuthIndex] = c.Models
				}
				if c.ID != "" {
					modelsByID[c.ID] = c.Models
				}
			}
		}
	}
	for _, rec := range records {
		models := modelsByIndex[rec.AuthIndex]
		if len(models) == 0 && rec.ID != "" {
			models = modelsByID[rec.ID]
		}
		acc := AccountReport{
			AuthIndex:      rec.AuthIndex,
			File:           rec.Name,
			Email:          rec.Email,
			Home:           rec.Home,
			Disabled:       rec.Disabled,
			Status:         rec.Status,
			StatusMessage:  rec.StatusMessage,
			Unavailable:    rec.Unavailable,
			NextRetryAfter: rec.NextRetryAfter,
			Models:         models,
			Groups:         []LimitGroup{},
		}
		accCfg, err := config.WithAccount(cfg, map[string]any{"home": rec.Home})
		if err != nil {
			acc.Error = err.Error()
			report.Accounts = append(report.Accounts, acc)
			continue
		}
		home := accCfg.AccountHome
		if home == "" {
			home, _ = os.UserHomeDir()
		}
		acc.SignedIn = AccountSignedIn(home)
		report.Accounts = append(report.Accounts, acc)
	}

	if !cfg.LimitsTracking {
		return report
	}
	if !probeLimits && !refresh {
		for i := range report.Accounts {
			acc := &report.Accounts[i]
			if acc.Error != "" || !acc.SignedIn || acc.Disabled {
				continue
			}
			accCfg, cfgErr := config.WithAccount(cfg, map[string]any{"home": acc.Home})
			if cfgErr != nil {
				acc.Error = cfgErr.Error()
				continue
			}
			limits, fetchedAt, lastErr := PeekLimitsState(accCfg)
			applyAccountLimits(acc, limits, fetchedAt, lastErr)
		}
		return report
	}
	sem := make(chan struct{}, maxConcurrentLimitsProbes)
	var wg sync.WaitGroup
	for i := range report.Accounts {
		acc := &report.Accounts[i]
		if acc.Error != "" || !acc.SignedIn || acc.Disabled {
			continue
		}
		accCfg, cfgErr := config.WithAccount(cfg, map[string]any{"home": acc.Home})
		if cfgErr != nil {
			acc.Error = cfgErr.Error()
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				acc.Error = ctx.Err().Error()
				return
			}
			if refresh {
				MarkAccountLimitsStale(accCfg)
			}
			limits, fetchedAt, err := CurrentLimitsContext(ctx, accCfg)
			applyAccountLimits(acc, limits, fetchedAt, err)
		}()
	}
	wg.Wait()
	return report
}

// applyAccountLimits copies a limits result onto an account row. Cached and
// fresh results both map a verification challenge to its code and sign-in link.
func applyAccountLimits(acc *AccountReport, limits *Limits, fetchedAt time.Time, err error) {
	if acc == nil {
		return
	}
	if limits != nil {
		acc.Groups = limits.Groups
	}
	if !fetchedAt.IsZero() {
		acc.FetchedAt = fetchedAt.UTC().Format(time.RFC3339)
	}
	if err == nil {
		return
	}
	if IsQuotaVerificationError(err) {
		applyQuotaVerificationToAccount(acc, err)
		return
	}
	acc.Error = err.Error()
}

func applyQuotaVerificationToAccount(acc *AccountReport, err error) {
	if acc == nil || err == nil {
		return
	}
	acc.Code = QuotaVerificationCode
	acc.VerificationURL = ExtractVerificationURL(err.Error())
	acc.Error = "Verify your account to continue."
	acc.Groups = []LimitGroup{}
	acc.FetchedAt = ""
}

// AccountLimitsContext fetches usage limits for a single agy auth file on demand.
func AccountLimitsContext(ctx context.Context, cfg config.Config, authDir, file string, refresh bool) (*Limits, time.Time, int, error) {
	trimmed := strings.TrimSpace(file)
	name := filepath.Base(trimmed)
	if trimmed == "" || name != trimmed || strings.ContainsAny(trimmed, "/\\") || !strings.HasSuffix(strings.ToLower(name), ".json") {
		return nil, time.Time{}, http.StatusBadRequest, errors.New("invalid account file")
	}
	var meta map[string]any
	if pluginabi.HasHostCaller() {
		records, _, _ := listAgyAuthRecords(authDir)
		var matched *agyAuthRecord
		for i := range records {
			rec := &records[i]
			if rec.Name == name {
				matched = rec
				break
			}
			if matched == nil && strings.EqualFold(rec.Name, name) {
				matched = rec
			}
		}
		if matched == nil {
			return nil, time.Time{}, http.StatusNotFound, errors.New("Antigravity account not found")
		}
		meta = map[string]any{"home": matched.Home}
	} else {
		if authDir == "" {
			return nil, time.Time{}, http.StatusNotFound, errors.New("account file not found")
		}
		raw, err := os.ReadFile(filepath.Join(authDir, name))
		if os.IsNotExist(err) {
			return nil, time.Time{}, http.StatusNotFound, errors.New("account file not found")
		}
		if err != nil {
			return nil, time.Time{}, http.StatusInternalServerError, errors.New("could not read account file")
		}
		if json.Unmarshal(raw, &meta) != nil {
			return nil, time.Time{}, http.StatusBadRequest, errors.New("invalid account file")
		}
		if typ, _ := meta["type"].(string); !strings.EqualFold(typ, config.ProviderID) {
			return nil, time.Time{}, http.StatusNotFound, errors.New("not an antigravity account")
		}
	}
	accCfg, err := config.WithAccount(cfg, meta)
	if err != nil {
		return nil, time.Time{}, http.StatusBadRequest, err
	}
	if !cfg.LimitsTracking {
		return nil, time.Time{}, http.StatusOK, nil
	}
	home := accCfg.AccountHome
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	if !AccountSignedIn(home) {
		return nil, time.Time{}, http.StatusOK, errors.New("account is not signed in")
	}
	if refresh {
		MarkAccountLimitsStale(accCfg)
	}
	limits, fetchedAt, err := CurrentLimitsContext(ctx, accCfg)
	status := http.StatusOK
	if err != nil && limits == nil && !IsQuotaVerificationError(err) {
		status = http.StatusBadGateway
	}
	return limits, fetchedAt, status, err
}

// ResetAccountCooldown clears the plugin's local runtime exhaustion cache for one
// account and, when the host callback bridge is active, invokes
// host.routing.reset_cooldown so the host also clears its routing cooldown state.
func ResetAccountCooldown(cfg config.Config, authDir, authIndex, file string) (AccountResetCooldownResult, int, error) {
	authIndex = strings.TrimSpace(authIndex)
	file = strings.TrimSpace(file)
	if authIndex == "" && file == "" {
		return AccountResetCooldownResult{}, http.StatusBadRequest, errors.New("auth_index or file is required")
	}
	records, _, _ := listAgyAuthRecords(authDir)
	var matched *agyAuthRecord
	for i := range records {
		rec := &records[i]
		if authIndex != "" && rec.AuthIndex == authIndex {
			matched = rec
			break
		}
		if file != "" && strings.EqualFold(rec.Name, file) {
			matched = rec
			break
		}
	}
	if matched == nil {
		return AccountResetCooldownResult{}, http.StatusNotFound, errors.New("Antigravity account not found")
	}
	accCfg, err := config.WithAccount(cfg, map[string]any{"home": matched.Home})
	if err != nil {
		return AccountResetCooldownResult{}, http.StatusBadRequest, err
	}
	localCleared := ResetAccountRuntimeCooldown(accCfg)
	res := AccountResetCooldownResult{
		Status:       "ok",
		AuthIndex:    matched.AuthIndex,
		File:         matched.Name,
		LocalCleared: localCleared,
	}
	if pluginabi.HasHostCaller() && matched.AuthIndex != "" {
		hostResp, errReset := pluginabi.HostRoutingResetCooldown(matched.AuthIndex)
		if errReset != nil {
			return res, http.StatusBadGateway, fmt.Errorf("reset host cooldown: %w", errReset)
		}
		res.HostReset = true
		res.AuthIndex = agytypes.NonEmpty(hostResp.AuthIndex, matched.AuthIndex)
		res.Models = hostResp.Models
		if rt, errRT := pluginabi.HostAuthGetRuntime(res.AuthIndex); errRT == nil {
			res.RuntimeStatus = rt.Status
			res.StatusMessage = rt.StatusMessage
			res.Unavailable = rt.Unavailable
			if !rt.NextRetryAfter.IsZero() {
				res.NextRetryAfter = rt.NextRetryAfter.UTC().Format(time.RFC3339)
			}
		}
	}
	return res, http.StatusOK, nil
}

func AccountsPageResponse() pluginabi.ManagementResponse {
	return pluginabi.ManagementResponse{
		StatusCode: http.StatusOK,
		Headers: http.Header{
			"Content-Type":  []string{"text/html; charset=utf-8"},
			"Cache-Control": []string{"no-store"},
		},
		Body: bytes.Clone(accountsPageHTML),
	}
}
