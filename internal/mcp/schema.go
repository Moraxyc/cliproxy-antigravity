package mcp

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

const Namespace = "mcp_client"

type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"inputSchema"`
}
type Catalog struct {
	Tools    []Tool `json:"tools"`
	original map[string]string
	server   string
}

var simpleName = regexp.MustCompile("^[A-Za-z][A-Za-z0-9_]{0,35}$")

func NewCatalog(specs []json.RawMessage) (*Catalog, error) {
	c := &Catalog{original: make(map[string]string)}
	for i, raw := range specs {
		var spec struct {
			Type     string
			Function struct {
				Name, Description string
				Parameters        json.RawMessage
			}
		}
		if json.Unmarshal(raw, &spec) != nil || spec.Type != "" && spec.Type != "function" || strings.TrimSpace(spec.Function.Name) == "" {
			return nil, fmt.Errorf("invalid function declaration %d", i)
		}
		f := spec.Function
		name := f.Name
		if !simpleName.MatchString(name) {
			name = fmt.Sprintf("fn_%x", sha256.Sum256([]byte(name)))[:36]
		}
		if _, ok := c.original[name]; ok {
			return nil, fmt.Errorf("duplicate tool at index %d", i)
		}
		if len(f.Parameters) == 0 || string(f.Parameters) == "null" {
			f.Parameters = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		var schema map[string]any
		dec := json.NewDecoder(bytes.NewReader(f.Parameters))
		dec.UseNumber()
		if dec.Decode(&schema) != nil {
			return nil, fmt.Errorf("invalid schema at index %d", i)
		}
		if kind, ok := schema["type"]; ok && kind != "object" {
			return nil, fmt.Errorf("tool %d needs object parameters", i)
		}
		schema["type"] = "object"
		f.Parameters, _ = json.Marshal(schema)
		c.original[name] = f.Name
		c.Tools = append(c.Tools, Tool{name, f.Description, f.Parameters})
	}
	// agy scopes MCP registrations to the process, not to the ACP session.
	sort.Slice(c.Tools, func(i, j int) bool { return c.Tools[i].Name < c.Tools[j].Name })
	data, err := c.Manifest()
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte(data))
	c.server = fmt.Sprintf("client%x", sum[:8])
	return c, nil
}
func (c *Catalog) Original(name string) (string, bool) { s, ok := c.original[name]; return s, ok }

func (c *Catalog) ServerName() string { return c.server }
func (c *Catalog) Prefix() string     { return "mcp_" + c.server + "_" }
