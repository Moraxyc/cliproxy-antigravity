package agy

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/proc"
)

// Adding an account from CLIProxyAPI runs agy's own interactive sign-in under a fresh account
// home. agy hands its Google sign-in URL to $BROWSER; Google redirects to
// antigravity.google/oauth-callback, and the user pastes that URL (or the code it shows) into
// CLIProxyAPI. The code is typed back into agy, which exchanges and stores the tokens itself.

const (
	loginStartTimeout = 45 * time.Second
	loginTTL          = 15 * time.Minute
	loginCodeTimeout  = 2 * time.Minute
	loginOutputLimit  = 256 << 10
)

// ParseAuth hands agy auth files back to the host unchanged, so their fields (such as home)
// keep reaching the executor as auth metadata.
func ParseAuth(req pluginabi.AuthParseRequest) pluginabi.AuthParseResponse {
	var meta map[string]any
	if err := json.Unmarshal(req.RawJSON, &meta); err != nil || meta == nil {
		return pluginabi.AuthParseResponse{}
	}
	if typ, _ := meta["type"].(string); !strings.EqualFold(typ, config.ProviderID) {
		return pluginabi.AuthParseResponse{}
	}
	return pluginabi.AuthParseResponse{Handled: true, Auth: AuthData(req.FileName, meta)}
}

func AuthData(fileName string, meta map[string]any) pluginabi.AuthData {
	raw, _ := json.Marshal(meta)
	label, _ := meta["label"].(string)
	if label == "" {
		label, _ = meta["email"].(string)
	}
	prefix, _ := meta["prefix"].(string)
	proxyURL, _ := meta["proxy_url"].(string)
	disabled, _ := meta["disabled"].(bool)
	var attributes map[string]string
	rawHome, _ := meta["home"].(string)
	if home, err := config.ValidateWorkdir(rawHome); err == nil {
		if fingerprint := config.SessionHome(home); fingerprint != "" {
			attributes = map[string]string{agytypes.SessionHomeAttr: fingerprint}
		}
	}
	return pluginabi.AuthData{
		Provider:    config.ProviderID,
		FileName:    fileName,
		Label:       label,
		Prefix:      prefix,
		ProxyURL:    proxyURL,
		Disabled:    disabled,
		StorageJSON: raw,
		Metadata:    meta,
		Attributes:  attributes,
		// agy refreshes its own tokens; there is nothing for the host to refresh.
		NextRefreshAfter: time.Now().Add(24 * time.Hour).UTC(),
	}
}

func RefreshAuth(req pluginabi.AuthRefreshRequest) (pluginabi.AuthRefreshResponse, error) {
	meta := req.Metadata
	if meta == nil {
		_ = json.Unmarshal(req.StorageJSON, &meta)
	}
	if meta == nil {
		meta = map[string]any{"type": config.ProviderID}
	}
	rawHome, _ := meta["home"].(string)
	if strings.TrimSpace(rawHome) != "" {
		home, err := config.ValidateWorkdir(rawHome)
		if err != nil {
			return pluginabi.AuthRefreshResponse{}, pluginabi.NewError("agy_authentication_error", "invalid Antigravity account home: "+err.Error(), http.StatusUnauthorized)
		}
		if !AccountSignedIn(home) {
			InvalidateAccountModels(home)
			return pluginabi.AuthRefreshResponse{}, pluginabi.NewError("agy_authentication_error", "Antigravity CLI account is not signed in under "+home, http.StatusUnauthorized)
		}
	} else {
		home, err := os.UserHomeDir()
		if err != nil || !AccountSignedIn(home) {
			InvalidateAccountModels("")
			return pluginabi.AuthRefreshResponse{}, pluginabi.NewError("agy_authentication_error", "Antigravity CLI is not signed in", http.StatusUnauthorized)
		}
	}
	auth := AuthData("", meta)
	return pluginabi.AuthRefreshResponse{Auth: auth, NextRefreshAfter: auth.NextRefreshAfter}, nil
}

type loginSession struct {
	mu        sync.Mutex
	state     string
	home      string
	name      string
	helperDir string
	cmd       *exec.Cmd
	pty       *os.File
	output    []byte
	answered  bool
	codeSent  time.Time
	exited    chan struct{}
	expiresAt time.Time
}

var loginSessions = struct {
	sync.Mutex
	byState map[string]*loginSession
}{byState: map[string]*loginSession{}}

var (
	ansiPattern     = regexp.MustCompile(`\x1b\[[0-9;?<>=]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(\x07|\x1b\\)|\x1b[()][A-Za-z0-9]|\x1b[=>]`)
	loginURLPattern = regexp.MustCompile(`https://accounts\.google\.com/o/oauth2/[^\s"'<>]+`)
	// agy also wraps the link in an OSC 8 hyperlink. Its target is the only complete copy when
	// the visible text is wrapped (seen on macOS, where agy wraps at about 80 columns).
	loginLinkPattern = regexp.MustCompile(`\x1b\]8;[^;\x07\x1b]*;(https://accounts\.google\.com/o/oauth2/[^\s\x07\x1b"'<>]+)`)
	oauthStateChars  = regexp.MustCompile(`^[A-Za-z0-9._-]{1,256}$`)
)

func screenText(raw []byte) string {
	return ansiPattern.ReplaceAllString(string(raw), "")
}

// screenTail returns the last meaningful lines agy printed, for error messages.
func (s *loginSession) screenTail() string {
	s.mu.Lock()
	text := screenText(s.output)
	s.mu.Unlock()
	var lines []string
	for _, line := range strings.Split(strings.ReplaceAll(text, "\r", "\n"), "\n") {
		if line = strings.TrimSpace(line); line != "" && !strings.ContainsAny(line, "▀▄") {
			lines = append(lines, line)
		}
	}
	if len(lines) > 4 {
		lines = lines[len(lines)-4:]
	}
	return strings.Join(lines, " / ")
}

func AccountsDirFor(cfg config.Config) (string, error) {
	if cfg.AccountsDir != "" {
		return cfg.AccountsDir, nil
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "", errors.New("cannot determine a directory for account homes; set accounts_dir")
	}
	return filepath.Join(home, ".agy-accounts"), nil
}

func StartLogin(cfg config.Config) (pluginabi.AuthLoginStartResponse, error) {
	return StartLoginContext(context.Background(), cfg)
}

func StartLoginContext(ctx context.Context, cfg config.Config) (pluginabi.AuthLoginStartResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctxErr := pluginabi.ContextErr(ctx); ctxErr != nil {
		return pluginabi.AuthLoginStartResponse{}, ctxErr
	}
	if err := config.ValidateBinaryPath(cfg.BinaryPath); err != nil {
		return pluginabi.AuthLoginStartResponse{}, err
	}
	accountsDir, err := AccountsDirFor(cfg)
	if err != nil {
		return pluginabi.AuthLoginStartResponse{}, err
	}
	if err := os.MkdirAll(accountsDir, 0o700); err != nil {
		return pluginabi.AuthLoginStartResponse{}, fmt.Errorf("create accounts_dir: %w", err)
	}
	suffix := make([]byte, 3)
	_, _ = rand.Read(suffix)
	name := "account-" + time.Now().UTC().Format("20060102-150405") + "-" + hex.EncodeToString(suffix)
	home := filepath.Join(accountsDir, name)
	if err := os.Mkdir(home, 0o700); err != nil {
		return pluginabi.AuthLoginStartResponse{}, fmt.Errorf("create account home: %w", err)
	}
	helperDir, err := os.MkdirTemp("", "agy-login-")
	if err != nil {
		os.RemoveAll(home)
		return pluginabi.AuthLoginStartResponse{}, err
	}
	s := &loginSession{home: home, name: name, helperDir: helperDir, exited: make(chan struct{})}

	// agy opens the sign-in URL with $BROWSER; capture it instead of opening a browser on the server.
	urlFile := filepath.Join(helperDir, "url")
	browser := filepath.Join(helperDir, "browser")
	script := "#!/bin/sh\nprintf '%s\\n' \"$1\" > '" + urlFile + "'\n"
	if err := os.WriteFile(browser, []byte(script), 0o700); err != nil {
		s.cleanup(true)
		return pluginabi.AuthLoginStartResponse{}, err
	}

	cmd := exec.Command(config.ResolveBinaryPath(cfg.BinaryPath))
	cmd.Dir = home
	env := append(os.Environ(),
		"HOME="+home, "USERPROFILE="+home, "BROWSER="+browser,
		"DISPLAY=", "WAYLAND_DISPLAY=", "TERM=xterm-256color")
	if runtime.GOOS == "linux" {
		// Isolate the fresh account home from the user's shared D-Bus/Secret Service keyring
		// so agy does not reuse an existing keyring token and stores the new token under HOME.
		env = append(env, "DBUS_SESSION_BUS_ADDRESS=/dev/null", "SSH_CONNECTION=127.0.0.1 1 127.0.0.1 22")
	}
	env = append(env, config.ProxyEnvVars(cfg.ProxyURL)...)
	cmd.Env = env
	pty, err := proc.StartInPTY(cmd)
	if err != nil {
		s.cleanup(true)
		return pluginabi.AuthLoginStartResponse{}, fmt.Errorf("start agy sign-in: %w", err)
	}
	s.cmd, s.pty = cmd, pty
	proc.Active.Add(cmd)
	go s.readOutput()
	go func() {
		_ = cmd.Wait()
		proc.Active.Remove(cmd)
		close(s.exited)
	}()

	loginURL, err := s.waitForURL(ctx, urlFile)
	if err != nil {
		s.cleanup(true)
		return pluginabi.AuthLoginStartResponse{}, err
	}
	parsed, err := url.Parse(loginURL)
	state := ""
	if err == nil {
		state = parsed.Query().Get("state")
	}
	if !oauthStateChars.MatchString(state) {
		s.cleanup(true)
		return pluginabi.AuthLoginStartResponse{}, errors.New("agy sign-in URL has no usable state parameter")
	}
	if ctxErr := pluginabi.ContextErr(ctx); ctxErr != nil {
		s.cleanup(true)
		return pluginabi.AuthLoginStartResponse{}, ctxErr
	}
	s.state = state
	s.expiresAt = time.Now().Add(loginTTL)

	loginSessions.Lock()
	loginSessions.byState[state] = s
	loginSessions.Unlock()
	time.AfterFunc(loginTTL, func() { s.finish(false) })

	return pluginabi.AuthLoginStartResponse{Provider: config.ProviderID, URL: loginURL, State: state, ExpiresAt: s.expiresAt.UTC()}, nil
}

// readOutput records the terminal output and picks "Google OAuth" when agy asks for a login method.
func (s *loginSession) readOutput() {
	buf := make([]byte, 32<<10)
	for {
		n, err := s.pty.Read(buf)
		if n > 0 {
			s.mu.Lock()
			s.output = append(s.output, buf[:n]...)
			if len(s.output) > loginOutputLimit {
				s.output = append([]byte(nil), s.output[len(s.output)-loginOutputLimit:]...)
			}
			answer := !s.answered && strings.Contains(screenText(s.output), "Select login method")
			if answer {
				s.answered = true
			}
			s.mu.Unlock()
			if answer {
				_, _ = s.pty.Write([]byte("\r"))
			}
		}
		if err != nil {
			return
		}
	}
}

func (s *loginSession) waitForURL(ctx context.Context, urlFile string) (string, error) {
	deadline := time.After(loginStartTimeout)
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		if ctxErr := pluginabi.ContextErr(ctx); ctxErr != nil {
			return "", ctxErr
		}
		if data, err := os.ReadFile(urlFile); err == nil && loginURLPattern.Match(data) {
			return loginURLPattern.FindString(string(data)), nil
		}
		s.mu.Lock()
		found := FindLoginURL(s.output)
		s.mu.Unlock()
		if found != "" {
			return found, nil
		}
		select {
		case <-ctx.Done():
			return "", pluginabi.ContextErr(ctx)
		case <-s.exited:
			return "", fmt.Errorf("agy exited before showing a sign-in link: %s", s.screenTail())
		case <-deadline:
			return "", fmt.Errorf("agy did not show a sign-in link within %s: %s", loginStartTimeout, s.screenTail())
		case <-tick.C:
		}
	}
}

// FindLoginURL returns the sign-in URL from agy's terminal output, preferring the OSC 8 link
// target over the visible text, which may be wrapped.
func FindLoginURL(raw []byte) string {
	if m := loginLinkPattern.FindSubmatch(raw); m != nil {
		return string(m[1])
	}
	return loginURLPattern.FindString(screenText(raw))
}

// finish stops agy and forgets the session. Unless the account signed in, its home is removed.
func (s *loginSession) finish(keepHome bool) {
	loginSessions.Lock()
	if loginSessions.byState[s.state] == s {
		delete(loginSessions.byState, s.state)
	}
	loginSessions.Unlock()
	s.cleanup(!keepHome)
}

func (s *loginSession) cleanup(removeHome bool) {
	if s.cmd != nil {
		proc.KillProcessTree(s.cmd)
		select {
		case <-s.exited:
		case <-time.After(5 * time.Second):
		}
	}
	if s.pty != nil {
		s.pty.Close()
	}
	os.RemoveAll(s.helperDir)
	if removeHome && !AccountSignedIn(s.home) {
		os.RemoveAll(s.home)
	}
}

func PollLogin(state, authDir string) pluginabi.AuthLoginPollResponse {
	loginSessions.Lock()
	s := loginSessions.byState[state]
	loginSessions.Unlock()
	if s == nil {
		return pluginabi.AuthLoginPollResponse{Status: "error", Message: "this Antigravity sign-in expired or was already used; start again"}
	}

	if AccountSignedIn(s.home) {
		s.finish(true)
		return pluginabi.AuthLoginPollResponse{Status: "success", Message: "Antigravity account added", Auth: newAccountAuth(s, authDir)}
	}
	select {
	case <-s.exited:
		msg := "agy sign-in ended without signing in"
		if tail := s.screenTail(); tail != "" {
			msg += ": " + tail
		}
		s.finish(false)
		return pluginabi.AuthLoginPollResponse{Status: "error", Message: msg}
	default:
	}

	s.mu.Lock()
	codeSent := s.codeSent
	s.mu.Unlock()
	if codeSent.IsZero() {
		code, errMsg, ok := readOAuthCallback(authDir, state)
		if ok {
			if errMsg != "" {
				s.finish(false)
				return pluginabi.AuthLoginPollResponse{Status: "error", Message: "Google sign-in failed: " + errMsg}
			}
			s.mu.Lock()
			s.codeSent = time.Now()
			s.mu.Unlock()
			_, _ = s.pty.Write([]byte(code + "\r"))
		}
	} else if time.Since(codeSent) > loginCodeTimeout {
		msg := "agy did not finish signing in with the pasted code"
		if tail := s.screenTail(); tail != "" {
			msg += ": " + tail
		}
		s.finish(false)
		return pluginabi.AuthLoginPollResponse{Status: "error", Message: msg}
	}
	return pluginabi.AuthLoginPollResponse{Status: "pending"}
}

// readOAuthCallback reads (and consumes) the callback CLIProxyAPI stores when the user pastes
// the redirect URL or code into the management UI.
func readOAuthCallback(authDir, state string) (code, errMsg string, ok bool) {
	if authDir == "" {
		return "", "", false
	}
	path := filepath.Join(authDir, ".oauth-"+config.ProviderID+"-"+state+".oauth")
	data, err := os.ReadFile(path)
	if err != nil {
		return "", "", false
	}
	var payload struct {
		Code  string `json:"code"`
		Error string `json:"error"`
	}
	if json.Unmarshal(data, &payload) != nil {
		return "", "", false
	}
	_ = os.Remove(path)
	code = strings.TrimSpace(payload.Code)
	errMsg = strings.TrimSpace(payload.Error)
	if code == "" && errMsg == "" {
		return "", "", false
	}
	return code, errMsg, true
}

func newAccountAuth(s *loginSession, authDir string) pluginabi.AuthData {
	email := EmailFromHome(s.home)
	if email == "" {
		email = s.name
	}
	fileName := "antigravity-" + SanitizeEmailForFilename(email) + ".json"
	if authFileNameExists(authDir, fileName) {
		fileName = "antigravity-" + SanitizeEmailForFilename(email) + "-" + s.name + ".json"
	}
	meta := map[string]any{"type": config.ProviderID, "email": email, "label": email, "home": s.home, "disabled": false}
	_ = MarkAuthFileIssued(s.home)
	auth := AuthData(fileName, meta)
	auth.ID = fileName
	return auth
}
