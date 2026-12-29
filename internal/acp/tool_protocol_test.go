package acp

import (
	"bufio"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/mcp"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/media"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/openai"
)

func TestPrepareBindingRespectsACPToolProtocol(t *testing.T) {
	payload := []byte(`{"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object","properties":{"q":{"type":"string"}},"required":["q"]}}}]}`)

	xmlCfg := config.Default()
	xmlCfg.ACPToolProtocol = config.ToolProtocolXML
	var xmlReq openai.CompletionRequest
	binding, err := prepareBinding(xmlCfg, payload, &xmlReq)
	if err != nil {
		t.Fatalf("xml prepareBinding: %v", err)
	}
	if binding != nil || xmlReq.ClientCatalog != nil {
		t.Fatalf("expected nil binding/catalog in xml mode, got binding=%v catalog=%v", binding, xmlReq.ClientCatalog)
	}

	nativeCfg := config.Default()
	nativeCfg.ACPToolProtocol = config.ToolProtocolNative
	var nativeReq openai.CompletionRequest
	binding, err = prepareBinding(nativeCfg, payload, &nativeReq)
	if err != nil {
		t.Fatalf("native prepareBinding: %v", err)
	}
	if binding == nil || nativeReq.ClientCatalog == nil {
		t.Fatalf("expected non-nil binding/catalog in native mode, got binding=%v catalog=%v", binding, nativeReq.ClientCatalog)
	}
}

func TestFollowUpHandoffPromptForProtocol(t *testing.T) {
	xmlText := FollowUpHandoffPromptForProtocol("/tmp/p.txt", "next msg", true, false, false)
	if !strings.Contains(xmlText, "<function_calls>") || strings.Contains(xmlText, "client MCP tools") {
		t.Fatalf("xml follow-up handoff has wrong tool guidance:\n%s", xmlText)
	}
	nativeText := FollowUpHandoffPromptForProtocol("/tmp/p.txt", "next msg", true, true, false)
	if !strings.Contains(nativeText, "client MCP tools") || strings.Contains(nativeText, "<function_calls>") {
		t.Fatalf("native follow-up handoff has wrong tool guidance:\n%s", nativeText)
	}
}

func TestRunTurnDelayedFallbackSessionCancel(t *testing.T) {
	prevDelay := acpPermissionCancelDelay
	acpPermissionCancelDelay = 40 * time.Millisecond
	t.Cleanup(func() { acpPermissionCancelDelay = prevDelay })

	specs := []json.RawMessage{json.RawMessage(`{"function":{"name":"score","parameters":{"type":"object","properties":{"label":{"type":"string"}},"required":["label"]}}}`)}
	catalog, err := mcp.NewCatalog(specs)
	if err != nil {
		t.Fatal(err)
	}
	binding := &toolBinding{cfg: config.Default(), catalog: catalog}
	toolName := catalog.Prefix() + "score"

	runCase := func(t *testing.T, selfCancel bool) []string {
		t.Helper()
		pr, pw := io.Pipe()
		defer pr.Close()
		defer pw.Close()

		c := &acpClient{
			in:       pw,
			pending:  make(map[int64]chan acpReply),
			sessions: make(map[string]*acpSink),
			dead:     make(chan struct{}),
		}
		defer close(c.dead)

		var mu sync.Mutex
		var seenMethods []string
		go func() {
			scanner := bufio.NewScanner(pr)
			var promptID int64
			for scanner.Scan() {
				var msg struct {
					ID     int64  `json:"id"`
					Method string `json:"method"`
				}
				if json.Unmarshal(scanner.Bytes(), &msg) != nil {
					continue
				}
				if msg.Method != "" {
					mu.Lock()
					seenMethods = append(seenMethods, msg.Method)
					mu.Unlock()
				}
				switch msg.Method {
				case "session/prompt":
					promptID = msg.ID
					pid := promptID
					go func() {
						c.answerAgentRequest(acpMessage{
							ID:     json.RawMessage("900"),
							Method: "session/request_permission",
							Params: json.RawMessage(`{"sessionId":"sess-1","toolCall":{"name":"` + toolName + `","toolCallId":"call_1","args":{"label":"ok"}}}`),
						})
						if selfCancel {
							c.dispatch(acpMessage{
								ID:     json.RawMessage(mustJSON(pid)),
								Result: json.RawMessage(`{"stopReason":"cancelled"}`),
							})
						}
					}()
				case "session/cancel":
					if !selfCancel && promptID != 0 {
						c.dispatch(acpMessage{
							ID:     json.RawMessage(mustJSON(promptID)),
							Result: json.RawMessage(`{"stopReason":"cancelled"}`),
						})
					}
				}
			}
		}()

		sink := c.register("sess-1")
		defer c.unregister("sess-1")

		res, err, _ := runTurn(t.Context(), c, "sess-1", sink, []media.PromptBlock{{"type": "text", "text": "go"}}, nil, nil, false, config.Default(), nil, binding)
		if err != nil {
			t.Fatalf("runTurn(selfCancel=%t): %v", selfCancel, err)
		}
		if !res.NativeTools || len(res.ClientCalls) != 1 || res.ClientCalls[0].Name != "score" {
			t.Fatalf("unexpected result: %+v", res)
		}
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), seenMethods...)
	}

	t.Run("self_cancel_skips_session_cancel", func(t *testing.T) {
		methods := runCase(t, true)
		for _, m := range methods {
			if m == "session/cancel" {
				t.Fatalf("unexpected fallback session/cancel when agy self-cancelled: %v", methods)
			}
		}
	})

	t.Run("fallback_sends_session_cancel_after_delay", func(t *testing.T) {
		methods := runCase(t, false)
		found := false
		for _, m := range methods {
			if m == "session/cancel" {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("expected fallback session/cancel when agy did not self-cancel: %v", methods)
		}
	})
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}
