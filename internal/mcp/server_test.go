package mcp

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestReadonlyServer(t *testing.T) {
	spec := json.RawMessage(`{"type":"function","function":{"name":"read.file","parameters":{"properties":{"code":{"type":"string"}},"required":["code"]}}}`)
	c, err := NewCatalog([]json.RawMessage{spec})
	if err != nil {
		t.Fatal(err)
	}
	if name, ok := c.Original(c.Tools[0].Name); !ok || name != "read.file" {
		t.Fatal(name)
	}
	if _, err := NewCatalog([]json.RawMessage{spec, spec}); err == nil {
		t.Fatal("duplicate accepted")
	}
	data, err := c.Manifest()
	if err != nil {
		t.Fatal(err)
	}
	path := t.TempDir() + "/manifest"
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	tools, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err = Serve(strings.NewReader(`{"jsonrpc":"2.0","method":"initialize","id":0,"params":{"protocolVersion":"2025-06-18"}}
{"method":"notifications/initialized"}
{"method":"tools/list","id":"list"}
{"method":"tools/call","params":{"arguments":{"code":"private"}},"id":2}
`), &out, tools)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 || !strings.Contains(lines[0], "2025-06-18") || !strings.Contains(lines[1], c.Tools[0].Name) || !strings.Contains(lines[1], `"required":["code"]`) || !strings.Contains(lines[2], "-32601") || strings.Contains(out.String(), "private") {
		t.Fatal(out.String())
	}
}
