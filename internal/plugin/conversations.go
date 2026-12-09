package plugin

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/acp"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/agy"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/openai"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

const conversationPrefix = "agy.v1."

type ConversationRef struct {
	NativeID string `json:"id"`
	Home     string `json:"home"`
	Managed  bool   `json:"managed,omitempty"`
}

// A signed, stateless ID survives plugin/host restarts without exposing emails or
// paths. Publish the signing key atomically so concurrent processes sharing the
// config directory can't mint IDs with two different keys.
func conversationKey() ([]byte, error) {
	base, err := os.UserConfigDir()
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(base, config.PluginID)
	path := filepath.Join(dir, "conversation.key")
	readKey := func() ([]byte, error) {
		key, err := os.ReadFile(path)
		if err == nil && len(key) != sha256.Size {
			return nil, errors.New("invalid conversation key length")
		}
		return key, err
	}
	if key, err := readKey(); !errors.Is(err, os.ErrNotExist) {
		return key, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	key := make([]byte, sha256.Size)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp(dir, ".conversation-key-*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(tmp.Name())
	_, writeErr := tmp.Write(key)
	closeErr := tmp.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		return nil, err
	}
	if err := os.Link(tmp.Name(), path); errors.Is(err, os.ErrExist) {
		return readKey()
	} else if err != nil {
		return nil, err
	}
	return key, nil
}

func signConversation(key, body []byte) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(conversationPrefix))
	mac.Write(body)
	return mac.Sum(nil)
}

func (ref ConversationRef) ClientID() string {
	if ref.NativeID == "" || ref.Home == "" {
		return ""
	}
	key, err := conversationKey()
	if err != nil {
		// Stateless clients still get their answer; never emit an unbound native ID.
		return ""
	}
	body, _ := json.Marshal(ref)
	return conversationPrefix + base64.RawURLEncoding.EncodeToString(append(body, signConversation(key, body)...))
}

func ParseConversation(id string) (ConversationRef, error) {
	var ref ConversationRef
	invalid := pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, "Invalid Antigravity conversation ID. Use the ID from a successful proxy response, or omit it and send the chat history to start a new session.", http.StatusBadRequest)
	if !strings.HasPrefix(id, conversationPrefix) || len(id) > 4096 {
		return ref, invalid
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(strings.TrimPrefix(id, conversationPrefix))
	if err != nil || len(raw) <= sha256.Size {
		return ref, invalid
	}
	key, err := conversationKey()
	if err != nil {
		return ref, pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, "Antigravity conversation routing is temporarily unavailable.", http.StatusServiceUnavailable)
	}
	body, sig := raw[:len(raw)-sha256.Size], raw[len(raw)-sha256.Size:]
	if !hmac.Equal(sig, signConversation(key, body)) || json.Unmarshal(body, &ref) != nil || ref.NativeID == "" || ref.Home == "" {
		return ConversationRef{}, invalid
	}
	return ref, nil
}

func ParseHandoff(headers http.Header) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(headers.Get(agytypes.HandoffHeader))) {
	case "true":
		return true, nil
	case "", "false":
		return false, nil
	default:
		return false, pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, agytypes.HandoffHeader+" must be true or false.", http.StatusBadRequest)
	}
}

func ownerUnavailable() error {
	return pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, "The Antigravity account for this conversation is unavailable. Retry when it is available, or use "+agytypes.HandoffHeader+": true and send the chat history to continue on another account.", http.StatusConflict)
}

func alternateUnavailable() error {
	return pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, "No other enabled Antigravity account is available for this model.", http.StatusConflict)
}

func handoffNeedsID() error {
	return pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, "Continuing on another account requires a conversation ID returned by this proxy.", http.StatusBadRequest)
}

func schedulerReject(err error) pluginabi.SchedulerResponse {
	pe := pluginabi.AsError(err)
	return pluginabi.SchedulerResponse{
		Handled:                 true,
		Reject:                  true,
		RejectCode:              pe.Code,
		RejectReason:            pe.Message,
		RejectHTTPStatus:        pe.HTTPStatus,
		RejectRetryAfterSeconds: pe.RetryAfterSeconds,
	}
}

type cachedExhaustedCandidates struct {
	byID         map[string]*pluginabi.Error
	excludedIDs  []string
	earliestErr  *pluginabi.Error
	hasRemaining bool
}

func earlierRetryError(a, b *pluginabi.Error) *pluginabi.Error {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	if b.RetryAfterSeconds > 0 && (a.RetryAfterSeconds <= 0 || b.RetryAfterSeconds < a.RetryAfterSeconds) {
		return b
	}
	return a
}

func findCachedExhaustedCandidates(cfg config.Config, req pluginabi.SchedulerRequest) cachedExhaustedCandidates {
	var out cachedExhaustedCandidates
	if !cfg.LimitsTracking || strings.TrimSpace(req.Model) == "" || len(req.Candidates) == 0 {
		return out
	}
	for _, candidate := range req.Candidates {
		if candidate.ID == "" {
			continue
		}
		if !strings.EqualFold(candidate.Provider, config.ProviderID) {
			out.hasRemaining = true
			continue
		}
		if out.byID[candidate.ID] != nil {
			continue
		}
		if pe := agy.CachedExhaustedModelError(cfg, candidate.Attributes[agytypes.SessionHomeAttr], req.Model); pe != nil {
			if out.byID == nil {
				out.byID = make(map[string]*pluginabi.Error, len(req.Candidates))
			}
			out.byID[candidate.ID] = pe
			out.excludedIDs = append(out.excludedIDs, candidate.ID)
			out.earliestErr = earlierRetryError(out.earliestErr, pe)
			continue
		}
		out.hasRemaining = true
	}
	return out
}

func pickHigherPriorityCandidate(best *pluginabi.SchedulerResponse, bestPriority *int, candidate pluginabi.SchedulerCandidate) {
	if !best.Handled || candidate.Priority > *bestPriority || (candidate.Priority == *bestPriority && candidate.ID < best.AuthID) {
		*best = pluginabi.SchedulerResponse{Handled: true, AuthID: candidate.ID}
		*bestPriority = candidate.Priority
	}
}

// PickConversationAccount overrides CLIProxyAPI's candidate selection for native resumes,
// explicit handoffs, warm ACP transcript affinity, and cached quota-exhausted exclusions.
func PickConversationAccount(req pluginabi.SchedulerRequest) (pluginabi.SchedulerResponse, error) {
	if !agy.ContainsFold(req.Providers, config.ProviderID) && !strings.EqualFold(req.Provider, config.ProviderID) {
		return pluginabi.SchedulerResponse{}, nil
	}
	id := agytypes.RequestConversationID(agytypes.ConversationFields{}, req.Options.Headers, req.Options.Metadata)
	handoff, err := ParseHandoff(req.Options.Headers)
	if err != nil {
		return schedulerReject(err), nil
	}
	cfg := config.Current()
	exhausted := findCachedExhaustedCandidates(cfg, req)
	if !strings.HasPrefix(id, conversationPrefix) {
		if handoff {
			return schedulerReject(handoffNeedsID()), nil
		}
		if cfg.IsACPFat() {
			if tKey := strings.TrimSpace(req.Options.Headers.Get(agytypes.ACPAffinityHeader)); tKey != "" {
				if homeHash := acp.LookupAffinity(tKey); homeHash != "" {
					var best pluginabi.SchedulerResponse
					var priority int
					for _, candidate := range req.Candidates {
						if candidate.ID == "" || !strings.EqualFold(candidate.Provider, config.ProviderID) {
							continue
						}
						if candidate.Attributes[agytypes.SessionHomeAttr] != homeHash || exhausted.byID[candidate.ID] != nil {
							continue
						}
						pickHigherPriorityCandidate(&best, &priority, candidate)
					}
					if best.Handled {
						return best, nil
					}
					// Soft affinity: fall back to CLIProxyAPI strategy when the warm account is unavailable or exhausted.
				}
			}
		}
		if len(exhausted.excludedIDs) > 0 {
			if exhausted.hasRemaining {
				return pluginabi.SchedulerResponse{Handled: false, ExcludeCandidates: exhausted.excludedIDs}, nil
			}
			if cfg.EnforceLimits && exhausted.earliestErr != nil {
				return schedulerReject(exhausted.earliestErr), nil
			}
		}
		return pluginabi.SchedulerResponse{}, nil
	}
	ref, err := ParseConversation(id)
	if err != nil {
		return schedulerReject(err), nil
	}
	var (
		best             pluginabi.SchedulerResponse
		priority         int
		fallback         pluginabi.SchedulerResponse
		fallbackPriority int
		fallbackErr      *pluginabi.Error
	)
	for _, candidate := range req.Candidates {
		home := candidate.Attributes[agytypes.SessionHomeAttr]
		if candidate.ID == "" || !strings.EqualFold(candidate.Provider, config.ProviderID) || home == "" {
			continue
		}
		sameHome := home == ref.Home
		if (sameHome && handoff) || (!sameHome && !handoff) {
			continue
		}
		if handoff {
			if pe := exhausted.byID[candidate.ID]; pe != nil {
				fallbackErr = earlierRetryError(fallbackErr, pe)
				pickHigherPriorityCandidate(&fallback, &fallbackPriority, candidate)
				continue
			}
		}
		pickHigherPriorityCandidate(&best, &priority, candidate)
	}
	if !best.Handled {
		if handoff {
			if fallback.Handled {
				if cfg.EnforceLimits && fallbackErr != nil {
					return schedulerReject(fallbackErr), nil
				}
				return fallback, nil
			}
			return schedulerReject(alternateUnavailable()), nil
		}
		return schedulerReject(ownerUnavailable()), nil
	}
	return best, nil
}

// ConversationRoutingHeaders copies routing hints from the request body into headers
// because the scheduler sees headers and metadata, not the JSON body.
func ConversationRoutingHeaders(body []byte) http.Header {
	if len(body) == 0 {
		return nil
	}
	cfg := config.Current()
	if cfg.IsACPFat() && acp.HasAffinity() {
		var chatReq openai.CompletionRequest
		if json.Unmarshal(body, &chatReq) != nil {
			return nil
		}
		if cfg.StripClientMetadata {
			openai.StripClientMetadata(chatReq.Messages)
		}
		id := agytypes.RequestConversationID(chatReq.ConversationFields, nil, nil)
		if strings.HasPrefix(id, conversationPrefix) {
			return http.Header{http.CanonicalHeaderKey(agytypes.ConversationHeader): []string{id}}
		}
		if last := openai.LastAssistantIndex(chatReq.Messages); last >= 0 && last < len(chatReq.Messages)-1 {
			tKey := acp.TranscriptKey(chatReq.Tools, chatReq.Messages[:last+1])
			if acp.LookupAffinity(tKey) != "" {
				return http.Header{http.CanonicalHeaderKey(agytypes.ACPAffinityHeader): []string{tKey}}
			}
		}
		return nil
	}
	id := agytypes.RequestConversationID(agytypes.ReadConversationFields(body), nil, nil)
	if strings.HasPrefix(id, conversationPrefix) {
		return http.Header{http.CanonicalHeaderKey(agytypes.ConversationHeader): []string{id}}
	}
	return nil
}

func ResolveConversation(id string, headers http.Header, dest ConversationRef) (nativeID string, handoff bool, err error) {
	handoff, err = ParseHandoff(headers)
	if err != nil {
		return "", false, err
	}
	if strings.HasPrefix(id, conversationPrefix) {
		source, err := ParseConversation(id)
		if err != nil {
			return "", false, err
		}
		if handoff {
			if !dest.Managed || dest.Home == "" || dest.Home == source.Home {
				return "", false, alternateUnavailable()
			}
			return "", true, nil
		}
		if dest.Home != source.Home || (source.Managed && !dest.Managed) {
			return "", false, ownerUnavailable()
		}
		return source.NativeID, false, nil
	}
	if handoff {
		return "", false, handoffNeedsID()
	}
	if id != "" && dest.Managed {
		return "", false, pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, "This older Antigravity conversation ID has no account binding. Omit the ID and send the chat history to start a new session.", http.StatusBadRequest)
	}
	return id, false, nil
}
