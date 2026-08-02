//go:build !unix

package builtin

import "os/exec"

// detach is a no-op outside unix: the command already has no stdin and
// discards its output.
func detach(*exec.Cmd) {}
