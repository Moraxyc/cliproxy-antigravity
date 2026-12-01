package pluginabi

import (
	"encoding/json"
	"errors"
	"net/http"
	"testing"
)

func TestErrorEnvelopeCarriesRetryAfter(t *testing.T) {
	raw := MustErrorEnvelope(&Error{
		Code:              "agy_quota_exhausted",
		Message:           "exhausted",
		HTTPStatus:        http.StatusTooManyRequests,
		Retryable:         true,
		RetryAfterSeconds: 90,
	})
	var env struct {
		OK    bool `json:"ok"`
		Error struct {
			Code              string `json:"code"`
			HTTPStatus        int    `json:"http_status"`
			Retryable         bool   `json:"retryable"`
			RetryAfterSeconds int    `json:"retry_after_seconds"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatal(err)
	}
	if env.OK || env.Error.Code != "agy_quota_exhausted" || env.Error.HTTPStatus != 429 || !env.Error.Retryable || env.Error.RetryAfterSeconds != 90 {
		t.Fatalf("unexpected envelope: %s", raw)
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
