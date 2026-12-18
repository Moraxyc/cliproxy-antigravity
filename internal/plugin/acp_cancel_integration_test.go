package plugin

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/acp"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/openai"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

func TestACPConfirmedCancelRetainsExactRetry(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stub agy acp is a shell script")
	}
	script := `#!/bin/sh
if [ "$1" != "acp" ]; then
  if [ "$1" = "models" ]; then
    printf 'gemini-4-hydrogen\tGemini 4 Hydrogen\n'
    exit 0
  fi
  exit 1
fi
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  method=$(printf '%s' "$line" | sed -n 's/.*"method":"\([^"]*\)".*/\1/p')
  case "$method" in
    initialize)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id"
      ;;
    session/new)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sess-cancel"}}\n' "$id"
      ;;
    session/set_model)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    session/prompt)
      printf '%s\n' "$line" >> "$ACP_PROMPT_LOG"
      sid=$(printf '%s' "$line" | sed -n 's/.*"sessionId":"\([^"]*\)".*/\1/p')
      if [ ! -f "$ACP_CANCEL_STATE" ]; then
        touch "$ACP_CANCEL_STATE"
        printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"pending"}}}}\n' "$sid"
        IFS= read -r cancel || exit 1
        case "$cancel" in *session/cancel*) ;; *) exit 2;; esac
        printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"%s"}}\n' "$id" "$ACP_CANCEL_REASON"
        continue
      fi
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":%s}}}}\n' "$sid" "$ACP_TEST_REPLY_JSON"
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}\n' "$id"
      ;;
    session/close)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
  esac
done
`
	for _, reason := range []string{"cancelled", "end_turn"} {
		t.Run(reason, func(t *testing.T) {
			dir := t.TempDir()
			bin := filepath.Join(dir, "agy")
			if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			logPath := filepath.Join(dir, "prompts.log")
			replyJSON, _ := json.Marshal("second reply")
			t.Setenv("ACP_PROMPT_LOG", logPath)
			t.Setenv("ACP_CANCEL_STATE", filepath.Join(dir, "cancelled"))
			t.Setenv("ACP_CANCEL_REASON", reason)
			t.Setenv("ACP_TEST_REPLY_JSON", string(replyJSON))
			useTempModelCache(t)
			cfg := config.Default()
			cfg.BinaryPath = bin
			cfg.Mode = config.ModeACPThin
			cfg.Workdir = dir
			cfg.LimitsTracking = false
			acp.ResetSessionIndexForTest(t.TempDir())
			acp.ResetQuiesceForTest()
			SetConfig(cfg)
			t.Cleanup(func() {
				acp.CloseAll()
				acp.DropAllConvs()
				SetConfig(config.Default())
			})
			acctHome := t.TempDir()
			signInAccount(t, acctHome, "cancel@example.com")
			payload := func(next string) []byte {
				return []byte(`{"model":"agy/default","stream":true,"messages":[{"role":"user","content":"first"},{"role":"assistant","content":"hi"},{"role":"user","content":"` + next + `"}]}`)
			}
			req := pluginabi.ExecutorRequest{
				StreamID:     "cancel-" + reason,
				Model:        "agy/default",
				AuthMetadata: map[string]any{"type": config.ProviderID, "home": acctHome},
				Payload:      payload("next"),
			}
			opts, _ := ResolveExecutionOptionsForRequest(req, cfg)

			prevEmit, prevClose := openai.StreamEmitChunk, openai.StreamClose
			t.Cleanup(func() { openai.StreamEmitChunk, openai.StreamClose = prevEmit, prevClose })
			var closeErr error
			emitted := 0
			openai.StreamEmitChunk = func(_ string, _ []byte) error {
				emitted++
				return pluginabi.NewError(pluginabi.ErrorCodeConnectionLifecycle, "client stream closed", pluginabi.StatusClientClosedRequest)
			}
			openai.StreamClose = func(_ string, err error) { closeErr = err }
			acp.ExecuteStream(req, cfg, opts)
			if emitted != 1 || closeErr != nil {
				t.Fatalf("first stream: emitted=%d closeErr=%v", emitted, closeErr)
			}

			openai.StreamEmitChunk, openai.StreamClose = prevEmit, prevClose
			retry := req
			retry.StreamID = "retry-" + reason
			result, err := acp.ExecuteNonStreamContext(t.Context(), retry, cfg, opts)
			if err != nil || result.Response != "second reply" {
				t.Fatalf("retry failed: err=%v result=%q", err, result.Response)
			}
			changed := req
			changed.StreamID = "changed-" + reason
			changed.Payload = payload("next ")
			if result, err := acp.ExecuteNonStreamContext(t.Context(), changed, cfg, opts); err != nil || result.Response != "second reply" {
				t.Fatalf("whitespace-edited request failed: err=%v result=%q", err, result.Response)
			}
			raw, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatal(err)
			}
			lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
			if len(lines) != 3 {
				t.Fatalf("got %d prompts, want 3: %s", len(lines), string(raw))
			}
			reused := strings.Contains(lines[1], "previous attempt at this turn ended without a reply")
			if reused != (reason == "cancelled") {
				t.Fatalf("retry reuse = %v for reason %s", reused, reason)
			}
			if strings.Contains(lines[2], "previous attempt at this turn ended without a reply") {
				t.Fatal("whitespace-edited turn reused retained session")
			}
		})
	}
}
