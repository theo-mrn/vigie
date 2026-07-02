//go:build !(darwin || dragonfly || freebsd || linux || netbsd || openbsd)

package audit

import "os"

// lockFile is a no-op where flock is unavailable: writes stay atomic
// O_APPEND lines, only concurrent rotation by two processes is unguarded.
func lockFile(*os.File) (unlock func(), err error) { return func() {}, nil }
