package main

import (
	"fmt"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/mcp"
	"os"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "expected tool manifest path")
		os.Exit(2)
	}
	tools, err := mcp.Load(os.Args[1])
	if err != nil || mcp.Serve(os.Stdin, os.Stdout, tools) != nil {
		fmt.Fprintln(os.Stderr, "MCP manifest or stream failure")
		os.Exit(1)
	}
}
