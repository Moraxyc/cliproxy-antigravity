// Package v2 implements the binary frame codec and host-call bridge for the
// CLIProxyAPI plugin ABI v2 contract. It mirrors the host wire protocol in
// sdk/pluginabi/v2 without importing the host module.
package v2

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi/v2/pb"
	"google.golang.org/protobuf/proto"
)

const (
	Plugin  uint32 = 1
	Host    uint32 = 2
	Request uint32 = 1
	Success uint32 = 2
	Failure uint32 = 3
)

var pluginMethodNames = []string{"", "plugin.register", "plugin.quiesce", "plugin.reconfigure", "plugin.shutdown", "model.register", "model.static", "model.for_auth", "auth.identifier", "auth.parse", "auth.login.start", "auth.login.poll", "auth.refresh", "frontend_auth.identifier", "frontend_auth.authenticate", "scheduler.pick", "scheduler.pick.cancel", "scheduler.continuity", "session_binding.outcome", "session_binding.restore.lookup", "session_binding.restore.event", "session_binding.restore.release", "model.route", "executor.identifier", "executor.execute", "executor.execute_stream", "executor.count_tokens", "executor.http_request", "request.translate", "request.normalize", "request.intercept_before", "request.intercept_after", "request.patch_body_before", "request.patch_body_after", "request.complete", "response.translate", "response.normalize_before", "response.normalize_after", "response.intercept_after", "response.intercept_stream_chunk", "websocket.response_event", "compaction.compact", "compaction.seal", "compaction.expand", "thinking.identifier", "thinking.apply", "usage.handle", "command_line.register", "command_line.execute", "management.register", "management.handle", "quota.identifier", "quota.describe", "quota.fetch", "quota.reset"}

var hostMethodNames = []string{"", "host.http.do", "host.http.do_stream", "host.http.operation_open", "host.http.cancel", "host.http.stream_read", "host.http.stream_close", "host.model.execute", "host.model.execute_stream", "host.model.stream_read", "host.model.stream_close", "host.stream.emit", "host.stream.close", "host.log", "host.auth.list", "host.auth.get", "host.auth.get_runtime", "host.auth.save", "host.auth.models", "host.affinity.lookup", "host.context.done", "host.context.wait", "host.routing.reset_cooldown"}

// PluginMethodName resolves a numeric PluginMethod id to its wire method name.
func PluginMethodName(id uint32) string {
	if int(id) < len(pluginMethodNames) {
		return pluginMethodNames[id]
	}
	return ""
}

// HostMethodID resolves a host wire method name to its numeric HostMethod id.
func HostMethodID(name string) (uint32, bool) {
	for i, n := range hostMethodNames {
		if n == name {
			return uint32(i), true
		}
	}
	return 0, false
}

// Frame is a decoded ABI v2 frame.
type Frame struct {
	Kind     uint32
	Meta     []byte
	Segments [][]byte
}

// ExecutorStreamMethodID is plugin method 25 (executor.execute_stream).
const ExecutorStreamMethodID uint32 = 25

var rawJSONKeys = map[string]bool{"json": true, "JSON": true, "RejectBody": true}
var timestampKeys = map[string]bool{
	"modtime": true, "updated_at": true, "created_at": true, "last_refresh": true, "next_retry_after": true,
	"NextRefreshAfter": true, "ExpiresAt": true, "NextRetryAfter": true,
}

// EncodeJSON encodes a JSON payload (marshal of a plugin response or host
// callback request) into a frame body. methodID and streamAsync are used only
// to populate the pb.Message header when needed.
func EncodeJSON(jsonSrc []byte, streamAsync bool) (*Frame, error) {
	f := &Frame{Kind: Success}
	msg := &pb.Message{}
	if streamAsync {
		msg.StreamMode = pb.StreamMode_ASYNC.Enum()
	}
	if strings.TrimSpace(string(jsonSrc)) == "" {
		msg.Fields = &pb.Record{}
	}
	if len(bytes.TrimSpace(jsonSrc)) > 0 {
		dec := json.NewDecoder(bytes.NewReader(jsonSrc))
		dec.UseNumber()
		var root any
		if err := dec.Decode(&root); err != nil {
			return nil, fmt.Errorf("decode json frame payload: %w", err)
		}
		m, ok := root.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("json frame payload must be an object")
		}
		rec, err := f.packObject(m, "", 0)
		if err != nil {
			return nil, err
		}
		msg.Fields = rec
	}
	raw, err := proto.Marshal(msg)
	if err != nil {
		return nil, err
	}
	f.Meta = raw
	return f, nil
}

// EncodeFailure encodes a structured plugin error as a Failure frame.
func EncodeFailure(err error) (*Frame, error) {
	detail := pluginabi.AsError(err)
	fail := &pb.Failure{
		Code:              proto.String(detail.Code),
		Message:           proto.String(detail.Message),
		Retryable:         proto.Bool(detail.Retryable),
		HttpStatus:        proto.Int32(int32(detail.HTTPStatus)),
		RetryAfterSeconds: proto.Int64(int64(detail.RetryAfterSeconds)),
		CredentialScoped:  proto.Bool(detail.CredentialScoped),
	}
	raw, err := proto.Marshal(fail)
	if err != nil {
		return nil, err
	}
	return &Frame{Kind: Failure, Meta: raw}, nil
}

// DecodeFailure parses a Failure frame into a pluginabi.Error.
func DecodeFailure(meta []byte) error {
	var fail pb.Failure
	if err := proto.Unmarshal(meta, &fail); err != nil {
		return err
	}
	return &pluginabi.Error{
		Code:              fail.GetCode(),
		Message:           fail.GetMessage(),
		Retryable:         fail.GetRetryable(),
		HTTPStatus:        int(fail.GetHttpStatus()),
		RetryAfterSeconds: int(fail.GetRetryAfterSeconds()),
		CredentialScoped:  fail.GetCredentialScoped(),
	}
}

// DecodeJSON converts a Success frame's metadata into the JSON payload expected
// by pluginabi types. Segments are substituted as base64 strings (or raw JSON
// for known raw-message fields).
func DecodeJSON(f *Frame) ([]byte, error) {
	if f == nil {
		return nil, errors.New("nil frame")
	}
	if f.Kind == Failure {
		return nil, DecodeFailure(f.Meta)
	}
	if f.Kind != Success && f.Kind != Request {
		return nil, fmt.Errorf("unexpected frame kind %d", f.Kind)
	}
	if len(f.Meta) == 0 {
		return []byte("{}"), nil
	}
	var msg pb.Message
	if err := proto.Unmarshal(f.Meta, &msg); err != nil {
		return nil, fmt.Errorf("decode frame message: %w", err)
	}
	if msg.GetFields() == nil {
		return []byte("{}"), nil
	}
	m := make(map[string]any, len(msg.GetFields().GetFields()))
	for _, field := range msg.GetFields().GetFields() {
		name := field.GetName()
		val, err := f.unpackValue(field.GetValue(), name, 0)
		if err != nil {
			return nil, fmt.Errorf("frame field %s: %w", name, err)
		}
		if val != nil {
			m[name] = val
		}
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("encode frame json: %w", err)
	}
	return raw, nil
}

func (f *Frame) addSegment(b []byte) *pb.SegmentRef {
	idx := uint32(len(f.Segments))
	copyBytes := append([]byte(nil), b...)
	f.Segments = append(f.Segments, copyBytes)
	return &pb.SegmentRef{Index: proto.Uint32(idx), Offset: proto.Uint64(0), Length: proto.Uint64(uint64(len(b)))}
}

func (f *Frame) resolveSegment(ref *pb.SegmentRef) ([]byte, error) {
	if ref == nil || int(ref.GetIndex()) >= len(f.Segments) {
		return nil, errors.New("segment index out of range")
	}
	seg := f.Segments[ref.GetIndex()]
	off := ref.GetOffset()
	length := ref.GetLength()
	if off > uint64(len(seg)) || length > uint64(len(seg))-off {
		return nil, errors.New("segment range out of range")
	}
	return seg[off : off+length], nil
}

func (f *Frame) packObject(m map[string]any, parent string, depth int) (*pb.Record, error) {
	if depth > 48 {
		return nil, errors.New("frame nesting too deep")
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	rec := &pb.Record{Fields: make([]*pb.Field, 0, len(keys))}
	for _, k := range keys {
		val, err := f.packValue(m[k], parent, k, depth+1)
		if err != nil {
			return nil, fmt.Errorf("field %s: %w", k, err)
		}
		rec.Fields = append(rec.Fields, &pb.Field{Name: proto.String(k), Value: val})
	}
	return rec, nil
}

func (f *Frame) packValue(v any, parent, key string, depth int) (*pb.Value, error) {
	if depth > 48 {
		return nil, errors.New("frame nesting too deep")
	}
	if v == nil {
		return &pb.Value{Kind: &pb.Value_Null{Null: true}}, nil
	}
	if timestampKeys[key] {
		if s, ok := v.(string); ok {
			if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
				raw, err := t.MarshalBinary()
				if err != nil {
					return nil, err
				}
				return &pb.Value{Kind: &pb.Value_Timestamp{Timestamp: raw}}, nil
			}
		}
	}
	if rawJSONKeys[key] {
		raw, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		return &pb.Value{Kind: &pb.Value_Segment{Segment: f.addSegment(raw)}}, nil
	}
	if s, ok := v.(string); ok {
		if isByteField(key) || (depth == 1 && key == "payload") {
			if b, err := base64.StdEncoding.DecodeString(s); err == nil {
				return &pb.Value{Kind: &pb.Value_Segment{Segment: f.addSegment(b)}}, nil
			}
		}
		return &pb.Value{Kind: &pb.Value_Text{Text: s}}, nil
	}
	switch x := v.(type) {
	case json.Number:
		// JSON loses the distinction between float64(1) and int(1). The host
		// requires the Number oneof even for whole-valued quota and usage data.
		asFloat := (parent == "buckets" && key == "remainingFraction") ||
			((parent == "summary" || parent == "usage_measurements") && key == "value")
		return numberValue(x, asFloat)
	case bool:
		return &pb.Value{Kind: &pb.Value_Boolean{Boolean: x}}, nil
	case float64:
		return &pb.Value{Kind: &pb.Value_Number{Number: x}}, nil
	case []any:
		list := &pb.List{Values: make([]*pb.Value, 0, len(x))}
		for _, item := range x {
			pv, err := f.packValue(item, "", key, depth+1)
			if err != nil {
				return nil, err
			}
			list.Values = append(list.Values, pv)
		}
		return &pb.Value{Kind: &pb.Value_List{List: list}}, nil
	case map[string]any:
		rec, err := f.packObject(x, key, depth+1)
		if err != nil {
			return nil, err
		}
		return &pb.Value{Kind: &pb.Value_Object{Object: rec}}, nil
	default:
		return nil, fmt.Errorf("unsupported json value %T", v)
	}
}

// isByteField marks JSON string fields that carry base64-encoded []byte values.
func isByteField(key string) bool {
	switch key {
	case "Payload", "Body", "RawJSON", "StorageJSON", "OriginalRequest", "ConfigYAML", "response_body", "ResponseBody":
		return true
	}
	return false
}

func numberValue(n json.Number, asFloat bool) (*pb.Value, error) {
	s := n.String()
	if !asFloat && !strings.ContainsAny(s, ".eE") {
		if i, err := n.Int64(); err == nil {
			return &pb.Value{Kind: &pb.Value_Integer{Integer: i}}, nil
		}
		if u, err := strconv.ParseUint(s, 10, 64); err == nil {
			return &pb.Value{Kind: &pb.Value_Unsigned{Unsigned: u}}, nil
		}
		// fall back to float for out-of-range integers
	}
	f, err := n.Float64()
	if err != nil {
		return nil, err
	}
	return &pb.Value{Kind: &pb.Value_Number{Number: f}}, nil
}

func (f *Frame) unpackValue(v *pb.Value, key string, depth int) (any, error) {
	if depth > 48 {
		return nil, errors.New("frame nesting too deep")
	}
	if v == nil || v.GetKind() == nil {
		return nil, nil
	}
	switch k := v.Kind.(type) {
	case *pb.Value_Null:
		return nil, nil
	case *pb.Value_Boolean:
		return k.Boolean, nil
	case *pb.Value_Integer:
		return k.Integer, nil
	case *pb.Value_Unsigned:
		return k.Unsigned, nil
	case *pb.Value_Number:
		return k.Number, nil
	case *pb.Value_Text:
		return k.Text, nil
	case *pb.Value_Segment:
		data, err := f.resolveSegment(k.Segment)
		if err != nil {
			return nil, err
		}
		if rawJSONKeys[key] {
			if len(data) == 0 {
				return nil, nil
			}
			if !json.Valid(data) {
				return nil, errors.New("invalid raw json segment")
			}
			return json.RawMessage(append([]byte(nil), data...)), nil
		}
		return base64.StdEncoding.EncodeToString(data), nil
	case *pb.Value_Timestamp:
		var t time.Time
		if err := t.UnmarshalBinary(k.Timestamp); err != nil {
			return nil, err
		}
		return t.Format(time.RFC3339Nano), nil
	case *pb.Value_Error:
		return map[string]any{
			"code": k.Error.GetCode(), "message": k.Error.GetMessage(), "retryable": k.Error.GetRetryable(),
			"http_status": k.Error.GetHttpStatus(), "retry_after_seconds": k.Error.GetRetryAfterSeconds(),
			"credential_scoped": k.Error.GetCredentialScoped(),
		}, nil
	case *pb.Value_Object:
		m := make(map[string]any, len(k.Object.GetFields()))
		for _, field := range k.Object.GetFields() {
			name := field.GetName()
			val, err := f.unpackValue(field.GetValue(), name, depth+1)
			if err != nil {
				return nil, fmt.Errorf("field %s: %w", name, err)
			}
			if val != nil {
				m[name] = val
			}
		}
		return m, nil
	case *pb.Value_List:
		list := make([]any, 0, len(k.List.GetValues()))
		for _, item := range k.List.GetValues() {
			val, err := f.unpackValue(item, "", depth+1)
			if err != nil {
				return nil, err
			}
			list = append(list, val)
		}
		return list, nil
	default:
		return nil, fmt.Errorf("unsupported value kind %T", v.Kind)
	}
}

// HostCaller adapts the pluginabi HostCaller interface to the v2 host bridge.
type HostCaller struct {
	Invoke func(method uint32, meta []byte, segments [][]byte) (kind uint32, outMeta []byte, outSegments [][]byte, err error)
}

func (c *HostCaller) Call(method string, payload any) (json.RawMessage, error) {
	if c == nil || c.Invoke == nil {
		return nil, errors.New("host v2 invoker is not configured")
	}
	id, ok := HostMethodID(method)
	if !ok {
		return nil, fmt.Errorf("unknown host method %q", method)
	}
	rawPayload, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal host callback %s: %w", method, err)
	}
	enc, err := EncodeJSON(rawPayload, false)
	if err != nil {
		return nil, fmt.Errorf("encode host callback %s: %w", method, err)
	}
	kind, outMeta, outSegs, err := c.Invoke(id, enc.Meta, enc.Segments)
	if err != nil {
		return nil, fmt.Errorf("host callback %s: %w", method, err)
	}
	out := &Frame{Kind: kind, Meta: outMeta, Segments: outSegs}
	if kind == Failure {
		return nil, DecodeFailure(outMeta)
	}
	return DecodeJSON(out)
}

// HandlePluginRequest decodes a plugin request frame, invokes the plugin
// handler, and encodes the reply frame.
func HandlePluginRequest(method uint32, frame *Frame, handle func(string, []byte) ([]byte, error)) (*Frame, error) {
	if frame == nil {
		return EncodeFailure(pluginabi.NewError("invalid_request", "missing request frame", 400))
	}
	name := PluginMethodName(method)
	if name == "" {
		return EncodeFailure(pluginabi.NewError("unknown_method", fmt.Sprintf("unknown plugin method %d", method), 404))
	}
	payload, err := DecodeJSON(&Frame{Kind: Request, Meta: frame.Meta, Segments: frame.Segments})
	if err != nil {
		return EncodeFailure(pluginabi.NewError("invalid_request", err.Error(), 400))
	}
	raw, err := handle(name, payload)
	if err != nil {
		return EncodeFailure(pluginabi.AsError(err))
	}
	raw, err = unwrapPluginEnvelope(raw)
	if err != nil {
		return EncodeFailure(err)
	}
	enc, err := EncodeJSON(raw, method == ExecutorStreamMethodID)
	if err != nil {
		return EncodeFailure(pluginabi.NewError("plugin_error", err.Error(), 500))
	}
	return enc, nil
}

// unwrapPluginEnvelope converts the v1 JSON envelope used by plugin.HandleMethod
// into the bare result record expected by the v2 wire protocol.
func unwrapPluginEnvelope(raw []byte) ([]byte, error) {
	var env pluginabi.Envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, pluginabi.NewError("plugin_error", "decode plugin envelope: "+err.Error(), 500)
	}
	if !env.OK {
		if env.Error != nil {
			return nil, &pluginabi.Error{
				Code: env.Error.Code, Message: env.Error.Message, Retryable: env.Error.Retryable,
				HTTPStatus: env.Error.HTTPStatus, RetryAfterSeconds: env.Error.RetryAfterSeconds,
				CredentialScoped: env.Error.CredentialScoped,
			}
		}
		return nil, pluginabi.NewError("plugin_error", "plugin returned failure envelope", 500)
	}
	if len(bytes.TrimSpace(env.Result)) == 0 {
		return []byte("{}"), nil
	}
	return env.Result, nil
}
