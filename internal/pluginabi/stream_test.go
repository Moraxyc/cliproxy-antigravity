package pluginabi

import (
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"testing"
)

func TestErrorEnvelopeCarriesRetryAfterAndCredentialScope(t *testing.T) {
	raw := MustErrorEnvelope(&Error{
		Code:              "agy_quota_exhausted",
		Message:           "exhausted",
		HTTPStatus:        http.StatusTooManyRequests,
		Retryable:         true,
		RetryAfterSeconds: 90,
		CredentialScoped:  true,
	})
	var env struct {
		OK    bool `json:"ok"`
		Error struct {
			Code              string `json:"code"`
			HTTPStatus        int    `json:"http_status"`
			Retryable         bool   `json:"retryable"`
			RetryAfterSeconds int    `json:"retry_after_seconds"`
			CredentialScoped  bool   `json:"credential_scoped"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatal(err)
	}
	if env.OK || env.Error.Code != "agy_quota_exhausted" || env.Error.HTTPStatus != 429 || !env.Error.Retryable || env.Error.RetryAfterSeconds != 90 || !env.Error.CredentialScoped {
		t.Fatalf("unexpected envelope: %s", raw)
	}
}

func TestWireTypesDecodeHostFields(t *testing.T) {
	var quotaReq QuotaFetchRequest
	if err := json.Unmarshal([]byte(`{"auth_index":"1","auth_id":"a.json","provider":"agy","host":{"AuthDir":"/tmp/auth"}}`), &quotaReq); err != nil {
		t.Fatal(err)
	}
	if quotaReq.AuthIndex != "1" || quotaReq.AuthID != "a.json" || quotaReq.Provider != "agy" || quotaReq.Host.AuthDir != "/tmp/auth" {
		t.Fatalf("unexpected quota request: %#v", quotaReq)
	}

	rawSched, err := json.Marshal(SchedulerResponse{
		Handled:                 true,
		Reject:                  true,
		RejectCode:              "owner_unavailable",
		RejectReason:            "account cooling",
		RejectHTTPStatus:        http.StatusConflict,
		RejectRetryAfterSeconds: 30,
		RejectBody:              json.RawMessage(`{"error":{"code":"owner_unavailable"}}`),
		ExcludeCandidates:       []string{"acc-1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var sched SchedulerResponse
	if err := json.Unmarshal(rawSched, &sched); err != nil {
		t.Fatal(err)
	}
	if !sched.Handled || !sched.Reject || sched.RejectCode != "owner_unavailable" || sched.RejectReason != "account cooling" ||
		sched.RejectHTTPStatus != http.StatusConflict || sched.RejectRetryAfterSeconds != 30 ||
		string(sched.RejectBody) != `{"error":{"code":"owner_unavailable"}}` ||
		len(sched.ExcludeCandidates) != 1 || sched.ExcludeCandidates[0] != "acc-1" {
		t.Fatalf("unexpected scheduler response: %#v", sched)
	}

	var schedReq SchedulerRequest
	if err := json.Unmarshal([]byte(`{"Provider":"agy","Model":"agy/claude-sonnet-4-6","Stream":true,"Candidates":[{"ID":"acc-1","Provider":"agy","Metadata":{"tier":"pro"}}]}`), &schedReq); err != nil {
		t.Fatal(err)
	}
	if schedReq.Model != "agy/claude-sonnet-4-6" || !schedReq.Stream || len(schedReq.Candidates) != 1 || schedReq.Candidates[0].Metadata["tier"] != "pro" {
		t.Fatalf("unexpected scheduler request: %#v", schedReq)
	}

	var loginReq AuthLoginStartRequest
	if err := json.Unmarshal([]byte(`{"Host":{"AuthDir":"/tmp/auth"},"host_callback_id":"cb-login"}`), &loginReq); err != nil {
		t.Fatal(err)
	}
	if loginReq.Host.AuthDir != "/tmp/auth" || loginReq.HostCallbackID != "cb-login" {
		t.Fatalf("unexpected login start request: %#v", loginReq)
	}
}

func TestFinishStreamPropagatesDoneEmitError(t *testing.T) {
	wantErr := errors.New("broken pipe")
	var gotCloseErr error
	var emitted [][]byte

	FinishStream("stream-1", false, func(_ string, payload []byte) error {
		emitted = append(emitted, append([]byte(nil), payload...))
		return wantErr
	}, func(_ string, err error) {
		gotCloseErr = err
	})
	if len(emitted) != 1 || string(emitted[0]) != "data: [DONE]\n\n" {
		t.Fatalf("emitted = %q, want data: [DONE]\\n\\n", emitted)
	}
	if !errors.Is(gotCloseErr, wantErr) {
		t.Fatalf("close err = %v, want %v", gotCloseErr, wantErr)
	}

	gotCloseErr = errors.New("unexpected")
	emitted = nil
	FinishStream("stream-2", true, func(_ string, payload []byte) error {
		emitted = append(emitted, payload)
		return wantErr
	}, func(_ string, err error) {
		gotCloseErr = err
	})
	if len(emitted) != 0 {
		t.Fatalf("raw stream must not emit [DONE], got %q", emitted)
	}
	if gotCloseErr != nil {
		t.Fatalf("raw stream close err = %v, want nil", gotCloseErr)
	}
}

func TestExecutorRequestDecodesAuthMetadata(t *testing.T) {
	var req ExecutorRequest
	if err := json.Unmarshal([]byte(`{"AuthID":"antigravity-a.json","AuthMetadata":{"type":"agy","home":"/accounts/a"}}`), &req); err != nil {
		t.Fatal(err)
	}
	if req.AuthMetadata["home"] != "/accounts/a" {
		t.Fatalf("AuthMetadata = %#v", req.AuthMetadata)
	}
}

type streamTestHostCaller func(method string, payload any) (json.RawMessage, error)

func (f streamTestHostCaller) Call(method string, payload any) (json.RawMessage, error) {
	return f(method, payload)
}

func TestUsageMeasurementsWireFormatAndStreamCallbacks(t *testing.T) {
	negZero := math.Copysign(0, -1)
	merged := MergeUsageMeasurements(
		[]UsageMeasurement{
			{Name: "quota_remaining_5h", Value: Float64Ptr(0.5), Unit: "fraction"},
			{Name: "ignored_nil", Value: nil, Unit: "fraction"},
			{Name: "ignored_nan", Value: Float64Ptr(math.NaN()), Unit: "fraction"},
			{Name: "ignored_inf", Value: Float64Ptr(math.Inf(1)), Unit: "fraction"},
			{Name: "zero_value", Value: &negZero, Unit: "fraction"},
		},
		[]UsageMeasurement{
			{Name: "quota_remaining_5h", Value: Float64Ptr(0.25), Unit: "fraction"},
			{Name: "staged_prompt_bytes", Value: Float64Ptr(2048), Unit: "bytes"},
		},
	)
	if len(merged) != 3 {
		t.Fatalf("merged = %#v, want 3 items", merged)
	}
	if merged[0].Name != "quota_remaining_5h" || *merged[0].Value != 0.25 || merged[0].Unit != "fraction" {
		t.Fatalf("merged[0] = %#v", merged[0])
	}
	if merged[1].Name != "zero_value" || *merged[1].Value != 0 || math.Signbit(*merged[1].Value) {
		t.Fatalf("merged[1] = %#v, want positive zero", merged[1])
	}
	if merged[2].Name != "staged_prompt_bytes" || *merged[2].Value != 2048 || merged[2].Unit != "bytes" {
		t.Fatalf("merged[2] = %#v", merged[2])
	}

	rawExec, err := json.Marshal(ExecutorResponse{
		Payload:           []byte(`{"ok":true}`),
		UsageMeasurements: merged,
	})
	if err != nil {
		t.Fatal(err)
	}
	var decodedExec ExecutorResponse
	if err := json.Unmarshal(rawExec, &decodedExec); err != nil {
		t.Fatal(err)
	}
	if len(decodedExec.UsageMeasurements) != 3 || *decodedExec.UsageMeasurements[1].Value != 0 {
		t.Fatalf("decoded ExecutorResponse = %#v", decodedExec)
	}

	rawStream, err := json.Marshal(ExecutorStreamResponse{UsageMeasurements: merged[:1]})
	if err != nil {
		t.Fatal(err)
	}
	var decodedStream ExecutorStreamResponse
	if err := json.Unmarshal(rawStream, &decodedStream); err != nil {
		t.Fatal(err)
	}
	if len(decodedStream.UsageMeasurements) != 1 || decodedStream.UsageMeasurements[0].Name != "quota_remaining_5h" {
		t.Fatalf("decoded ExecutorStreamResponse = %#v", decodedStream)
	}

	var gotEmit StreamEmitRequest
	var gotClose StreamCloseRequest
	closeErr := errors.New("stream s-1 is not open")
	RegisterHostCaller(streamTestHostCaller(func(method string, payload any) (json.RawMessage, error) {
		raw, _ := json.Marshal(payload)
		switch method {
		case MethodHostStreamEmit:
			_ = json.Unmarshal(raw, &gotEmit)
			return json.RawMessage(`{}`), nil
		case MethodHostStreamClose:
			_ = json.Unmarshal(raw, &gotClose)
			return nil, closeErr
		default:
			t.Fatalf("unexpected host method %q", method)
			return nil, nil
		}
	}))
	t.Cleanup(func() { RegisterHostCaller(nil) })

	if err := EmitStreamChunkWithMeasurements("s-1", []byte("data: {}\n\n"), merged[:1]); err != nil {
		t.Fatalf("EmitStreamChunkWithMeasurements: %v", err)
	}
	if gotEmit.StreamID != "s-1" || string(gotEmit.Payload) != "data: {}\n\n" || len(gotEmit.UsageMeasurements) != 1 || *gotEmit.UsageMeasurements[0].Value != 0.25 {
		t.Fatalf("gotEmit = %#v", gotEmit)
	}
	if err := CloseStreamWithMeasurements("s-1", nil, merged[2:]); !errors.Is(err, closeErr) {
		t.Fatalf("CloseStreamWithMeasurements err = %v, want %v", err, closeErr)
	}
	if gotClose.StreamID != "s-1" || len(gotClose.UsageMeasurements) != 1 || gotClose.UsageMeasurements[0].Name != "staged_prompt_bytes" {
		t.Fatalf("gotClose = %#v", gotClose)
	}
}
