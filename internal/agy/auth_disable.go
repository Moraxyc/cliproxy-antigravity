package agy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

const ErrorCodeTOSDisabled = "agy_tos_disabled"

// StructuredTOSError marks an error classified from a structured upstream
// Terms-of-Service / suspension reason. Only this wrapper can authorize a
// host.auth.save disable when auto_disable_tos is enabled; plain-text banners,
// streamed text, and free-form stderr never produce it.
type StructuredTOSError struct {
	Err error
}

func (e *StructuredTOSError) Error() string {
	if e == nil || e.Err == nil {
		return ""
	}
	return e.Err.Error()
}

func (e *StructuredTOSError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// AuthSaveFunc is the host.auth.save bridge, replaceable in unit tests.
var AuthSaveFunc = func(name string, rawJSON json.RawMessage) (pluginabi.HostAuthSaveResponse, error) {
	return pluginabi.HostAuthSave(name, rawJSON)
}

// HandleTOSFailover asks the host to disable all matching agy auth records for
// home when auto_disable_tos is enabled and err carries a StructuredTOSError.
// Only after confirming at least one matching record exists and none remain
// enabled does it convert the error into a retryable 503 (agy_tos_disabled) so
// CLIProxyAPI can fail over silently within the same request.
func HandleTOSFailover(home string, err error) error {
	if !config.Current().AutoDisableTOS {
		return err
	}
	var unconfirmed *UnconfirmedTOSError
	if errors.As(err, &unconfirmed) {
		log.Printf("cliproxy-antigravity: ToS failover: account home %q returned a Terms of Service banner without a structured suspension reason; left enabled for manual review", home)
		return err
	}
	var violation *StructuredTOSError
	if !errors.As(err, &violation) {
		return err
	}
	disabled, saveErr := DisableAgyAuthForHome(CurrentAuthDir(), home)
	if saveErr != nil {
		log.Printf("cliproxy-antigravity: ToS failover: %v", saveErr)
	}
	if !disabled {
		return err
	}
	return pluginabi.NewRetryableErrorAfter(ErrorCodeTOSDisabled, violation.Error(), http.StatusServiceUnavailable, 1)
}

type agyAuthTarget struct {
	Type     string `json:"type"`
	Home     string `json:"home"`
	Disabled bool   `json:"disabled"`
}

func (a agyAuthTarget) matches(home string) bool {
	if !strings.EqualFold(strings.TrimSpace(a.Type), config.ProviderID) {
		return false
	}
	candidate, err := config.ValidateWorkdir(a.Home)
	return err == nil && candidate == home
}

// DisableAgyAuthForHome confirms that at least one matching auth exists for the
// explicit account home and that none remain enabled after host.auth.save calls.
// The host owns all credential writes.
func DisableAgyAuthForHome(authDir, home string) (bool, error) {
	// Credentials using the process HOME cannot be identified by an empty home.
	if strings.TrimSpace(home) == "" {
		return false, nil
	}
	home, err := config.ValidateWorkdir(home)
	if err != nil {
		return false, err
	}
	if strings.TrimSpace(authDir) == "" {
		if pluginabi.HasHostCaller() {
			return disableAgyAuthViaHostList(home)
		}
		return false, nil
	}
	entries, err := os.ReadDir(authDir)
	if err != nil {
		return false, err
	}
	var matched bool
	var saveErrors []error
	for _, entry := range entries {
		if !isRegularAgyAuthFile(entry) {
			continue
		}
		path := filepath.Join(authDir, entry.Name())
		raw, err := os.ReadFile(path)
		var target agyAuthTarget
		if err != nil || json.Unmarshal(raw, &target) != nil || !target.matches(home) {
			continue
		}
		matched = true
		if !target.Disabled {
			if err := disableAuthFile(path, home, raw); err != nil {
				saveErrors = append(saveErrors, fmt.Errorf("disable %s: %w", entry.Name(), err))
			}
		}
	}
	if !matched {
		return false, nil
	}
	disabled, err := confirmAgyAuthDisabled(authDir, home)
	return disabled, errors.Join(append(saveErrors, err)...)
}

func disableAgyAuthViaHostList(home string) (bool, error) {
	entries, err := pluginabi.HostAuthList()
	if err != nil {
		return false, err
	}
	var matched bool
	var saveErrors []error
	for _, entry := range entries {
		if entry.AuthIndex == "" || entry.Name == "" || entry.RuntimeOnly {
			continue
		}
		resp, errGet := pluginabi.HostAuthGet(entry.AuthIndex)
		if errGet != nil || len(resp.JSON) == 0 {
			continue
		}
		var target agyAuthTarget
		if json.Unmarshal(resp.JSON, &target) != nil || !target.matches(home) {
			continue
		}
		matched = true
		if target.Disabled {
			continue
		}
		var doc map[string]json.RawMessage
		if err := json.Unmarshal(resp.JSON, &doc); err != nil {
			saveErrors = append(saveErrors, fmt.Errorf("disable %s: %w", entry.Name, err))
			continue
		}
		doc["disabled"] = json.RawMessage("true")
		encoded, err := json.Marshal(doc)
		if err != nil {
			saveErrors = append(saveErrors, fmt.Errorf("disable %s: %w", entry.Name, err))
			continue
		}
		if _, err := AuthSaveFunc(entry.Name, encoded); err != nil {
			saveErrors = append(saveErrors, fmt.Errorf("disable %s: %w", entry.Name, err))
		}
	}
	if !matched {
		return false, nil
	}
	// Re-inspect host auth list to confirm none remain enabled.
	recheck, err := pluginabi.HostAuthList()
	if err != nil {
		return false, errors.Join(append(saveErrors, err)...)
	}
	found := false
	for _, entry := range recheck {
		if entry.AuthIndex == "" {
			continue
		}
		resp, errGet := pluginabi.HostAuthGet(entry.AuthIndex)
		if errGet != nil || len(resp.JSON) == 0 {
			continue
		}
		var target agyAuthTarget
		if json.Unmarshal(resp.JSON, &target) == nil && target.matches(home) {
			if !target.Disabled && !entry.Disabled {
				return false, errors.Join(saveErrors...)
			}
			found = true
		}
	}
	return found, errors.Join(saveErrors...)
}

func confirmAgyAuthDisabled(authDir, home string) (bool, error) {
	entries, err := os.ReadDir(authDir)
	if err != nil {
		return false, err
	}
	var found bool
	for _, entry := range entries {
		path := filepath.Join(authDir, entry.Name())
		linked := entry.Type()&os.ModeSymlink != 0 && strings.HasSuffix(strings.ToLower(entry.Name()), ".json")
		switch {
		case isRegularAgyAuthFile(entry):
		case linked:
			// The host can load linked JSON. Inspect it without offering it to AuthSaveFunc.
			target, err := os.Stat(path)
			if err != nil {
				return false, err
			}
			if !target.Mode().IsRegular() {
				return false, fmt.Errorf("auth link %s does not point to a regular file", entry.Name())
			}
		default:
			continue
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return false, err
		}
		var target agyAuthTarget
		if err := json.Unmarshal(raw, &target); err != nil {
			if linked {
				return false, fmt.Errorf("inspect auth link %s: %w", entry.Name(), err)
			}
			continue
		}
		if target.matches(home) {
			if !target.Disabled {
				return false, nil
			}
			found = true
		}
	}
	return found, nil
}

func isRegularAgyAuthFile(entry os.DirEntry) bool {
	return entry.Type().IsRegular() && strings.HasSuffix(strings.ToLower(entry.Name()), ".json")
}

func isDisabledAgyAuth(raw []byte, home string) bool {
	var target agyAuthTarget
	return json.Unmarshal(raw, &target) == nil && target.Disabled && target.matches(home)
}

func disableAuthFile(path, home string, raw []byte) error {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		return err
	}
	doc["disabled"] = json.RawMessage("true")
	encoded, err := json.Marshal(doc)
	if err != nil {
		return err
	}

	// This reread narrows the race window but is not a compare-and-swap.
	// The host or an operator can still change the document before the save.
	current, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if !bytes.Equal(current, raw) {
		if isDisabledAgyAuth(current, home) {
			return nil
		}
		return errors.New("auth file changed while preparing the disable")
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("auth file is no longer a regular file")
	}
	_, err = AuthSaveFunc(filepath.Base(path), encoded)
	if err != nil {
		// A concurrent disable can have succeeded even when this save failed.
		if latest, readErr := os.ReadFile(path); readErr == nil && isDisabledAgyAuth(latest, home) {
			return nil
		}
	}
	return err
}
