//go:build unix

package main

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// redirectStderr points file descriptor 2 at the log file while the TUI owns
// the terminal: client-go exec credential plugins (EKS, GKE, OIDC…) write
// their stderr straight to fd 2 and would corrupt the screen. The returned
// function restores the original stderr.
func redirectStderr(logPath string) (restore func(), err error) {
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open log for stderr: %w", err)
	}
	saved, err := unix.Dup(2)
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("dup stderr: %w", err)
	}
	if err := unix.Dup2(int(f.Fd()), 2); err != nil {
		_ = f.Close()
		_ = unix.Close(saved)
		return nil, fmt.Errorf("redirect stderr: %w", err)
	}
	return func() {
		_ = unix.Dup2(saved, 2)
		_ = unix.Close(saved)
		_ = f.Close()
	}, nil
}
