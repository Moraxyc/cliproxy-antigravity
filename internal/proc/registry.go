package proc

import (
	"os/exec"
	"sync"
)

// Registry tracks active child processes so shutdown can terminate their process trees.
type Registry struct {
	mu   sync.Mutex
	cmds map[*exec.Cmd]struct{}
}

// Active tracks all currently running agy child processes launched by the plugin.
var Active = &Registry{cmds: make(map[*exec.Cmd]struct{})}

func (r *Registry) Add(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	r.mu.Lock()
	r.cmds[cmd] = struct{}{}
	r.mu.Unlock()
}

func (r *Registry) Remove(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	r.mu.Lock()
	delete(r.cmds, cmd)
	r.mu.Unlock()
}

func (r *Registry) KillAll() {
	r.mu.Lock()
	cmds := make([]*exec.Cmd, 0, len(r.cmds))
	for cmd := range r.cmds {
		cmds = append(cmds, cmd)
	}
	r.mu.Unlock()
	for _, cmd := range cmds {
		KillProcessTree(cmd)
	}
}
