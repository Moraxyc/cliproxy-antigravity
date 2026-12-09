package agy

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

const (
	ErrorCodeVerificationRequired = "validation_required"
	QuotaVerificationCode         = "agy_validation_required"

	verificationLogMaxAge    = 10 * time.Minute
	verificationLogTailBytes = 256 << 10
	verificationPromptMarker = "Sending user message to conversation "
)

var (
	verificationLinkRe = regexp.MustCompile("https://accounts\\.google\\.com/(?:v\\d+/)?signin/(?:continue\\?|[^\\s<>\"')\\]}\\\\]*auth_success_gemini)[^\\s<>\"')\\]}\\\\]*")
	escapedAmpRe       = regexp.MustCompile("\\\\+[uU]0026")
	escapedEqRe        = regexp.MustCompile("\\\\+[uU]003[dD]")
	escapedSlashRe     = regexp.MustCompile("\\\\+(?:[uU]002[fF]|/)")
	escapedQuoteRe     = regexp.MustCompile("\\\\+\"")
)

// IsVerificationRequiredMessage reports whether an agy error or warning banner
// indicates Google's account eligibility / VALIDATION_REQUIRED check.
func IsVerificationRequiredMessage(msg string) bool {
	norm := strings.Join(strings.Fields(strings.ToLower(msg)), " ")
	if norm == "" {
		return false
	}
	if strings.Contains(norm, ErrorCodeVerificationRequired) ||
		strings.Contains(norm, "verify your account to continue") ||
		strings.Contains(norm, "please verify your account in your browser to continue") ||
		strings.Contains(norm, "verification required. please complete verification") {
		return true
	}
	if strings.Contains(norm, "not eligible for antigravity") &&
		(strings.Contains(norm, "verify your account") || ExtractVerificationURL(msg) != "") {
		return true
	}
	stripped := strings.TrimSpace(strings.TrimLeft(norm, "⚠️ "))
	if stripped == "verification required" ||
		stripped == "verification required." ||
		stripped == "verification required:" {
		return true
	}
	if strings.HasPrefix(stripped, "verification required") &&
		(strings.Contains(stripped, "account") || strings.Contains(stripped, "verify") || strings.Contains(stripped, "browser") || strings.Contains(stripped, "accounts.google.com")) {
		return true
	}
	return false
}

func decodeVerificationEscapes(raw string) string {
	if !strings.Contains(raw, "\\") {
		return raw
	}
	s := escapedAmpRe.ReplaceAllString(raw, "&")
	s = escapedEqRe.ReplaceAllString(s, "=")
	s = escapedSlashRe.ReplaceAllString(s, "/")
	s = escapedQuoteRe.ReplaceAllString(s, "\"")
	return s
}

// ExtractVerificationURL extracts the newest valid HTTPS Google account
// verification URL from text, decoding JSON/Go string escapes when present.
func ExtractVerificationURL(text string) string {
	if strings.TrimSpace(text) == "" {
		return ""
	}
	decoded := decodeVerificationEscapes(text)
	matches := verificationLinkRe.FindAllString(decoded, -1)
	for i := len(matches) - 1; i >= 0; i-- {
		candidate := strings.TrimRight(matches[i], ".,;:")
		parsed, err := url.Parse(candidate)
		if err != nil {
			continue
		}
		if strings.EqualFold(parsed.Scheme, "https") &&
			strings.EqualFold(parsed.Host, "accounts.google.com") &&
			parsed.User == nil &&
			parsed.Path != "" &&
			parsed.RawQuery != "" &&
			parsed.Fragment == "" {
			return candidate
		}
	}
	return ""
}

// NewVerificationRequiredError constructs the 403 retryable, credential-scoped
// error for Google account verification failures, preserving or embedding verifyURL.
func NewVerificationRequiredError(msg, verifyURL string) *pluginabi.Error {
	verifyURL = strings.TrimSpace(verifyURL)
	trimmed := strings.TrimSpace(msg)
	detail := strings.TrimSpace(strings.TrimLeft(trimmed, "⚠️ "))
	var formatted string
	switch {
	case verifyURL != "" && strings.Contains(trimmed, verifyURL):
		formatted = trimmed
	case verifyURL != "" && (detail == "" || strings.EqualFold(detail, "Verification Required") || strings.HasPrefix(detail, "Account verification required (Verification Required).")):
		formatted = "Account verification required: your current account is not eligible for Antigravity until verified. Please verify your account in your browser to continue: " + verifyURL
	case verifyURL != "":
		formatted = detail + "\n\nPlease verify your account in your browser to continue: " + verifyURL
	case detail == "" || strings.EqualFold(detail, "Verification Required"):
		formatted = "Account verification required (Verification Required). Complete Google account verification for this account before retrying."
	default:
		formatted = agytypes.NonEmpty(detail, "Account verification required")
	}
	return &pluginabi.Error{
		Code:             ErrorCodeVerificationRequired,
		Message:          formatted,
		HTTPStatus:       http.StatusForbidden,
		Retryable:        true,
		CredentialScoped: true,
	}
}

// QuotaVerificationError detects an account verification challenge emitted by
// `agy usage`. Verification during quota inspection returns a non-retryable
// 403 `agy_validation_required` error rather than disabling or cooling the
// account, embedding a validated Google verification URL when available.
func QuotaVerificationError(home, output string) error {
	structured, _, text := splitAgyStderr(output)
	if !strings.EqualFold(strings.TrimSpace(structured.Reason), "VALIDATION_REQUIRED") &&
		!IsVerificationRequiredMessage(text) &&
		!IsVerificationRequiredMessage(structured.ShortError) {
		return nil
	}
	combined := text + "\n" + structured.ShortError
	verifyURL := ExtractVerificationURL(combined)
	if verifyURL == "" && strings.TrimSpace(home) != "" {
		verifyURL = FindVerificationURLInAgyLogs(home, "", combined, verificationLogMaxAge)
	}
	msg := "Verify your account to continue"
	if verifyURL != "" {
		msg += ": " + verifyURL
	}
	return pluginabi.NewError(QuotaVerificationCode, msg, http.StatusForbidden)
}

// IsQuotaVerificationError reports whether err is a quota-refresh verification challenge.
func IsQuotaVerificationError(err error) bool {
	var pe *pluginabi.Error
	return errors.As(err, &pe) && pe != nil && pe.Code == QuotaVerificationCode
}

// EnrichVerificationError attempts to populate a missing verification URL from
// extra text (such as stderr) or recent agy logs under cfg's account home.
func EnrichVerificationError(cfg config.Config, sessionID, extra string, err error) error {
	if err == nil {
		return nil
	}
	var pe *pluginabi.Error
	if !errors.As(err, &pe) || pe == nil || (pe.Code != ErrorCodeVerificationRequired && pe.Code != ErrorCodeAccountNotEligible) {
		return err
	}
	if ExtractVerificationURL(pe.Message) != "" {
		return err
	}
	verifyURL := FindVerificationURLInAgyLogs(cfg.AccountHome, sessionID, extra, verificationLogMaxAge)
	if verifyURL == "" {
		return err
	}
	if pe.Code == ErrorCodeAccountNotEligible {
		cp := *pe
		cp.Message = strings.TrimSpace(cp.Message) + "\n\nPlease verify your account in your browser to continue: " + verifyURL
		return &cp
	}
	return NewVerificationRequiredError(pe.Message, verifyURL)
}

type agyLogCandidate struct {
	path string
	info os.FileInfo
}

func collectRecentAgyLogs(home string, cutoff time.Time) []agyLogCandidate {
	stateDir := StateDir(home)
	logDirs := []string{
		filepath.Join(stateDir, "log"),
		filepath.Join(stateDir, "logs"),
		filepath.Join(home, ".gemini", "antigravity-acp", "log"),
	}
	var candidates []agyLogCandidate
	add := func(path string, info os.FileInfo) {
		if info == nil || info.IsDir() || info.Size() <= 0 {
			return
		}
		if !cutoff.IsZero() && info.ModTime().Before(cutoff) {
			return
		}
		for _, existing := range candidates {
			if os.SameFile(existing.info, info) || existing.path == path {
				return
			}
		}
		candidates = append(candidates, agyLogCandidate{path: path, info: info})
	}
	for _, dir := range logDirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() || !strings.EqualFold(filepath.Ext(entry.Name()), ".log") {
				continue
			}
			full := filepath.Join(dir, entry.Name())
			if info, statErr := os.Stat(full); statErr == nil {
				add(full, info)
			}
		}
	}
	if info, statErr := os.Stat(filepath.Join(stateDir, "cli.log")); statErr == nil {
		add(filepath.Join(stateDir, "cli.log"), info)
	}
	sort.Slice(candidates, func(i, j int) bool {
		if !candidates[i].info.ModTime().Equal(candidates[j].info.ModTime()) {
			return candidates[i].info.ModTime().After(candidates[j].info.ModTime())
		}
		return candidates[i].path < candidates[j].path
	})
	return candidates
}

func readLogTail(path string, size int64) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	offset := int64(0)
	if size > verificationLogTailBytes {
		offset = size - verificationLogTailBytes
	}
	if offset > 0 {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			return ""
		}
	}
	data, err := io.ReadAll(io.LimitReader(f, verificationLogTailBytes))
	if err != nil {
		return ""
	}
	return string(data)
}

// FindVerificationURLInAgyLogs looks up the latest VALIDATION_REQUIRED continuation
// URL in extra text or recent agy log files under home (or os.UserHomeDir when empty).
func FindVerificationURLInAgyLogs(home, sessionID, extra string, maxAge time.Duration) string {
	if u := ExtractVerificationURL(extra); u != "" {
		return u
	}
	home = strings.TrimSpace(home)
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	if home == "" {
		return ""
	}
	var cutoff time.Time
	if maxAge > 0 {
		cutoff = time.Now().Add(-maxAge)
	}
	candidates := collectRecentAgyLogs(home, cutoff)
	if len(candidates) == 0 {
		return ""
	}
	tails := make([]string, len(candidates))
	sessionID = strings.TrimSpace(sessionID)
	if sessionID != "" {
		marker := verificationPromptMarker + sessionID
		for i, cand := range candidates {
			tail := readLogTail(cand.path, cand.info.Size())
			tails[i] = tail
			idx := strings.LastIndex(tail, marker)
			if idx < 0 {
				continue
			}
			segment := tail[idx:]
			if next := strings.Index(segment[len(marker):], verificationPromptMarker); next >= 0 {
				segment = segment[:len(marker)+next]
			}
			if strings.Contains(segment, "VALIDATION_REQUIRED") || strings.Contains(strings.ToLower(segment), "verify your account") {
				if u := ExtractVerificationURL(segment); u != "" {
					return u
				}
			}
		}
	}
	for i, cand := range candidates {
		tail := tails[i]
		if tail == "" {
			tail = readLogTail(cand.path, cand.info.Size())
		}
		idx := strings.LastIndex(tail, "VALIDATION_REQUIRED")
		if idx < 0 {
			continue
		}
		start := idx - 4096
		if start < 0 {
			start = 0
		}
		end := idx + 8192
		if end > len(tail) {
			end = len(tail)
		}
		if u := ExtractVerificationURL(tail[start:end]); u != "" {
			return u
		}
	}
	return ""
}
