//go:build !unix

package builtin

import (
	"time"

	"golang.org/x/term"
)

// watch polls the terminal size (no SIGWINCH outside unix) until stop.
func (q *sizeQueue) watch() {
	t := time.NewTicker(250 * time.Millisecond)
	defer t.Stop()
	lastW, lastH, _ := term.GetSize(q.fd)
	for {
		select {
		case <-q.done:
			return
		case <-t.C:
			w, h, err := term.GetSize(q.fd)
			if err == nil && (w != lastW || h != lastH) {
				lastW, lastH = w, h
				q.push()
			}
		}
	}
}
