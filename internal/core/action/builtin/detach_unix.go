//go:build unix

package builtin

import (
	"os/exec"
	"syscall"
)

// detach puts a background command in its own process group, so that
// terminal signals sent to Vigie's group do not reach it.
func detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}
