//go:build unix

package builtin

import (
	"os"
	"os/signal"
	"syscall"
)

// watch pushes the terminal size on every SIGWINCH until stop.
func (q *sizeQueue) watch() {
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGWINCH)
	defer signal.Stop(sig)
	for {
		select {
		case <-q.done:
			return
		case <-sig:
			q.push()
		}
	}
}
