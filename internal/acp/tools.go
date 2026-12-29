package acp

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/mcp"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/openai"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

func prepareBinding(cfg config.Config, payload []byte, req *openai.CompletionRequest) (*toolBinding, error) {
	if !cfg.UseNativeMCPTools() {
		return nil, nil
	}
	specs := openai.EffectiveTools(payload)
	if len(specs) == 0 {
		return nil, nil
	}
	if cfg.DangerouslySkipPermissions {
		return nil, pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, "client tools require permission checks", 400)
	}
	catalog, err := mcp.NewCatalog(specs)
	if err != nil {
		return nil, pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, err.Error(), 400)
	}
	req.ClientCatalog = catalog
	return &toolBinding{cfg, catalog}, nil
}

func (b *toolBinding) scope() string {
	if b == nil {
		return ""
	}
	return "\x00native-mcp:" + b.catalog.ServerName()
}

type toolBinding struct {
	cfg     config.Config
	catalog *mcp.Catalog
}
type stagedManifest struct {
	cfg  config.Config
	path string
}

func (c *acpClient) clearManifests() {
	c.manifestMu.Lock()
	defer c.manifestMu.Unlock()
	for _, m := range c.manifests {
		RemoveStagedPrompt(m.cfg, m.path)
	}
	c.manifests = nil
}

// Changing even the manifest path makes agy rename a same-name server. Keep
// one immutable registration per catalog until this ACP process exits.
func (c *acpClient) manifestPath(b *toolBinding) (string, error) {
	c.manifestMu.Lock()
	defer c.manifestMu.Unlock()
	if !c.alive() {
		return "", fmt.Errorf("ACP process exited")
	}
	key := b.catalog.ServerName()
	if m, ok := c.manifests[key]; ok {
		return m.path, nil
	}
	data, err := b.catalog.Manifest()
	if err != nil {
		return "", err
	}
	cfg := b.cfg
	cfg.Workdir = ResolveSessionWorkdir(cfg.Workdir)
	path, err := writeStage(cfg, "tools.json", data)
	if err != nil {
		return "", err
	}
	if c.manifests == nil {
		c.manifests = make(map[string]stagedManifest)
	}
	c.manifests[key] = stagedManifest{cfg, path}
	return path, nil
}
func (c *acpClient) bindTools(params map[string]any, bindings []*toolBinding) error {
	if len(bindings) == 0 || bindings[0] == nil {
		return nil
	}
	b := bindings[0]
	if c.skipPermissions || b.cfg.DangerouslySkipPermissions {
		return fmt.Errorf("client tools require ACP permission checks")
	}
	path, err := c.manifestPath(b)
	if err != nil {
		return err
	}
	params["mcpServers"] = []any{map[string]any{"type": "stdio", "name": b.catalog.ServerName(), "command": "cliproxy-antigravity-mcp", "args": []string{path}, "env": []any{}}}
	meta, _ := params["_meta"].(map[string]any)
	if meta == nil {
		meta = map[string]any{}
		params["_meta"] = meta
	}
	ag, _ := meta["antigravity"].(map[string]any)
	if ag == nil {
		ag = map[string]any{}
		meta["antigravity"] = ag
	}
	ag["eagerMcpServers"] = []string{b.catalog.ServerName()}
	return nil
}

type toolEvent struct {
	Name, ToolCallID, Status string
	Args, RawInput           json.RawMessage
}
type toolBatch struct {
	binding    *toolBinding
	calls      []agytypes.ClientCall
	reason     string
	diagnostic string
}

func (b *toolBatch) active() bool { return len(b.calls) > 0 || b.reason != "" }

var diagnosticIdentifier = regexp.MustCompile("^[a-zA-Z0-9_.-]{1,80}$")

func diagnosticToken(s string) string {
	if s == "" {
		return "absent"
	}
	if !diagnosticIdentifier.MatchString(s) {
		return "redacted"
	}
	return s
}

// Parallel siblings can first appear as failed updates after cancellation.
func (b *toolBatch) add(u acpUpdate) bool {
	e := u.toolEvent
	if b.binding == nil {
		return false
	}
	key, ok := strings.CutPrefix(e.Name, b.binding.catalog.Prefix())
	if !ok {
		return false
	}
	name, ok := b.binding.catalog.Original(key)
	if !ok || e.ToolCallID == "" {
		b.reason = "unknown_client_tool"
		if ok {
			b.reason = "missing_tool_call_id"
		}
		names := make([]string, 0, len(b.binding.catalog.Tools))
		for _, t := range b.binding.catalog.Tools {
			names = append(names, b.binding.catalog.Prefix()+t.Name)
		}
		b.diagnostic = fmt.Sprintf("reason=%s event=%s status=%s name=%s has_id=%t registered=%q", b.reason, u.Kind, diagnosticToken(e.Status), diagnosticToken(e.Name), e.ToolCallID != "", names)
		return true
	}
	raw := e.Args
	if len(raw) == 0 || string(raw) == "null" {
		raw = e.RawInput
	}
	for _, prior := range b.calls {
		if prior.ID == e.ToolCallID {
			if prior.Name != name {
				b.reason = "conflicting_tool_id"
			}
			return true
		}
	}
	var args map[string]json.RawMessage
	if json.Unmarshal(raw, &args) != nil || args == nil {
		b.reason = "invalid_arguments"
		return true
	}
	for _, t := range b.binding.catalog.Tools {
		if t.Name != key {
			continue
		}
		var schema struct {
			Properties map[string]json.RawMessage
			Required   []string
		}
		if json.Unmarshal(t.InputSchema, &schema) != nil {
			b.reason = "invalid_schema"
			return true
		}
		if _, ok := schema.Properties["toolSummary"]; !ok {
			delete(args, "toolSummary")
		}
		for k := range args {
			if prop, ok := schema.Properties[k]; ok {
				if !openai.MatchesArgument(prop, args[k]) {
					b.reason = "invalid_parameter_value"
				}
			} else {
				b.reason = "unknown_parameter"
			}
		}
		for _, k := range schema.Required {
			if _, ok := args[k]; !ok {
				b.reason = "missing_parameter"
			}
		}
		break
	}
	data, _ := json.Marshal(args)
	b.calls = append(b.calls, agytypes.ClientCall{ID: e.ToolCallID, Name: name, Arguments: data})
	return true
}
