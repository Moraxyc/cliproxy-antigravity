// Package agytypes defines shared backend wire types, header constants, and stateless helpers.
package agytypes

import (
	"encoding/json"
	"net/http"
	"strings"
)

const (
	ConversationHeader = "X-AGY-Conversation-ID"
	// PromptBytesHeader carries the built prompt byte size on mode: print routes.
	PromptBytesHeader = "X-AGY-Prompt-Bytes"
	// PromptStagedHeader carries the staged prompt size on translated routes.
	PromptStagedHeader = "X-AGY-Prompt-Staged"
	HandoffHeader      = "X-AGY-Continue-On-Another-Account"
	ACPAffinityHeader  = "X-AGY-ACP-Transcript"
	ACPSessionHeader   = "X-AGY-ACP-Session"
	SessionHomeAttr    = "agy_session_home"
)

type Usage struct {
	// Retain cumulative counters internally, but report only the newest turn's
	// usage to CLIProxyAPI so hidden ACP repair/continuation turns do not
	// multiply prompt token accounting.
	Latest          *Usage `json:"-"`
	InputTokens     int    `json:"input_tokens"`
	OutputTokens    int    `json:"output_tokens"`
	ThinkingTokens  int    `json:"thinking_tokens"`
	CacheReadTokens int    `json:"cache_read_tokens"`
	TotalTokens     int    `json:"total_tokens"`
}

// AddTurn accumulates next into u while preserving the newest turn in u.Latest.
func (u *Usage) AddTurn(next Usage) {
	latest := next
	if next.Latest != nil {
		latest = *next.Latest
	}
	latest.Latest = nil
	u.InputTokens += next.InputTokens
	u.OutputTokens += next.OutputTokens
	u.ThinkingTokens += next.ThinkingTokens
	u.CacheReadTokens += next.CacheReadTokens
	u.TotalTokens += next.TotalTokens
	u.Latest = &latest
}

// Reported returns the usage exposed to CLIProxyAPI and OpenAI clients.
func (u Usage) Reported() Usage {
	if u.Latest != nil {
		return *u.Latest
	}
	return u
}

// IncludePrintCache converts native print usage, which reports cache reads
// separately from input, into the normalized ACP shape. Never call it on
// internal round trips that were already normalized.
func (u *Usage) IncludePrintCache() {
	if u.CacheReadTokens <= 0 {
		return
	}
	if u.TotalTokens == 0 || u.TotalTokens == u.InputTokens+u.OutputTokens {
		u.TotalTokens = u.InputTokens + u.OutputTokens + u.CacheReadTokens
	}
	u.InputTokens += u.CacheReadTokens
}

type CacheMetricsUsage struct {
	InputTokens      *int `json:"inputTokens"`
	CachedReadTokens *int `json:"cachedReadTokens"`
}

// TurnCompletion records ACP turn activity counts without storing payloads.
type TurnCompletion struct {
	UnsupportedRequest bool
	StagedReadOnly     bool
	StagedRead         bool
	Stop               string
	ThoughtBytes       int
	Calls              int
	Updates            int
	Permissions        int
}

func (c TurnCompletion) CanContinue() bool {
	return (c.Stop == "" || c.Stop == "end_turn") && !c.UnsupportedRequest && c.Calls == 0 && c.Updates == 0 && c.Permissions == 0
}

type ClientCall struct {
	ID, Name  string
	Arguments json.RawMessage
}
type Result struct {
	CanContinueEmpty   bool           `json:"-"`
	NativeTools        bool           `json:"-"`
	ClientCalls        []ClientCall   `json:"-"`
	ClientCallError    string         `json:"-"`
	Completion         TurnCompletion `json:"-"`
	ConfirmedReference bool           `json:"-"`
	ConversationID     string         `json:"conversation_id"`
	Status             string         `json:"status"`
	Response           string         `json:"response"`
	Thinking           string         `json:"thinking,omitempty"`
	Error              string         `json:"error"`
	DurationSeconds    float64        `json:"duration_seconds"`
	NumTurns           int            `json:"num_turns"`
	Usage              Usage          `json:"usage"`
	// DeniedActions lists native tool calls print mode soft-denied. agy
	// cancels the turn on the first one, so it explains an empty response.
	DeniedActions []DeniedAction     `json:"denied_actions"`
	PromptBytes   int                `json:"-"`
	StagedBytes   int                `json:"-"`
	SessionPath   string             `json:"-"`
	CacheMetrics  *CacheMetricsUsage `json:"-"`
}

type DeniedAction struct {
	Action      string `json:"action"`
	DisplayName string `json:"display_name"`
}

// NativeToolDenyRules are the agy actions deny_native_tools refuses. Web search
// turns forbid URL fetching too, so the list is the same for every turn.
var NativeToolDenyRules = []string{"command", "write_file", "mcp", "execute_url"}

func CoveredByNativeToolDeny(action string) bool {
	for _, rule := range NativeToolDenyRules {
		if action == rule {
			return true
		}
	}
	return false
}

type StreamEvent struct {
	Event          string `json:"event"`
	Message        string `json:"message"`
	ConversationID string `json:"conversation_id,omitempty"`
	StepUpdate     struct {
		StepIndex int    `json:"step_index"`
		StepType  string `json:"step_type"`
		State     string `json:"state"`
		TextDelta string `json:"text_delta"`
	} `json:"step_update"`
	Result *Result `json:"result"`

	// Some older builds can emit a terminal result without an event wrapper.
	Status        string         `json:"status"`
	Response      string         `json:"response"`
	Error         string         `json:"error"`
	Usage         Usage          `json:"usage"`
	DeniedActions []DeniedAction `json:"denied_actions"`
}

type Options struct {
	NativeModel     string
	OutputFormat    string
	ConversationID  string
	ReasoningEffort string
	HasTools        bool
	HasVideo        bool
	WebSearch       bool
	// OnStreamGrace releases deferred reasoning after the optional grace period.
	OnStreamGrace func() error
}

type ConversationFields struct {
	ConversationID string `json:"conversation_id,omitempty"`
	SessionID      string `json:"session_id,omitempty"`
}

func ReadConversationFields(body []byte) ConversationFields {
	var ids ConversationFields
	_ = json.Unmarshal(body, &ids)
	return ids
}

func RequestConversationID(ids ConversationFields, headers http.Header, metadata map[string]any) string {
	for _, value := range []string{
		ids.ConversationID, ids.SessionID, headers.Get(ConversationHeader),
		headers.Get("X-Conversation-ID"), headers.Get("Conversation-ID"),
	} {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	for _, field := range []string{"conversation_id", "agy_conversation_id", "session_id"} {
		if value, _ := metadata[field].(string); strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func NonEmpty(value, fallback string) string {
	if strings.TrimSpace(value) != "" {
		return strings.TrimSpace(value)
	}
	return fallback
}
