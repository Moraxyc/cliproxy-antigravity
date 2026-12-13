package agy

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

type agyAuthRecord struct {
	ID             string
	AuthIndex      string
	Name           string
	Path           string
	Email          string
	Home           string
	Disabled       bool
	Unavailable    bool
	Status         string
	StatusMessage  string
	NextRetryAfter string
	RuntimeOnly    bool
}

type rawAuthMeta struct {
	Type     string `json:"type"`
	Email    string `json:"email"`
	Home     string `json:"home"`
	Disabled bool   `json:"disabled"`
}

func parseRawAuthMeta(data []byte) (rawAuthMeta, bool) {
	var meta rawAuthMeta
	if err := json.Unmarshal(data, &meta); err != nil {
		return rawAuthMeta{}, false
	}
	return meta, true
}

func readAuthMetaForEntry(entry pluginabi.HostAuthFileEntry) (rawAuthMeta, bool) {
	if entry.AuthIndex != "" {
		if resp, err := pluginabi.HostAuthGet(entry.AuthIndex); err == nil && len(resp.JSON) > 0 {
			return parseRawAuthMeta(resp.JSON)
		}
	}
	if entry.Path != "" {
		if data, err := os.ReadFile(entry.Path); err == nil {
			return parseRawAuthMeta(data)
		}
	}
	return rawAuthMeta{}, false
}

// listAgyAuthRecords returns agy credentials and all known auth file names.
// When the host callback bridge is active it queries host.auth.list/get so
// runtime state (disabled/unavailable/cooldown) matches the host manager;
// otherwise it reads authDir directly for standalone unit tests.
func listAgyAuthRecords(authDir string) (records []agyAuthRecord, allNames []string, ok bool) {
	if pluginabi.HasHostCaller() {
		entries, err := pluginabi.HostAuthList()
		if err != nil {
			return nil, nil, false
		}
		for _, entry := range entries {
			if entry.Name != "" {
				allNames = append(allNames, entry.Name)
			}
			provider := agytypes.NonEmpty(entry.Provider, entry.Type)
			var (
				meta    rawAuthMeta
				hasMeta bool
			)
			if provider == "" {
				meta, hasMeta = readAuthMetaForEntry(entry)
				provider = meta.Type
			}
			if !strings.EqualFold(provider, config.ProviderID) {
				continue
			}
			if !hasMeta {
				meta, _ = readAuthMetaForEntry(entry)
			}
			nextRetry := ""
			if !entry.NextRetryAfter.IsZero() {
				nextRetry = entry.NextRetryAfter.UTC().Format(time.RFC3339)
			}
			records = append(records, agyAuthRecord{
				ID:             entry.ID,
				AuthIndex:      entry.AuthIndex,
				Name:           entry.Name,
				Path:           entry.Path,
				Email:          agytypes.NonEmpty(entry.Email, meta.Email),
				Home:           meta.Home,
				Disabled:       entry.Disabled || (entry.AuthIndex == "" && meta.Disabled),
				Unavailable:    entry.Unavailable,
				Status:         entry.Status,
				StatusMessage:  entry.StatusMessage,
				NextRetryAfter: nextRetry,
				RuntimeOnly:    entry.RuntimeOnly,
			})
		}
		return records, allNames, true
	}

	if authDir == "" {
		return nil, nil, false
	}
	entries, err := os.ReadDir(authDir)
	if err != nil {
		return nil, nil, false
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || strings.HasPrefix(name, ".") || !strings.HasSuffix(strings.ToLower(name), ".json") {
			continue
		}
		allNames = append(allNames, name)
		full := filepath.Join(authDir, name)
		data, errRead := os.ReadFile(full)
		if errRead != nil {
			continue
		}
		meta, okMeta := parseRawAuthMeta(data)
		if !okMeta || !strings.EqualFold(meta.Type, config.ProviderID) {
			continue
		}
		records = append(records, agyAuthRecord{
			Name:     name,
			Path:     full,
			Email:    meta.Email,
			Home:     meta.Home,
			Disabled: meta.Disabled,
		})
	}
	return records, allNames, true
}

// EnsureAuthFiles registers missing agy credentials with the host (via host.auth.save
// when available, or in CurrentAuthDir during standalone tests) so CLIProxyAPI
// discovers configured accounts_dir homes and the default signed-in home.
func EnsureAuthFiles(cfg config.Config) {
	EnsureAuthFilesInDir(CurrentAuthDir(), cfg)
}

func EnsureAuthFilesInDir(authDir string, cfg config.Config) {
	if !pluginabi.HasHostCaller() {
		if authDir == "" {
			return
		}
		if info, err := os.Stat(authDir); err != nil || !info.IsDir() {
			return
		}
	}
	records, allNames, ok := listAgyAuthRecords(authDir)
	if !ok {
		return
	}

	existingNames := make(map[string]bool, len(allNames))
	for _, name := range allNames {
		existingNames[strings.ToLower(name)] = true
	}
	hasAgyAuth := len(records) > 0
	knownHomes := map[string]bool{}
	for _, rec := range records {
		if home, errHome := config.ValidateWorkdir(rec.Home); errHome == nil && home != "" {
			knownHomes[home] = true
			_ = MarkAuthFileIssued(home)
		}
	}

	saveAuth := func(fileName, email, home string) bool {
		content := map[string]any{
			"type":     config.ProviderID,
			"email":    email,
			"label":    email,
			"disabled": false,
		}
		if home != "" {
			content["home"] = home
		}
		encoded, errMarshal := json.MarshalIndent(content, "", "  ")
		if errMarshal != nil {
			return false
		}
		marker := ""
		hadMarker := false
		if home != "" {
			marker = filepath.Join(home, authFileIssuedMarker)
			_, errStat := os.Stat(marker)
			hadMarker = errStat == nil
			if !hadMarker {
				if err := os.WriteFile(marker, nil, 0o600); err != nil {
					return false
				}
			}
		}
		var saveErr error
		if pluginabi.HasHostCaller() {
			_, saveErr = pluginabi.HostAuthSave(fileName, encoded)
		} else {
			saveErr = os.WriteFile(filepath.Join(authDir, fileName), encoded, 0o600)
		}
		if saveErr != nil {
			if marker != "" && !hadMarker {
				_ = os.Remove(marker)
			}
			return false
		}
		existingNames[strings.ToLower(fileName)] = true
		return true
	}

	if cfg.AccountsDir != "" {
		entries, err := os.ReadDir(cfg.AccountsDir)
		if err == nil {
			for _, entry := range entries {
				if !entry.IsDir() {
					continue
				}
				home := filepath.Join(cfg.AccountsDir, entry.Name())
				if knownHomes[home] || AuthFileIssued(home) || !AccountSignedIn(home) {
					continue
				}
				email := EmailFromHome(home)
				if email == "" {
					email = entry.Name()
				}
				fileName := "antigravity-" + SanitizeEmailForFilename(email) + ".json"
				if existingNames[strings.ToLower(fileName)] {
					fileName = "antigravity-" + SanitizeEmailForFilename(email) + "-" + SanitizeEmailForFilename(entry.Name()) + ".json"
					if existingNames[strings.ToLower(fileName)] {
						continue
					}
				}
				if saveAuth(fileName, email, home) {
					knownHomes[home] = true
				}
			}
		}
	}

	if hasAgyAuth {
		return
	}
	if cfg.AccountsDir != "" {
		home, errHome := os.UserHomeDir()
		if errHome != nil || !AccountSignedIn(home) {
			return
		}
	}
	email := DetectAntigravityEmail()
	if email == "" {
		email = "antigravity-cli"
	}
	fileName := "antigravity-" + SanitizeEmailForFilename(email) + ".json"
	_ = saveAuth(fileName, email, "")
}

// authFileIssuedMarker sits in an account home once an auth file was created for it, so an auth
// file deleted in the panel stays deleted instead of being recreated from the signed-in home.
const authFileIssuedMarker = ".cpa-auth-file-issued"

func MarkAuthFileIssued(home string) error {
	marker := filepath.Join(home, authFileIssuedMarker)
	if _, err := os.Stat(marker); err == nil {
		return nil
	}
	return os.WriteFile(marker, nil, 0o600)
}

func AuthFileIssued(home string) bool {
	_, err := os.Stat(filepath.Join(home, authFileIssuedMarker))
	return err == nil
}

func isAccountHealthyForCatalog(rec agyAuthRecord) bool {
	if rec.Disabled || rec.Unavailable {
		return false
	}
	status := strings.TrimSpace(rec.Status)
	if strings.EqualFold(status, "error") || strings.EqualFold(status, "disabled") {
		return false
	}
	return true
}

func agyHomesFromRecords(records []agyAuthRecord, include func(agyAuthRecord) bool) []string {
	var homes []string
	seen := map[string]bool{}
	for _, rec := range records {
		if !include(rec) {
			continue
		}
		home := ""
		if strings.TrimSpace(rec.Home) != "" {
			validated, err := config.ValidateWorkdir(rec.Home)
			if err != nil || !AccountSignedIn(validated) {
				continue
			}
			home = validated
		} else {
			processHome, err := os.UserHomeDir()
			if err != nil || !AccountSignedIn(processHome) {
				continue
			}
		}
		if !seen[home] {
			seen[home] = true
			homes = append(homes, home)
		}
	}
	return homes
}

// EnabledAgyHomes lists the homes of enabled, signed-in agy credentials, deduped.
// An empty entry is the process HOME, which a credential without a home runs against.
func EnabledAgyHomes(authDir string) ([]string, bool) {
	records, _, ok := listAgyAuthRecords(authDir)
	if !ok {
		return nil, false
	}
	return agyHomesFromRecords(records, func(rec agyAuthRecord) bool {
		return !rec.Disabled
	}), true
}

// HealthyAgyHomes lists the homes of enabled, signed-in agy credentials that are
// not marked unavailable or errored by the host.
func HealthyAgyHomes(authDir string) (homes []string, hasRecords bool, ok bool) {
	records, _, ok := listAgyAuthRecords(authDir)
	if !ok {
		return nil, false, false
	}
	return agyHomesFromRecords(records, isAccountHealthyForCatalog), len(records) > 0, true
}

func StateDir(home string) string {
	return filepath.Join(home, ".gemini", "antigravity-cli")
}

// accountTokenPath prefers agy's unified token over a potentially stale legacy token.
func accountTokenPath(home string) string {
	dir := StateDir(home)
	for _, name := range []string{"antigravity-oauth-token-unified", "antigravity-oauth-token"} {
		path := filepath.Join(dir, name)
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() && info.Size() > 0 {
			return path
		}
	}
	return ""
}

// AccountSignedIn reports whether agy has stored a login under home.
func AccountSignedIn(home string) bool {
	return accountTokenPath(home) != ""
}

var authDirState struct {
	sync.RWMutex
	dir string
}

// SetAuthDir remembers where CLIProxyAPI keeps its auth files (used by oauth callbacks and tests).
func SetAuthDir(dir string) {
	authDirState.Lock()
	authDirState.dir = dir
	authDirState.Unlock()
}

// RememberAuthDir records the auth-dir the host reports with auth requests.
func RememberAuthDir(dir string) {
	if dir = strings.TrimSpace(dir); dir != "" {
		SetAuthDir(dir)
	}
}

func CurrentAuthDir() string {
	authDirState.RLock()
	defer authDirState.RUnlock()
	return authDirState.dir
}

func authFileNameExists(authDir, fileName string) bool {
	if pluginabi.HasHostCaller() {
		if entries, err := pluginabi.HostAuthList(); err == nil {
			for _, entry := range entries {
				if strings.EqualFold(entry.Name, fileName) {
					return true
				}
			}
			return false
		}
	}
	if authDir == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(authDir, fileName))
	return err == nil
}

func DetectAntigravityEmail() string {
	if email := strings.TrimSpace(os.Getenv("ANTIGRAVITY_EMAIL")); email != "" {
		return email
	}
	if email := strings.TrimSpace(os.Getenv("AGY_EMAIL")); email != "" {
		return email
	}

	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return EmailFromHome(home)
}

// EmailFromHome reads the signed-in account's email from the agy state under home.
func EmailFromHome(home string) string {
	if tokenPath := accountTokenPath(home); tokenPath != "" {
		if data, errRead := os.ReadFile(tokenPath); errRead == nil && len(data) > 0 {
			var tokenData struct {
				IDTokenEmail string `json:"id_token_email"`
				Email        string `json:"email"`
			}
			if errJSON := json.Unmarshal(data, &tokenData); errJSON == nil {
				if strings.TrimSpace(tokenData.IDTokenEmail) != "" {
					return strings.TrimSpace(tokenData.IDTokenEmail)
				}
				if strings.TrimSpace(tokenData.Email) != "" {
					return strings.TrimSpace(tokenData.Email)
				}
			}
		}
	}

	settingsPath := filepath.Join(StateDir(home), "settings.json")
	if data, errRead := os.ReadFile(settingsPath); errRead == nil && len(data) > 0 {
		var settingsData struct {
			Email string `json:"email"`
			User  string `json:"user"`
		}
		if errJSON := json.Unmarshal(data, &settingsData); errJSON == nil {
			if strings.TrimSpace(settingsData.Email) != "" {
				return strings.TrimSpace(settingsData.Email)
			}
			if strings.TrimSpace(settingsData.User) != "" {
				return strings.TrimSpace(settingsData.User)
			}
		}
	}

	return ""
}

func SanitizeEmailForFilename(email string) string {
	var b strings.Builder
	for _, r := range email {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '@' || r == '.' || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteRune('_')
		}
	}
	res := b.String()
	if res == "" {
		return "account"
	}
	return res
}
