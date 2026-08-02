//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package audit

import (
	"errors"
	"os"
	"syscall"
)

// lockFile takes an exclusive advisory lock on f, serializing writers and
// rotation across Vigie processes. A nil f is not locked.
func lockFile(f *os.File) (unlock func(), err error) {
	if f == nil {
		return func() {}, nil
	}
	conn, err := f.SyscallConn()
	if err != nil {
		return nil, err
	}
	var lockErr error
	if err := conn.Control(func(fd uintptr) {
		for {
			lockErr = syscall.Flock(int(fd), syscall.LOCK_EX)
			if !errors.Is(lockErr, syscall.EINTR) {
				return
			}
		}
	}); err != nil {
		return nil, err
	}
	if lockErr != nil {
		return nil, lockErr
	}
	return func() {
		_ = conn.Control(func(fd uintptr) {
			_ = syscall.Flock(int(fd), syscall.LOCK_UN)
		})
	}, nil
}
