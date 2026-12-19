package mcp

import (
	"bufio"
	"encoding/json"
	"io"
)

func Serve(in io.Reader, out io.Writer, tools []Tool) error {
	scan := bufio.NewScanner(in)
	scan.Buffer(nil, maxManifest)
	enc := json.NewEncoder(out)
	enc.SetEscapeHTML(false)
	for scan.Scan() {
		var req struct {
			ID     json.RawMessage
			Method string
			Params struct{ ProtocolVersion string }
		}
		if json.Unmarshal(scan.Bytes(), &req) != nil || len(req.ID) == 0 {
			continue
		}
		reply := map[string]any{"jsonrpc": "2.0", "id": req.ID}
		var result any
		switch req.Method {
		case "initialize":
			v := req.Params.ProtocolVersion
			switch v {
			case "2024-11-05", "2025-03-26", "2025-06-18", "2025-11-25":
			default:
				v = "2025-06-18"
			}
			result = map[string]any{"protocolVersion": v, "capabilities": map[string]any{"tools": struct{}{}}, "serverInfo": map[string]string{"name": "cliproxy-antigravity-mcp", "version": "1"}}
		case "ping":
			result = struct{}{}
		case "tools/list":
			result = map[string]any{"tools": tools}
		default:
			reply["error"] = map[string]any{"code": -32601, "message": "method not supported"}
		}
		if result != nil {
			reply["result"] = result
		}
		if err := enc.Encode(reply); err != nil {
			return err
		}
	}
	return scan.Err()
}
