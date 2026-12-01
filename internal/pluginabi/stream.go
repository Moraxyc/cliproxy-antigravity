package pluginabi

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
)

// HostCaller invokes host callbacks exposed via the CLIProxyAPI C-ABI.
type HostCaller interface {
	Call(method string, payload any) (json.RawMessage, error)
}

var hostCallerState struct {
	mu     sync.RWMutex
	caller HostCaller
}

// RegisterHostCaller sets the active host callback implementation.
func RegisterHostCaller(caller HostCaller) {
	hostCallerState.mu.Lock()
	hostCallerState.caller = caller
	hostCallerState.mu.Unlock()
}

func currentHostCaller() HostCaller {
	hostCallerState.mu.RLock()
	defer hostCallerState.mu.RUnlock()
	return hostCallerState.caller
}

func CallHost(method string, payload any) (json.RawMessage, error) {
	caller := currentHostCaller()
	if caller == nil {
		return nil, errors.New("host caller is not registered")
	}
	return caller.Call(method, payload)
}

// SafeGo runs fn on a goroutine that can never take the CLIProxyAPI process down with a panic.
func SafeGo(name string, fn func()) {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("cliproxy-antigravity: %s panic: %v", name, r)
			}
		}()
		fn()
	}()
}

func EmitStreamChunk(streamID string, payload []byte) error {
	if strings.TrimSpace(streamID) == "" {
		return fmt.Errorf("plugin stream id is required")
	}
	_, err := CallHost(MethodHostStreamEmit, StreamEmitRequest{StreamID: streamID, Payload: payload})
	return err
}

// CloseStream ends a plugin stream; a non-nil err is reported with its status, code and retry-after.
func CloseStream(streamID string, err error) {
	if strings.TrimSpace(streamID) == "" {
		return
	}
	req := StreamCloseRequest{StreamID: streamID}
	if err != nil {
		pe := AsError(err)
		req.Error = strings.TrimSpace(pe.Message)
		req.ErrorDetail = pe.EnvelopeError()
	}
	_, _ = CallHost(MethodHostStreamClose, req)
}

// FinishStream emits the SSE [DONE] sentinel on translated routes and closes
// the stream, surfacing any emission error to the host.
func FinishStream(streamID string, rawChunks bool, emitChunk func(string, []byte) error, closeStream func(string, error)) {
	var err error
	if !rawChunks {
		err = emitChunk(streamID, []byte("data: [DONE]\n\n"))
	}
	closeStream(streamID, err)
}
