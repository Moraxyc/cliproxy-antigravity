package pluginabi

import (
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strings"
	"time"
)

const (
	MethodPluginRegister           = "plugin.register"
	MethodPluginReconfigure        = "plugin.reconfigure"
	MethodModelRegister            = "model.register"
	MethodModelStatic              = "model.static"
	MethodModelForAuth             = "model.for_auth"
	MethodModelRoute               = "model.route"
	MethodSchedulerPick            = "scheduler.pick"
	MethodInterceptBefore          = "request.intercept_before"
	MethodInterceptAfter           = "request.intercept_after"
	MethodExecutorIdentifier       = "executor.identifier"
	MethodExecutorExecute          = "executor.execute"
	MethodExecutorExecuteStream    = "executor.execute_stream"
	MethodExecutorCountTokens      = "executor.count_tokens"
	MethodExecutorHTTPRequest      = "executor.http_request"
	MethodManagementRegister       = "management.register"
	MethodManagementHandle         = "management.handle"
	MethodQuotaIdentifier          = "quota.identifier"
	MethodQuotaDescribe            = "quota.describe"
	MethodQuotaFetch               = "quota.fetch"
	MethodQuotaReset               = "quota.reset"
	MethodAuthIdentifier           = "auth.identifier"
	MethodAuthParse                = "auth.parse"
	MethodAuthLoginStart           = "auth.login.start"
	MethodAuthLoginPoll            = "auth.login.poll"
	MethodAuthRefresh              = "auth.refresh"
	MethodHostStreamEmit           = "host.stream.emit"
	MethodHostStreamClose          = "host.stream.close"
	MethodHostLog                  = "host.log"
	MethodHostAuthList             = "host.auth.list"
	MethodHostAuthGet              = "host.auth.get"
	MethodHostAuthGetRuntime       = "host.auth.get_runtime"
	MethodHostAuthSave             = "host.auth.save"
	MethodHostAuthModels           = "host.auth.models"
	MethodHostRoutingResetCooldown = "host.routing.reset_cooldown"
	MethodHostContextDone          = "host.context.done"
	MethodHostContextWait          = "host.context.wait"
	MethodPluginQuiesce            = "plugin.quiesce"
	MethodPluginShutdown           = "plugin.shutdown"
)

// Error codes CLIProxyAPI's routing and cooldown pipeline recognizes (pluginabi.ErrorCode*).
const (
	// ErrorCodeCredentialQuota marks a 429 refusal as applying to the entire credential across all models.
	ErrorCodeCredentialQuota = "credential_quota"
	// ErrorCodeTransientRateLimit cools only the reporting model until RetryAfterSeconds without quota backoff.
	ErrorCodeTransientRateLimit = "transient_rate_limit"
	// ErrorCodeRequestScoped marks a failure caused by the request itself: no cooldown, no credential rotation.
	ErrorCodeRequestScoped = "request_scoped"
	// ErrorCodeForceCooldown enforces cooldown even when cooling is disabled for the credential.
	ErrorCodeForceCooldown = "force_cooldown"
	// ErrorCodeStreamTruncated marks an accepted upstream stream that ended without a completion frame.
	ErrorCodeStreamTruncated = "stream_truncated"
	// ErrorCodeConnectionLifecycle marks client disconnect or session-close failures that must skip cooldown.
	ErrorCodeConnectionLifecycle = "connection_lifecycle"
	// ErrorCodeTransientTransport marks a pre-HTTP dial/TLS/DNS/reset failure that skips cooldown.
	ErrorCodeTransientTransport = "transient_transport"
	// ErrorCodeModelNotFound cools only the requested model as unsupported.
	ErrorCodeModelNotFound = "model_not_found"
	// ErrorCodeNotImplemented keeps optional capability refusals availability-neutral.
	ErrorCodeNotImplemented = "not_implemented"
)

// StatusClientClosedRequest is the nginx-style status CLIProxyAPI uses when a
// client aborts the request before execution finishes (context.Canceled).
const StatusClientClosedRequest = 499

type Envelope struct {
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *EnvelopeError  `json:"error,omitempty"`
}

type EnvelopeError struct {
	Code       string `json:"code"`
	Message    string `json:"message"`
	Retryable  bool   `json:"retryable,omitempty"`
	HTTPStatus int    `json:"http_status,omitempty"`
	// RetryAfterSeconds feeds CLIProxyAPI's cooldown and the client Retry-After header.
	RetryAfterSeconds int  `json:"retry_after_seconds,omitempty"`
	CredentialScoped  bool `json:"credential_scoped,omitempty"`
}

type Error struct {
	Code              string
	Message           string
	HTTPStatus        int
	Retryable         bool
	RetryAfterSeconds int
	CredentialScoped  bool
}

func (e *Error) Error() string { return e.Message }

func (e *Error) EnvelopeError() *EnvelopeError {
	return &EnvelopeError{
		Code:              e.Code,
		Message:           e.Message,
		Retryable:         e.Retryable,
		HTTPStatus:        e.HTTPStatus,
		RetryAfterSeconds: e.RetryAfterSeconds,
		CredentialScoped:  e.CredentialScoped,
	}
}

func AsError(err error) *Error {
	if err == nil {
		return &Error{Code: "plugin_error", Message: "unknown error", HTTPStatus: 500}
	}
	var pe *Error
	if errors.As(err, &pe) {
		return pe
	}
	return &Error{Code: "plugin_error", Message: err.Error(), HTTPStatus: 500}
}

func NewError(code, message string, status int) error {
	return &Error{Code: code, Message: message, HTTPStatus: status}
}

func NewRetryableError(code, message string, status int) error {
	return &Error{Code: code, Message: message, HTTPStatus: status, Retryable: true}
}

// NewRetryableErrorAfter marks a transient upstream failure retryable and
// carries an advisory cooldown for hosts that honor retry_after_seconds.
func NewRetryableErrorAfter(code, message string, status, retryAfterSeconds int) error {
	return &Error{Code: code, Message: message, HTTPStatus: status, Retryable: true, RetryAfterSeconds: retryAfterSeconds}
}

func OKEnvelope(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return json.Marshal(Envelope{OK: true, Result: raw})
}

func MustErrorEnvelope(pe *Error) []byte {
	raw, _ := json.Marshal(Envelope{OK: false, Error: pe.EnvelopeError()})
	return raw
}

type LifecycleRequest struct {
	ConfigYAML    []byte `json:"config_yaml"`
	SchemaVersion uint32 `json:"schema_version"`
}

type Registration struct {
	SchemaVersion uint32                 `json:"schema_version"`
	Metadata      Metadata               `json:"metadata"`
	Capabilities  RegistrationCapability `json:"capabilities"`
}

type Metadata struct {
	Name             string
	Version          string
	Author           string
	GitHubRepository string
	Logo             string
	ConfigFields     []ConfigField
}

type ConfigFieldType string

const (
	ConfigFieldTypeString  ConfigFieldType = "string"
	ConfigFieldTypeNumber  ConfigFieldType = "number"
	ConfigFieldTypeInteger ConfigFieldType = "integer"
	ConfigFieldTypeBoolean ConfigFieldType = "boolean"
	ConfigFieldTypeEnum    ConfigFieldType = "enum"
	ConfigFieldTypeArray   ConfigFieldType = "array"
	ConfigFieldTypeObject  ConfigFieldType = "object"
)

type ConfigField struct {
	Name        string
	Type        ConfigFieldType
	Default     any
	EnumValues  []string
	Description string
}

type RegistrationCapability struct {
	Scheduler                        bool     `json:"scheduler"`
	SchedulerAcrossPriorities        bool     `json:"scheduler_across_priorities"`
	RequestInterceptor               bool     `json:"request_interceptor"`
	RequestInterceptorOmitBodyBefore bool     `json:"request_interceptor_omit_body_before,omitempty"`
	RequestInterceptorOmitBodyAfter  bool     `json:"request_interceptor_omit_body_after,omitempty"`
	ModelRegistrar                   bool     `json:"model_registrar"`
	ModelProvider                    bool     `json:"model_provider"`
	ModelRouter                      bool     `json:"model_router"`
	Executor                         bool     `json:"executor"`
	ExecutorModelScope               string   `json:"executor_model_scope"`
	ExecutorInputFormats             []string `json:"executor_input_formats"`
	ExecutorOutputFormats            []string `json:"executor_output_formats"`
	ManagementAPI                    bool     `json:"management_api"`
	QuotaProvider                    bool     `json:"quota_provider"`
	AuthProvider                     bool     `json:"auth_provider"`
}

type IdentifierResponse struct {
	Identifier string `json:"identifier"`
}

type ModelRegistrationResponse struct {
	Provider string      `json:"Provider"`
	Models   []ModelInfo `json:"Models"`
}

type ModelResponse struct {
	Provider string      `json:"Provider"`
	Models   []ModelInfo `json:"Models"`
}

type ModelAlias struct {
	Name  string
	Alias string
}

type HostConfigSummary struct {
	AuthDir          string
	ProxyURL         string
	ForceModelPrefix bool
	OAuthModelAlias  map[string][]ModelAlias
	ExcludedModels   map[string][]string
}

type AuthModelRequest struct {
	AuthID         string
	AuthProvider   string
	Metadata       map[string]any
	Host           HostConfigSummary
	HostCallbackID string `json:"host_callback_id,omitempty"`
}

type ThinkingSupport struct {
	Min            int      `json:"Min,omitempty"`
	Max            int      `json:"Max,omitempty"`
	ZeroAllowed    bool     `json:"ZeroAllowed,omitempty"`
	DynamicAllowed bool     `json:"DynamicAllowed,omitempty"`
	DisableType    string   `json:"DisableType,omitempty"`
	Levels         []string `json:"Levels,omitempty"`
}

type ModelInfo struct {
	ID                         string           `json:"ID"`
	Object                     string           `json:"Object"`
	OwnedBy                    string           `json:"OwnedBy"`
	Type                       string           `json:"Type,omitempty"`
	DisplayName                string           `json:"DisplayName"`
	Name                       string           `json:"Name"`
	Description                string           `json:"Description"`
	InputTokenLimit            int64            `json:"InputTokenLimit,omitempty"`
	OutputTokenLimit           int64            `json:"OutputTokenLimit,omitempty"`
	SupportedGenerationMethods []string         `json:"SupportedGenerationMethods"`
	ContextLength              int64            `json:"ContextLength,omitempty"`
	MaxCompletionTokens        int64            `json:"MaxCompletionTokens,omitempty"`
	SupportedParameters        []string         `json:"SupportedParameters,omitempty"`
	SupportedInputModalities   []string         `json:"SupportedInputModalities,omitempty"`
	SupportedOutputModalities  []string         `json:"SupportedOutputModalities,omitempty"`
	Thinking                   *ThinkingSupport `json:"Thinking,omitempty"`
	UserDefined                bool             `json:"UserDefined"`
	SupportsDecisions          bool             `json:"supports_decisions,omitempty"`
}

// GetSupportsDecisions lets hosts discover the declaration across SDK versions.
func (m ModelInfo) GetSupportsDecisions() bool { return m.SupportsDecisions }

type ExecutorRequest struct {
	AuthID            string
	AuthProvider      string
	AuthMetadata      map[string]any
	Model             string
	Format            string
	Stream            bool
	Alt               string
	Headers           http.Header
	OriginalRequest   []byte
	SourceFormat      string
	Payload           []byte
	Metadata          map[string]any
	StreamID          string `json:"stream_id,omitempty"`
	HostCallbackID    string `json:"host_callback_id,omitempty"`
	WebSearch         bool   `json:"-"`
	WebSearchResolved bool   `json:"-"`
}

// ModelRouteRequest is the subset of pluginapi.ModelRouteRequest the router needs.
type ModelRouteRequest struct {
	RequestedModel     string
	AvailableProviders []string
	Alt                string
	Headers            http.Header
	Body               []byte
	Metadata           map[string]any
}

type ModelRouteResponse struct {
	Handled    bool
	TargetKind string
	Target     string `json:",omitempty"`
	Reason     string
}

// UsageMeasurement reports an optional upstream-metered usage value alongside
// standard token accounting (CLIProxyAPI v8.1.16+). The host canonically
// namespaces metric names as "<pluginID>:<metric>" and preserves explicit zeros.
type UsageMeasurement struct {
	Name  string   `json:"name"`
	Value *float64 `json:"value"`
	Unit  string   `json:"unit,omitempty"`
}

func Float64Ptr(v float64) *float64 {
	return &v
}

func (m UsageMeasurement) Clone() UsageMeasurement {
	var val *float64
	if m.Value != nil {
		v := *m.Value
		val = &v
	}
	return UsageMeasurement{
		Name:  m.Name,
		Value: val,
		Unit:  m.Unit,
	}
}

func CloneUsageMeasurements(items []UsageMeasurement) []UsageMeasurement {
	if len(items) == 0 {
		return nil
	}
	out := make([]UsageMeasurement, len(items))
	for i := range items {
		out[i] = items[i].Clone()
	}
	return out
}

// MergeUsageMeasurements merges measurement slices by trimmed name (last-write-wins,
// preserving insertion order), dropping nil or non-finite values.
func MergeUsageMeasurements(groups ...[]UsageMeasurement) []UsageMeasurement {
	var out []UsageMeasurement
	indexByName := map[string]int{}
	for _, items := range groups {
		for _, item := range items {
			name := strings.TrimSpace(item.Name)
			if name == "" || item.Value == nil {
				continue
			}
			val := *item.Value
			if math.IsNaN(val) || math.IsInf(val, 0) {
				continue
			}
			if val == 0 {
				val = 0
			}
			entry := UsageMeasurement{
				Name:  name,
				Value: Float64Ptr(val),
				Unit:  strings.TrimSpace(item.Unit),
			}
			if idx, exists := indexByName[name]; exists {
				out[idx] = entry
				continue
			}
			indexByName[name] = len(out)
			out = append(out, entry)
		}
	}
	return out
}

type ExecutorResponse struct {
	Payload           []byte             `json:"Payload"`
	Headers           http.Header        `json:"Headers,omitempty"`
	Metadata          map[string]any     `json:"Metadata,omitempty"`
	UsageMeasurements []UsageMeasurement `json:"usage_measurements,omitempty"`
}

type ExecutorStreamResponse struct {
	Headers           http.Header        `json:"headers,omitempty"`
	Chunks            []StreamChunk      `json:"chunks,omitempty"`
	UsageMeasurements []UsageMeasurement `json:"usage_measurements,omitempty"`
}

type StreamChunk struct {
	Payload           []byte
	Err               error
	UsageMeasurements []UsageMeasurement `json:"usage_measurements,omitempty"`
}

type ExecutorHTTPResponse struct {
	StatusCode int
	Headers    http.Header
	Body       []byte
}

type StreamEmitRequest struct {
	StreamID          string             `json:"stream_id"`
	Payload           []byte             `json:"payload,omitempty"`
	Error             string             `json:"error,omitempty"`
	ErrorDetail       *EnvelopeError     `json:"error_detail,omitempty"`
	UsageMeasurements []UsageMeasurement `json:"usage_measurements,omitempty"`
}

type StreamCloseRequest struct {
	StreamID string `json:"stream_id"`
	Error    string `json:"error,omitempty"`
	// ErrorDetail keeps the HTTP status, code and retry-after that Error alone cannot carry.
	// Hosts that predate it fall back to Error.
	ErrorDetail       *EnvelopeError     `json:"error_detail,omitempty"`
	UsageMeasurements []UsageMeasurement `json:"usage_measurements,omitempty"`
}

type HostContextDoneRequest struct {
	HostCallbackID string `json:"host_callback_id"`
}

type HostContextDoneResponse struct {
	Done   bool   `json:"done"`
	Reason string `json:"reason,omitempty"`
	Error  string `json:"error,omitempty"`
}

type HostContextWaitRequest struct {
	HostCallbackID string `json:"host_callback_id"`
	TimeoutMS      int64  `json:"timeout_ms,omitempty"`
}

type HostContextWaitResponse struct {
	Done     bool   `json:"done"`
	TimedOut bool   `json:"timed_out,omitempty"`
	Reason   string `json:"reason,omitempty"`
	Error    string `json:"error,omitempty"`
}

type HostLogRequest struct {
	HostCallbackID string         `json:"host_callback_id,omitempty"`
	Level          string         `json:"level,omitempty"`
	Message        string         `json:"message,omitempty"`
	Fields         map[string]any `json:"fields,omitempty"`
}

type HostRecentRequestEntry struct {
	Time    string `json:"time,omitempty"`
	Success int64  `json:"success,omitempty"`
	Failed  int64  `json:"failed,omitempty"`
}

type HostAuthFileEntry struct {
	ID             string                   `json:"id,omitempty"`
	AuthIndex      string                   `json:"auth_index,omitempty"`
	Name           string                   `json:"name"`
	Type           string                   `json:"type,omitempty"`
	Provider       string                   `json:"provider,omitempty"`
	Label          string                   `json:"label,omitempty"`
	Status         string                   `json:"status,omitempty"`
	StatusMessage  string                   `json:"status_message,omitempty"`
	Disabled       bool                     `json:"disabled,omitempty"`
	Unavailable    bool                     `json:"unavailable,omitempty"`
	RuntimeOnly    bool                     `json:"runtime_only,omitempty"`
	Source         string                   `json:"source,omitempty"`
	Path           string                   `json:"path,omitempty"`
	Size           int64                    `json:"size,omitempty"`
	ModTime        time.Time                `json:"modtime,omitempty"`
	UpdatedAt      time.Time                `json:"updated_at,omitempty"`
	CreatedAt      time.Time                `json:"created_at,omitempty"`
	LastRefresh    time.Time                `json:"last_refresh,omitempty"`
	NextRetryAfter time.Time                `json:"next_retry_after,omitempty"`
	Email          string                   `json:"email,omitempty"`
	ProjectID      string                   `json:"project_id,omitempty"`
	AccountType    string                   `json:"account_type,omitempty"`
	Account        string                   `json:"account,omitempty"`
	Priority       int                      `json:"priority,omitempty"`
	Note           string                   `json:"note,omitempty"`
	BaseURL        string                   `json:"base_url,omitempty"`
	Websockets     bool                     `json:"websockets,omitempty"`
	Success        int64                    `json:"success,omitempty"`
	Failed         int64                    `json:"failed,omitempty"`
	RecentRequests []HostRecentRequestEntry `json:"recent_requests,omitempty"`
}

type HostAuthListResponse struct {
	Files []HostAuthFileEntry `json:"files"`
}

type HostAuthGetRequest struct {
	AuthIndex string `json:"auth_index"`
}

type HostAuthGetResponse struct {
	AuthIndex string          `json:"auth_index"`
	Name      string          `json:"name,omitempty"`
	Path      string          `json:"path,omitempty"`
	JSON      json.RawMessage `json:"json"`
}

type HostAuthGetRuntimeResponse struct {
	Auth HostAuthFileEntry `json:"auth"`
}

type HostAuthSaveRequest struct {
	Name string          `json:"name"`
	JSON json.RawMessage `json:"json"`
}

type HostAuthSaveResponse struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

type HostAuthModelsRequest struct {
	AuthIndex string `json:"auth_index,omitempty"`
}

type HostAuthModelsResponse struct {
	Credentials []HostAuthModelsEntry `json:"credentials"`
}

type HostAuthModelsEntry struct {
	ID        string   `json:"id"`
	AuthIndex string   `json:"auth_index"`
	Provider  string   `json:"provider"`
	Models    []string `json:"models"`
}

type HostRoutingResetCooldownRequest struct {
	AuthIndex string `json:"auth_index"`
}

type HostRoutingResetCooldownResponse struct {
	AuthIndex string   `json:"auth_index"`
	Models    []string `json:"models,omitempty"`
}

type SchedulerRequest struct {
	Provider  string
	Providers []string
	Model     string
	Stream    bool
	Options   struct {
		Headers  http.Header
		Metadata map[string]any
	}
	Candidates     []SchedulerCandidate
	HostCallbackID string `json:"host_callback_id,omitempty"`
}

type SchedulerCandidate struct {
	ID         string
	Provider   string
	Priority   int
	Status     string
	Attributes map[string]string
	Metadata   map[string]any
}

type SchedulerResponse struct {
	AuthID                  string `json:",omitempty"`
	DelegateBuiltin         string `json:",omitempty"`
	Handled                 bool
	Reject                  bool            `json:",omitempty"`
	RejectReason            string          `json:",omitempty"`
	RejectCode              string          `json:",omitempty"`
	RejectHTTPStatus        int             `json:",omitempty"`
	RejectRetryAfterSeconds int             `json:",omitempty"`
	RejectBody              json.RawMessage `json:",omitempty"`
	ExcludeCandidates       []string        `json:",omitempty"`
}

// Management API wire types. The host's structs carry no json tags, so Go field names are the keys.
type ManagementRegistrationResponse struct {
	Routes    []ManagementRoute `json:"routes,omitempty"`
	Resources []ResourceRoute   `json:"resources,omitempty"`
}

// ResourceRoute is a browser page served without management auth, listed in the UI sidebar.
type ResourceRoute struct {
	Path        string
	Menu        string
	Description string
}

type ManagementRoute struct {
	Method      string
	Path        string
	Description string
}

type ManagementRequest struct {
	Method         string
	Path           string
	Headers        http.Header
	Query          map[string][]string
	Body           []byte
	HostCallbackID string `json:"host_callback_id,omitempty"`
}

type ManagementResponse struct {
	StatusCode int
	Headers    http.Header
	Body       []byte
}

// Quota provider wire types (CLIProxyAPI's pluginapi.Quota* structs).
type QuotaDescribeResponse struct {
	SupportedProviders []string `json:"supported_providers,omitempty"`
	DisplayName        string   `json:"display_name,omitempty"`
	SupportsReset      bool     `json:"supports_reset,omitempty"`
}

type QuotaFetchRequest struct {
	AuthIndex      string            `json:"auth_index,omitempty"`
	AuthID         string            `json:"auth_id,omitempty"`
	Provider       string            `json:"provider,omitempty"`
	StorageJSON    []byte            `json:"storage_json,omitempty"`
	Metadata       map[string]any    `json:"metadata,omitempty"`
	Attributes     map[string]string `json:"attributes,omitempty"`
	Host           HostConfigSummary `json:"host,omitempty"`
	HostCallbackID string            `json:"host_callback_id,omitempty"`
}

type QuotaSubscription struct {
	Plan     string `json:"plan,omitempty"`
	TierName string `json:"tierName,omitempty"`
	TierID   string `json:"tierId,omitempty"`
}

type QuotaMetric struct {
	Key      string  `json:"key"`
	Label    string  `json:"label"`
	Value    float64 `json:"value"`
	Unit     string  `json:"unit,omitempty"`
	Format   string  `json:"format,omitempty"`
	Currency string  `json:"currency,omitempty"`
}

type QuotaFetchResponse struct {
	Subscription       *QuotaSubscription `json:"subscription,omitempty"`
	Summary            []QuotaMetric      `json:"summary,omitempty"`
	ServerTimeOffsetMs int64              `json:"serverTimeOffsetMs,omitempty"`
	Groups             []QuotaGroup       `json:"groups,omitempty"`
}

type QuotaGroup struct {
	DisplayName string        `json:"displayName,omitempty"`
	Buckets     []QuotaBucket `json:"buckets,omitempty"`
}

type QuotaBucket struct {
	Window            string  `json:"window,omitempty"`
	RemainingFraction float64 `json:"remainingFraction"`
	ResetTime         string  `json:"resetTime,omitempty"`
	Description       string  `json:"description,omitempty"`
}

type QuotaResetRequest struct {
	AuthIndex      string            `json:"auth_index,omitempty"`
	AuthID         string            `json:"auth_id,omitempty"`
	Provider       string            `json:"provider,omitempty"`
	StorageJSON    []byte            `json:"storage_json,omitempty"`
	Metadata       map[string]any    `json:"metadata,omitempty"`
	Attributes     map[string]string `json:"attributes,omitempty"`
	Host           HostConfigSummary `json:"host,omitempty"`
	HostCallbackID string            `json:"host_callback_id,omitempty"`
}

type QuotaResetResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message,omitempty"`
}

// Auth provider wire types (CLIProxyAPI's pluginapi.Auth* structs; no json tags, so Go field names).
type AuthData struct {
	Provider         string
	ID               string `json:",omitempty"`
	FileName         string
	Label            string
	Prefix           string `json:",omitempty"`
	ProxyURL         string `json:",omitempty"`
	Disabled         bool
	StorageJSON      []byte
	Metadata         map[string]any
	Attributes       map[string]string `json:",omitempty"`
	NextRefreshAfter time.Time         `json:",omitempty"`
}

type AuthParseRequest struct {
	Provider string
	FileName string
	RawJSON  []byte
	Host     HostConfigSummary
}

type AuthParseResponse struct {
	Handled bool
	Auth    AuthData
}

type AuthLoginStartRequest struct {
	Host           HostConfigSummary
	Metadata       map[string]any
	HostCallbackID string `json:"host_callback_id,omitempty"`
}

type AuthLoginStartResponse struct {
	Provider  string
	URL       string
	State     string
	ExpiresAt time.Time
}

type AuthLoginPollRequest struct {
	State          string
	Host           HostConfigSummary
	HostCallbackID string `json:"host_callback_id,omitempty"`
}

type AuthLoginPollResponse struct {
	Status  string
	Message string `json:",omitempty"`
	Auth    AuthData
}

type AuthRefreshRequest struct {
	StorageJSON    []byte
	Metadata       map[string]any
	Host           HostConfigSummary
	HostCallbackID string `json:"host_callback_id,omitempty"`
}

type AuthRefreshResponse struct {
	Auth             AuthData
	NextRefreshAfter time.Time
}
