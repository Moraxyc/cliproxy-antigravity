package mcp

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
)

const maxManifest = 16 << 20

func (c *Catalog) Manifest() (string, error) {
	b, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	if len(b) > maxManifest {
		return "", fmt.Errorf("tool manifest too large")
	}
	return string(b), nil
}

func Load(path string) ([]Tool, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() > maxManifest {
		return nil, fmt.Errorf("invalid manifest file")
	}
	var c Catalog
	b, err := io.ReadAll(io.LimitReader(f, maxManifest+1))
	if err != nil || len(b) > maxManifest || json.Unmarshal(b, &c) != nil || len(c.Tools) == 0 {
		return nil, fmt.Errorf("invalid tool manifest")
	}
	return c.Tools, nil
}
