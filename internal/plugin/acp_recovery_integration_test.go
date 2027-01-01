package plugin

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/acp"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/openai"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

func TestACPXMLStreamRecovery(t *testing.T) {
	const idle = "\n⚠ agent executor error: generating and executing: request failed: stream idle timeout (5m0s): context deadline exceeded\n"
	const quota = "⚠ Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 30m."
	const capacity = "⚠ No capacity available for model test on the server"
	const call = `<function_calls><invoke name="edit"><parameter name="change">{"text":"keep"}</parameter></invoke></function_calls>`
	const invalid = `<function_calls><invoke name="edit"><parameter name="change">not-json</parameter></invoke></function_calls>`
	const prefix = "Checking.\n"
	const window = 5 * time.Second
	for _, mode := range []string{config.ModeACPThin, config.ModeACPFat} {
		for _, tc := range []struct {
			name                                  string
			replies                               []string
			timeout                               time.Duration
			code                                  string
			committed, disconnect, nativeActivity bool
		}{
			{name: "off", replies: []string{idle}, code: "agy_upstream_stream_timeout"},
			{name: "idle replay", replies: []string{idle, call}, timeout: window},
			{name: "replay once", replies: []string{idle, idle}, timeout: window, code: "agy_upstream_stream_timeout"},
			{name: "insufficient budget", replies: []string{idle}, timeout: time.Millisecond, code: "agy_upstream_stream_timeout"},
			{name: "disconnect", replies: []string{idle}, timeout: window, disconnect: true},
			{name: "committed", replies: []string{idle}, timeout: window, committed: true, code: "agy_upstream_stream_timeout"},
			{name: "native activity", replies: []string{idle}, timeout: window, nativeActivity: true, code: "agy_upstream_stream_timeout"},
			{name: "capacity", replies: []string{capacity}, timeout: window, code: "agy_service_unavailable"},
			{name: "quota", replies: []string{quota}, timeout: window, code: "agy_rate_limit"},
			{name: "repair", replies: []string{invalid, call}, timeout: window},
			{name: "missing argument", replies: []string{`<function_calls><invoke name="edit"></invoke></function_calls>`, call}, timeout: window},
			{name: "stop", replies: []string{invalid, "STOP"}, timeout: window, code: "request_scoped"},
			{name: "extended repair", replies: []string{invalid, invalid, call}, timeout: window},
			{name: "repair deadline", replies: []string{invalid, invalid}, timeout: 500 * time.Millisecond, code: "request_scoped"},
			{name: "unsafe replacement", replies: []string{invalid, "ordinary text"}, timeout: window, code: "request_scoped"},
			{name: "mixed confirmation", replies: []string{prefix + call, call}, timeout: window},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				cfg, _, _, promptLog := setupFakeACP(t)
				cfg.Mode = mode
				cfg.AccountHome = t.TempDir()
				signInAccount(t, cfg.AccountHome, "recovery@example.com")
				cfg.ACPToolProtocol = config.ToolProtocolXML
				cfg.ACPDeferStreamStart = !tc.committed
				cfg.ACPRecoveryTimeout = tc.timeout
				SetConfig(cfg)
				var replies strings.Builder
				encoder := json.NewEncoder(&replies)
				for _, reply := range tc.replies {
					if err := encoder.Encode(reply); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(promptLog+".replies", []byte(replies.String()), 0600); err != nil {
					t.Fatal(err)
				}
				if tc.nativeActivity {
					t.Setenv("ACP_TEST_UPDATE", "tool_call")
				} else if tc.committed {
					t.Setenv("ACP_TEST_UPDATE", "agent_thought_chunk")
				}

				prevEmit, prevClose := openai.StreamEmitChunk, openai.StreamClose
				t.Cleanup(func() { openai.StreamEmitChunk, openai.StreamClose = prevEmit, prevClose })
				var stream strings.Builder
				var terminal error
				var closes, probes int
				openai.StreamEmitChunk = func(_ string, raw []byte) error {
					if len(raw) == 0 {
						probes++
						if tc.disconnect {
							return context.Canceled
						}
					}
					stream.Write(raw)
					return nil
				}
				openai.StreamClose = func(_ string, err error) { closes++; terminal = err }
				req := pluginabi.ExecutorRequest{
					StreamID: "recovery",
					Model:    "agy/default",
					Payload:  []byte(`{"model":"agy/default","stream":true,"messages":[{"role":"user","content":"edit"}],"tools":[{"type":"function","function":{"name":"edit","parameters":{"type":"object","required":["change"],"properties":{"change":{"type":"object"}}}}}]}`),
				}
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				opts, _ := ResolveExecutionOptionsForRequestContext(ctx, req, cfg)
				acp.ExecuteStreamContext(ctx, req, cfg, opts)
				prompts := strings.Split(strings.TrimSpace(string(mustReadFile(t, promptLog))), "\n")
				if len(prompts) != len(tc.replies) {
					t.Errorf("prompts=%d, want %d, terminal=%v", len(prompts), len(tc.replies), terminal)
				}
				var firstSession string
				for index, line := range prompts {
					var prompt struct {
						Params struct {
							SessionID string `json:"sessionId"`
						}
					}
					if err := json.Unmarshal([]byte(line), &prompt); err != nil {
						t.Fatal(err)
					}
					if prompt.Params.SessionID == "" {
						t.Fatal("missing sessionId")
					}
					if index == 0 {
						firstSession = prompt.Params.SessionID
						continue
					}
					same := firstSession == prompt.Params.SessionID
					if same != (tc.replies[0] != idle) {
						t.Errorf("prompt %d reused session=%v", index+1, same)
					}
				}
				raw := stream.String()
				if tc.disconnect {
					if probes == 0 || closes != 0 || raw != "" {
						t.Fatalf("disconnect: probes=%d closes=%d output=%q error=%v", probes, closes, raw, terminal)
					}
					return
				}
				if closes != 1 {
					t.Fatalf("stream closed %d times", closes)
				}
				if tc.code != "" {
					if terminal == nil || pluginabi.AsError(terminal).Code != tc.code {
						t.Fatalf("got %v, want %s", terminal, tc.code)
					}
					if tc.code == "request_scoped" && pluginabi.AsError(terminal).HTTPStatus != 422 {
						t.Fatal(terminal)
					}
					if tc.committed {
						if !strings.Contains(raw, `"reasoning_content":"planning"`) || strings.Contains(raw, "idle timeout") {
							t.Fatalf("unexpected committed stream %q", raw)
						}
					} else if raw != "" {
						t.Fatalf("failure emitted %q", raw)
					}
					return
				}
				if probes == 0 {
					t.Fatal("retried without checking client liveness")
				}
				if terminal != nil || strings.Count(raw, `"tool_calls":[`) != 1 || strings.Count(raw, `"name":"edit"`) != 1 || strings.Count(raw, "keep") != 1 || strings.Contains(raw, "function_calls") || strings.Contains(raw, "idle timeout") {
					t.Fatalf("terminal=%v output=%s", terminal, raw)
				}
				if strings.HasPrefix(tc.replies[0], prefix) && strings.Count(raw, "Checking.") != 1 {
					t.Fatalf("mixed prefix lost or duplicated: %s", raw)
				}
			})
		}
	}
}
