package agy

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
)

// EnsureAuthFile ensures an auth file for the agy provider is present in CLIProxyAPI's
// auth-dir so the credential and quota card are displayed in CLIProxyAPI's management UI.
// With accounts_dir set, every signed-in account home in it gets its own auth file,
// so CLIProxyAPI schedules the accounts like any other multi-credential provider.
func EnsureAuthFile(configYAML []byte, cfg config.Config) {
	authDir := ResolveAuthDir(configYAML)
	if authDir == "" {
		return
	}
	if info, err := os.Stat(authDir); err != nil || !info.IsDir() {
		return
	}

	// Check which agy auth files already exist.
	entries, err := os.ReadDir(authDir)
	if err != nil {
		return
	}

	var emptyCandidate string
	hasAgyAuth := false
	knownHomes := map[string]bool{}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".json") {
			continue
		}
		filePath := filepath.Join(authDir, entry.Name())
		data, errRead := os.ReadFile(filePath)
		if errRead != nil {
			continue
		}
		if len(strings.TrimSpace(string(data))) == 0 {
			if strings.HasPrefix(strings.ToLower(entry.Name()), "antigravity") || strings.HasPrefix(strings.ToLower(entry.Name()), "agy") {
				emptyCandidate = filePath
			}
			continue
		}
		var meta struct {
			Type string `json:"type"`
			Home string `json:"home"`
		}
		if errParse := json.Unmarshal(data, &meta); errParse == nil && strings.EqualFold(meta.Type, "agy") {
			hasAgyAuth = true
			if home, errHome := config.ValidateWorkdir(meta.Home); errHome == nil && home != "" {
				knownHomes[home] = true
				_ = MarkAuthFileIssued(home)
			}
		}
	}

	if cfg.AccountsDir != "" {
		SyncAccountAuthFiles(authDir, cfg.AccountsDir, knownHomes)
	}

	// The process HOME account is only added when no agy auth file exists yet. With accounts_dir
	// set it must also be signed in, so an unused default home does not join the rotation.
	if hasAgyAuth {
		return
	}
	if cfg.AccountsDir != "" {
		home, errHome := os.UserHomeDir()
		if errHome != nil || !AccountSignedIn(home) {
			return
		}
	}

	// Determine account identifier / email from official agy CLI config
	email := DetectAntigravityEmail()
	if email == "" {
		email = "antigravity-cli"
	}

	targetPath := emptyCandidate
	if targetPath == "" {
		safeEmail := SanitizeEmailForFilename(email)
		targetPath = filepath.Join(authDir, "antigravity-"+safeEmail+".json")
	}
	writeAgyAuthFile(targetPath, email, "")
}

// SyncAccountAuthFiles adds an auth file for every signed-in account home under accountsDir
// that no existing auth file points at. Accounts are signed in with HOME=<accountsDir>/<name> agy.
func SyncAccountAuthFiles(authDir, accountsDir string, knownHomes map[string]bool) {
	entries, err := os.ReadDir(accountsDir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		home := filepath.Join(accountsDir, entry.Name())
		if knownHomes[home] || AuthFileIssued(home) || !AccountSignedIn(home) {
			continue
		}
		email := EmailFromHome(home)
		if email == "" {
			email = entry.Name()
		}
		targetPath := filepath.Join(authDir, "antigravity-"+SanitizeEmailForFilename(email)+".json")
		if _, errStat := os.Stat(targetPath); errStat == nil {
			targetPath = filepath.Join(authDir, "antigravity-"+SanitizeEmailForFilename(email)+"-"+SanitizeEmailForFilename(entry.Name())+".json")
			if _, errStat := os.Stat(targetPath); errStat == nil {
				continue
			}
		}
		if writeAgyAuthFile(targetPath, email, home) {
			knownHomes[home] = true
		}
	}
}

func writeAgyAuthFile(path, email, home string) bool {
	content := map[string]any{
		"type":     "agy",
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
	if err := os.WriteFile(path, encoded, 0o600); err != nil {
		if marker != "" && !hadMarker {
			_ = os.Remove(marker)
		}
		return false
	}
	return true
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

// EnabledAgyHomes lists the homes of enabled, signed-in agy auth files, deduped. An empty entry is
// the process HOME, which an auth file without a home runs against. The boolean reports whether
// authDir could be read, so callers can distinguish zero enabled accounts from an unconfigured dir.
func EnabledAgyHomes(authDir string) ([]string, bool) {
	if authDir == "" {
		return nil, false
	}
	entries, err := os.ReadDir(authDir)
	if err != nil {
		return nil, false
	}
	var homes []string
	seen := map[string]bool{}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(authDir, entry.Name()))
		if err != nil {
			continue
		}
		var meta struct {
			Type     string `json:"type"`
			Disabled bool   `json:"disabled"`
			Home     string `json:"home"`
		}
		if json.Unmarshal(data, &meta) != nil || !strings.EqualFold(meta.Type, config.ProviderID) || meta.Disabled {
			continue
		}
		home := ""
		if strings.TrimSpace(meta.Home) != "" {
			validated, err := config.ValidateWorkdir(meta.Home)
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
	return homes, true
}

func StateDir(home string) string {
	return filepath.Join(home, ".gemini", "antigravity-cli")
}

// AccountSignedIn reports whether agy has stored a login under home.
func AccountSignedIn(home string) bool {
	info, err := os.Stat(filepath.Join(StateDir(home), "antigravity-oauth-token"))
	return err == nil && !info.IsDir() && info.Size() > 0
}

var authDirState struct {
	sync.RWMutex
	dir string
}

// SetAuthDir remembers where CLIProxyAPI keeps its auth files.
func SetAuthDir(dir string) {
	authDirState.Lock()
	authDirState.dir = dir
	authDirState.Unlock()
}

// RememberAuthDir records the auth-dir the host reports with auth requests. It is authoritative,
// unlike the guess made from the plugin's own config section at registration.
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

func ResolveAuthDir(configYAML []byte) string {
	for _, line := range strings.Split(string(configYAML), "\n") {
		line = strings.TrimSpace(config.StripYAMLComment(line))
		if line == "" {
			continue
		}
		idx := strings.IndexByte(line, ':')
		if idx < 0 {
			continue
		}
		key := config.NormalizeKey(strings.TrimSpace(line[:idx]))
		if key == "auth_dir" {
			val := config.UnquoteYAMLScalar(strings.TrimSpace(line[idx+1:]))
			if val != "" {
				return config.ExpandHome(val)
			}
		}
	}

	// Default fallback: ~/.cli-proxy-api
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".cli-proxy-api")
	}
	return ""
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
	tokenPath := filepath.Join(StateDir(home), "antigravity-oauth-token")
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
