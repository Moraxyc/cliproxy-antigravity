package acp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agy"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/media"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/openai"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type nopWriteCloser struct{}

func (nopWriteCloser) Write(p []byte) (int, error) { return len(p), nil }
func (nopWriteCloser) Close() error                { return nil }

type nopWriteCloserBuf struct{ *bytes.Buffer }

func (nopWriteCloserBuf) Close() error { return nil }

func TestACPModelChoiceSupportsExtendedEfforts(t *testing.T) {
	models := acpModelSet{
		Bases: []acpModelOption{{ID: "gemini-4-hydrogen"}},
		Variants: []acpModelOption{
			{ID: "gemini-4-hydrogen-xhigh"},
			{ID: "gemini-4-hydrogen-max"},
		},
	}
	if got := acpModelChoice(agytypes.Options{NativeModel: "gemini-4-hydrogen", ReasoningEffort: "xhigh"}, models); got != "gemini-4-hydrogen-xhigh" {
		t.Fatalf("got %q, want gemini-4-hydrogen-xhigh", got)
	}
	if got := acpModelChoice(agytypes.Options{NativeModel: "gemini-4-hydrogen", ReasoningEffort: "max"}, models); got != "gemini-4-hydrogen-max" {
		t.Fatalf("got %q, want gemini-4-hydrogen-max", got)
	}
	if got := acpModelChoice(agytypes.Options{NativeModel: "gemini-4-hydrogen", ReasoningEffort: "low"}, models); got != "gemini-4-hydrogen" {
		t.Fatalf("missing variant should fall back to base model, got %q", got)
	}

	partial := acpModelSet{
		Variants: []acpModelOption{
			{ID: "gemini-4-neon-low"},
			{ID: "gemini-4-neon-high"},
			{ID: "gemini-4-neon-xhigh"},
			{ID: "gemini-4-carbon-low"},
			{ID: "gemini-4-carbon-high"},
			{ID: "claude-opus-5-5-high"},
		},
	}
	if got := acpModelChoice(agytypes.Options{NativeModel: "gemini-4-neon", ReasoningEffort: "max"}, partial); got != "gemini-4-neon-xhigh" {
		t.Fatalf("max -> xhigh fallback = %q, want gemini-4-neon-xhigh", got)
	}
	if got := acpModelChoice(agytypes.Options{NativeModel: "gemini-4-carbon", ReasoningEffort: "xhigh"}, partial); got != "gemini-4-carbon-high" {
		t.Fatalf("xhigh -> high fallback = %q, want gemini-4-carbon-high", got)
	}
	if got := acpModelChoice(agytypes.Options{NativeModel: "claude-opus-5-5", ReasoningEffort: "high"}, partial); got != "claude-opus-5-5-high" {
		t.Fatalf("claude-opus-5-5 high = %q, want claude-opus-5-5-high", got)
	}
}

func TestACPFollowUpPromptGuardsSlashCommands(t *testing.T) {
	msg := []openai.Message{{Role: "user", Content: json.RawMessage(`"/usage"`)}}
	out, err := openai.BuildFollowUpPrompt(msg, false, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if openai.StartsWithSlash(out) {
		t.Fatalf("slash-command follow-up must be wrapped, got %q", out)
	}
	if !strings.Contains(out, "--- message role=user ---") || !strings.Contains(out, "/usage") {
		t.Fatalf("unexpected wrapped follow-up: %q", out)
	}

	normal := []openai.Message{{Role: "user", Content: json.RawMessage(`"normal question"`)}}
	out2, err := openai.BuildFollowUpPrompt(normal, false, "", nil)
	if err != nil || out2 != "normal question" {
		t.Fatalf("normal follow-up = %q, %v", out2, err)
	}
}

func TestACPPermissionRequestDenialAndAllow(t *testing.T) {
	var buf bytes.Buffer
	denyClient := &acpClient{in: nopWriteCloserBuf{&buf}, skipPermissions: false}
	denyClient.answerAgentRequest(acpMessage{
		ID:     json.RawMessage("1"),
		Method: "session/request_permission",
		Params: json.RawMessage(`{"options":[{"optionId":"allow-once","kind":"allow_once"}]}`),
	})
	if !strings.Contains(buf.String(), `"outcome":"cancelled"`) {
		t.Fatalf("expected cancelled permission outcome, got %s", buf.String())
	}

	buf.Reset()
	allowClient := &acpClient{in: nopWriteCloserBuf{&buf}, skipPermissions: true}
	allowClient.answerAgentRequest(acpMessage{
		ID:     json.RawMessage("2"),
		Method: "session/request_permission",
		Params: json.RawMessage(`{"options":[{"optionId":"allow-once","kind":"allow_once"}]}`),
	})
	if !strings.Contains(buf.String(), `"optionId":"allow-once"`) {
		t.Fatalf("expected selected allow option, got %s", buf.String())
	}
}

func TestACPPlanSessionReuseSkipsHistoricalAttachmentFetch(t *testing.T) {
	ResetSessionIndexForTest(t.TempDir())
	t.Cleanup(func() { ResetSessionIndexForTest("") })
	cfg := config.Default()
	cfg.Mode = config.ModeACPFat
	cfg.Workdir = t.TempDir()
	opts := agytypes.Options{NativeModel: "gemini-4-hydrogen", ReasoningEffort: "xhigh"}

	turn1Payload := []byte(`{"model":"agy/gemini-4-hydrogen:xhigh","messages":[
		{"role":"user","content":[{"type":"text","text":"look"},{"type":"image_url","image_url":{"url":"https://expired.example.com/gone.png"}}]}
	]}`)
	chat1, err := openai.DecodeRequest(turn1Payload)
	if err != nil {
		t.Fatal(err)
	}
	fakeClient := &acpClient{dead: make(chan struct{})}
	plan1 := &Plan{scope: ConvScope(cfg, opts), tools: chat1.Tools, messages: chat1.Messages, chatReq: chat1, opts: opts, cfg: cfg}
	plan1.retainConv(&Conv{client: fakeClient, sessionID: "sess-hist"}, "saw it", "", nil, false)
	t.Cleanup(DropAllConvs)

	// Subsequent turn includes the old expired URL in history: PlanRequest must hit reuse without fetching it.
	prev := media.RemoteFetchClientOverride
	media.RemoteFetchClientOverride = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return nil, fmt.Errorf("unexpected historical fetch for %s", r.URL.String())
		}),
	}
	t.Cleanup(func() { media.RemoteFetchClientOverride = prev })

	turn2Req := pluginabi.ExecutorRequest{
		Model: "agy/gemini-4-hydrogen:xhigh",
		Payload: []byte(`{"model":"agy/gemini-4-hydrogen:xhigh","messages":[
			{"role":"user","content":[{"type":"text","text":"look"},{"type":"image_url","image_url":{"url":"https://expired.example.com/gone.png"}}]},
			{"role":"assistant","content":"saw it"},
			{"role":"user","content":"follow up"}
		]}`),
	}
	plan2, err := PlanRequest(turn2Req, opts, cfg)
	if err != nil {
		t.Fatalf("PlanRequest failed on cached session with expired historical URL: %v", err)
	}
	if plan2.reuse == nil || plan2.reuse.sessionID != "sess-hist" {
		t.Fatalf("expected retained session reuse, got %+v", plan2.reuse)
	}
}

func TestACPResolveSessionWorkdirAndSetModelErrorClassification(t *testing.T) {
	wd := ResolveSessionWorkdir("")
	if !filepath.IsAbs(wd) {
		t.Fatalf("ResolveSessionWorkdir(\"\") = %q, want absolute path", wd)
	}
	if !isACPModelRejection(&acpRPCError{Code: -32602, Message: "invalid params"}) {
		t.Fatal("expected -32602 to classify as model rejection")
	}
	if isACPModelRejection(&acpRPCError{Code: -32601, Message: "method not found"}) {
		t.Fatal("-32601 method not found must not classify as model_not_found")
	}
	if isACPModelRejection(&acpRPCError{Code: -32603, Message: "rate limit exceeded"}) {
		t.Fatal("-32603 rate limit must not classify as model_not_found")
	}
}

func TestACPFollowUpMediaFailureKeepsRetainedSessionAndWorkdirScope(t *testing.T) {
	ResetSessionIndexForTest(t.TempDir())
	t.Cleanup(func() { ResetSessionIndexForTest("") })
	cfgA := config.Default()
	cfgA.Mode = config.ModeACPFat
	cfgA.Workdir = t.TempDir()
	cfgB := cfgA
	cfgB.Workdir = t.TempDir()
	opts := agytypes.Options{NativeModel: "gemini-4-hydrogen", ReasoningEffort: "xhigh"}

	if ConvScope(cfgA, opts) == ConvScope(cfgB, opts) {
		t.Fatal("expected ConvScope to isolate conversations across different workdirs")
	}

	turn1Payload := []byte(`{"model":"agy/gemini-4-hydrogen:xhigh","messages":[
		{"role":"user","content":[{"type":"text","text":"look"},{"type":"image_url","image_url":{"url":"https://expired.example.com/gone.png"}}]}
	]}`)
	chat1, err := openai.DecodeRequest(turn1Payload)
	if err != nil {
		t.Fatal(err)
	}
	var closeBuf bytes.Buffer
	fakeClient := &acpClient{dead: make(chan struct{}), in: nopWriteCloserBuf{&closeBuf}}
	plan1 := &Plan{scope: ConvScope(cfgA, opts), tools: chat1.Tools, messages: chat1.Messages, chatReq: chat1, opts: opts, cfg: cfgA}
	plan1.retainConv(&Conv{client: fakeClient, sessionID: "sess-retain"}, "saw it", "", nil, false)
	t.Cleanup(DropAllConvs)

	turn2DifferentWorkdir := pluginabi.ExecutorRequest{
		Model: "agy/gemini-4-hydrogen:xhigh",
		Payload: []byte(`{"model":"agy/gemini-4-hydrogen:xhigh","messages":[
			{"role":"user","content":"look"},
			{"role":"assistant","content":"saw it"},
			{"role":"user","content":"follow up"}
		]}`),
	}
	if p, err := PlanRequest(turn2DifferentWorkdir, opts, cfgB); err != nil || p.reuse != nil {
		t.Fatalf("expected workdir miss without reuse, got p=%+v err=%v", p, err)
	}

	prev := media.RemoteFetchClientOverride
	allowFollowUp := false
	media.RemoteFetchClientOverride = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if strings.Contains(r.URL.Host, "expired.example.com") {
				return nil, fmt.Errorf("unexpected historical fetch for %s", r.URL.String())
			}
			if !allowFollowUp {
				return &http.Response{
					StatusCode: http.StatusServiceUnavailable,
					Header:     http.Header{},
					Body:       io.NopCloser(strings.NewReader("unavailable")),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"image/png"}},
				Body:       io.NopCloser(strings.NewReader("ok-img")),
			}, nil
		}),
	}
	t.Cleanup(func() { media.RemoteFetchClientOverride = prev })

	turn2Req := pluginabi.ExecutorRequest{
		Model: "agy/gemini-4-hydrogen:xhigh",
		Payload: []byte(`{"model":"agy/gemini-4-hydrogen:xhigh","messages":[
			{"role":"user","content":[{"type":"text","text":"look"},{"type":"image_url","image_url":{"url":"https://expired.example.com/gone.png"}}]},
			{"role":"assistant","content":"saw it"},
			{"role":"user","content":[{"type":"text","text":"now this"},{"type":"image_url","image_url":{"url":"https://cdn.example.com/new.png"}}]}
		]}`),
	}
	if _, err := PlanRequest(turn2Req, opts, cfgA); err == nil {
		t.Fatal("expected follow-up attachment failure")
	}
	if closeBuf.Len() != 0 {
		t.Fatalf("retained session must stay open on follow-up failure, got close write: %q", closeBuf.String())
	}

	allowFollowUp = true
	plan2, err := PlanRequest(turn2Req, opts, cfgA)
	if err != nil {
		t.Fatalf("expected retry to succeed: %v", err)
	}
	if plan2.reuse == nil || plan2.reuse.sessionID != "sess-retain" {
		t.Fatalf("expected retained session sess-retain on retry, got %+v", plan2.reuse)
	}
}

func TestACPMessageContentReleasesEarlierMediaOnInvalidBlockTypeAndVideoStringURL(t *testing.T) {
	workdir := t.TempDir()
	keep := map[string]bool{}
	videoBlock, label, err := media.MediaBlock(map[string]any{
		"type":      "input_video",
		"video_url": "data:video/mp4;base64," + base64.StdEncoding.EncodeToString([]byte{0, 0, 0, 24, 'f', 't', 'y', 'p', 'm', 'p', '4', '2'}),
	}, workdir, keep)
	if err != nil || label != "video" || videoBlock["type"] != "resource_link" {
		t.Fatalf("expected string video_url to stage as resource_link, got block=%+v label=%q err=%v", videoBlock, label, err)
	}
	media.ReleaseRefs(media.PathsFromBlocks([]media.PromptBlock{videoBlock}))

	msgs := []openai.Message{
		{Role: "user", Content: json.RawMessage(fmt.Sprintf(`[{"type":"input_audio","input_audio":{"data":%q,"format":"wav"}}]`, base64.StdEncoding.EncodeToString([]byte("RIFF\x00\x00\x00\x00WAVEfmt "))))},
		{Role: "user", Content: json.RawMessage(`{"unexpected":"object"}`)},
	}
	var attachments []media.PromptBlock
	_, err = openai.BuildFollowUpPrompt(msgs, false, workdir, &attachments)
	if err == nil {
		t.Fatal("expected error for object content")
	}
	if refs := media.ActiveMediaRefCount(); refs != 0 {
		t.Fatalf("expected all active media refs released on error, got %d remaining", refs)
	}
}

func TestACPWriteCancellationAndTempShutdown(t *testing.T) {
	client := &acpClient{
		writeCh:  make(chan acpWriteReq),
		pending:  map[int64]chan acpReply{},
		sessions: map[string]*acpSink{},
		dead:     make(chan struct{}),
		in:       nopWriteCloser{},
		cmd:      &exec.Cmd{},
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := client.call(ctx, "session/prompt", map[string]any{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if !client.alive() {
		t.Fatal("client must stay alive when ctx expires before enqueue")
	}

	ResetQuiesceForTest()
	t.Cleanup(ResetQuiesceForTest)
	temp := &acpClient{
		dead: make(chan struct{}),
		in:   nopWriteCloser{},
		cmd:  &exec.Cmd{},
	}
	acpPool.Lock()
	acpPool.temps[temp] = struct{}{}
	acpPool.Unlock()
	RetireAll()
	if temp.alive() {
		t.Fatal("expected RetireAll to shut down tracked temporary discovery client")
	}
}

func TestACPMaxPromptActionErrorReturns413AndRestoresSession(t *testing.T) {
	config.Set(config.Config{BinaryPath: "agy", Mode: config.ModeACPFat, MaxPromptBytes: 20000, MaxPromptAction: config.PromptActionError})
	t.Cleanup(func() {
		DropAllConvs()
		config.Set(config.Default())
	})
	cfg := config.Current()
	opts := agytypes.Options{NativeModel: "gemini-4-hydrogen"}

	blob := strings.Repeat("x", 30000)
	fullReq := pluginabi.ExecutorRequest{
		Model:   "agy/gemini-4-hydrogen",
		Payload: []byte(`{"model":"agy/gemini-4-hydrogen","messages":[{"role":"user","content":"` + blob + `"}]}`),
	}
	_, err := PlanRequest(fullReq, opts, cfg)
	var pe *pluginabi.Error
	if !errors.As(err, &pe) || pe.HTTPStatus != http.StatusRequestEntityTooLarge || pe.Code != pluginabi.ErrorCodeRequestScoped {
		t.Fatalf("expected 413 %s for oversized ACP full prompt, got %v", pluginabi.ErrorCodeRequestScoped, err)
	}

	priorMsgs := []openai.Message{
		{Role: "user", Content: json.RawMessage(`"hi"`)},
		{Role: "assistant", Content: json.RawMessage(`"hello"`)},
	}
	client := &acpClient{
		dead: make(chan struct{}),
		in:   nopWriteCloser{},
		cmd:  &exec.Cmd{},
	}
	key := ConvKey(ConvScope(cfg, opts), nil, priorMsgs)
	PutConv(key, &Conv{client: client, sessionID: "sess-1"})

	followReq := pluginabi.ExecutorRequest{
		Model:   "agy/gemini-4-hydrogen",
		Payload: []byte(`{"model":"agy/gemini-4-hydrogen","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"hello"},{"role":"user","content":"` + blob + `"}]}`),
	}
	_, err = PlanRequest(followReq, opts, cfg)
	if !errors.As(err, &pe) || pe.HTTPStatus != http.StatusRequestEntityTooLarge || pe.Code != pluginabi.ErrorCodeRequestScoped {
		t.Fatalf("expected 413 %s for oversized ACP follow-up, got %v", pluginabi.ErrorCodeRequestScoped, err)
	}
	if restored := TakeConv(key); restored == nil || restored.sessionID != "sess-1" {
		t.Fatalf("expected cached ACP session to be restored after 413 error, got %+v", restored)
	}
}

func TestConvKeyIgnoresMagicContextTags(t *testing.T) {
	plain := []openai.Message{
		{Role: "user", Content: json.RawMessage(`"hi"`)},
		{Role: "assistant", Content: json.RawMessage(`"hello there"`)},
	}
	tagged := []openai.Message{
		{Role: "user", Content: json.RawMessage(`"§3§ hi"`)},
		{Role: "assistant", Content: json.RawMessage(`[{"type":"text","text":"§4§ hello"},{"type":"text","text":"§5\">§ there"}]`)},
	}
	if ConvKey("s", nil, plain) != ConvKey("s", nil, tagged) {
		t.Fatal("Magic Context tags changed the conversation key")
	}
	dropped := []openai.Message{plain[0], {Role: "assistant", Content: json.RawMessage(`"[dropped §4§]"`)}}
	if ConvKey("s", nil, plain) == ConvKey("s", nil, dropped) {
		t.Fatal("dropped placeholder must not match the original reply")
	}
}

func TestACPStageWithoutWorkdirReturns413(t *testing.T) {
	cfg := config.Config{BinaryPath: "agy", Mode: config.ModeACPFat, MaxPromptBytes: 20000, MaxPromptAction: config.PromptActionStage}
	req := pluginabi.ExecutorRequest{
		Model:   "agy/gemini-4-hydrogen",
		Payload: []byte(`{"model":"agy/gemini-4-hydrogen","messages":[{"role":"user","content":"` + strings.Repeat("x", 30000) + `"}]}`),
	}
	_, err := PlanRequest(req, agytypes.Options{NativeModel: "gemini-4-hydrogen"}, cfg)
	var pe *pluginabi.Error
	if !errors.As(err, &pe) || pe.HTTPStatus != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 when an oversized ACP prompt cannot be staged, got %v", err)
	}
}

func TestACPRetiresDisabledHomesWithoutKillingBusyTurns(t *testing.T) {
	homeA := t.TempDir()
	homeB := t.TempDir()
	fakeRes := func(home string) *acpClient {
		return &acpClient{key: "fake:" + home, home: home, cmd: &exec.Cmd{}, in: nopWriteCloser{}, dead: make(chan struct{})}
	}
	residentA, residentB := fakeRes(homeA), fakeRes(homeB)
	residentB.busy.Store(1)
	acpPool.Lock()
	acpPool.clients = map[string]*acpClient{residentA.key: residentA, residentB.key: residentB}
	acpPool.Unlock()
	t.Cleanup(func() {
		acpPool.Lock()
		acpPool.clients = map[string]*acpClient{}
		acpPool.Unlock()
	})

	RetireExcept(map[string]bool{homeA: true})
	time.Sleep(150 * time.Millisecond)
	if !residentB.alive() {
		t.Fatal("busy resident was killed mid-turn")
	}
	if !residentA.alive() {
		t.Fatal("enabled resident was closed")
	}
	residentB.busy.Store(0)
	deadline := time.Now().Add(3 * time.Second)
	for residentB.alive() && time.Now().Before(deadline) {
		time.Sleep(25 * time.Millisecond)
	}
	if residentB.alive() {
		t.Fatal("idle disabled resident was not closed")
	}

	RetireExcept(map[string]bool{})
	deadline = time.Now().Add(3 * time.Second)
	for residentA.alive() && time.Now().Before(deadline) {
		time.Sleep(25 * time.Millisecond)
	}
	if residentA.alive() {
		t.Fatal("last disabled account resident was not retired")
	}
}

func TestClassifyACPWarningReplyAndStreamGuard(t *testing.T) {
	if err := ClassifyWarningReply("⚠ Caution: check disk space before upgrading."); err != nil {
		t.Fatalf("normal prose misclassified as error: %v", err)
	}
	if err := ClassifyWarningReply("⚠ Quota overview:\n1. Check /usage."); err != nil {
		t.Fatalf("multi-line prose misclassified as error: %v", err)
	}

	authErr := pluginabi.AsError(ClassifyWarningReply("\n⚠ Authentication expired. log back in.\n"))
	if authErr.HTTPStatus != http.StatusUnauthorized || authErr.Code != "agy_authentication_error" {
		t.Fatalf("unexpected auth warning classification: %#v", authErr)
	}
	midTurn := pluginabi.AsError(ClassifyWarningReply("Partial response.\n\n⚠ Individual quota reached. Resets in 10m.\n"))
	if midTurn.HTTPStatus != http.StatusTooManyRequests || midTurn.RetryAfterSeconds != 600 {
		t.Fatalf("unexpected mid-turn warning classification: %#v", midTurn)
	}
	twoLine := pluginabi.AsError(ClassifyWarningReply("⚠ Individual quota reached.\nResets in 10m.\n"))
	if twoLine.HTTPStatus != http.StatusTooManyRequests || twoLine.RetryAfterSeconds != 600 {
		t.Fatalf("unexpected two-line warning classification: %#v", twoLine)
	}
	tosBanner := "⚠ This service has been disabled in this account for violation\n of Terms of Service. Please submit an appeal to continue using\n this product."
	tosErr := pluginabi.AsError(ClassifyWarningReply(tosBanner))
	if tosErr.Code != "agy_permission_denied" || tosErr.HTTPStatus != http.StatusForbidden {
		t.Fatalf("unexpected ToS warning classification: %#v", tosErr)
	}
	midTurnTOS := pluginabi.AsError(ClassifyWarningReply("Partial response.\n\n" + tosBanner + "\n"))
	if midTurnTOS.Code != "agy_permission_denied" || midTurnTOS.HTTPStatus != http.StatusForbidden {
		t.Fatalf("unexpected mid-turn ToS warning classification: %#v", midTurnTOS)
	}
	capErr := pluginabi.AsError(ClassifyWarningReply("⚠ MODEL_CAPACITY_EXHAUSTED: No capacity available for model."))
	if capErr.Code != "agy_service_unavailable" || capErr.HTTPStatus != http.StatusServiceUnavailable || !capErr.Retryable {
		t.Fatalf("unexpected capacity warning classification: %#v", capErr)
	}
	creditsBanner := "⚠ Credits Exhausted\n  ⎿  Prepaid wallet empty (PREPAID_BALANCE_EXHAUSTED)."
	creditsErr := pluginabi.AsError(ClassifyWarningReply(creditsBanner))
	if creditsErr.HTTPStatus != http.StatusTooManyRequests || !creditsErr.CredentialScoped {
		t.Fatalf("unexpected multiline credits banner classification: %#v", creditsErr)
	}
	licenseBanner := "⚠ You do not have a valid license of this product. Please contact your administrator to request a license. Also, please try using the latest version and logging in again."
	licErr := pluginabi.AsError(ClassifyWarningReply(licenseBanner))
	if licErr.Code != "agy_license_unavailable" || licErr.HTTPStatus != http.StatusServiceUnavailable || !licErr.Retryable || licErr.RetryAfterSeconds != 30 {
		t.Fatalf("unexpected license warning classification: %#v", licErr)
	}
	midTurnLic := pluginabi.AsError(ClassifyWarningReply("Partial output.\n\n" + licenseBanner + "\n"))
	if midTurnLic.Code != "agy_license_unavailable" || midTurnLic.HTTPStatus != http.StatusServiceUnavailable || !midTurnLic.Retryable || midTurnLic.RetryAfterSeconds != 30 {
		t.Fatalf("unexpected mid-turn license warning classification: %#v", midTurnLic)
	}
	if err := ClassifyWarningReply("⚠ Reminder: check the MIT license header before publishing."); err != nil {
		t.Fatalf("ordinary license prose misclassified: %v", err)
	}
	modelNotFoundBanner := "⚠ agent executor error: generating and executing: unknown model key MODEL_PLACEHOLDER_M532: model not found"
	modelErr := pluginabi.AsError(ClassifyWarningReply(modelNotFoundBanner))
	if modelErr.Code != pluginabi.ErrorCodeModelNotFound || modelErr.HTTPStatus != http.StatusNotFound {
		t.Fatalf("unexpected model-not-found warning classification: %#v", modelErr)
	}
	midTurnModelErr := pluginabi.AsError(ClassifyWarningReply("Partial output.\n\n" + modelNotFoundBanner + "\n"))
	if midTurnModelErr.Code != pluginabi.ErrorCodeModelNotFound || midTurnModelErr.HTTPStatus != http.StatusNotFound {
		t.Fatalf("unexpected mid-turn model-not-found warning classification: %#v", midTurnModelErr)
	}
	execErr := pluginabi.AsError(ClassifyWarningReply("⚠ agent executor error: generating and executing: unexpected backend state"))
	if execErr.Code != "agy_execution_error" || execErr.HTTPStatus != http.StatusBadGateway {
		t.Fatalf("unexpected agent executor error classification: %#v", execErr)
	}
	if err := ClassifyWarningReply("⚠ Note: check why an agent executor error happened in the logs."); err != nil {
		t.Fatalf("ordinary prose mentioning agent executor error misclassified: %v", err)
	}
	verErr := pluginabi.AsError(ClassifyWarningReply("⚠ Verification Required"))
	if verErr.Code != agy.ErrorCodeVerificationRequired || verErr.HTTPStatus != http.StatusForbidden || !verErr.Retryable || !verErr.CredentialScoped {
		t.Fatalf("unexpected verification warning classification: %#v", verErr)
	}
	eligURL := "https://accounts.google.com/v3/signin/continue?plt=abc"
	eligBanner := "⚠ Eligibility Check\n  ⎿  Eligibility check failed: Your current account is not eligible for Antigravity. Verify your account to continue.\n\n     Please verify your account in your browser to continue:\n     " + eligURL
	eligErr := pluginabi.AsError(ClassifyWarningReply(eligBanner))
	if eligErr.Code != agy.ErrorCodeVerificationRequired || eligErr.HTTPStatus != http.StatusForbidden || !eligErr.Retryable || !eligErr.CredentialScoped || !strings.Contains(eligErr.Message, eligURL) {
		t.Fatalf("unexpected eligibility warning classification: %#v", eligErr)
	}
	home := t.TempDir()
	logDir := filepath.Join(agy.StateDir(home), "log")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	logURL := "https://accounts.google.com/v3/signin/continue?plt=turn-plt"
	logLine := "Sending user message to conversation sess-warn\n{\"reason\":\"VALIDATION_REQUIRED\",\"metadata\":{\"validation_url\":\"https:\\/\\/accounts.google.com\\/v3\\/signin\\/continue?plt=turn-plt\"}}\n"
	if err := os.WriteFile(filepath.Join(logDir, "acp-server.log"), []byte(logLine), 0o600); err != nil {
		t.Fatal(err)
	}
	warnCfg := config.Default()
	warnCfg.AccountHome = home
	turnErr := pluginabi.AsError(ClassifyWarningReplyForTurn(warnCfg, &Conv{sessionID: "sess-warn"}, "⚠ Verification Required"))
	if turnErr.Code != agy.ErrorCodeVerificationRequired || !strings.Contains(turnErr.Message, logURL) {
		t.Fatalf("ClassifyWarningReplyForTurn = %#v, want URL %q", turnErr, logURL)
	}

	gNBSP := &StreamGuard{}
	if got := gNBSP.Feed("\u00a0" + licenseBanner); got != "" {
		t.Fatalf("expected leading NBSP + ⚠ license banner to hold, got %q", got)
	}
	if nbspErr := pluginabi.AsError(ClassifyWarningReply(gNBSP.Flush())); nbspErr.Code != "agy_license_unavailable" || nbspErr.HTTPStatus != http.StatusServiceUnavailable {
		t.Fatalf("NBSP license banner classification = %#v", nbspErr)
	}

	g1 := &StreamGuard{}
	if got := g1.Feed("\n"); got != "" {
		t.Fatalf("expected leading whitespace to hold, got %q", got)
	}
	if got := g1.Feed("Hello"); got != "\nHello" {
		t.Fatalf("expected release on non-warning text, got %q", got)
	}
	if got := g1.Feed("!"); got != "!" {
		t.Fatalf("expected pass-through after decision, got %q", got)
	}

	g2 := &StreamGuard{}
	if got := g2.Feed("⚠ This service has been disabled in this account for violation\n"); got != "" {
		t.Fatalf("expected multi-line ⚠ within guard cap to hold, got %q", got)
	}
	if got := g2.Feed(" of Terms of Service. Please submit an appeal to continue using\n this product."); got != "" {
		t.Fatalf("expected ToS warning lines within guard cap to keep holding, got %q", got)
	}
	if flushed := g2.Flush(); flushed != tosBanner {
		t.Fatalf("Flush() = %q, want %q", flushed, tosBanner)
	}

	g3 := &StreamGuard{}
	if got := g3.Feed("⚠ Individual quota reached: "); got != "" {
		t.Fatalf("expected known leading ⚠ banner prefix to hold, got %q", got)
	}
	if got := g3.Feed(strings.Repeat("x", acpWarningGuardMaxBytes)); !strings.HasPrefix(got, "⚠ Individual quota reached: ") {
		t.Fatalf("expected guard to release once buffer exceeds cap, got %q", got)
	}
}

func TestDetachGenerationInvalidatesPooledConv(t *testing.T) {
	DropAllConvs()
	t.Cleanup(DropAllConvs)

	gen := PoolGeneration()
	client := &acpClient{
		dead:       make(chan struct{}),
		in:         nopWriteCloser{},
		cmd:        &exec.Cmd{},
		pooled:     true,
		generation: gen,
	}
	PutConv("stale-key", &Conv{client: client, sessionID: "sess-gen"})

	_ = DetachGeneration()
	if got := TakeConv("stale-key"); got != nil {
		t.Fatalf("expected detached pool generation to invalidate cached conv, got %+v", got)
	}
}

func TestACPDispatchUsageUpdateAndClampTurnUsage(t *testing.T) {
	pr, pw := io.Pipe()
	client := &acpClient{
		sessions: map[string]*acpSink{},
		pending:  map[int64]chan acpReply{},
		dead:     make(chan struct{}),
		in:       pw,
	}
	sink := client.register("sess-u")
	done := make(chan struct{})
	go func() {
		defer close(done)
		var req acpMessage
		dec := json.NewDecoder(pr)
		if err := dec.Decode(&req); err != nil {
			return
		}
		client.dispatch(acpMessage{
			Method: "session/update",
			Params: json.RawMessage(`{"sessionId":"sess-u","update":{"sessionUpdate":"tool_call"}}`),
		})
		client.dispatch(acpMessage{
			Method: "session/update",
			Params: json.RawMessage(`{"sessionId":"sess-u","update":{"sessionUpdate":"usage_update","used":12345,"size":1048576}}`),
		})
		client.dispatch(acpMessage{
			Method: "session/update",
			Params: json.RawMessage(`{"sessionId":"sess-u","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"done"}}}`),
		})
		client.dispatch(acpMessage{
			ID:     req.ID,
			Result: json.RawMessage(`{"stopReason":"end_turn","usage":{"inputTokens":2400000,"outputTokens":250,"cachedReadTokens":2400000}}`),
		})
		_ = pr.Close()
	}()

	res, err, _ := runTurn(context.Background(), client, "sess-u", sink, []media.PromptBlock{{"type": "text", "text": "hi"}}, nil, nil, false, config.Config{}, nil)
	<-done
	if err != nil {
		t.Fatalf("runTurn error = %v", err)
	}
	if res.Usage.InputTokens != 12345 || res.Usage.CacheReadTokens != 6172 || res.Usage.TotalTokens != 12595 {
		t.Fatalf("unexpected clamped usage: %+v", res.Usage)
	}

	// Single-step normal turn preserves exact usage.
	normal := clampACPUsage(agytypes.Usage{InputTokens: 15000, OutputTokens: 300, CacheReadTokens: 10000, TotalTokens: 15300}, 12000, false)
	if normal.InputTokens != 15000 || normal.CacheReadTokens != 10000 {
		t.Fatalf("normal single-step usage should stay unchanged, got %+v", normal)
	}
	// Missing inputTokens falls back to usage_update.used.
	missing := clampACPUsage(agytypes.Usage{OutputTokens: 100}, 8500, false)
	if missing.InputTokens != 8500 || missing.TotalTokens != 8600 {
		t.Fatalf("missing inputTokens fallback = %+v", missing)
	}
}

func TestACPSessionTTLsAndCacheSizeFollowConfig(t *testing.T) {
	DropAllConvs()
	t.Cleanup(func() {
		DropAllConvs()
		config.Set(config.Default())
	})
	cfg := config.Default()
	cfg.ACPSessionIdleTTL = 12 * time.Hour
	cfg.ACPOneShotSessionTTL = 15 * time.Second
	cfg.ACPSessionCacheSize = 16
	config.Set(cfg)

	var closeBuf bytes.Buffer
	client := &acpClient{dead: make(chan struct{}), in: nopWriteCloserBuf{&closeBuf}}

	oneShot, err := openai.DecodeRequest([]byte(`{"model":"agy/gemini-3.8-flash","messages":[{"role":"user","content":"rate this"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	c1 := &Conv{client: client, sessionID: "sess-oneshot"}
	(&Plan{scope: ConvScope(cfg, agytypes.Options{NativeModel: "gemini-3.8-flash"}), messages: oneShot.Messages, chatReq: oneShot, cfg: cfg}).retainConv(c1, "ok", "", nil, false)
	if c1.ttl() != 15*time.Second {
		t.Fatalf("tool-less turn kept for %v, want 15s", c1.ttl())
	}

	agent, err := openai.DecodeRequest([]byte(`{"model":"agy/gemini-3.8-flash","messages":[{"role":"user","content":"work"}],"tools":[{"type":"function","function":{"name":"read_file","parameters":{"type":"object"}}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	c2 := &Conv{client: client, sessionID: "sess-agent"}
	(&Plan{scope: ConvScope(cfg, agytypes.Options{NativeModel: "gemini-3.8-flash"}), tools: agent.Tools, messages: agent.Messages, chatReq: agent, cfg: cfg}).retainConv(c2, "done", "", nil, false)
	if c2.ttl() != 12*time.Hour {
		t.Fatalf("tool turn kept for %v, want 12h", c2.ttl())
	}

	// Verify one-shot TTL expiry and custom cache size cap.
	DropAllConvs()
	old := &Conv{client: client, sessionID: "sess-expired", idleTTL: 15 * time.Second}
	PutConv("k-expired", old)
	acpConvs.Lock()
	old.lastUsed = time.Now().Add(-30 * time.Second)
	acpConvs.Unlock()

	for i := 0; i < 18; i++ {
		PutConv(fmt.Sprintf("k-%02d", i), &Conv{client: client, sessionID: fmt.Sprintf("sess-%02d", i), idleTTL: time.Hour})
	}
	if got := TakeConv("k-expired"); got != nil {
		t.Fatalf("expected expired one-shot session to be evicted, got %+v", got)
	}
	if got := TakeConv("k-00"); got != nil {
		t.Fatalf("expected oldest session above cache cap 16 to be evicted, got %+v", got)
	}
	if got := TakeConv("k-17"); got == nil {
		t.Fatal("expected newest session within cache cap 16 to remain")
	}
}

func TestClearAffinityOnFatalError(t *testing.T) {
	ResetSessionIndexForTest(t.TempDir())
	t.Cleanup(func() { ResetSessionIndexForTest("") })

	cfgA := config.Default()
	cfgA.AccountHome = filepath.Join(t.TempDir(), "acct-a")
	cfgB := config.Default()
	cfgB.AccountHome = filepath.Join(t.TempDir(), "acct-b")
	hashA := config.SessionHome(cfgA.AccountHome)
	hashB := config.SessionHome(cfgB.AccountHome)

	SaveAffinity("tx-a1", hashA)
	SaveAffinity("tx-a2", hashA)
	SaveAffinity("tx-b1", hashB)

	// Non-fatal model rate limit must keep affinity intact.
	if ClearAffinityOnFatalError(cfgA, pluginabi.NewRetryableError("agy_rate_limit", "rate limited", http.StatusTooManyRequests)) {
		t.Fatal("non-fatal error must not clear affinity")
	}
	if LookupAffinity("tx-a1") != hashA {
		t.Fatal("expected tx-a1 affinity to remain after non-fatal error")
	}

	// tos_violation must evict all affinity entries for acct-a only.
	if !ClearAffinityOnFatalError(cfgA, &pluginabi.Error{Code: "tos_violation", HTTPStatus: http.StatusForbidden, CredentialScoped: true}) {
		t.Fatal("expected tos_violation to clear affinity for acct-a")
	}
	if LookupAffinity("tx-a1") != "" || LookupAffinity("tx-a2") != "" {
		t.Fatal("expected acct-a affinity entries to be cleared")
	}
	if LookupAffinity("tx-b1") != hashB {
		t.Fatal("expected acct-b affinity to stay intact")
	}

	// Credential-scoped 429 must also clear affinity for acct-b.
	if !ClearAffinityOnFatalError(cfgB, &pluginabi.Error{Code: "agy_rate_limit", HTTPStatus: http.StatusTooManyRequests, CredentialScoped: true}) {
		t.Fatal("expected credential_scoped error to clear affinity for acct-b")
	}
	if LookupAffinity("tx-b1") != "" {
		t.Fatal("expected acct-b affinity entry to be cleared")
	}
}

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) Close() error { return nil }

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func waitForClose(t *testing.T, buf *syncBuf, sessionID string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(buf.String(), sessionID) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("session %s was not closed: %q", sessionID, buf.String())
}

func TestACPTakeConvClosesExpiredWithoutPriorSweep(t *testing.T) {
	DropAllConvs()
	t.Cleanup(DropAllConvs)
	buf := &syncBuf{}
	client := &acpClient{dead: make(chan struct{}), in: buf, pending: map[int64]chan acpReply{}}
	t.Cleanup(func() {
		close(client.dead)
	})

	expired := &Conv{client: client, sessionID: "sess-idle-expired", idleTTL: time.Minute}
	PutConv("k-idle-expired", expired)
	otherExpired := &Conv{client: client, sessionID: "sess-other-expired", idleTTL: time.Minute}
	PutConv("k-other-expired", otherExpired)
	fresh := &Conv{client: client, sessionID: "sess-fresh", idleTTL: time.Hour}
	PutConv("k-fresh", fresh)

	acpConvs.Lock()
	expired.lastUsed = time.Now().Add(-2 * time.Minute)
	otherExpired.lastUsed = time.Now().Add(-2 * time.Minute)
	acpConvs.Unlock()

	if got := TakeConv("k-idle-expired"); got != nil {
		t.Fatalf("expected expired session not to be resumed, got %+v", got)
	}
	waitForClose(t, buf, "sess-idle-expired")
	waitForClose(t, buf, "sess-other-expired")
	if got := TakeConv("k-fresh"); got != fresh {
		t.Fatalf("expected fresh session to remain, got %+v", got)
	}
}

func TestACPSetConvCacheSizeTrimsImmediatelyAndRacesSafe(t *testing.T) {
	DropAllConvs()
	t.Cleanup(func() {
		DropAllConvs()
		SetConvCacheSize(config.DefaultACPSessionCacheSize)
	})
	buf := &syncBuf{}
	client := &acpClient{dead: make(chan struct{}), in: buf, pending: map[int64]chan acpReply{}}
	t.Cleanup(func() {
		close(client.dead)
	})

	SetConvCacheSize(10)
	for i := 0; i < 6; i++ {
		PutConv(fmt.Sprintf("k-%d", i), &Conv{client: client, sessionID: fmt.Sprintf("sess-trim-%d", i), idleTTL: time.Hour})
		time.Sleep(time.Millisecond)
	}
	// Lowering the cap trims the oldest sessions immediately.
	SetConvCacheSize(2)
	waitForClose(t, buf, "sess-trim-0")
	waitForClose(t, buf, "sess-trim-3")
	acpConvs.Lock()
	count := acpConvs.lru.Len()
	acpConvs.Unlock()
	if count != 2 {
		t.Fatalf("cache len after trim = %d, want 2", count)
	}

	// Concurrent PutConv racing with SetConvCacheSize must never exceed the lowered cap.
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				PutConv(fmt.Sprintf("r-%d-%d", id, i), &Conv{client: client, sessionID: fmt.Sprintf("sess-r-%d-%d", id, i), idleTTL: time.Hour})
			}
		}(g)
	}
	SetConvCacheSize(3)
	wg.Wait()
	acpConvs.Lock()
	finalLen := acpConvs.lru.Len()
	finalCap := acpConvs.cap
	acpConvs.Unlock()
	if finalCap != 3 || finalLen > 3 {
		t.Fatalf("cache exceeded lowered cap after race: len=%d cap=%d", finalLen, finalCap)
	}
}

// An empty reply keeps the acp-fat session in memory for an exact retry only (not persisted to disk).
func TestACPEmptyReplyKeepsSessionForExactRetryOnly(t *testing.T) {
	ResetSessionIndexForTest(t.TempDir())
	t.Cleanup(func() { ResetSessionIndexForTest("") })
	DropAllConvs()
	t.Cleanup(DropAllConvs)
	cfg := config.Default()
	cfg.Mode = config.ModeACPFat
	cfg.Workdir = t.TempDir()
	cfg.AccountHome = filepath.Join(t.TempDir(), "acct-empty")
	opts := agytypes.Options{NativeModel: "gemini-4-hydrogen", ReasoningEffort: "high"}

	turn1, err := openai.DecodeRequest([]byte(`{"model":"agy/gemini-4-hydrogen:high","messages":[{"role":"user","content":"start"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	buf := &syncBuf{}
	client := &acpClient{dead: make(chan struct{}), in: buf, pending: map[int64]chan acpReply{}}
	t.Cleanup(func() { close(client.dead) })
	conv := &Conv{client: client, sessionID: "sess-empty"}
	(&Plan{scope: ConvScope(cfg, opts), tools: turn1.Tools, messages: turn1.Messages, chatReq: turn1, opts: opts, cfg: cfg}).retainConv(conv, "first answer", "", nil, false)

	request := func(next string) pluginabi.ExecutorRequest {
		return pluginabi.ExecutorRequest{Model: "agy/gemini-4-hydrogen:high", Payload: []byte(`{"model":"agy/gemini-4-hydrogen:high","messages":[
			{"role":"user","content":"start"},
			{"role":"assistant","content":"first answer"},
			{"role":"user","content":"` + next + `"}
		]}`)}
	}

	// Turn 2 continues the session, then agy answers with no text.
	plan2, err := PlanRequest(request("next step"), opts, cfg)
	if err != nil || plan2.reuse != conv {
		t.Fatalf("turn 2: expected reuse of sess-empty, got plan=%+v err=%v", plan2, err)
	}
	plan2.retainConv(plan2.reuse, "  ", "", nil, false)
	if got := TakeSavedSession(RetryKey(plan2.scope, plan2.tools, plan2.messages, true)); got != "" {
		t.Fatalf("empty-reply retry session must not be persisted to disk index, got %q", got)
	}

	// A different follow-up sharing the prefix must not continue a session that already saw "next step".
	other, err := PlanRequest(request("something else"), opts, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if other.reuse != nil {
		t.Fatalf("different follow-up resumed the session kept after the empty reply")
	}

	// The exact retry continues the session and resends the turn with a note.
	retry, err := PlanRequest(request("next step"), opts, cfg)
	if err != nil || retry.reuse != conv {
		t.Fatalf("retry: expected reuse of sess-empty, got plan=%+v err=%v", retry, err)
	}
	text := fmt.Sprint(retry.follow[0]["text"])
	if !strings.HasPrefix(text, emptyRetryNote) || !strings.Contains(text, "next step") || strings.Contains(text, "first answer") {
		t.Fatalf("retry: expected the note and only the new turn, got %q", text)
	}
	if strings.Contains(buf.String(), "sess-empty") {
		t.Fatalf("the kept session was closed: %q", buf.String())
	}

	// A successful retry is stored under the normal key for the next turn.
	retry.retainConv(retry.reuse, "second answer", "", nil, false)
	next, err := PlanRequest(pluginabi.ExecutorRequest{Model: "agy/gemini-4-hydrogen:high", Payload: []byte(`{"model":"agy/gemini-4-hydrogen:high","messages":[
		{"role":"user","content":"start"},
		{"role":"assistant","content":"first answer"},
		{"role":"user","content":"next step"},
		{"role":"assistant","content":"second answer"},
		{"role":"user","content":"third"}
	]}`)}, opts, cfg)
	if err != nil || next.reuse != conv {
		t.Fatalf("turn after the retry: expected reuse, got plan=%+v err=%v", next, err)
	}
}

func TestACPEmptyFirstTurnAndStagedFullPromptCloseSession(t *testing.T) {
	ResetSessionIndexForTest(t.TempDir())
	t.Cleanup(func() { ResetSessionIndexForTest("") })
	DropAllConvs()
	t.Cleanup(DropAllConvs)
	cfg := config.Default()
	cfg.Mode = config.ModeACPFat
	cfg.Workdir = t.TempDir()
	cfg.MaxPromptBytes = 20000
	cfg.DisableSystemPromptAppend = true
	opts := agytypes.Options{NativeModel: "gemini-4-hydrogen"}

	turn1, err := openai.DecodeRequest([]byte(`{"model":"agy/gemini-4-hydrogen","messages":[{"role":"user","content":"start"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	buf1 := &syncBuf{}
	client1 := &acpClient{dead: make(chan struct{}), in: buf1, pending: map[int64]chan acpReply{}}
	t.Cleanup(func() { close(client1.dead) })
	(&Plan{scope: ConvScope(cfg, opts), messages: turn1.Messages, chatReq: turn1, opts: opts, cfg: cfg}).retainConv(&Conv{client: client1, sessionID: "sess-first"}, "", "", nil, false)
	waitForClose(t, buf1, "sess-first")

	big := strings.Repeat("x", 30000)
	plan, err := PlanRequest(pluginabi.ExecutorRequest{Model: "agy/gemini-4-hydrogen", Payload: []byte(`{"model":"agy/gemini-4-hydrogen","messages":[
		{"role":"user","content":"start"},
		{"role":"assistant","content":"` + big + `"},
		{"role":"user","content":"next step"}
	]}`)}, opts, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer plan.Release()
	if plan.reuse != nil || plan.fullStaged == "" {
		t.Fatalf("expected a staged full prompt on a fresh session, reuse=%v fullStaged=%q", plan.reuse, plan.fullStaged)
	}
	buf2 := &syncBuf{}
	client2 := &acpClient{dead: make(chan struct{}), in: buf2, pending: map[int64]chan acpReply{}}
	t.Cleanup(func() { close(client2.dead) })
	plan.retainConv(&Conv{client: client2, sessionID: "sess-staged"}, "", "", nil, false)
	waitForClose(t, buf2, "sess-staged")
	acpConvs.Lock()
	n := acpConvs.lru.Len()
	acpConvs.Unlock()
	if n != 0 {
		t.Fatalf("kept %d sessions after empty replies", n)
	}
}

func TestACPStreamEmptyReplyKeepsSessionViaRetain(t *testing.T) {
	DropAllConvs()
	t.Cleanup(DropAllConvs)
	prevEmit, prevClose := openai.StreamEmitChunk, openai.StreamClose
	t.Cleanup(func() {
		openai.StreamEmitChunk = prevEmit
		openai.StreamClose = prevClose
	})
	openai.StreamEmitChunk = func(string, []byte) error { return nil }
	var closeErr error
	openai.StreamClose = func(_ string, err error) { closeErr = err }

	cfg := config.Default()
	cfg.Mode = config.ModeACPThin
	opts := agytypes.Options{NativeModel: "gemini-4-hydrogen"}
	turnReq := pluginabi.ExecutorRequest{
		StreamID: "s-empty-retry",
		Model:    "agy/gemini-4-hydrogen",
		Payload: []byte(`{"model":"agy/gemini-4-hydrogen","stream":true,"messages":[
			{"role":"user","content":"start"},
			{"role":"assistant","content":"first"},
			{"role":"user","content":"next"}
		]}`),
	}
	plan, err := planThinRequest(turnReq, opts, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer plan.Release()
	buf := &syncBuf{}
	client := &acpClient{dead: make(chan struct{}), in: buf, pending: map[int64]chan acpReply{}}
	t.Cleanup(func() { close(client.dead) })
	conv := &Conv{client: client, sessionID: "sess-stream-empty"}

	runACPStream(
		context.Background(), turnReq, cfg, opts, true, nil,
		func(context.Context, func(string) error, func(string) error, func(), func() bool, func() bool, func(*Conv) bool, func() error) (agytypes.Result, *Conv, error) {
			return agytypes.Result{Status: "SUCCESS", Response: ""}, conv, nil
		},
		plan.retainConv,
		plan.parkFailed,
		plan.Release,
	)
	if closeErr == nil {
		t.Fatal("expected empty response stream close error")
	}
	if strings.Contains(buf.String(), "sess-stream-empty") {
		t.Fatalf("streaming empty reply closed kept session: %q", buf.String())
	}
	retry, err := planThinRequest(turnReq, opts, cfg)
	if err != nil || retry.reuse != conv {
		t.Fatalf("expected streaming retry to reuse kept session, got plan=%+v err=%v", retry, err)
	}
}

func TestACPFatTrimDropsMiddleFallbackToStageAndNoOrphanTools(t *testing.T) {
	cfg := config.Default()
	cfg.Mode = config.ModeACPFat
	cfg.Workdir = t.TempDir()
	cfg.MaxPromptBytes = 100000
	cfg.MaxPromptAction = config.PromptActionTrim
	opts := agytypes.Options{NativeModel: "gemini-4-neon", ReasoningEffort: "high"}

	big := strings.Repeat("x", 20000)
	msgs := `{"role":"system","content":"rules"},{"role":"user","content":"the task"}`
	for i := 0; i < 20; i++ {
		msgs += fmt.Sprintf(`,{"role":"assistant","content":"step %d %s"},{"role":"user","content":"result %d"}`, i, big, i)
	}
	msgs += `,{"role":"user","content":"NEWEST REQUEST"}`
	body := `{"model":"agy/gemini-4-neon:high","messages":[` + msgs + `]}`
	chatReq, err := openai.DecodeRequest([]byte(body))
	if err != nil {
		t.Fatal(err)
	}

	for _, split := range []bool{false, true} {
		blocks, sysPrompt, paths, stagedPath, err := BuildBlocksFor(chatReq, opts, cfg, split)
		if err != nil {
			t.Fatal(err)
		}
		media.ReleaseRefs(paths)
		if stagedPath != "" {
			RemoveStagedPrompt(cfg, stagedPath)
			t.Fatalf("split=%v expected trimmed inline prompt, staged at %s", split, stagedPath)
		}
		text := fmt.Sprint(blocks[0]["text"])
		if len(text) > cfg.MaxPromptBytes {
			t.Fatalf("split=%v trimmed prompt is %d bytes (limit %d)", split, len(text), cfg.MaxPromptBytes)
		}
		combined := sysPrompt + "\n" + text
		for _, want := range []string{"rules", "the task", "NEWEST REQUEST", "result 19", "omitted"} {
			if !strings.Contains(combined, want) {
				t.Fatalf("split=%v trimmed prompt lost %q", split, want)
			}
		}
		if strings.Contains(combined, "step 0 ") {
			t.Fatalf("split=%v oldest middle message should have been dropped", split)
		}
	}

	// When head+newest cannot fit, acp-fat stages the untrimmed prompt to cpa-stage.
	cfg.MaxPromptBytes = 50000
	task := strings.Repeat("t", 60000)
	headReq, err := openai.DecodeRequest([]byte(`{"model":"agy/gemini-4-neon:high","messages":[{"role":"system","content":"rules"},{"role":"user","content":"` + task + `"},{"role":"assistant","content":"middle"},{"role":"user","content":"NEWEST REQUEST"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	blocks, _, paths, stagedPath, err := BuildBlocksFor(headReq, opts, cfg, true)
	if err != nil {
		t.Fatal(err)
	}
	media.ReleaseRefs(paths)
	defer RemoveStagedPrompt(cfg, stagedPath)
	if stagedPath == "" || !strings.Contains(fmt.Sprint(blocks[0]["text"]), "READ THIS FIRST") {
		t.Fatalf("expected fallback to staged handoff, got stagedPath=%q", stagedPath)
	}
	stagedRaw, err := os.ReadFile(stagedPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(stagedRaw), "NEWEST REQUEST") || !strings.Contains(string(stagedRaw), "middle") || strings.Contains(string(stagedRaw), "omitted") {
		t.Fatal("staged fallback file should contain full untrimmed history")
	}

	// Kept tail must never start on orphaned tool results.
	cfg.MaxPromptBytes = 60000
	toolMsgs := `{"role":"user","content":"the task"}`
	for i := 0; i < 6; i++ {
		toolMsgs += fmt.Sprintf(`,{"role":"assistant","content":"thinking %d %s","tool_calls":[{"id":"c%d","type":"function","function":{"name":"read","arguments":"{}"}}]},{"role":"tool","tool_call_id":"c%d","content":"RESULT-%d"}`, i, big, i, i, i)
	}
	toolMsgs += `,{"role":"user","content":"NEWEST REQUEST"}`
	toolReq, err := openai.DecodeRequest([]byte(`{"model":"agy/gemini-4-neon:high","messages":[` + toolMsgs + `],"tools":[{"type":"function","function":{"name":"read","parameters":{"type":"object"}}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	toolBlocks, _, toolPaths, toolStaged, err := BuildBlocksFor(toolReq, opts, cfg, true)
	if err != nil {
		t.Fatal(err)
	}
	media.ReleaseRefs(toolPaths)
	if toolStaged != "" {
		RemoveStagedPrompt(cfg, toolStaged)
		t.Fatalf("expected inline trimmed prompt, staged at %s", toolStaged)
	}
	toolText := fmt.Sprint(toolBlocks[0]["text"])
	after := toolText[strings.Index(toolText, "omitted"):]
	next := strings.Index(after, " role=")
	if next < 0 || strings.HasPrefix(after[next:], " role=tool") {
		t.Fatalf("kept history starts with an orphaned tool result:\n%.400s", after)
	}
}

func TestACPStreamMalformedToolCallClosesErrorAndSession(t *testing.T) {
	DropAllConvs()
	t.Cleanup(DropAllConvs)

	const typedEditTool = `{"type":"function","function":{"name":"edit","parameters":{"properties":{"change":{"type":"object"}}}}}`
	const malformedCall = "<function_calls><invoke name=\"edit\"><parameter name=\"change\">{\"text\":\"line one\nline two\"}</parameter></invoke></function_calls>"

	buf := &syncBuf{}
	client := &acpClient{dead: make(chan struct{}), in: buf, pending: map[int64]chan acpReply{}}
	t.Cleanup(func() { close(client.dead) })
	conv := &Conv{client: client, sessionID: "sess-malformed"}

	prevEmit, prevClose := openai.StreamEmitChunk, openai.StreamClose
	t.Cleanup(func() { openai.StreamEmitChunk, openai.StreamClose = prevEmit, prevClose })
	var emitted strings.Builder
	openai.StreamEmitChunk = func(_ string, raw []byte) error { emitted.Write(raw); return nil }
	var closeErr error
	openai.StreamClose = func(_ string, err error) { closeErr = err }

	retained := false
	req := pluginabi.ExecutorRequest{
		StreamID: "s-malformed",
		Payload:  []byte(`{"messages":[{"role":"user","content":"edit this"}],"tools":[` + typedEditTool + `]}`),
	}
	runACPStream(
		context.Background(),
		req,
		config.Default(),
		agytypes.Options{HasTools: true},
		true,
		nil,
		func(_ context.Context, onDelta, _ func(string) error, onPromptStart func(), _ func() bool, _ func() bool, _ func(*Conv) bool, _ func() error) (agytypes.Result, *Conv, error) {
			if onPromptStart != nil {
				onPromptStart()
			}
			_ = onDelta("<function_calls>")
			return agytypes.Result{Status: "SUCCESS", Response: malformedCall}, conv, nil
		},
		func(*Conv, string, string, []openai.ToolCall, bool) { retained = true },
		nil,
		nil,
	)

	if closeErr == nil || pluginabi.AsError(closeErr).Code != "invalid_tool_call" {
		t.Fatalf("closeErr = %v, want invalid_tool_call", closeErr)
	}
	if emitted.Len() != 0 {
		t.Fatalf("malformed tool call leaked stream chunks: %q", emitted.String())
	}
	if retained {
		t.Fatal("malformed tool call must not retain session")
	}
	waitForClose(t, buf, "sess-malformed")
}

func TestStreamGuardHoldsSplitUnicodeBannerAndReleasesNormalWarningEarly(t *testing.T) {
	// Ordinary warning-led prose streams immediately once its wording diverges from known banners.
	var g StreamGuard
	if out := g.Feed("⚠"); out != "" {
		t.Fatalf("lone warning symbol should be held, got %q", out)
	}
	if out := g.Feed(" Warning: make sure to run tests."); out == "" {
		t.Fatal("ordinary warning-led prose should release immediately once wording diverges")
	}

	// Split NBSP + ⚠ + license banner stays held until end of turn.
	var g2 StreamGuard
	for _, chunk := range []string{"\u00a0", "⚠", " ", "You do not have a valid license of this product."} {
		if out := g2.Feed(chunk); out != "" {
			t.Fatalf("known license banner leaked chunk %q: %q", chunk, out)
		}
	}
	if err := ClassifyWarningReply(g2.Text()); err == nil || pluginabi.AsError(err).Code != agy.ErrorCodeLicenseUnavailable {
		t.Fatalf("expected license error from held banner, got %v", err)
	}

	// Ordinary answer mentioning capacity is NOT misclassified as 503.
	if err := ClassifyWarningReply("⚠ Kubernetes cluster has no capacity available in namespace prod."); err != nil {
		t.Fatalf("ordinary capacity prose misclassified: %v", err)
	}
	// Actual upstream capacity banner IS classified as retryable 503 with 120s cooldown.
	capErr := ClassifyWarningReply("⚠ No capacity available for model gemini-4-hydrogen. Try again later.")
	if capErr == nil {
		t.Fatal("expected 503 for capacity banner")
	}
	if pe := pluginabi.AsError(capErr); pe.HTTPStatus != http.StatusServiceUnavailable || !pe.Retryable || pe.RetryAfterSeconds != 120 {
		t.Fatalf("capacity banner = %#v, want retryable 503 after 120s", pe)
	}
}

func TestACPModelChoiceResolvesBareGeminiFamilyFallback(t *testing.T) {
	models := acpModelSet{
		Variants: []acpModelOption{
			{ID: "gemini-4-neon-low"},
			{ID: "gemini-4-neon-high"},
		},
	}
	if got := acpModelChoice(agytypes.Options{NativeModel: "gemini-4-neon"}, models); got != "gemini-4-neon-high" {
		t.Fatalf("bare family default resolution = %q, want gemini-4-neon-high", got)
	}
	if got := acpModelChoice(agytypes.Options{NativeModel: "gemini-4-neon", ReasoningEffort: "max"}, models); got != "gemini-4-neon-high" {
		t.Fatalf("bare family missing effort resolution = %q, want gemini-4-neon-high", got)
	}
	if got := acpModelChoice(agytypes.Options{NativeModel: "gemini-4-neon", ReasoningEffort: "low"}, models); got != "gemini-4-neon-low" {
		t.Fatalf("bare family requested effort resolution = %q, want gemini-4-neon-low", got)
	}
}
