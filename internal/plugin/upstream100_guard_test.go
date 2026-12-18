package plugin

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/acp"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/openai"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

func setupStubACP(t *testing.T, script string, configure func(*config.Config)) (config.Config, string, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("stub agy acp is a shell script")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "agy")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	promptLog := filepath.Join(dir, "prompts.log")
	pidLog := filepath.Join(dir, "pids.log")
	t.Setenv("ACP_PROMPT_LOG", promptLog)
	t.Setenv("ACP_PID_LOG", pidLog)
	useTempModelCache(t)
	cfg := config.Default()
	cfg.BinaryPath = bin
	cfg.Mode = config.ModeACP
	cfg.Workdir = dir
	cfg.LimitsTracking = false
	if configure != nil {
		configure(&cfg)
	}
	acp.ResetSessionIndexForTest(t.TempDir())
	acp.ResetQuiesceForTest()
	SetConfig(cfg)
	t.Cleanup(func() {
		acp.CloseAll()
		acp.DropAllConvs()
		acp.ResetQuiesceForTest()
		SetConfig(config.Default())
	})
	return cfg, promptLog, pidLog
}

const stallStubACP = `#!/bin/sh
if [ "$1" != "acp" ]; then
  if [ "$1" = "models" ]; then
    printf 'gemini-4-hydrogen\tGemini 4 Hydrogen\n'
    exit 0
  fi
  exit 1
fi
echo "$$" >> "$ACP_PID_LOG"
session_n=0
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  method=$(printf '%s' "$line" | sed -n 's/.*"method":"\([^"]*\)".*/\1/p')
  case "$method" in
    initialize) printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id" ;;
    session/new)
      session_n=$((session_n + 1))
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sess-%s"}}\n' "$id" "$session_n"
      ;;
    session/set_model) printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id" ;;
    session/prompt)
      printf '%s\n' "$line" >> "$ACP_PROMPT_LOG"
      sid=$(printf '%s' "$line" | sed -n 's/.*"sessionId":"\([^"]*\)".*/\1/p')
      update() {
        printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"%s","content":{"type":"text","text":"%s"}}}}\n' "$sid" "$1" "$2"
      }
      case "$STALL_SCENARIO" in
        silent) update usage_update ignored; update agent_thought_chunk ' '; sleep 0.35 ;;
        partial) update agent_message_chunk '<function_calls>'; sleep 0.35 ;;
        thought) update agent_thought_chunk planning; sleep 0.35 ;;
        progress) for i in 1 2 3 4 5; do update agent_message_chunk x; sleep 0.06; done ;;
        tool) for i in 1 2 3 4 5; do update tool_call pending; sleep 0.06; done ;;
        off) sleep 0.35 ;;
      esac
      case "$STALL_SCENARIO" in
        tool|off) update agent_message_chunk done ;;
      esac
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":2,"outputTokens":1,"cachedReadTokens":0}}}\n' "$id"
      ;;
    session/cancel) : ;;
    session/close) printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id" ;;
  esac
done
`

func TestACPProgressGuardIntegration(t *testing.T) {
	for _, mode := range []string{config.ModeACPThin, config.ModeACPFat} {
		for _, tc := range []struct{ scenario, expect string }{
			{"silent", "first response"}, {"partial", "inactivity"}, {"thought", "inactivity"},
			{"progress", ""}, {"tool", ""}, {"off", ""},
		} {
			t.Run(mode+"/"+tc.scenario, func(t *testing.T) {
				cfg, promptLog, _ := setupStubACP(t, stallStubACP, func(cfg *config.Config) {
					cfg.Mode = mode
					if tc.scenario != "off" {
						cfg.ACPFirstResponseTimeout = 180 * time.Millisecond
						cfg.ACPInactivityTimeout = 180 * time.Millisecond
					}
				})
				acctHome := t.TempDir()
				signInAccount(t, acctHome, "stall@example.com")
				t.Setenv("STALL_SCENARIO", tc.scenario)
				req := pluginabi.ExecutorRequest{
					Model:        "agy/default",
					AuthMetadata: map[string]any{"type": config.ProviderID, "home": acctHome},
					Payload:      []byte(`{"model":"agy/default","messages":[{"role":"user","content":"test"}]}`),
				}
				_, err := ExecuteNonStream(req)
				if tc.expect == "" {
					if err != nil {
						t.Fatalf("active turn failed: %v", err)
					}
					return
				}
				pe := pluginabi.AsError(err)
				if pe.HTTPStatus != http.StatusGatewayTimeout || !pe.Retryable || !strings.Contains(pe.Message, tc.expect) {
					t.Fatalf("expected %s timeout 504 retryable, got %v (%#v)", tc.expect, err, pe)
				}
				if raw, readErr := os.ReadFile(promptLog); readErr != nil || strings.Count(string(raw), "\n") != 1 {
					t.Fatalf("timed out prompt replayed: %v %q", readErr, raw)
				}
				_ = cfg
			})
		}
	}
}

const silentStartStubACP = `#!/bin/sh
if [ "$1" != "acp" ]; then
  if [ "$1" = "models" ]; then printf 'gemini-4-hydrogen\tGemini 4 Hydrogen\n'; exit 0; fi
  exit 1
fi
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  method=$(printf '%s' "$line" | sed -n 's/.*"method":"\([^"]*\)".*/\1/p')
  case "$method" in
    initialize) printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id" ;;
    session/new) printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sess-silent"}}\n' "$id" ;;
    session/set_model) printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id" ;;
    session/prompt)
      sleep 0.3
      sid=$(printf '%s' "$line" | sed -n 's/.*"sessionId":"\([^"]*\)".*/\1/p')
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"late"}}}}\n' "$sid"
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}\n' "$id"
      ;;
    session/cancel) : ;;
    session/close) printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id" ;;
  esac
done
`

func TestACPSilentStartHoldsKeepalive(t *testing.T) {
	cfg, _, _ := setupStubACP(t, silentStartStubACP, func(cfg *config.Config) {
		cfg.ACPFirstResponseTimeout = 100 * time.Millisecond
	})
	SetConfig(cfg)
	acctHome := t.TempDir()
	signInAccount(t, acctHome, "silent@example.com")
	prevEmit, prevClose, prevInterval := openai.StreamEmitChunk, openai.StreamClose, config.StreamKeepaliveOverride
	t.Cleanup(func() {
		openai.StreamEmitChunk, openai.StreamClose, config.StreamKeepaliveOverride = prevEmit, prevClose, prevInterval
	})
	config.StreamKeepaliveOverride = 5 * time.Millisecond
	var sent int
	var failure error
	openai.StreamEmitChunk = func(_ string, raw []byte) error { sent += len(raw); return nil }
	openai.StreamClose = func(_ string, err error) { failure = err }
	req := pluginabi.ExecutorRequest{
		StreamID:     "silent",
		Model:        "agy/default",
		AuthMetadata: map[string]any{"type": config.ProviderID, "home": acctHome},
		Payload:      []byte(`{"model":"agy/default","stream":true,"messages":[{"role":"user","content":"hello"}]}`),
	}
	opts, _ := ResolveExecutionOptionsForRequest(req, cfg)
	acp.ExecuteStreamContext(t.Context(), req, cfg, opts)
	if sent != 0 || pluginabi.AsError(failure).HTTPStatus != http.StatusGatewayTimeout {
		t.Fatalf("sent %d bytes, error %v", sent, failure)
	}
}

const graceStubACP = `#!/bin/sh
if [ "$1" != "acp" ]; then
  if [ "$1" = "models" ]; then printf 'gemini-4-hydrogen\tGemini 4 Hydrogen\n'; exit 0; fi
  exit 1
fi
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  method=$(printf '%s' "$line" | sed -n 's/.*"method":"\([^"]*\)".*/\1/p')
  case "$method" in
    initialize) printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id" ;;
    session/new) printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sess-grace"}}\n' "$id" ;;
    session/set_model) printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id" ;;
    session/prompt)
      sid=$(printf '%s' "$line" | sed -n 's/.*"sessionId":"\([^"]*\)".*/\1/p')
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"planning"}}}}\n' "$sid"
      sleep 0.25
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":%s}}}}\n' "$sid" "$ACP_TEST_REPLY_JSON"
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}\n' "$id"
      ;;
    session/cancel) : ;;
    session/close) printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id" ;;
  esac
done
`

func TestACPStreamGraceIntegration(t *testing.T) {
	for _, tc := range []struct {
		name, grace, reply string
		early, fail        bool
	}{
		{"deferred", "0s", "answer", false, false},
		{"early thought", "35ms", "answer", true, false},
		{"early failure", "5s", "⚠ No capacity available for model test on the server", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, _, _ := setupStubACP(t, graceStubACP, func(cfg *config.Config) {
				cfg.ACPDeferStreamStart = true
				d, _ := time.ParseDuration(tc.grace)
				cfg.ACPStreamGracePeriod = d
			})
			SetConfig(cfg)
			acctHome := t.TempDir()
			signInAccount(t, acctHome, "grace@example.com")
			reply, _ := json.Marshal(tc.reply)
			t.Setenv("ACP_TEST_REPLY_JSON", string(reply))
			prevEmit, prevClose := openai.StreamEmitChunk, openai.StreamClose
			t.Cleanup(func() { openai.StreamEmitChunk, openai.StreamClose = prevEmit, prevClose })
			var data strings.Builder
			var early bool
			var closeErr error
			start := time.Now()
			openai.StreamEmitChunk = func(_ string, raw []byte) error {
				data.Write(raw)
				if strings.Contains(string(raw), "planning") && time.Since(start) < 180*time.Millisecond {
					early = true
				}
				return nil
			}
			openai.StreamClose = func(_ string, err error) { closeErr = err }
			req := pluginabi.ExecutorRequest{
				StreamID:     "grace",
				Model:        "agy/default",
				AuthMetadata: map[string]any{"type": config.ProviderID, "home": acctHome},
				Payload:      []byte(`{"model":"agy/default","stream":true,"messages":[{"role":"user","content":"sample"}]}`),
			}
			opts, _ := ResolveExecutionOptionsForRequest(req, cfg)
			acp.ExecuteStreamContext(t.Context(), req, cfg, opts)
			if early != tc.early {
				t.Errorf("early thought=%v want %v", early, tc.early)
			}
			if tc.fail {
				if closeErr == nil || data.Len() != 0 {
					t.Fatalf("lost silent failover: closeErr=%v data=%q", closeErr, data.String())
				}
				return
			}
			if closeErr != nil || strings.Count(data.String(), "planning") != 1 {
				t.Errorf("stream error or invalid thought count: %v / %s", closeErr, data.String())
			}
		})
	}
}
