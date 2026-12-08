//go:build !windows

package audit

import "os"

// openLog opens the log for appending, creating it with 0600.
func openLog(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600) //nolint:gosec // G304: configured audit path
}
