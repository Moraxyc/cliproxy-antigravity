package pluginabi

import (
	"encoding/json"
	"errors"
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
