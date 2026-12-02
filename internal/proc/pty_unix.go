//go:build !windows

package proc

import (
	"os"
	"os/exec"

	"github.com/creack/pty"
)

// StartInPTY starts cmd attached to a new pseudo-terminal and returns its controlling side.
// agy only offers sign-in through its interactive terminal UI, which needs a real TTY.
// The terminal is very wide so long URLs are printed on one line.
func StartInPTY(cmd *exec.Cmd) (*os.File, error) {
	return pty.StartWithSize(cmd, &pty.Winsize{Rows: 50, Cols: 4000})
}
