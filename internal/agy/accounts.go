package agy

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

//go:embed assets/accounts_page.html
var accountsPageHTML []byte

const (
	AccountsManagementPath = "/agy/accounts"
	AccountsResourcePath   = "/accounts"
)

type AccountReport struct {
	File      string       `json:"file"`
	Email     string       `json:"email"`
	Home      string       `json:"home,omitempty"`
	Disabled  bool         `json:"disabled"`
	SignedIn  bool         `json:"signed_in"`
	FetchedAt string       `json:"fetched_at,omitempty"`
	Groups    []LimitGroup `json:"groups"`
	Error     string       `json:"error,omitempty"`
}

type AccountsReport struct {
	AccountsDir string          `json:"accounts_dir"`
	Tracking    bool            `json:"tracking"`
	Accounts    []AccountReport `json:"accounts"`
}

func ListAccounts(cfg config.Config, authDir string, refresh bool) AccountsReport {
	report := AccountsReport{Tracking: cfg.LimitsTracking, Accounts: []AccountReport{}}
	report.AccountsDir, _ = AccountsDirFor(cfg)
	entries, _ := os.ReadDir(authDir)
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || strings.HasPrefix(name, ".") || !strings.HasSuffix(strings.ToLower(name), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(authDir, name))
		if err != nil {
			continue
		}
		var meta map[string]any
		if json.Unmarshal(data, &meta) != nil {
			continue
		}
		if typ, _ := meta["type"].(string); !strings.EqualFold(typ, config.ProviderID) {
			continue
		}
		acc := AccountReport{File: name, Groups: []LimitGroup{}}
		acc.Email, _ = meta["email"].(string)
		acc.Home, _ = meta["home"].(string)
		acc.Disabled, _ = meta["disabled"].(bool)
		accCfg, err := config.WithAccount(cfg, meta)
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
	var wg sync.WaitGroup
	for i := range report.Accounts {
		acc := &report.Accounts[i]
		if acc.Error != "" || !acc.SignedIn || acc.Disabled {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			accCfg, _ := config.WithAccount(cfg, map[string]any{"home": acc.Home})
			if refresh {
				MarkAccountLimitsStale(accCfg)
			}
			limits, fetchedAt, err := CurrentLimits(accCfg)
			if limits != nil {
				acc.Groups = limits.Groups
			}
			if !fetchedAt.IsZero() {
				acc.FetchedAt = fetchedAt.UTC().Format(time.RFC3339)
			}
			if err != nil {
				acc.Error = err.Error()
			}
		}()
	}
	wg.Wait()
	return report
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
