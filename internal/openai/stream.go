package openai

import (
	"errors"
	"reflect"
	"sync"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

var (
	StreamEmitChunk                 = pluginabi.EmitStreamChunk
	StreamEmitChunkWithMeasurements func(string, []byte, []pluginabi.UsageMeasurement) error
	StreamClose                     = pluginabi.CloseStream
)

// ChatStream writes Chat Completions chunks to a plugin stream. The role chunk waits
// for the first real output (or keepalive tick after startup) so startup errors can
// still reach the host's retry path.
type ChatStream struct {
	mu                        sync.Mutex
	streamID                  string
	completionID              string
	created                   int64
	model                     string
	conversationID            string
	rawChunks                 bool
	sentRole                  bool
	closed                    bool
	emitChunk                 func(string, []byte) error
	emitChunkWithMeasurements func(string, []byte, []pluginabi.UsageMeasurement) error
	closeStream               func(string, error)
	keepaliveStop             chan struct{}
	keepaliveErr              error
	keepaliveOnce             sync.Once
	keepaliveWG               sync.WaitGroup
}

func NewChatStream(req pluginabi.ExecutorRequest, conversationID string) *ChatStream {
	path, _ := req.Metadata["request_path"].(string)
	emitWithMeasurements := StreamEmitChunkWithMeasurements
	if emitWithMeasurements == nil {
		if reflect.ValueOf(StreamEmitChunk).Pointer() == reflect.ValueOf(pluginabi.EmitStreamChunk).Pointer() {
			emitWithMeasurements = pluginabi.EmitStreamChunkWithMeasurements
		} else {
			baseEmit := StreamEmitChunk
			emitWithMeasurements = func(streamID string, payload []byte, _ []pluginabi.UsageMeasurement) error {
				return baseEmit(streamID, payload)
			}
		}
	}
	return &ChatStream{
		streamID:       req.StreamID,
		completionID:   newCompletionID(),
		created:        time.Now().Unix(),
		model:          DisplayModel(req.Model),
		conversationID: conversationID,
		// The OpenAI HTTP handlers frame plain JSON chunks and send [DONE].
		// Other entrypoints may translate these chunks as SSE, so keep that framing.
		rawChunks:                 path == "/v1/chat/completions" || path == "/v1/completions",
		emitChunk:                 StreamEmitChunk,
		emitChunkWithMeasurements: emitWithMeasurements,
		closeStream:               StreamClose,
	}
}

func (s *ChatStream) SetConversationID(conversationID string) {
	s.mu.Lock()
	s.conversationID = conversationID
	s.mu.Unlock()
}

func (s *ChatStream) HasSent() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sentRole
}

// Probe checks stream liveness via a zero-byte host emit without committing output.
func (s *ChatStream) Probe() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.emitChunk == nil {
		return errors.New("stream already closed")
	}
	return s.emitChunk(s.streamID, nil)
}

func (s *ChatStream) sendLocked(delta map[string]any, finishReason *string, usage map[string]any, measurements []pluginabi.UsageMeasurement) error {
	chunk := MakeChatChunk(s.completionID, s.created, s.model, delta, finishReason, usage, s.conversationID)
	if !s.rawChunks {
		chunk = append(append([]byte("data: "), chunk...), '\n', '\n')
	}
	if len(measurements) > 0 && s.emitChunkWithMeasurements != nil {
		return s.emitChunkWithMeasurements(s.streamID, chunk, measurements)
	}
	return s.emitChunk(s.streamID, chunk)
}

func (s *ChatStream) emitLocked(delta map[string]any, finishReason *string, usage map[string]any, measurements []pluginabi.UsageMeasurement) error {
	if s.closed {
		return errors.New("stream already closed")
	}
	if !s.sentRole {
		if err := s.sendLocked(map[string]any{"role": "assistant"}, nil, nil, nil); err != nil {
			return err
		}
		s.sentRole = true
	}
	return s.sendLocked(delta, finishReason, usage, measurements)
}

func (s *ChatStream) Emit(delta map[string]any, finishReason *string, usage map[string]any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.emitLocked(delta, finishReason, usage, nil)
}

// EmitWithMeasurements emits one chunk with optional upstream-metered usage
// measurements attached to the same host.stream.emit call.
func (s *ChatStream) EmitWithMeasurements(delta map[string]any, finishReason *string, usage map[string]any, measurements []pluginabi.UsageMeasurement) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.emitLocked(delta, finishReason, usage, measurements)
}

func (s *ChatStream) KeepaliveFailure() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.keepaliveErr
}

func (s *ChatStream) emitKeepalive(stop <-chan struct{}) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case <-stop:
		return nil
	default:
	}
	if s.closed {
		return nil
	}
	if err := s.emitLocked(map[string]any{"content": ""}, nil, nil, nil); err != nil {
		s.keepaliveErr = err
		return err
	}
	return nil
}

// StartKeepalive emits no-op content deltas on interval until StopKeepalive or
// terminal closure. If an emission fails, onErr runs so the caller can abort the
// upstream execution immediately. Tests can pass any positive duration; config enforces >= 15s.
func (s *ChatStream) StartKeepalive(interval time.Duration, onErr func(error)) {
	if interval <= 0 {
		return
	}
	s.mu.Lock()
	if s.closed || s.keepaliveStop != nil {
		s.mu.Unlock()
		return
	}
	stop := make(chan struct{})
	s.keepaliveStop = stop
	s.keepaliveWG.Add(1)
	s.mu.Unlock()

	pluginabi.SafeGo("streamKeepalive", func() {
		defer s.keepaliveWG.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				if err := s.emitKeepalive(stop); err != nil {
					if onErr != nil {
						onErr(err)
					}
					return
				}
			}
		}
	})
}

// StopKeepalive stops the keepalive ticker and waits for any in-flight tick
// emission to finish before terminal chunks or [DONE] are written.
func (s *ChatStream) StopKeepalive() {
	s.mu.Lock()
	stop := s.keepaliveStop
	s.mu.Unlock()
	if stop == nil {
		return
	}
	s.keepaliveOnce.Do(func() { close(stop) })
	s.keepaliveWG.Wait()
}

func (s *ChatStream) Finish() {
	s.StopKeepalive()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	streamID, rawChunks, emitChunk, closeStream := s.streamID, s.rawChunks, s.emitChunk, s.closeStream
	s.mu.Unlock()
	pluginabi.FinishStream(streamID, rawChunks, emitChunk, closeStream)
}

func (s *ChatStream) CloseError(err error) {
	s.StopKeepalive()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	streamID, closeStream := s.streamID, s.closeStream
	s.mu.Unlock()
	closeStream(streamID, err)
}
