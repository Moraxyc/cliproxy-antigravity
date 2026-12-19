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
	err = c.bindTools(params, []*toolBinding{binding})
	if err != nil {
		t.Fatal(err)
	}
	prefix := catalog.Prefix()
	if ag["systemPrompt"] != "test" || ag["eagerMcpServers"] == nil {
		t.Fatal(ag)
	}
	path := c.manifests[catalog.ServerName()].path
	if _, err = mcp.Load(path); err != nil {
		t.Fatal(err)
	}
	if err := c.bindTools(params, []*toolBinding{binding}); err != nil {
		t.Fatal(err)
	}
	server := params["mcpServers"].([]any)[0].(map[string]any)
	if server["args"].([]string)[0] != path || server["name"] != catalog.ServerName() || ag["eagerMcpServers"].([]string)[0] != catalog.ServerName() {
		t.Fatal(server)
	}
	c.clearManifests()
	if _, err = os.Stat(path); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, id, reason, field string }{
		{prefix + "score", "", "missing_tool_call_id", "has_id=false"}, {prefix + "other", "private-id", "unknown_client_tool", "name=" + prefix + "other"}, {prefix + "other\nprivate", "private-id", "unknown_client_tool", "name=redacted"}} {
		b := toolBatch{binding: binding}
		b.add(acpUpdate{Kind: "tool_call_update", toolEvent: toolEvent{Name: tc.name, ToolCallID: tc.id, Status: "failed", Args: json.RawMessage(`{"label":"private"}`)}})
		if b.reason != tc.reason || !strings.Contains(b.diagnostic, tc.field) || !strings.Contains(b.diagnostic, "event=tool_call_update status=failed") || !strings.Contains(b.diagnostic, `registered=["`+prefix+`score"]`) || strings.Contains(b.diagnostic, "private") {
			t.Fatal(b.reason, b.diagnostic)
		}
	}
	batch := toolBatch{binding: binding}
	sink := c.register("s")
	c.dispatch(acpMessage{Method: "session/update", Params: json.RawMessage(`{"sessionId":"s","update":{"sessionUpdate":"tool_call","name":"` + prefix + `score","toolCallId":"a","args":{"label":"A","toolSummary":"extra"}}}`)})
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

func TestProcessScopedToolRegistration(t *testing.T) {
	cfg := config.Config{Workdir: t.TempDir()}
	c := &acpClient{dead: make(chan struct{})}
	defer c.clearManifests()
	a := json.RawMessage(`{"function":{"name":"codemode"}}`)
	b := json.RawMessage(`{"function":{"name":"tool_search"}}`)
	register := func(specs ...json.RawMessage) (*toolBinding, string) {
		t.Helper()
		cat, err := mcp.NewCatalog(specs)
		if err != nil {
			t.Fatal(err)
		}
		binding := &toolBinding{cfg, cat}
		path, err := c.manifestPath(binding)
		if err != nil {
			t.Fatal(err)
		}
		return binding, path
	}
	first, path := register(a, b)
	again, reused := register(b, a)
	changed, other := register(a)
	if first.scope() != again.scope() || path != reused || path == other || first.scope() == changed.scope() || len(c.manifests) != 2 {
		t.Fatal("registration identity mismatch")
	}
	batch := toolBatch{binding: first}
	for _, name := range []string{"mcp_client_e047581b_codemode", "mcp_client_fe4849f9_codemode", changed.catalog.Prefix() + "codemode"} {
		if batch.add(acpUpdate{toolEvent: toolEvent{Name: name, ToolCallID: "x", Args: json.RawMessage("{}")}}) {
			t.Fatal("accepted foreign server", name)
		}
	}
	c.markDead(nil)
	for _, file := range []string{path, other} {
		if _, err := os.Stat(file); !os.IsNotExist(err) {
			t.Fatal(file, err)
		}
	}
}
