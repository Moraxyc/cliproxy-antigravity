package pluginabi

import (
	"encoding/json"
	"errors"
	"net/http"
	"time"
)

const (
	MethodPluginRegister        = "plugin.register"
	MethodPluginReconfigure     = "plugin.reconfigure"
	MethodModelRegister         = "model.register"
	MethodModelStatic           = "model.static"
	MethodModelForAuth          = "model.for_auth"
	MethodModelRoute            = "model.route"
	MethodSchedulerPick         = "scheduler.pick"
	MethodInterceptBefore       = "request.intercept_before"
	MethodInterceptAfter        = "request.intercept_after"
	MethodExecutorIdentifier    = "executor.identifier"
	MethodExecutorExecute       = "executor.execute"
	MethodExecutorExecuteStream = "executor.execute_stream"
	MethodExecutorCountTokens   = "executor.count_tokens"
	MethodExecutorHTTPRequest   = "executor.http_request"
	MethodManagementRegister    = "management.register"
	MethodManagementHandle      = "management.handle"
	MethodQuotaIdentifier       = "quota.identifier"
	MethodQuotaDescribe         = "quota.describe"
	MethodQuotaFetch            = "quota.fetch"
	MethodQuotaReset            = "quota.reset"
	MethodAuthIdentifier        = "auth.identifier"
	MethodAuthParse             = "auth.parse"
	MethodAuthLoginStart        = "auth.login.start"
	MethodAuthLoginPoll         = "auth.login.poll"
	MethodAuthRefresh           = "auth.refresh"
	MethodHostStreamEmit        = "host.stream.emit"
	MethodHostStreamClose       = "host.stream.close"
	MethodPluginQuiesce         = "plugin.quiesce"
	MethodPluginShutdown        = "plugin.shutdown"
)

// Error codes CLIProxyAPI's routing and cooldown pipeline recognizes (pluginabi.ErrorCode*).
const (
	// ErrorCodeRequestScoped marks a failure caused by the request itself: no cooldown, no credential rotation.
	ErrorCodeRequestScoped = "request_scoped"
	// ErrorCodeModelNotFound cools only the requested model as unsupported.
	ErrorCodeModelNotFound = "model_not_found"
)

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
	RetryAfterSeconds int `json:"retry_after_seconds,omitempty"`
}

type Error struct {
	Code              string
	Message           string
	HTTPStatus        int
	Retryable         bool
	RetryAfterSeconds int
}

func (e *Error) Error() string { return e.Message }

func (e *Error) EnvelopeError() *EnvelopeError {
	return &EnvelopeError{
		Code:              e.Code,
		Message:           e.Message,
		Retryable:         e.Retryable,
		HTTPStatus:        e.HTTPStatus,
		RetryAfterSeconds: e.RetryAfterSeconds,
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

type ConfigField struct {
	Name        string
	Type        string
	Default     any
	EnumValues  []string
	Description string
}

type RegistrationCapability struct {
	Scheduler                 bool     `json:"scheduler"`
	SchedulerAcrossPriorities bool     `json:"scheduler_across_priorities"`
	RequestInterceptor        bool     `json:"request_interceptor"`
	ModelRegistrar            bool     `json:"model_registrar"`
	ModelProvider             bool     `json:"model_provider"`
	ModelRouter               bool     `json:"model_router"`
	Executor                  bool     `json:"executor"`
	ExecutorModelScope        string   `json:"executor_model_scope"`
	ExecutorInputFormats      []string `json:"executor_input_formats"`
	ExecutorOutputFormats     []string `json:"executor_output_formats"`
	ManagementAPI             bool     `json:"management_api"`
	QuotaProvider             bool     `json:"quota_provider"`
	AuthProvider              bool     `json:"auth_provider"`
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

type HostConfigSummary struct {
	AuthDir string
}

type AuthModelRequest struct {
	AuthID       string
	AuthProvider string
	Metadata     map[string]any
	Host         HostConfigSummary
}

type ModelInfo struct {
	ID                         string   `json:"ID"`
	Object                     string   `json:"Object"`
	OwnedBy                    string   `json:"OwnedBy"`
	DisplayName                string   `json:"DisplayName"`
	Name                       string   `json:"Name"`
	Description                string   `json:"Description"`
	SupportedGenerationMethods []string `json:"SupportedGenerationMethods"`
	ContextLength              int      `json:"ContextLength,omitempty"`
	MaxCompletionTokens        int      `json:"MaxCompletionTokens,omitempty"`
	UserDefined                bool     `json:"UserDefined"`
}

type ExecutorRequest struct {
	AuthID          string
	AuthProvider    string
	AuthMetadata    map[string]any
	Model           string
	Format          string
	Stream          bool
	Alt             string
	Headers         http.Header
	OriginalRequest []byte
	SourceFormat    string
	Payload         []byte
	Metadata        map[string]any
	StreamID        string `json:"stream_id,omitempty"`
	HostCallbackID  string `json:"host_callback_id,omitempty"`
}

// ModelRouteRequest is the subset of pluginapi.ModelRouteRequest the router needs.
type ModelRouteRequest struct {
	RequestedModel     string
	AvailableProviders []string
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

type ExecutorResponse struct {
	Payload  []byte         `json:"Payload"`
	Headers  http.Header    `json:"Headers,omitempty"`
	Metadata map[string]any `json:"Metadata,omitempty"`
}

type ExecutorStreamResponse struct {
	Headers http.Header   `json:"headers,omitempty"`
	Chunks  []StreamChunk `json:"chunks,omitempty"`
}

type StreamChunk struct {
	Payload []byte
	Err     error
}

type ExecutorHTTPResponse struct {
	StatusCode int
	Headers    http.Header
	Body       []byte
}

type StreamEmitRequest struct {
	StreamID string `json:"stream_id"`
	Payload  []byte `json:"payload,omitempty"`
	Error    string `json:"error,omitempty"`
}

type StreamCloseRequest struct {
	StreamID string `json:"stream_id"`
	Error    string `json:"error,omitempty"`
	// ErrorDetail keeps the HTTP status, code and retry-after that Error alone cannot carry.
	// Hosts that predate it fall back to Error.
	ErrorDetail *EnvelopeError `json:"error_detail,omitempty"`
}

type SchedulerRequest struct {
	Provider  string
	Providers []string
	Options   struct {
		Headers  http.Header
		Metadata map[string]any
	}
	Candidates []SchedulerCandidate
}

type SchedulerCandidate struct {
	ID         string
	Provider   string
	Priority   int
	Attributes map[string]string
}

type SchedulerResponse struct {
	Handled bool
	AuthID  string `json:",omitempty"`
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
	Method  string
	Path    string
	Headers http.Header
	Query   map[string][]string
	Body    []byte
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

// QuotaFetchRequest is the subset of pluginapi.QuotaFetchRequest needed to pick the account.
type QuotaFetchRequest struct {
	Metadata map[string]any `json:"metadata,omitempty"`
}

type QuotaFetchResponse struct {
	Groups []QuotaGroup `json:"groups,omitempty"`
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
	Host     HostConfigSummary
	Metadata map[string]any
}

type AuthLoginStartResponse struct {
	Provider  string
	URL       string
	State     string
	ExpiresAt time.Time
}

type AuthLoginPollRequest struct {
	State string
	Host  HostConfigSummary
}

type AuthLoginPollResponse struct {
	Status  string
	Message string `json:",omitempty"`
	Auth    AuthData
}

type AuthRefreshRequest struct {
	StorageJSON []byte
	Metadata    map[string]any
}

type AuthRefreshResponse struct {
	Auth             AuthData
	NextRefreshAfter time.Time
}
