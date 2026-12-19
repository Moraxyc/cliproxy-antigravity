package acp

import (
	"encoding/json"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/mcp"
	"os"
	"strings"
	"testing"
)

func TestClientTools(t *testing.T) {
	catalog, err := mcp.NewCatalog([]json.RawMessage{json.RawMessage(`{"function":{"name":"score","parameters":{"properties":{"label":{"type":"string"}},"required":["label"]}}}`)})
	if err != nil {
		t.Fatal(err)
	}
	binding := &toolBinding{config.Config{Workdir: t.TempDir()}, catalog}
	c := &acpClient{sessions: make(map[string]*acpSink), dead: make(chan struct{})}
	ag := map[string]any{"systemPrompt": "test"}
	params := map[string]any{"_meta": map[string]any{"antigravity": ag}}
	done, err := c.bindTools(params, []*toolBinding{binding})
	if err != nil {
		t.Fatal(err)
	}
	done("s")
	if ag["systemPrompt"] != "test" || ag["eagerMcpServers"] == nil {
		t.Fatal(ag)
	}
	v, _ := c.manifests.Load("s")
	path := v.(stagedManifest).path
	if _, err = mcp.Load(path); err != nil {
		t.Fatal(err)
	}
	c.removeManifest("s")
	if _, err = os.Stat(path); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, id, reason, field string }{
		{"mcp_client_score", "", "missing_tool_call_id", "has_id=false"}, {"mcp_client_other", "private-id", "unknown_client_tool", "name=mcp_client_other"}, {"mcp_client_other\nprivate", "private-id", "unknown_client_tool", "name=redacted"}} {
		b := toolBatch{binding: binding}
		b.add(acpUpdate{Kind: "tool_call_update", toolEvent: toolEvent{Name: tc.name, ToolCallID: tc.id, Status: "failed", Args: json.RawMessage(`{"label":"private"}`)}})
		if b.reason != tc.reason || !strings.Contains(b.diagnostic, tc.field) || !strings.Contains(b.diagnostic, "event=tool_call_update status=failed") || !strings.Contains(b.diagnostic, `registered=["mcp_client_score"]`) || strings.Contains(b.diagnostic, "private") {
			t.Fatal(b.reason, b.diagnostic)
		}
	}
	batch := toolBatch{binding: binding}
	sink := c.register("s")
	c.dispatch(acpMessage{Method: "session/update", Params: json.RawMessage(`{"sessionId":"s","update":{"sessionUpdate":"tool_call","name":"mcp_client_score","toolCallId":"a","args":{"label":"A","toolSummary":"extra"}}}`)})
	e := sink.drain()[0]
	batch.add(e)
	batch.add(e)
	e.ToolCallID = "b"
	batch.add(e)
	if batch.reason != "" || len(batch.calls) != 2 || string(batch.calls[0].Arguments) != `{"label":"A"}` {
		t.Fatal(batch)
	}
	e.ToolCallID = "c"
	e.Args = json.RawMessage(`{"name":"X"}`)
	batch.add(e)
	if batch.reason == "" {
		t.Fatal("accepted wrong key")
	}
}
