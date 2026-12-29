package acp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agy"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/mcp"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/proc"
)

// Resident `agy acp` mode: one long-lived agy process per account home serves requests
// through ACP sessions so sign-in, config fetches, and process startup are paid once.

const (
	acpInitTimeout      = 30 * time.Second
	acpSessionTimeout   = 60 * time.Second
	acpCloseTimeout     = 5 * time.Second
	acpWriteTimeout     = 10 * time.Second
	acpModelCacheTTL    = time.Hour
	acpStderrTailBytes  = 4096
	acpCancelGrace      = 3 * time.Second
	acpPermissionCancel = "cancelled"
)

type acpRPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *acpRPCError) Error() string { return fmt.Sprintf("agy acp error %d: %s", e.Code, e.Message) }

type acpMessage struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *acpRPCError    `json:"error,omitempty"`
}

type acpReply struct {
	result json.RawMessage
	err    error
}

type acpUpdate struct {
	toolEvent
	tool    *acpReadEvent
	Kind    string
	Text    string
	Content json.RawMessage
	Used    int
	Size    int
}

type acpWriteReq struct {
	data []byte
	done chan error
}

// acpSink queues one session's updates without blocking the shared reader.
type acpSink struct {
	observedUpdate bool             // Owned by runTurn; a started image job must not be replayed.
	stagedReads    *acpStagedReads  // Owned by runTurn consuming updates.
	mu             sync.Mutex
	callbackID     string
	items          []acpUpdate
	notify         chan struct{}
}

func newACPSink(callbackID string) *acpSink {
	return &acpSink{callbackID: callbackID, notify: make(chan struct{}, 1)}
}

func (s *acpSink) push(u acpUpdate) {
	s.mu.Lock()
	s.items = append(s.items, u)
	s.mu.Unlock()
	select {
	case s.notify <- struct{}{}:
	default:
	}
}

func (s *acpSink) drain() []acpUpdate {
	s.mu.Lock()
	items := s.items
	s.items = nil
	s.mu.Unlock()
	return items
}

type acpModelOption struct {
	ID   string
	Name string
}

type acpModelSet struct {
	Bases    []acpModelOption // configOptions "model" values, e.g. gemini-4-hydrogen
	Variants []acpModelOption // models.availableModels, e.g. gemini-4-hydrogen-high
	Fetched  time.Time
}

func (m acpModelSet) has(id string) bool {
	for _, o := range m.Bases {
		if o.ID == id {
			return true
		}
	}
	for _, o := range m.Variants {
		if o.ID == id {
			return true
		}
	}
	return false
}

var errACPWorkerExited = errors.New("agy acp exited")

type acpClient struct {
	manifestMu sync.Mutex
	manifests  map[string]stagedManifest
	key        string
	home       string
	busy       atomic.Int64
	lastUsed   atomic.Int64 // unix nanos of last reserve/release, for LRU worker eviction
	lastDone   atomic.Int64 // unix nanos when the last prompt turn ended
	cmd        *exec.Cmd
	in         io.WriteCloser
	writeCh    chan acpWriteReq
	next       atomic.Int64

	mu       sync.Mutex
	pending  map[int64]chan acpReply
	sessions map[string]*acpSink
	models   acpModelSet

	pooled                     bool
	generation                 uint64
	skipPermissions            bool
	supportsSystemPromptAppend bool
	dead                       chan struct{}
	deadOnce                   sync.Once
	deadErr                    error
	stderr                     *tailBuffer
}

type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.max {
		t.buf = t.buf[len(t.buf)-t.max:]
	}
	t.mu.Unlock()
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}

func startACP(cfg config.Config, key string, temporary bool) (*acpClient, error) {
	if err := config.ValidateBinaryPath(cfg.BinaryPath); err != nil {
		return nil, pluginabi.NewError("invalid_binary", err.Error(), http.StatusBadRequest)
	}
	binPath := config.ResolveBinaryPath(cfg.BinaryPath)
	cmd := exec.Command(binPath, acpArgs(cfg)...)
	if cfg.Workdir != "" {
		cmd.Dir = cfg.Workdir
	}
	config.ApplyAccountEnv(cmd, cfg)
	proc.ConfigureSysProcAttr(cmd)
	// The resident process outlives any request context; Cancel is only valid with CommandContext,
	// and shutdown kills the process group itself.
	cmd.Cancel = nil
	stderr := &tailBuffer{max: acpStderrTailBytes}
	cmd.Stderr = stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, agy.ClassifyError(err, "")
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, agy.ClassifyError(err, "")
	}
	if err := cmd.Start(); err != nil {
		return nil, agy.ClassifyError(err, stderr.String())
	}
	c := &acpClient{
		key:             key,
		home:            cfg.AccountHome,
		cmd:             cmd,
		in:              in,
		writeCh:         make(chan acpWriteReq, 16),
		pending:         map[int64]chan acpReply{},
		sessions:        map[string]*acpSink{},
		skipPermissions: cfg.DangerouslySkipPermissions,
		dead:            make(chan struct{}),
		stderr:          stderr,
	}
	go c.writeLoop()
	go c.readLoop(out)

	acpPool.Lock()
	if acpPool.retired {
		acpPool.Unlock()
		err := pluginabi.NewRetryableError("plugin_quiescing", "cliproxy-antigravity plugin is shutting down", http.StatusServiceUnavailable)
		c.shutdown(err)
		return nil, err
	}
	if err := agy.AccountCoolingError(cfg); err != nil {
		acpPool.Unlock()
		c.shutdown(err)
		return nil, err
	}
	// Track both temporary discovery processes and in-flight pool startups so shutdown stops them immediately.
	acpPool.temps[c] = struct{}{}
	acpPool.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), acpInitTimeout)
	defer cancel()
	initRaw, err := c.call(ctx, "initialize", map[string]any{
		"protocolVersion":    1,
		"clientCapabilities": map[string]any{},
		"clientInfo":         map[string]any{"name": config.PluginID, "version": config.Version},
	})
	if err != nil {
		untrackTempACP(c)
		c.shutdown(err)
		return nil, c.wrapErr(err)
	}
	var initRes struct {
		AgentCapabilities struct {
			Meta struct {
				Antigravity struct {
					SystemPrompt struct {
						Append bool `json:"append"`
					} `json:"systemPrompt"`
				} `json:"antigravity"`
			} `json:"_meta"`
		} `json:"agentCapabilities"`
	}
	if json.Unmarshal(initRaw, &initRes) == nil {
		c.supportsSystemPromptAppend = initRes.AgentCapabilities.Meta.Antigravity.SystemPrompt.Append
	}
	rememberBinarySystemPromptAppend(binPath, c.supportsSystemPromptAppend)
	_ = temporary
	return c, nil
}

func (c *acpClient) alive() bool {
	select {
	case <-c.dead:
		return false
	default:
		return true
	}
}

// agy writes a finished turn to disk asynchronously. A worker killed immediately
// after a turn leaves an incomplete on-disk history for session/resume.
var acpSettleWindowNanos atomic.Int64

func init() {
	acpSettleWindowNanos.Store(int64(5 * time.Second))
}

// SetSettleWindowForTest overrides the worker shutdown settle window and returns the previous value.
func SetSettleWindowForTest(d time.Duration) time.Duration {
	return time.Duration(acpSettleWindowNanos.Swap(int64(d)))
}

// shutdownSettled waits up to acpSettleWindow after the worker's last finished
// turn before stopping it, bounded to twice the window.
func (c *acpClient) shutdownSettled(reason error) {
	window := time.Duration(acpSettleWindowNanos.Load())
	if window <= 0 {
		c.shutdown(reason)
		return
	}
	deadline := time.Now().Add(2 * window)
	for c.alive() {
		last := c.lastDone.Load()
		if last == 0 {
			break
		}
		settleUntil := time.Unix(0, last).Add(window)
		if settleUntil.After(deadline) {
			settleUntil = deadline
		}
		wait := time.Until(settleUntil)
		if wait <= 0 {
			break
		}
		timer := time.NewTimer(wait)
		select {
		case <-c.dead:
			timer.Stop()
			c.shutdown(reason)
			return
		case <-timer.C:
		}
	}
	c.shutdown(reason)
}

func shutdownSettledAll(clients []*acpClient, reason error) {
	var wg sync.WaitGroup
	for _, c := range clients {
		if c == nil {
			continue
		}
		wg.Add(1)
		go func(c *acpClient) { defer wg.Done(); c.shutdownSettled(reason) }(c)
	}
	wg.Wait()
}

func (c *acpClient) shutdown(reason error) {
	c.markDead(reason)
	_ = c.in.Close()
	proc.KillProcessTree(c.cmd)
}

func (c *acpClient) markDead(reason error) {
	c.deadOnce.Do(func() {
		if reason == nil {
			reason = errACPWorkerExited
		}
		c.deadErr = reason
		close(c.dead)
		c.clearManifests()
		c.mu.Lock()
		for id, ch := range c.pending {
			ch <- acpReply{err: reason}
			delete(c.pending, id)
		}
		for _, sink := range c.sessions {
			sink.push(acpUpdate{Kind: "__dead"})
		}
		c.mu.Unlock()
	})
}

func (c *acpClient) writeLoop() {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("cliproxy-antigravity: acp writer panic: %v", r)
		}
	}()
	for {
		select {
		case <-c.dead:
			return
		case req := <-c.writeCh:
			_, err := c.in.Write(req.data)
			req.done <- err
		}
	}
}

func (c *acpClient) readLoop(out io.Reader) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("cliproxy-antigravity: acp reader panic: %v", r)
		}
		c.markDead(errACPWorkerExited)
		// agy spawns a language-server child in its process group; reap the whole group.
		proc.KillProcessTree(c.cmd)
		_ = c.cmd.Wait()
	}()
	scan := bufio.NewScanner(out)
	scan.Buffer(make([]byte, 64*1024), 32*1024*1024)
	for scan.Scan() {
		line := bytes.TrimSpace(scan.Bytes())
		if len(line) == 0 {
			continue
		}
		var msg acpMessage
		if json.Unmarshal(line, &msg) != nil {
			continue
		}
		c.dispatch(msg)
	}
	if err := scan.Err(); err != nil {
		c.markDead(fmt.Errorf("reading agy acp output: %w", err))
	}
}

func (c *acpClient) dispatch(msg acpMessage) {
	hasID := len(msg.ID) > 0 && string(msg.ID) != "null"
	switch {
	case msg.Method != "" && hasID:
		c.answerAgentRequest(msg)
	case msg.Method == "session/update":
		var p struct {
			SessionID string `json:"sessionId"`
			Update    struct {
				toolEvent
				Kind    string          `json:"sessionUpdate"`
				Content json.RawMessage `json:"content"`
				Used    int             `json:"used"`
				Size    int             `json:"size"`
			} `json:"update"`
		}
		if json.Unmarshal(msg.Params, &p) != nil {
			return
		}
		c.mu.Lock()
		sink := c.sessions[p.SessionID]
		c.mu.Unlock()
		if sink == nil {
			return
		}
		u := acpUpdate{toolEvent: p.Update.toolEvent, Kind: p.Update.Kind, Content: p.Update.Content, Used: p.Update.Used, Size: p.Update.Size}
		if u.Kind == "tool_call" || u.Kind == "tool_call_update" {
			u.tool = readEvent(msg.Params)
		}
		var block struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(p.Update.Content, &block) == nil && block.Type == "text" {
			u.Text = block.Text
		}
		sink.push(u)
	case msg.Method == "" && hasID:
		var id int64
		if json.Unmarshal(msg.ID, &id) != nil {
			return
		}
		c.mu.Lock()
		ch := c.pending[id]
		delete(c.pending, id)
		c.mu.Unlock()
		if ch == nil {
			return
		}
		if msg.Error != nil {
			ch <- acpReply{err: msg.Error}
			return
		}
		ch <- acpReply{result: msg.Result}
	}
}

// answerAgentRequest refuses every agent->client request: built-in tool permissions are denied
// (so agy cannot touch the CLIProxyAPI host) and fs/terminal methods are not offered.
func (c *acpClient) answerAgentRequest(msg acpMessage) {
	if msg.Method == "session/request_permission" {
		outcome := map[string]any{"outcome": acpPermissionCancel}
		var p struct {
			SessionID string
			ToolCall  toolEvent
		}
		_ = json.Unmarshal(msg.Params, &p)
		c.mu.Lock()
		sink := c.sessions[p.SessionID]
		c.mu.Unlock()
		if c.skipPermissions && !strings.HasPrefix(p.ToolCall.Name, mcp.Namespace) {
			if id := firstAllowOption(msg.Params); id != "" {
				outcome = map[string]any{"outcome": "selected", "optionId": id}
			}
		} else {
			if !strings.HasPrefix(p.ToolCall.Name, mcp.Namespace) {
				c.logPermissionDenied(msg.Params)
			}
		}
		_ = c.writeWithTimeout(context.Background(), map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{"outcome": outcome}}, acpCancelGrace)
		if sink != nil {
			sink.push(acpUpdate{Kind: "permission", toolEvent: p.ToolCall})
		}
		return
	}
	var p struct {
		SessionID string `json:"sessionId"`
	}
	if json.Unmarshal(msg.Params, &p) == nil && p.SessionID != "" {
		c.mu.Lock()
		sink := c.sessions[p.SessionID]
		c.mu.Unlock()
		if sink != nil {
			sink.push(acpUpdate{Kind: "unsupported_agent_request"})
		}
	}
	_ = c.writeWithTimeout(context.Background(), map[string]any{"jsonrpc": "2.0", "id": msg.ID, "error": map[string]any{"code": -32601, "message": "not supported by cliproxy-antigravity"}}, acpCancelGrace)
}

func firstAllowOption(params json.RawMessage) string {
	var p struct {
		Options []struct {
			OptionID string `json:"optionId"`
			Kind     string `json:"kind"`
		} `json:"options"`
	}
	if json.Unmarshal(params, &p) != nil {
		return ""
	}
	for _, o := range p.Options {
		if strings.HasPrefix(o.Kind, "allow") {
			return o.OptionID
		}
	}
	return ""
}

func (c *acpClient) write(v any) error {
	return c.writeWithTimeout(context.Background(), v, acpWriteTimeout)
}

func (c *acpClient) writeWithTimeout(ctx context.Context, v any, timeout time.Duration) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if c.writeCh == nil {
		// Direct writer fallback for unit tests constructing lightweight acpClient stubs.
		if _, err = c.in.Write(raw); err != nil {
			c.shutdown(fmt.Errorf("writing to agy acp: %w", err))
			return err
		}
		return nil
	}
	req := acpWriteReq{data: raw, done: make(chan error, 1)}
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case c.writeCh <- req:
	case <-c.dead:
		return c.deadErr
	case <-ctx.Done():
		// Not queued yet, so the resident connection framing is still intact.
		return ctx.Err()
	case <-timer.C:
		err := errors.New("writing to agy acp timed out")
		c.shutdown(err)
		return err
	}

	select {
	case err := <-req.done:
		if err != nil {
			c.shutdown(fmt.Errorf("writing to agy acp: %w", err))
		}
		return err
	case <-c.dead:
		return c.deadErr
	case <-ctx.Done():
		// A partially written JSON-RPC line corrupts framing, so retire the resident.
		c.shutdown(ctx.Err())
		return ctx.Err()
	case <-timer.C:
		err := errors.New("writing to agy acp timed out")
		c.shutdown(err)
		return err
	}
}

func (c *acpClient) notify(method string, params any) {
	_ = c.writeWithTimeout(context.Background(), map[string]any{"jsonrpc": "2.0", "method": method, "params": params}, acpCancelGrace)
}

func (c *acpClient) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	return c.callWithWriteSignal(ctx, method, params, nil)
}

func (c *acpClient) callWithWriteSignal(ctx context.Context, method string, params any, written chan<- struct{}) (json.RawMessage, error) {
	id := c.next.Add(1)
	ch := make(chan acpReply, 1)
	c.mu.Lock()
	if !c.alive() {
		c.mu.Unlock()
		return nil, c.deadErr
	}
	c.pending[id] = ch
	c.mu.Unlock()
	if err := c.writeWithTimeout(ctx, map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}, acpWriteTimeout); err != nil {
		c.forget(id)
		return nil, err
	}
	if written != nil {
		close(written)
	}
	select {
	case r := <-ch:
		return r.result, r.err
	case <-ctx.Done():
		c.forget(id)
		return nil, ctx.Err()
	}
}

func (c *acpClient) forget(id int64) {
	c.mu.Lock()
	delete(c.pending, id)
	c.mu.Unlock()
}

func (c *acpClient) logPermissionDenied(params json.RawMessage) {
	var p struct {
		SessionID string `json:"sessionId"`
		ToolCall  struct {
			Title string `json:"title"`
			Kind  string `json:"kind"`
		} `json:"toolCall"`
	}
	_ = json.Unmarshal(params, &p)
	var callbackID string
	if p.SessionID != "" {
		c.mu.Lock()
		if sink := c.sessions[p.SessionID]; sink != nil {
			callbackID = sink.callbackID
		}
		c.mu.Unlock()
	}
	pluginabi.HostLog(callbackID, "warn", fmt.Sprintf("acp denied session/request_permission (session=%s, kind=%s, title=%q); enable dangerously_skip_permissions if agy needs access to cpa-stage", p.SessionID, p.ToolCall.Kind, p.ToolCall.Title), map[string]any{
		"session_id": p.SessionID,
		"kind":       p.ToolCall.Kind,
		"title":      p.ToolCall.Title,
	})
}

func (c *acpClient) register(sessionID string) *acpSink {
	return c.registerWithCallback(sessionID, "")
}

func (c *acpClient) registerWithCallback(sessionID, callbackID string) *acpSink {
	sink := newACPSink(callbackID)
	c.mu.Lock()
	c.sessions[sessionID] = sink
	c.mu.Unlock()
	return sink
}

func (c *acpClient) unregister(sessionID string) {
	c.mu.Lock()
	delete(c.sessions, sessionID)
	c.mu.Unlock()
}

func (c *acpClient) wrapErr(err error) error {
	return c.wrapErrForSession(err, "")
}

func (c *acpClient) wrapErrForSession(err error, sessionID string) error {
	classified := c.classifyErrForSession(err, sessionID)
	if agy.NoteAccountCooldownFromError(c.home, classified) {
		RetireAccount(c.home, "agy acp account cooling down")
	}
	return classified
}

func (c *acpClient) classifyErrForSession(err error, sessionID string) error {
	if err == nil {
		return nil
	}
	var pe *pluginabi.Error
	if errors.As(err, &pe) {
		return err
	}
	stderr := ""
	if c.stderr != nil {
		stderr = c.stderr.String()
	}
	var classified error
	var rpcErr *acpRPCError
	switch {
	case errors.As(err, &rpcErr):
		if structured := acpStructuredAccountError(rpcErr); structured != nil {
			classified = agy.ClassifyFailure(errors.New(rpcErr.Message), *structured, true, "")
		} else {
			classified = agy.ClassifyError(errors.New(rpcErr.Message), "")
		}
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return agy.ClassifyError(err, "")
	default:
		// A resident worker's stderr spans turns and must not classify this turn's failure.
		classified = agy.ClassifyError(err, "")
	}
	return agy.EnrichVerificationError(config.Config{AccountHome: c.home}, sessionID, stderr, classified)
}

// acpStructuredAccountError extracts structured account errors from the current
// RPC response's error.data. Message text, streamed output, and resident stderr
// are never treated as structured evidence for permanent disables.
func acpStructuredAccountError(err *acpRPCError) *agy.StructuredError {
	if err == nil || len(err.Data) == 0 {
		return nil
	}
	var structured agy.StructuredError
	if json.Unmarshal(err.Data, &structured) == nil &&
		(agy.IsTOSViolationReason(structured.Reason) ||
			strings.EqualFold(strings.TrimSpace(structured.Reason), "VALIDATION_REQUIRED") ||
			agy.IsLicenseUnavailableMessage(structured.ShortError) ||
			agy.IsAccountNotEligibleMessage(structured.ShortError)) {
		return &structured
	}
	return nil
}

func isACPModelRejection(err *acpRPCError) bool {
	if err == nil {
		return false
	}
	if err.Code == -32602 {
		return true
	}
	lower := strings.ToLower(err.Message)
	return strings.Contains(lower, "model") && (strings.Contains(lower, "not found") ||
		strings.Contains(lower, "unknown") ||
		strings.Contains(lower, "not available") ||
		strings.Contains(lower, "unavailable") ||
		strings.Contains(lower, "unsupported") ||
		strings.Contains(lower, "invalid"))
}

type acpSessionInfo struct {
	SessionID     string `json:"sessionId"`
	ConfigOptions []struct {
		ID       string `json:"id"`
		Category string `json:"category"`
		Options  []struct {
			Value string `json:"value"`
			Name  string `json:"name"`
		} `json:"options"`
	} `json:"configOptions"`
	Models struct {
		AvailableModels []struct {
			ModelID string `json:"modelId"`
			Name    string `json:"name"`
		} `json:"availableModels"`
	} `json:"models"`
}

func (s acpSessionInfo) modelSet() acpModelSet {
	set := acpModelSet{Fetched: time.Now()}
	for _, o := range s.ConfigOptions {
		if o.Category != "model" && o.ID != "model" {
			continue
		}
		for _, v := range o.Options {
			if v.Value != "" {
				set.Bases = append(set.Bases, acpModelOption{ID: v.Value, Name: v.Name})
			}
		}
	}
	for _, m := range s.Models.AvailableModels {
		if m.ModelID != "" {
			set.Variants = append(set.Variants, acpModelOption{ID: m.ModelID, Name: m.Name})
		}
	}
	return set
}

func (c *acpClient) newSession(ctx context.Context, cwd, systemPrompt string, bindings ...*toolBinding) (acpSessionInfo, error) {
	var info acpSessionInfo
	sctx, cancel := context.WithTimeout(ctx, acpSessionTimeout)
	defer cancel()
	params := map[string]any{"cwd": cwd, "mcpServers": []any{}}
	if systemPrompt != "" {
		params["_meta"] = map[string]any{
			"antigravity": map[string]any{
				"systemPrompt": map[string]any{
					"append": systemPrompt,
				},
			},
		}
	}
	if err := c.bindTools(params, bindings); err != nil {
		return info, err
	}

	raw, err := c.call(sctx, "session/new", params)
	if err != nil {
		return info, err
	}
	if err := json.Unmarshal(raw, &info); err != nil || info.SessionID == "" {
		return info, pluginabi.NewError("invalid_upstream_response", "agy acp returned no session ID", http.StatusBadGateway)
	}
	if set := info.modelSet(); len(set.Bases)+len(set.Variants) > 0 {
		c.mu.Lock()
		c.models = set
		c.mu.Unlock()
	}
	return info, nil
}

// resumeSession reopens a stored agy conversation without replaying its history (agy >= 1.5.0).
func (c *acpClient) resumeSession(ctx context.Context, cwd, sessionID string, bindings ...*toolBinding) (acpSessionInfo, error) {
	var info acpSessionInfo
	sctx, cancel := context.WithTimeout(ctx, acpSessionTimeout)
	defer cancel()
	params := map[string]any{"sessionId": sessionID, "cwd": cwd, "mcpServers": []any{}}
	if err := c.bindTools(params, bindings); err != nil {
		return info, err
	}

	raw, err := c.call(sctx, "session/resume", params)
	if err != nil {
		return info, err
	}
	_ = json.Unmarshal(raw, &info)
	info.SessionID = sessionID
	if set := info.modelSet(); len(set.Bases)+len(set.Variants) > 0 {
		c.mu.Lock()
		c.models = set
		c.mu.Unlock()
	}
	return info, nil
}

func (c *acpClient) closeSession(sessionID string) {
	c.unregister(sessionID)

	if !c.alive() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), acpCloseTimeout)
	defer cancel()
	_, _ = c.call(ctx, "session/close", map[string]any{"sessionId": sessionID})
}

// listModels returns the account's ACP model set, opening a throwaway session when the cache is stale.
func (c *acpClient) listModels(ctx context.Context, cwd string) (acpModelSet, error) {
	c.mu.Lock()
	cached := c.models
	c.mu.Unlock()
	if len(cached.Bases)+len(cached.Variants) > 0 && time.Since(cached.Fetched) < acpModelCacheTTL {
		return cached, nil
	}
	info, err := c.newSession(ctx, cwd, "")
	if err != nil {
		return acpModelSet{}, err
	}
	c.closeSession(info.SessionID)
	return info.modelSet(), nil
}
