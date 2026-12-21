package plugin

import (
	"encoding/json"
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

const repairScript = `#!/bin/sh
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
      server=$(printf '%s' "$line" | sed -n 's/.*"name":"\(client[0-9a-f]*\)".*/\1/p')
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sess-repair"}}\n' "$id"
      ;;
    session/set_model)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    session/prompt)
      printf '%s\n' "$line" >> "$ACP_TEST_LOG"
      n=$(wc -l < "$ACP_TEST_LOG")
      if [ "$n" -eq 1 ]; then
        printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sess-repair","update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"thinking"}}}}\n'
      fi
      if [ "$ACP_TEST_EMPTY" = 1 ]; then
        if [ "$n" -gt 1 ]; then
          echo '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sess-repair","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"fixed"}}}}'
        fi
        echo '{"jsonrpc":"2.0","id":'"$id"',"result":{"stopReason":"end_turn","usage":{"inputTokens":2,"outputTokens":3}}}'
        continue
      fi
      reply="$ACP_TEST_BAD"
      if [ "$n" -gt 1 ]; then reply="$ACP_TEST_GOOD"; fi
      prompt_id=$id
      printf '{"jsonrpc":"2.0","id":900,"method":"session/request_permission","params":{"sessionId":"sess-repair","toolCall":{"name":"mcp_'"$server"'_edit","toolCallId":"call_1","args":%s}}}\n' "$reply"
      ;;
    session/cancel)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"cancelled"}}\n' "$prompt_id"
      ;;
    session/close)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
  esac
done
`

func TestACPToolRepairSameSession(t *testing.T)  { testRepair(t, false) }
func TestACPEmptyRepairSameSession(t *testing.T) { testRepair(t, true) }
func testRepair(t *testing.T, empty bool) {
	if empty {
		t.Setenv("ACP_TEST_EMPTY", "1")
	} else {
		t.Setenv("ACP_TEST_EMPTY", "0")
	}
	if runtime.GOOS == "windows" {
		t.Skip("stub agy acp is a shell script")
	}
	const malformed = `{"change":"line one"}`
	const good = `{"change":{"text":"fixed"}}`
	const typedEditTool = `{"type":"function","function":{"name":"edit","parameters":{"type":"object","properties":{"change":{"type":"object"}}}}}`

	for _, mode := range []string{config.ModeACPThin, config.ModeACPFat} {
		for _, stream := range []bool{true, false} {
			name := mode + "/nonstream"
			if stream {
				name = mode + "/stream"
			}
			t.Run(name, func(t *testing.T) {
				dir := t.TempDir()
				bin := filepath.Join(dir, "agy")
				if err := os.WriteFile(bin, []byte(repairScript), 0o755); err != nil {
					t.Fatal(err)
				}
				logPath := filepath.Join(dir, "prompts.log")
				badJSON, _ := json.Marshal(json.RawMessage(malformed))
				goodJSON, _ := json.Marshal(json.RawMessage(good))
				t.Setenv("ACP_TEST_LOG", logPath)
				t.Setenv("ACP_TEST_BAD", string(badJSON))
				t.Setenv("ACP_TEST_GOOD", string(goodJSON))
				useTempModelCache(t)
				cfg := config.Default()
				cfg.BinaryPath = bin
				cfg.Mode = mode
				cfg.Workdir = dir
				cfg.ACPFirstResponseTimeout = time.Minute
				acp.ResetSessionIndexForTest(t.TempDir())
				acp.ResetQuiesceForTest()
				SetConfig(cfg)
				t.Cleanup(func() {
					acp.CloseAll()
					acp.DropAllConvs()
					SetConfig(config.Default())
				})
				acctHome := t.TempDir()
				signInAccount(t, acctHome, "repair@example.com")
				req := pluginabi.ExecutorRequest{
					StreamID:     "repair-" + name,
					Model:        "agy/default",
					AuthMetadata: map[string]any{"type": config.ProviderID, "home": acctHome},
					Payload:      []byte(`{"model":"agy/default","messages":[{"role":"user","content":"edit this"}],"tools":[` + typedEditTool + `]}`),
				}
				opts, _ := ResolveExecutionOptionsForRequest(req, cfg)
				if stream {
					prevEmit, prevClose := openai.StreamEmitChunk, openai.StreamClose
					t.Cleanup(func() { openai.StreamEmitChunk, openai.StreamClose = prevEmit, prevClose })
					var out strings.Builder
					var closeErr error
					openai.StreamEmitChunk = func(_ string, raw []byte) error { out.Write(raw); return nil }
					openai.StreamClose = func(_ string, err error) { closeErr = err }
					start := time.Now()
					acp.ExecuteStream(req, cfg, opts)
					if closeErr != nil || time.Since(start) > 10*time.Second {
						t.Fatalf("stream failed: %v", closeErr)
					}
					if !strings.Contains(out.String(), "reasoning_content") || strings.Count(out.String(), "fixed") != 1 || strings.Contains(out.String(), "line one") || (!empty && !strings.Contains(out.String(), `"arguments"`)) {
						t.Fatalf("unclean stream: %s", out.String())
					}
				} else {
					result, err := acp.ExecuteNonStreamContext(t.Context(), req, cfg, opts)
					if empty {
						if err != nil || result.Response != "fixed" || result.Usage.OutputTokens != 6 {
							t.Fatalf("continuation: %v %+v", err, result)
						}
					} else if err != nil || len(result.ClientCalls) != 1 || string(result.ClientCalls[0].Arguments) != good {
						t.Fatalf("repair failed: %v result=%q", err, result.Response)
					}
				}
				raw, err := os.ReadFile(logPath)
				if err != nil {
					t.Fatal(err)
				}
				lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
				if len(lines) != 2 {
					t.Fatalf("got %d prompts, want 2", len(lines))
				}
				var sid string
				for i, line := range lines {
					var v struct {
						Params struct {
							SessionID string `json:"sessionId"`
						} `json:"params"`
					}
					if err := json.Unmarshal([]byte(line), &v); err != nil {
						t.Fatal(err)
					}
					if i == 0 {
						sid = v.Params.SessionID
						continue
					}
					if sid == "" || v.Params.SessionID != sid || strings.Contains(line, "line one") || (!empty && !strings.Contains(line, "No tool was executed")) || (empty && (!strings.Contains(line, "Continue from the current state") || strings.Contains(line, "edit this"))) {
						t.Fatalf("unsafe repair or session changed: line=%s", line)
					}
				}
			})
		}
	}
}
