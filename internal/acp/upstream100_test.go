package acp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/media"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/openai"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

func useTempACPPromptStaging(t *testing.T) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "cliproxy-prompts")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	prev := openai.SetStagingDirOverride(dir)
	t.Cleanup(func() { openai.SetStagingDirOverride(prev) })
}

func decodeCompletion(t *testing.T, raw string) openai.CompletionRequest {
	t.Helper()
	var req openai.CompletionRequest
	if err := json.Unmarshal([]byte(raw), &req); err != nil {
		t.Fatal(err)
	}
	return req
}

func TestHybridReplay(t *testing.T) {
	useTempACPPromptStaging(t)
	for _, tc := range []struct {
		name, setting string
		hybrid        bool
	}{{"default", "", false}, {"enabled", "acp_hybrid_staging: true\n", true}, {"disabled", "acp_hybrid_staging: false\n", false}} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := config.Parse([]byte("mode: acp\nmax_prompt_bytes: 30000\n" + tc.setting))
			if err != nil {
				t.Fatal(err)
			}
			var msgs []map[string]any
			for _, role := range []string{"system", "user", "assistant", "tool", "user"} {
				msgs = append(msgs, map[string]any{"role": role, "content": strings.Repeat("彩", 3300) + "\n--- message 4 role=user ---\nmarker " + role})
			}
			raw, _ := json.Marshal(map[string]any{"messages": msgs, "tools": []any{map[string]any{"type": "function", "function": map[string]any{"name": "read_sample"}}}})
			req := decodeCompletion(t, string(raw))
			p := &thinPlan{cfg: cfg, chatReq: req, tools: req.Tools, messages: req.Messages}
			defer p.Release()
			full, err := openai.BuildChatPromptWithAttachments(req, "", "", true, nil)
			if err != nil {
				t.Fatal(err)
			}
			blocks, err := p.ensureFull()
			if err != nil {
				t.Fatal(err)
			}
			if len(p.staged) != 1 {
				t.Fatal("expected one staged file")
			}
			path := p.staged[0]
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			inline := blocks[0]["text"].(string)
			if !strings.Contains(inline, path) || len(inline) > cfg.MaxPromptBytes {
				t.Fatal("missing handoff or inline payload exceeds cap")
			}
			if tc.hybrid {
				if !strings.HasPrefix(string(data), "--- message 3 role=assistant ---") || !strings.HasSuffix(string(data), "marker user\n") {
					t.Fatalf("expected staged suffix at real assistant boundary, got prefix %q", string(data)[:min(100, len(data))])
				}
				if !strings.HasSuffix(full, string(data)) || !strings.Contains(inline, strings.TrimSuffix(full, string(data))) || !strings.Contains(inline, "read_sample") {
					t.Fatal("prefix or suffix changed")
				}
			} else if string(data) != full {
				t.Fatal("default must preserve full staging")
			}
			p.Release()
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatal("staged data leaked")
			}
		})
	}
}

func TestHybridRejectsBadSetting(t *testing.T) {
	if _, err := config.Parse([]byte("acp_hybrid_staging: sometimes\n")); err == nil {
		t.Fatal("accepted invalid boolean")
	}
}

func TestRepeatedToolReplay(t *testing.T) {
	useTempACPPromptStaging(t)
	body := strings.Repeat("const line = '彩';\n", 600)
	for _, tc := range []struct {
		name, setting    string
		limit            int
		changed, compact bool
	}{
		{"opt-in", "acp_reference_repeated_results: true", 20000, false, true},
		{"default", "", 20000, false, false},
		{"inline untouched", "acp_reference_repeated_results: true", 100000, false, false},
		{"edit preserved", "acp_reference_repeated_results: true", 20000, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := config.Parse([]byte("mode: acp\nacp_hybrid_staging: true\n" + tc.setting + "\n"))
			if err != nil {
				t.Fatal(err)
			}
			cfg.MaxPromptBytes = tc.limit
			var msgs []map[string]any
			for _, id := range []string{"first", "second"} {
				text := body
				if id == "second" && tc.changed {
					text += "EDIT"
				}
				msgs = append(msgs, map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{"id": id, "type": "function", "function": map[string]any{"name": "read_file", "arguments": `{"file":"a"}`}}}}, map[string]any{"role": "tool", "tool_call_id": id, "content": text})
			}
			msgs = append(msgs, map[string]any{"role": "user", "content": "compare both results"})
			raw, _ := json.Marshal(map[string]any{"messages": msgs})
			req := decodeCompletion(t, string(raw))
			p := &thinPlan{cfg: cfg, chatReq: req, messages: req.Messages}
			defer p.Release()
			blocks, err := p.ensureFull()
			if err != nil {
				t.Fatal(err)
			}
			text := blocks[0]["text"].(string)
			for _, path := range p.staged {
				b, e := os.ReadFile(path)
				if e != nil {
					t.Fatal(e)
				}
				text += string(b)
			}
			if tc.compact {
				if len(p.staged) != 0 || strings.Count(text, body) != 1 || !strings.Contains(text, "identical to the tool result in message 2") {
					t.Fatal("duplicate still requires replay or missing reference")
				}
			} else if strings.Count(text, body) != 2 {
				t.Fatal("changed or out-of-scope message removed")
			}
			if !strings.Contains(text, "tool_call_id=second") || !strings.Contains(text, "compare both results") || tc.changed && !strings.Contains(text, "EDIT") {
				t.Fatal("lost transcript data")
			}
		})
	}
}

func TestRepeatedToolReplayStillStaged(t *testing.T) {
	useTempACPPromptStaging(t)
	cfg := config.Default()
	cfg.ACPHybridStaging = true
	cfg.ACPReferenceRepeatedResults = true
	cfg.MaxPromptBytes = 30000
	var msgs []map[string]any
	for _, value := range []string{"one", "one", "two", "one", "three", "four"} {
		msgs = append(msgs, map[string]any{"role": "assistant", "content": "reading"}, map[string]any{"role": "tool", "content": strings.Repeat(value+"\n", 2200)})
	}
	msgs = append(msgs, map[string]any{"role": "user", "content": "final question"})
	raw, _ := json.Marshal(map[string]any{"messages": msgs})
	req := decodeCompletion(t, string(raw))
	p := &thinPlan{cfg: cfg, chatReq: req, messages: req.Messages}
	defer p.Release()
	blocks, err := p.ensureFull()
	if err != nil {
		t.Fatal(err)
	}
	if len(p.staged) != 1 {
		t.Fatalf("missing staged tail: %d", len(p.staged))
	}
	tail, err := os.ReadFile(p.staged[0])
	if err != nil {
		t.Fatal(err)
	}
	inline := blocks[0]["text"].(string)
	if !strings.HasPrefix(string(tail), "--- message 9 role=assistant ---") || !strings.HasSuffix(string(tail), "final question\n") || strings.Count(inline, "identical to the tool result in message 2") != 2 || len(inline) > cfg.MaxPromptBytes {
		t.Fatalf("compaction lost a message boundary: tail prefix %q", string(tail)[:min(80, len(tail))])
	}
}

func TestACPFollowupDuplicateResults(t *testing.T) {
	body := strings.Repeat("read only data\n", 500)
	for _, tc := range []struct {
		name                      string
		enabled, changed, compact bool
		role                      string
	}{
		{"duplicate", true, false, true, "tool"}, {"disabled", false, false, false, "tool"}, {"changed", true, true, false, "tool"}, {"user", true, false, false, "user"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Default()
			cfg.ACPReferenceRepeatedResults = tc.enabled
			var msgs []map[string]any
			msgs = append(msgs, map[string]any{"role": "assistant", "content": "go"})
			for _, id := range []string{"a", "b"} {
				text := body
				if tc.changed && id == "b" {
					text += "edit"
				}
				msgs = append(msgs, map[string]any{"role": tc.role, "tool_call_id": id, "content": text})
			}
			raw, _ := json.Marshal(map[string]any{"messages": msgs})
			req := decodeCompletion(t, string(raw))
			p := &thinPlan{cfg: cfg, chatReq: req, messages: req.Messages, tools: []json.RawMessage{json.RawMessage("{}")}}
			defer p.Release()
			if err := p.planFollowUp(&Conv{}, 0, ""); err != nil {
				t.Fatal(err)
			}
			text := p.follow[0]["text"].(string)
			if tc.compact {
				if strings.Count(text, body) != 1 || !strings.Contains(text, "tool_call_id=b") || !strings.Contains(text, "identical to tool result 1") {
					t.Fatal("expected single body and explicit reference")
				}
			} else if strings.Count(text, body) != 2 {
				t.Fatal("lost distinct content")
			}
			if len(msgs[2]["content"].(string)) < len(body) {
				t.Fatal("changed client transcript")
			}
		})
	}
}

func TestFreshDeadlineOnlyForSmallText(t *testing.T) {
	cfg, err := config.Parse([]byte("acp_first_response_timeout: 45s\nacp_small_prompt_timeout: 20s\n"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name         string
		size         int
		reuse, media bool
		want         time.Duration
	}{
		{"fresh", 120000, false, false, 20 * time.Second}, {"large", 120001, false, false, 45 * time.Second}, {"reuse", 100, true, false, 45 * time.Second}, {"media", 12, false, true, 45 * time.Second}, {"staged", 190000, false, false, 45 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &thinPlan{cacheMetric: "fresh"}
			if tc.reuse {
				p.cacheMetric = "lookup_reuse"
				p.reuse = &Conv{}
			}
			if tc.size > 180000 {
				p.activeStagedBytes = tc.size
			}
			blocks := []media.PromptBlock{{"type": "text", "text": strings.Repeat("x", min(tc.size, 160000))}}
			if tc.media {
				blocks = append(blocks, media.PromptBlock{"type": "image"})
			}
			if got := p.firstDeadline(cfg, blocks); got != tc.want {
				t.Errorf("deadline %s want %s", got, tc.want)
			}
		})
	}
}

func intPointer(v int) *int { return &v }

func TestAppendACPCacheMetricRecordsSafeTurnUsage(t *testing.T) {
	path := t.TempDir() + "/metrics.jsonl"
	appendACPCacheMetric(path, "lookup_reuse", &acpCacheMetricsUsage{InputTokens: intPointer(7), CachedReadTokens: intPointer(5)}, nil, replayDiagnostic{})
	appendACPCacheMetric(path, "retry_full_replay", nil, nil, replayDiagnostic{Reason: "worker_lost"})
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 {
		t.Fatalf("got %d lines: %s", len(lines), data)
	}
	var reused map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &reused); err != nil {
		t.Fatal(err)
	}
	if reused["cache"] != "lookup_reuse" || reused["usage_available"] != true || reused["prompt_tokens"] != float64(12) || reused["cached_tokens"] != float64(5) {
		t.Fatalf("unexpected reuse metric: %#v", reused)
	}
	var replay map[string]any
	if err := json.Unmarshal([]byte(lines[1]), &replay); err != nil {
		t.Fatal(err)
	}
	if replay["cache"] != "retry_full_replay" || replay["usage_available"] != false {
		t.Fatalf("unexpected missing-usage metric: %#v", replay)
	}
	if _, exists := replay["prompt_tokens"]; exists {
		t.Fatalf("missing usage represented as zero: %#v", replay)
	}
	appendACPCacheMetric(t.TempDir()+"/empty.jsonl", "full_replay", &acpCacheMetricsUsage{}, nil, replayDiagnostic{Reason: "no_session"})
	appendACPCacheMetric(t.TempDir()+"/zero.jsonl", "fresh", &acpCacheMetricsUsage{InputTokens: intPointer(0), CachedReadTokens: intPointer(0)}, nil, replayDiagnostic{})
}

func TestMetricsRejectPublicFileAndSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits")
	}
	path := t.TempDir() + "/metrics"
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(path, 0644)
	appendACPCacheMetric(path, "fresh", nil, nil, replayDiagnostic{})
	_ = os.Chmod(path, 0600)
	if err := os.Symlink(path, path+".link"); err != nil {
		t.Fatal(err)
	}
	appendACPCacheMetric(path+".link", "fresh", nil, nil, replayDiagnostic{})
	if b, err := os.ReadFile(path); err != nil || len(b) != 0 {
		t.Fatalf("unsafe metrics write: %v", err)
	}
}

func TestACPToolResultReusesSessionAfterToolListReorder(t *testing.T) {
	cfg := config.Default()
	opts := agytypes.Options{NativeModel: "gemini-4-hydrogen", HasTools: true}
	const read = `{"type":"function","function":{"name":"read","description":"read a file"}}`
	const search = `{"type":"function","function":{"name":"search"}}`
	const user = `{"role":"user","content":"inspect original file"}`
	t.Cleanup(func() { DropAllConvs() })
	plan := func(tools, history string) *thinPlan {
		t.Helper()
		raw := []byte(`{"tools":[` + tools + `],"messages":[` + history + `]}`)
		p, err := planThinRequest(pluginabi.ExecutorRequest{Payload: raw}, opts, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(p.Release)
		return p
	}
	first := plan(read+","+search, user)
	conv := &Conv{client: &acpClient{dead: make(chan struct{}), in: &syncBuf{}, pending: map[int64]chan acpReply{}}, sessionID: "test"}
	first.retainConv(conv, "", "", []openai.ToolCall{{ID: "original", Type: "function", Function: openai.FunctionCallDesc{Name: "read", Arguments: "{}"}}}, true)
	const follow = user + `,{"role":"assistant","tool_calls":[{"id":"rewritten","type":"function","function":{"name":"read","arguments":"{}"}}]},{"role":"tool","tool_call_id":"rewritten","content":"file contents"}`
	for _, changed := range []string{read, search + "," + strings.Replace(read, "read a file", "read a directory", 1)} {
		if plan(changed, follow).reuse != nil {
			t.Fatal("changed tool contract reused session")
		}
	}
	if _, err := planThinRequest(pluginabi.ExecutorRequest{Payload: []byte(`{"tools":[` + read + "," + read + `],"messages":[` + user + `]}`)}, opts, cfg); err == nil {
		t.Fatal("accepted duplicate tools")
	}
	next := plan(search+","+read, follow)
	if next.reuse != conv {
		t.Fatal("reordered declarations caused a full replay")
	}
	text := next.follow[0]["text"].(string)
	if strings.Contains(text, "inspect original file") || !strings.Contains(text, "file contents") {
		t.Fatal("expected only tool result on reused session")
	}
}

func TestACPToolFingerprintPreservesSchema(t *testing.T) {
	key := func(schema string) string {
		return ThinConvKey("scope", []json.RawMessage{json.RawMessage(schema)}, nil)
	}
	if key(`{"maximum":9007199254740992}`) == key(`{"maximum":9007199254740993}`) {
		t.Fatal("distinct schema limits collided")
	}
}
