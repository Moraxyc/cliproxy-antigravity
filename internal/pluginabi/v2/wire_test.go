package v2

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi/v2/pb"
	"google.golang.org/protobuf/proto"
)

func TestEncodeDecodeJSONBytesTimesRawJSON(t *testing.T) {
	type sample struct {
		SchemaVersion    uint32          `json:"schema_version"`
		Body             []byte          `json:"Body"`
		NextRefreshAfter time.Time       `json:"NextRefreshAfter"`
		RejectBody       json.RawMessage `json:"RejectBody,omitempty"`
		Items            []string        `json:"items"`
	}
	at := time.Date(2026, 3, 4, 5, 6, 7, 123000000, time.UTC)
	in := sample{
		SchemaVersion:    13,
		Body:             []byte("stream-body"),
		NextRefreshAfter: at,
		RejectBody:       json.RawMessage(`{"error":{"code":"owner_unavailable"}}`),
		Items:            []string{"a", "b"},
	}
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	frame, err := EncodeJSON(raw, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(frame.Segments) != 2 {
		t.Fatalf("segments = %d, want 2 (body + reject body)", len(frame.Segments))
	}
	gotRaw, err := DecodeJSON(frame)
	if err != nil {
		t.Fatal(err)
	}
	var got sample
	if err := json.Unmarshal(gotRaw, &got); err != nil {
		t.Fatalf("decode %s: %v", gotRaw, err)
	}
	if got.SchemaVersion != in.SchemaVersion || string(got.Body) != string(in.Body) || !got.NextRefreshAfter.Equal(at) {
		t.Fatalf("got %+v, want %+v", got, in)
	}
	if len(got.Items) != 2 || got.Items[0] != "a" || got.Items[1] != "b" {
		t.Fatalf("items = %#v", got.Items)
	}
	var reject map[string]any
	if err := json.Unmarshal(got.RejectBody, &reject); err != nil {
		t.Fatalf("RejectBody = %s: %v", got.RejectBody, err)
	}
	if _, ok := reject["error"]; !ok {
		t.Fatalf("RejectBody lost raw structure: %s", got.RejectBody)
	}
}

func TestEncodeJSONStreamMode(t *testing.T) {
	frame, err := EncodeJSON([]byte(`{"headers":{}}`), true)
	if err != nil {
		t.Fatal(err)
	}
	var msg pb.Message
	if err := proto.Unmarshal(frame.Meta, &msg); err != nil {
		t.Fatal(err)
	}
	if msg.GetStreamMode() != pb.StreamMode_ASYNC {
		t.Fatalf("stream mode = %v, want ASYNC", msg.GetStreamMode())
	}
}

func TestFailureRoundTrip(t *testing.T) {
	in := &pluginabi.Error{Code: "credential_quota", Message: "busy", Retryable: true, HTTPStatus: 429, RetryAfterSeconds: 12, CredentialScoped: true}
	frame, err := EncodeFailure(in)
	if err != nil {
		t.Fatal(err)
	}
	if frame.Kind != Failure {
		t.Fatalf("kind = %d", frame.Kind)
	}
	var out *pluginabi.Error
	if err := DecodeFailure(frame.Meta); !errors.As(err, &out) {
		t.Fatalf("DecodeFailure = %T %v", err, err)
	}
	if out.Code != in.Code || out.Message != in.Message || !out.Retryable || out.HTTPStatus != 429 || out.RetryAfterSeconds != 12 || !out.CredentialScoped {
		t.Fatalf("got %+v", out)
	}
}

func TestHostCallerRoundTripAndFailure(t *testing.T) {
	var gotMethod uint32
	var gotPayload []byte
	caller := &HostCaller{Invoke: func(method uint32, meta []byte, segments [][]byte) (uint32, []byte, [][]byte, error) {
		gotMethod = method
		payload, err := DecodeJSON(&Frame{Kind: Request, Meta: meta, Segments: segments})
		if err != nil {
			return 0, nil, nil, err
		}
		gotPayload = payload
		if method == mustHostID(t, "host.context.wait") {
			enc, err := EncodeJSON([]byte(`{"done":false,"timed_out":true}`), false)
			if err != nil {
				return 0, nil, nil, err
			}
			return Success, enc.Meta, enc.Segments, nil
		}
		fail, err := EncodeFailure(pluginabi.NewRetryableError("host_busy", "try later", 503))
		if err != nil {
			return 0, nil, nil, err
		}
		return Failure, fail.Meta, nil, nil
	}}
	raw, err := caller.Call(pluginabi.MethodHostContextWait, pluginabi.HostContextWaitRequest{HostCallbackID: "cb-1"})
	if err != nil {
		t.Fatal(err)
	}
	if gotMethod != mustHostID(t, "host.context.wait") {
		t.Fatalf("method = %d", gotMethod)
	}
	var req pluginabi.HostContextWaitRequest
	if err := json.Unmarshal(gotPayload, &req); err != nil || req.HostCallbackID != "cb-1" {
		t.Fatalf("payload %s: %v", gotPayload, err)
	}
	var resp pluginabi.HostContextWaitResponse
	if err := json.Unmarshal(raw, &resp); err != nil || !resp.TimedOut || resp.Done {
		t.Fatalf("resp %s: %v", raw, err)
	}

	_, err = caller.Call(pluginabi.MethodHostStreamClose, pluginabi.StreamCloseRequest{})
	var pe *pluginabi.Error
	if !errors.As(err, &pe) || pe.Code != "host_busy" || pe.HTTPStatus != 503 || !pe.Retryable {
		t.Fatalf("failure err = %T %v", err, err)
	}
}

func TestHandlePluginRequestUnwrapsEnvelopeAndErrors(t *testing.T) {
	frame, err := EncodeJSON([]byte(`{"schema_version":13}`), false)
	if err != nil {
		t.Fatal(err)
	}
	result, err := HandlePluginRequest(mustPluginID(t, "plugin.register"), frame, func(method string, request []byte) ([]byte, error) {
		if method != pluginabi.MethodPluginRegister {
			t.Fatalf("method = %q", method)
		}
		var req pluginabi.LifecycleRequest
		if err := json.Unmarshal(request, &req); err != nil || req.SchemaVersion != 13 {
			t.Fatalf("request %s: %v", request, err)
		}
		return pluginabi.OKEnvelope(pluginabi.IdentifierResponse{Identifier: "agy"})
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Kind != Success {
		t.Fatalf("kind = %d", result.Kind)
	}
	raw, err := DecodeJSON(result)
	if err != nil {
		t.Fatal(err)
	}
	var got pluginabi.IdentifierResponse
	if err := json.Unmarshal(raw, &got); err != nil || got.Identifier != "agy" {
		t.Fatalf("result %s: %v", raw, err)
	}

	failFrame, err := HandlePluginRequest(mustPluginID(t, "plugin.register"), frame, func(string, []byte) ([]byte, error) {
		return pluginabi.MustErrorEnvelope(pluginabi.AsError(pluginabi.NewRetryableError("bad_config", "nope", 400))), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if failFrame.Kind != Failure {
		t.Fatalf("kind = %d, want Failure", failFrame.Kind)
	}
	var pe *pluginabi.Error
	if err := DecodeFailure(failFrame.Meta); !errors.As(err, &pe) || pe.Code != "bad_config" || pe.HTTPStatus != 400 {
		t.Fatalf("failure = %T %v", err, err)
	}
}

func TestByteFieldBase64OnlyWhenKeyIsByte(t *testing.T) {
	raw, _ := json.Marshal(map[string]string{"text": base64.StdEncoding.EncodeToString([]byte("hello")), "Body": base64.StdEncoding.EncodeToString([]byte("hello"))})
	frame, err := EncodeJSON(raw, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(frame.Segments) != 1 || string(frame.Segments[0]) != "hello" {
		t.Fatalf("segments = %#v", frame.Segments)
	}
}

func mustHostID(t *testing.T, name string) uint32 {
	t.Helper()
	id, ok := HostMethodID(name)
	if !ok {
		t.Fatalf("missing host method %q", name)
	}
	return id
}

func mustPluginID(t *testing.T, name string) uint32 {
	t.Helper()
	for i, n := range pluginMethodNames {
		if n == name {
			return uint32(i)
		}
	}
	t.Fatalf("missing plugin method %q", name)
	return 0
}
