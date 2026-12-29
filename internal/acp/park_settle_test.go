package acp

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/media"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/openai"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

func TestShutdownSettledWaitsAfterRecentTurn(t *testing.T) {
	prev := SetSettleWindowForTest(120 * time.Millisecond)
	t.Cleanup(func() { SetSettleWindowForTest(prev) })

	buf := &syncBuf{}
	c := &acpClient{
		dead:    make(chan struct{}),
		in:      buf,
		pending: map[int64]chan acpReply{},
	}
	c.lastDone.Store(time.Now().UnixNano())

	start := time.Now()
	c.shutdownSettled(errors.New("test settle"))
	elapsed := time.Since(start)
	if elapsed < 80*time.Millisecond {
		t.Fatalf("shutdownSettled returned too early: %v", elapsed)
	}
	if c.alive() {
		t.Fatal("client should be marked dead after shutdownSettled")
	}
}

func TestShutdownSettledSkipsWaitWhenNeverRanOrAlreadyDead(t *testing.T) {
	prev := SetSettleWindowForTest(500 * time.Millisecond)
	t.Cleanup(func() { SetSettleWindowForTest(prev) })

	c := &acpClient{
		dead:    make(chan struct{}),
		in:      &syncBuf{},
		pending: map[int64]chan acpReply{},
	}
	start := time.Now()
	c.shutdownSettled(errors.New("idle"))
	if elapsed := time.Since(start); elapsed >= 200*time.Millisecond {
		t.Fatalf("shutdownSettled waited for worker with no completed turns: %v", elapsed)
	}

	c2 := &acpClient{
		dead:    make(chan struct{}),
		in:      &syncBuf{},
		pending: map[int64]chan acpReply{},
	}
	c2.lastDone.Store(time.Now().UnixNano())
	go func() {
		time.Sleep(30 * time.Millisecond)
		c2.markDead(errors.New("exited"))
	}()
	start = time.Now()
	c2.shutdownSettled(errors.New("retire"))
	if elapsed := time.Since(start); elapsed >= 250*time.Millisecond {
		t.Fatalf("shutdownSettled did not wake early when worker died: %v", elapsed)
	}
}

func TestShutdownSettledAllRunsConcurrently(t *testing.T) {
	prev := SetSettleWindowForTest(120 * time.Millisecond)
	t.Cleanup(func() { SetSettleWindowForTest(prev) })

	clients := make([]*acpClient, 3)
	for i := range clients {
		c := &acpClient{
			dead:    make(chan struct{}),
			in:      &syncBuf{},
			pending: map[int64]chan acpReply{},
		}
		c.lastDone.Store(time.Now().UnixNano())
		clients[i] = c
	}
	start := time.Now()
	shutdownSettledAll(clients, errors.New("parallel"))
	if elapsed := time.Since(start); elapsed < 80*time.Millisecond || elapsed >= 300*time.Millisecond {
		t.Fatalf("expected parallel settle ~120ms, got %v", elapsed)
	}
}

func TestRepairToolCallHandsConvToParkCallbackOnExhaustion(t *testing.T) {
	cfg := config.Default()
	cfg.ToolCallRepairAttempts = 1
	var parked *Conv
	initial := repairTestConv()
	_, conv, err := repairToolCall(
		context.Background(), "", cfg, nil,
		agytypes.Result{NativeTools: true, ClientCallError: "unknown_client_tool"},
		initial, nil,
		func(c *Conv) bool {
			parked = c
			return true
		},
		func(_ context.Context, _ []media.PromptBlock, c *Conv) (agytypes.Result, *Conv, error) {
			return agytypes.Result{NativeTools: true, ClientCallError: "unknown_client_tool"}, c, nil
		},
	)
	if err == nil || pluginabi.AsError(err).Code != "invalid_tool_call" || pluginabi.AsError(err).HTTPStatus != 422 {
		t.Fatalf("got err=%v, want invalid_tool_call/422", err)
	}
	if conv != nil {
		t.Fatalf("expected nil returned conv, got %+v", conv)
	}
	if parked != initial {
		t.Fatalf("expected park callback to receive %p, got %p", initial, parked)
	}
}

func TestParkFailedReuseAndNoticeReuseAcrossProfiles(t *testing.T) {
	const toolSpec = `{"type":"function","function":{"name":"edit","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}}`
	baseMsgs := `[{"role":"user","content":"first"},{"role":"assistant","content":"ok"},{"role":"user","content":"run tool"}]`
	noticeMsgs := `[{"role":"user","content":"first"},{"role":"assistant","content":"ok"},{"role":"user","content":"run tool"},{"role":"assistant","content":"Your request was not processed."},{"role":"user","content":"try again"}]`
	continuedMsgs := `[{"role":"user","content":"first"},{"role":"assistant","content":"ok"},{"role":"user","content":"run tool"},{"role":"assistant","content":"Looking into it."},{"role":"user","content":"Continue"}]`

	for _, mode := range []string{config.ModeACPThin, config.ModeACPFat} {
		t.Run(mode, func(t *testing.T) {
			DropAllConvs()
			t.Cleanup(DropAllConvs)

			cfg := config.Default()
			cfg.Mode = mode
			cfg.AccountHome = t.TempDir()
			opts := agytypes.Options{NativeModel: "gemini-4-neon-high", HasTools: true}
			req := pluginabi.ExecutorRequest{
				Payload: []byte(`{"messages":` + baseMsgs + `,"tools":[` + toolSpec + `]}`),
			}

			makeConv := func(id string) *Conv {
				c := &acpClient{
					dead:       make(chan struct{}),
					in:         &syncBuf{},
					pending:    map[int64]chan acpReply{},
					pooled:     true,
					generation: PoolGeneration(),
				}
				t.Cleanup(func() { close(c.dead) })
				return &Conv{client: c, sessionID: id}
			}

			// 1. Exact retry reuse after failure (nothing emitted), parks only once.
			if mode == config.ModeACPThin {
				plan, err := planThinRequest(req, opts, cfg)
				if err != nil {
					t.Fatal(err)
				}
				defer plan.Release()
				conv := makeConv("sess-thin-1")
				plan.parkFailed(conv, "")

				retryPlan, err := planThinRequest(req, opts, cfg)
				if err != nil {
					t.Fatal(err)
				}
				defer retryPlan.Release()
				if retryPlan.reuse != conv || retryPlan.cacheMetric != "failure_reuse" {
					t.Fatalf("thin retry: reuse=%v metric=%q, want %p failure_reuse", retryPlan.reuse, retryPlan.cacheMetric, conv)
				}
				if gotText, _ := retryPlan.follow[0]["text"].(string); !strings.HasPrefix(gotText, failedRetryNote) {
					t.Fatalf("thin retry follow missing failedRetryNote: %q", gotText)
				}

				// Second consecutive failure must NOT park again (lineage parks once).
				retryPlan.parkFailed(conv, "")
				again, err := planThinRequest(req, opts, cfg)
				if err != nil {
					t.Fatal(err)
				}
				defer again.Release()
				if again.reuse != nil {
					t.Fatal("thin: parked lineage must not park a second consecutive time")
				}

				// 2. Failure notice reuse when client inserts its own assistant notice.
				conv2 := makeConv("sess-thin-2")
				plan.parkFailed(conv2, "")
				noticeReq := pluginabi.ExecutorRequest{
					Payload: []byte(`{"messages":` + noticeMsgs + `,"tools":[` + toolSpec + `]}`),
				}
				noticePlan, err := planThinRequest(noticeReq, opts, cfg)
				if err != nil {
					t.Fatal(err)
				}
				defer noticePlan.Release()
				if noticePlan.reuse != conv2 || noticePlan.cacheMetric != "failure_notice_reuse" {
					t.Fatalf("thin notice: reuse=%v metric=%q, want %p failure_notice_reuse", noticePlan.reuse, noticePlan.cacheMetric, conv2)
				}
				if gotText, _ := noticePlan.follow[0]["text"].(string); !strings.HasPrefix(gotText, failedNoticeNote) {
					t.Fatalf("thin notice follow missing failedNoticeNote: %q", gotText)
				}

				// 3. Partial emitted text parks under synthetic assistant turn.
				conv3 := makeConv("sess-thin-3")
				plan.parkFailed(conv3, "Looking into it.")
				contReq := pluginabi.ExecutorRequest{
					Payload: []byte(`{"messages":` + continuedMsgs + `,"tools":[` + toolSpec + `]}`),
				}
				contPlan, err := planThinRequest(contReq, opts, cfg)
				if err != nil {
					t.Fatal(err)
				}
				defer contPlan.Release()
				if contPlan.reuse != conv3 || contPlan.cacheMetric != "failure_reuse" {
					t.Fatalf("thin continue: reuse=%v metric=%q, want %p failure_reuse", contPlan.reuse, contPlan.cacheMetric, conv3)
				}
				if gotText, _ := contPlan.follow[0]["text"].(string); !strings.HasPrefix(gotText, failedContinueNote) {
					t.Fatalf("thin continue follow missing failedContinueNote: %q", gotText)
				}
				// Successful retain clears parked/note.
				contPlan.retainConv(conv3, "done", "", nil, false)
				if conv3.parked || conv3.note != "" {
					t.Fatalf("thin retain did not clear parked/note: %+v", conv3)
				}
			} else {
				plan, err := PlanRequest(req, opts, cfg)
				if err != nil {
					t.Fatal(err)
				}
				defer plan.Release()
				conv := makeConv("sess-fat-1")
				plan.parkFailed(conv, "")

				retryPlan, err := PlanRequest(req, opts, cfg)
				if err != nil {
					t.Fatal(err)
				}
				defer retryPlan.Release()
				if retryPlan.reuse != conv || retryPlan.cacheMetric != "failure_reuse" {
					t.Fatalf("fat retry: reuse=%v metric=%q, want %p failure_reuse", retryPlan.reuse, retryPlan.cacheMetric, conv)
				}
				if gotText, _ := retryPlan.follow[0]["text"].(string); !strings.HasPrefix(gotText, failedRetryNote) {
					t.Fatalf("fat retry follow missing failedRetryNote: %q", gotText)
				}

				retryPlan.parkFailed(conv, "")
				again, err := PlanRequest(req, opts, cfg)
				if err != nil {
					t.Fatal(err)
				}
				defer again.Release()
				if again.reuse != nil {
					t.Fatal("fat: parked lineage must not park a second consecutive time")
				}

				conv2 := makeConv("sess-fat-2")
				plan.parkFailed(conv2, "")
				noticeReq := pluginabi.ExecutorRequest{
					Payload: []byte(`{"messages":` + noticeMsgs + `,"tools":[` + toolSpec + `]}`),
				}
				noticePlan, err := PlanRequest(noticeReq, opts, cfg)
				if err != nil {
					t.Fatal(err)
				}
				defer noticePlan.Release()
				if noticePlan.reuse != conv2 || noticePlan.cacheMetric != "failure_notice_reuse" {
					t.Fatalf("fat notice: reuse=%v metric=%q, want %p failure_notice_reuse", noticePlan.reuse, noticePlan.cacheMetric, conv2)
				}
				if gotText, _ := noticePlan.follow[0]["text"].(string); !strings.HasPrefix(gotText, failedNoticeNote) {
					t.Fatalf("fat notice follow missing failedNoticeNote: %q", gotText)
				}

				conv3 := makeConv("sess-fat-3")
				plan.parkFailed(conv3, "Looking into it.")
				contReq := pluginabi.ExecutorRequest{
					Payload: []byte(`{"messages":` + continuedMsgs + `,"tools":[` + toolSpec + `]}`),
				}
				contPlan, err := PlanRequest(contReq, opts, cfg)
				if err != nil {
					t.Fatal(err)
				}
				defer contPlan.Release()
				if contPlan.reuse != conv3 || contPlan.cacheMetric != "failure_reuse" {
					t.Fatalf("fat continue: reuse=%v metric=%q, want %p failure_reuse", contPlan.reuse, contPlan.cacheMetric, conv3)
				}
				if gotText, _ := contPlan.follow[0]["text"].(string); !strings.HasPrefix(gotText, failedContinueNote) {
					t.Fatalf("fat continue follow missing failedContinueNote: %q", gotText)
				}
				contPlan.retainConv(conv3, "done", "", nil, false)
				if conv3.parked || conv3.note != "" {
					t.Fatalf("fat retain did not clear parked/note: %+v", conv3)
				}
			}
		})
	}
}

func TestRunACPStreamParksOnExhaustedRepairAndDirectToolError(t *testing.T) {
	const toolSpec = `{"type":"function","function":{"name":"edit","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}}`
	payload := []byte(`{"messages":[{"role":"user","content":"hi"}],"tools":[` + toolSpec + `]}`)

	t.Run("exhausted repair parks conv with emitted text", func(t *testing.T) {
		_, closeErr := captureTestStream(t)
		conv := repairTestConv()
		var gotConv *Conv
		var gotEmitted string
		runACPStream(
			context.Background(),
			pluginabi.ExecutorRequest{StreamID: "park-repair", Payload: payload},
			config.Default(),
			agytypes.Options{HasTools: true},
			true, nil,
			func(_ context.Context, _ func(string) error, _ func(string) error, _ func(), _ func() bool, _ func() bool, parkConv func(*Conv) bool, _ func() error) (agytypes.Result, *Conv, error) {
				if !parkConv(conv) {
					t.Fatal("parkConv returned false")
				}
				return agytypes.Result{}, nil, pluginabi.NewError("invalid_tool_call", "bad", 422)
			},
			func(*Conv, string, string, []openai.ToolCall, bool) {},
			func(c *Conv, emitted string) {
				gotConv = c
				gotEmitted = emitted
			},
			nil,
		)
		if *closeErr == nil || pluginabi.AsError(*closeErr).HTTPStatus != 422 {
			t.Fatalf("closeErr = %v, want 422", *closeErr)
		}
		if gotConv != conv || gotEmitted != "" {
			t.Fatalf("park got conv=%p emitted=%q, want %p empty", gotConv, gotEmitted, conv)
		}
	})

	t.Run("direct native tool error parks conv", func(t *testing.T) {
		_, closeErr := captureTestStream(t)
		conv := repairTestConv()
		var gotConv *Conv
		var gotEmitted string
		runACPStream(
			context.Background(),
			pluginabi.ExecutorRequest{StreamID: "park-direct", Payload: payload},
			config.Default(),
			agytypes.Options{HasTools: true},
			true, nil,
			func(_ context.Context, onDelta func(string) error, _ func(string) error, _ func(), _ func() bool, _ func() bool, _ func(*Conv) bool, _ func() error) (agytypes.Result, *Conv, error) {
				_ = onDelta("Checking file.")
				return agytypes.Result{Status: "SUCCESS", Response: "Checking file.", NativeTools: true, ClientCallError: "unknown_client_tool"}, conv, nil
			},
			func(*Conv, string, string, []openai.ToolCall, bool) {},
			func(c *Conv, emitted string) {
				gotConv = c
				gotEmitted = emitted
			},
			nil,
		)
		if *closeErr == nil || pluginabi.AsError(*closeErr).HTTPStatus != 422 {
			t.Fatalf("closeErr = %v, want 422", *closeErr)
		}
		if gotConv != conv || gotEmitted != "Checking file." {
			t.Fatalf("park got conv=%p emitted=%q, want %p Checking file.", gotConv, gotEmitted, conv)
		}
	})
}

var _ = json.Marshal
