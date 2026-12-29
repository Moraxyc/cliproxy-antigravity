package acp

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agy"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/openai"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

type syncStreamBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *syncStreamBuffer) Write(p []byte) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Write(p)
}

func (b *syncStreamBuffer) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Len()
}

func (b *syncStreamBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func captureTestStream(t *testing.T) (*syncStreamBuffer, *error) {
	t.Helper()
	prevEmit, prevClose, prevInterval := openai.StreamEmitChunk, openai.StreamClose, config.StreamKeepaliveOverride
	t.Cleanup(func() {
		openai.StreamEmitChunk = prevEmit
		openai.StreamClose = prevClose
		config.StreamKeepaliveOverride = prevInterval
	})
	stream := &syncStreamBuffer{}
	var closeErr error
	openai.StreamEmitChunk = func(_ string, raw []byte) error {
		stream.Write(raw)
		return nil
	}
	openai.StreamClose = func(_ string, err error) {
		closeErr = err
	}
	return stream, &closeErr
}

func TestRunACPStreamDeferThresholdAndBoundaries(t *testing.T) {
	const limit = 64 << 10
	payload := []byte(`{"messages":[{"role":"user","content":"hi"}]}`)

	t.Run("exact 64 KiB stays deferred until error", func(t *testing.T) {
		stream, closeErr := captureTestStream(t)
		config.StreamKeepaliveOverride = 5 * time.Millisecond
		cfg := config.Default()
		cfg.ACPDeferStreamStart = true
		cfg.StreamKeepaliveInterval = "15s"

		runACPStream(
			context.Background(),
			pluginabi.ExecutorRequest{StreamID: "exact-64k", Payload: payload},
			cfg,
			agytypes.Options{},
			true,
			nil,
			func(_ context.Context, _ func(string) error, onThought func(string) error, onPromptStart func(), canRetry func() bool, _ func() bool, _ func(*Conv) bool, _ func() error) (agytypes.Result, *Conv, error) {
				onPromptStart()
				if err := onThought(strings.Repeat("a", limit)); err != nil {
					return agytypes.Result{}, nil, err
				}
				if !canRetry() {
					t.Fatal("canRetry should remain true at exact 64 KiB deferred thought")
				}
				time.Sleep(25 * time.Millisecond)
				if stream.Len() != 0 {
					t.Fatalf("expected 0 emitted bytes while deferred, got %d", stream.Len())
				}
				return agytypes.Result{}, nil, agy.ClassifyError(errors.New("rate limit exceeded; resets in 10s"), "")
			},
			func(*Conv, string, string, []openai.ToolCall, bool) {},
			nil,
			nil,
		)
		pe := pluginabi.AsError(*closeErr)
		if pe.HTTPStatus != 429 || stream.Len() != 0 {
			t.Fatalf("got err=%#v bytes=%d, want 429 and 0 bytes", pe, stream.Len())
		}
	})

	t.Run("64 KiB plus one byte resumes normal streaming and keepalive", func(t *testing.T) {
		stream, closeErr := captureTestStream(t)
		config.StreamKeepaliveOverride = 5 * time.Millisecond
		cfg := config.Default()
		cfg.ACPDeferStreamStart = true
		cfg.StreamKeepaliveInterval = "15s"

		runACPStream(
			context.Background(),
			pluginabi.ExecutorRequest{StreamID: "over-64k", Payload: payload},
			cfg,
			agytypes.Options{},
			true,
			nil,
			func(_ context.Context, onDelta, onThought func(string) error, onPromptStart func(), canRetry func() bool, _ func() bool, _ func(*Conv) bool, _ func() error) (agytypes.Result, *Conv, error) {
				onPromptStart()
				if err := onThought(strings.Repeat("a", limit)); err != nil {
					return agytypes.Result{}, nil, err
				}
				if stream.Len() != 0 {
					t.Fatalf("expected 0 bytes at limit, got %d", stream.Len())
				}
				if err := onThought("Z"); err != nil {
					return agytypes.Result{}, nil, err
				}
				if canRetry() || stream.Len() == 0 {
					t.Fatal("expected stream to flush once reasoning exceeded 64 KiB")
				}
				time.Sleep(20 * time.Millisecond)
				if err := onDelta("done"); err != nil {
					return agytypes.Result{}, nil, err
				}
				return agytypes.Result{Response: "done"}, nil, nil
			},
			func(*Conv, string, string, []openai.ToolCall, bool) {},
			nil,
			nil,
		)
		if *closeErr != nil {
			t.Fatalf("unexpected close error: %v", *closeErr)
		}
		text := stream.String()
		if !strings.Contains(text, `"reasoning_content":"Z"`) || !strings.Contains(text, `"content":"done"`) {
			t.Fatalf("missing flushed chunks: %s", text)
		}
	})

	t.Run("guard-held ordinary text flushes reasoning first", func(t *testing.T) {
		stream, closeErr := captureTestStream(t)
		cfg := config.Default()
		cfg.ACPDeferStreamStart = true

		runACPStream(
			context.Background(),
			pluginabi.ExecutorRequest{StreamID: "guard-held", Payload: payload},
			cfg,
			agytypes.Options{},
			true,
			nil,
			func(_ context.Context, onDelta, onThought func(string) error, onPromptStart func(), _ func() bool, _ func() bool, _ func(*Conv) bool, _ func() error) (agytypes.Result, *Conv, error) {
				onPromptStart()
				if err := onThought("thinking"); err != nil {
					return agytypes.Result{}, nil, err
				}
				if err := onDelta("⚠ Individual"); err != nil {
					return agytypes.Result{}, nil, err
				}
				if stream.Len() != 0 {
					t.Fatalf("expected reasoning and guard-held text to wait, got %s", stream.String())
				}
				return agytypes.Result{Response: "⚠ Individual"}, nil, nil
			},
			func(*Conv, string, string, []openai.ToolCall, bool) {},
			nil,
			nil,
		)
		if *closeErr != nil {
			t.Fatalf("unexpected close error: %v", *closeErr)
		}
		text := stream.String()
		rIdx := strings.Index(text, `"reasoning_content":"thinking"`)
		cIdx := strings.Index(text, "⚠ Individual")
		if rIdx < 0 || cIdx < 0 || rIdx >= cIdx {
			t.Fatalf("expected reasoning before guard-released content, got %s", text)
		}
	})

	t.Run("thought-only empty response emits zero bytes", func(t *testing.T) {
		stream, closeErr := captureTestStream(t)
		cfg := config.Default()
		cfg.ACPDeferStreamStart = true

		runACPStream(
			context.Background(),
			pluginabi.ExecutorRequest{StreamID: "thought-only", Payload: payload},
			cfg,
			agytypes.Options{},
			true,
			nil,
			func(_ context.Context, _, onThought func(string) error, onPromptStart func(), _ func() bool, _ func() bool, _ func(*Conv) bool, _ func() error) (agytypes.Result, *Conv, error) {
				onPromptStart()
				if err := onThought("only thought"); err != nil {
					return agytypes.Result{}, nil, err
				}
				return agytypes.Result{Response: ""}, nil, nil
			},
			func(*Conv, string, string, []openai.ToolCall, bool) {},
			nil,
			nil,
		)
		pe := pluginabi.AsError(*closeErr)
		if pe.HTTPStatus != 502 || stream.Len() != 0 {
			t.Fatalf("got err=%#v bytes=%d, want empty-response 502 and 0 bytes", pe, stream.Len())
		}
	})

	t.Run("cancel while deferred emits zero bytes", func(t *testing.T) {
		stream, closeErr := captureTestStream(t)
		cfg := config.Default()
		cfg.ACPDeferStreamStart = true
		ctx, cancel := context.WithCancel(context.Background())

		runACPStream(
			ctx,
			pluginabi.ExecutorRequest{StreamID: "cancel-deferred", Payload: payload},
			cfg,
			agytypes.Options{},
			true,
			nil,
			func(runCtx context.Context, _, onThought func(string) error, onPromptStart func(), _ func() bool, _ func() bool, _ func(*Conv) bool, _ func() error) (agytypes.Result, *Conv, error) {
				onPromptStart()
				if err := onThought("partial thought"); err != nil {
					return agytypes.Result{}, nil, err
				}
				cancel()
				<-runCtx.Done()
				return agytypes.Result{}, nil, pluginabi.NewError(pluginabi.ErrorCodeConnectionLifecycle, "canceled", pluginabi.StatusClientClosedRequest)
			},
			func(*Conv, string, string, []openai.ToolCall, bool) {},
			nil,
			nil,
		)
		pe := pluginabi.AsError(*closeErr)
		if pe.Code != pluginabi.ErrorCodeConnectionLifecycle || stream.Len() != 0 {
			t.Fatalf("got err=%#v bytes=%d, want connection_lifecycle and 0 bytes", pe, stream.Len())
		}
	})

	t.Run("internal retry drops previous attempt buffered reasoning", func(t *testing.T) {
		stream, closeErr := captureTestStream(t)
		cfg := config.Default()
		cfg.ACPDeferStreamStart = true

		runACPStream(
			context.Background(),
			pluginabi.ExecutorRequest{StreamID: "retry-deferred", Payload: payload},
			cfg,
			agytypes.Options{},
			true,
			nil,
			func(_ context.Context, onDelta, onThought func(string) error, onPromptStart func(), canRetry func() bool, _ func() bool, _ func(*Conv) bool, _ func() error) (agytypes.Result, *Conv, error) {
				onPromptStart()
				if err := onThought("stale-attempt-1"); err != nil {
					return agytypes.Result{}, nil, err
				}
				if !canRetry() {
					t.Fatal("canRetry should still be true before flush")
				}
				onPromptStart()
				if err := onThought("fresh-attempt-2"); err != nil {
					return agytypes.Result{}, nil, err
				}
				if err := onDelta("ok"); err != nil {
					return agytypes.Result{}, nil, err
				}
				return agytypes.Result{Response: "ok"}, nil, nil
			},
			func(*Conv, string, string, []openai.ToolCall, bool) {},
			nil,
			nil,
		)
		if *closeErr != nil {
			t.Fatalf("unexpected close error: %v", *closeErr)
		}
		text := stream.String()
		if strings.Contains(text, "stale-attempt-1") || !strings.Contains(text, "fresh-attempt-2") {
			t.Fatalf("unexpected reasoning across internal retry: %s", text)
		}
	})

	t.Run("disabled option emits reasoning and keepalive immediately", func(t *testing.T) {
		stream, closeErr := captureTestStream(t)
		config.StreamKeepaliveOverride = 5 * time.Millisecond
		cfg := config.Default()
		cfg.ACPDeferStreamStart = false
		cfg.StreamKeepaliveInterval = "15s"

		runACPStream(
			context.Background(),
			pluginabi.ExecutorRequest{StreamID: "defer-off", Payload: payload},
			cfg,
			agytypes.Options{},
			true,
			nil,
			func(_ context.Context, onDelta, onThought func(string) error, onPromptStart func(), canRetry func() bool, _ func() bool, _ func(*Conv) bool, _ func() error) (agytypes.Result, *Conv, error) {
				onPromptStart()
				time.Sleep(20 * time.Millisecond)
				if err := onThought("immediate"); err != nil {
					return agytypes.Result{}, nil, err
				}
				if canRetry() || stream.Len() == 0 {
					t.Fatal("expected immediate emission when acp_defer_stream_start=false")
				}
				if err := onDelta("ok"); err != nil {
					return agytypes.Result{}, nil, err
				}
				return agytypes.Result{Response: "ok"}, nil, nil
			},
			func(*Conv, string, string, []openai.ToolCall, bool) {},
			nil,
			nil,
		)
		if *closeErr != nil {
			t.Fatalf("unexpected close error: %v", *closeErr)
		}
		if !strings.Contains(stream.String(), `"reasoning_content":"immediate"`) {
			t.Fatalf("expected immediate reasoning chunk, got %s", stream.String())
		}
	})
}
