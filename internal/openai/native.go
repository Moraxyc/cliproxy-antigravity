package openai

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

const NativeReminder = "Use the registered client MCP tools directly. Never simulate tools in text. Client tool results in role=tool messages supersede local cancellation notices; do not repeat completed actions.\n"

func writeInstructions(b *strings.Builder, req CompletionRequest, tools []json.RawMessage) {
	if req.ClientCatalog == nil {
		WriteToolInstruction(b, tools)
		return
	}
	b.WriteString("[SYSTEM INSTRUCTION: CLIENT-SIDE TOOL CALLING]\n")
	b.WriteString(NativeReminder)
	for _, t := range req.ClientCatalog.Tools {
		name, _ := req.ClientCatalog.Original(t.Name)
		fmt.Fprintf(b, "%q => %s%s\n", name, req.ClientCatalog.Prefix(), t.Name)
	}
}

func writeHistory(b *strings.Builder, raw json.RawMessage, native bool) {
	if !native {
		writePriorToolCalls(b, raw)
		return
	}
	if !HasToolCalls(raw) {
		return
	}
	var calls []ToolCall
	if json.Unmarshal(raw, &calls) != nil {
		return
	}
	for i := range calls {
		calls[i].ID = priorToolCallID(calls[i], i)
	}
	data, _ := json.Marshal(calls)
	b.WriteString("Prior client tool calls: " + string(data) + "\n")
}

func ResultCalls(r agytypes.Result, tools []json.RawMessage) ([]ToolCall, bool, error) {
	if !r.NativeTools {
		return DecodeToolReply(r.Response, tools)
	}
	if r.ClientCallError != "" {
		// A malformed tool call is not an account outage; CLIProxyAPI cools credentials on 502.
		return nil, false, pluginabi.NewError("invalid_tool_call", "Invalid client tool call: "+r.ClientCallError, http.StatusUnprocessableEntity)
	}
	var calls []ToolCall
	for i, c := range r.ClientCalls {
		calls = append(calls, ToolCall{Index: i, ID: c.ID, Type: "function", Function: FunctionCallDesc{Name: c.Name, Arguments: string(c.Arguments)}})
	}
	return calls, len(calls) > 0, nil
}

func MatchesArgument(schema, raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	kinds := parameterSchemaKinds(schema)
	if kinds&(parameterUnspecified|parameterJSONKind(raw[0])) == 0 {
		return false
	}
	var s struct{ Type string }
	if json.Unmarshal(schema, &s) != nil {
		return true
	}
	switch s.Type {
	case "integer":
		var n int64
		return string(raw) != "null" && json.Unmarshal(raw, &n) == nil
	case "boolean":
		return string(raw) == "true" || string(raw) == "false"
	case "null":
		return string(raw) == "null"
	case "number":
		return raw[0] == '-' || raw[0] >= '0' && raw[0] <= '9'
	}
	return true
}
