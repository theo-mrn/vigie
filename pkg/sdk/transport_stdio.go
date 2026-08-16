//go:build !wasip1

package sdk

import (
	"fmt"
	"io"
	"os"
)

// stdioTransport returns the T2 transport: the process's stdin and stdout.
// It redirects os.Stdout to stderr and os.Stdin to an empty reader while
// serving, so stray prints and reads cannot corrupt the stream; restore
// undoes it.
func stdioTransport() (io.ReadWriteCloser, func(), error) {
	in, out := os.Stdin, os.Stdout
	devnull, err := os.Open(os.DevNull)
	if err != nil {
		return nil, nil, fmt.Errorf("sdk: open %s: %w", os.DevNull, err)
	}
	os.Stdout = os.Stderr
	os.Stdin = devnull
	restore := func() {
		os.Stdout, os.Stdin = out, in
		_ = devnull.Close()
	}
	return stdio{in: in, out: out}, restore, nil
}

type stdio struct {
	in  *os.File
	out *os.File
}

func (s stdio) Read(p []byte) (int, error)  { return s.in.Read(p) }
func (s stdio) Write(p []byte) (int, error) { return s.out.Write(p) }

// Close closes stdout, telling Vigie the plugin is done; stdin is left to
// the process exit (a pending read on it cannot be interrupted).
func (s stdio) Close() error { return s.out.Close() }
