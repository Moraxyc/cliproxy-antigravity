package mcp

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

const ServerName = "client"
const Prefix = "mcp_" + ServerName + "_"

type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"inputSchema"`
}
type Catalog struct {
	Tools    []Tool `json:"tools"`
	original map[string]string
}

var simpleName = regexp.MustCompile("^[A-Za-z][A-Za-z0-9_]{0,51}$")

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
			name = fmt.Sprintf("fn_%x", sha256.Sum256([]byte(name)))[:40]
		}
		if _, ok := c.original[name]; ok {
			return nil, fmt.Errorf("duplicate tool at index %d", i)
		}
		if len(f.Parameters) == 0 || string(f.Parameters) == "null" {
			f.Parameters = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		var schema map[string]json.RawMessage
		if json.Unmarshal(f.Parameters, &schema) != nil {
			return nil, fmt.Errorf("invalid schema at index %d", i)
		}
		if _, ok := schema["type"]; !ok {
			schema["type"] = json.RawMessage(`"object"`)
			f.Parameters, _ = json.Marshal(schema)
		} else if string(schema["type"]) != `"object"` {
			return nil, fmt.Errorf("tool %d needs object parameters", i)
		}
		c.original[name] = f.Name
		c.Tools = append(c.Tools, Tool{name, f.Description, f.Parameters})
	}
	return c, nil
}
func (c *Catalog) Original(name string) (string, bool) { s, ok := c.original[name]; return s, ok }
