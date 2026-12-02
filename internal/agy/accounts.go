package agy

import (
	"bytes"
	"context"
	_ "embed"
	"net/http"
	"os"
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
	File           string       `json:"file"`
	Email          string       `json:"email"`
	Home           string       `json:"home,omitempty"`
	Disabled       bool         `json:"disabled"`
	Status         string       `json:"status,omitempty"`
	StatusMessage  string       `json:"status_message,omitempty"`
	Unavailable    bool         `json:"unavailable,omitempty"`
	NextRetryAfter string       `json:"next_retry_after,omitempty"`
	SignedIn       bool         `json:"signed_in"`
	FetchedAt      string       `json:"fetched_at,omitempty"`
	Groups         []LimitGroup `json:"groups"`
	Error          string       `json:"error,omitempty"`
}

type AccountsReport struct {
	AccountsDir string          `json:"accounts_dir"`
	Tracking    bool            `json:"tracking"`
	Accounts    []AccountReport `json:"accounts"`
}

func ListAccounts(cfg config.Config, authDir string, refresh bool) AccountsReport {
	return ListAccountsContext(context.Background(), cfg, authDir, refresh)
}

func ListAccountsContext(ctx context.Context, cfg config.Config, authDir string, refresh bool) AccountsReport {
	report := AccountsReport{Tracking: cfg.LimitsTracking, Accounts: []AccountReport{}}
	report.AccountsDir, _ = AccountsDirFor(cfg)
	records, _, _ := listAgyAuthRecords(authDir)
	for _, rec := range records {
		acc := AccountReport{
			File:           rec.Name,
			Email:          rec.Email,
			Home:           rec.Home,
			Disabled:       rec.Disabled,
			Status:         rec.Status,
			StatusMessage:  rec.StatusMessage,
			Unavailable:    rec.Unavailable,
			NextRetryAfter: rec.NextRetryAfter,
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
			limits, fetchedAt, err := CurrentLimitsContext(ctx, accCfg)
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
