//go:build wasip1

package sdk

import (
	"fmt"
	"io"
	"os"
	"syscall"
)

// stdioTransport returns the T3 (WebAssembly) transport: the same framed
// messages as T2, over the WASI standard streams Vigie wires to the host.
//
// A WebAssembly module has a single thread. A blocking read of stdin would
// stop every goroutine of the plugin until the next message, including the
// hook Vigie is waiting for, so stdin is read in non-blocking mode: the Go
// runtime then polls it and runs the other goroutines meanwhile.
func stdioTransport() (io.ReadWriteCloser, func(), error) {
	if err := syscall.SetNonblock(0, true); err != nil {
		return nil, nil, fmt.Errorf("sdk: non-blocking stdin: %w", err)
	}
	in, out := os.Stdin, os.Stdout
	polled := os.NewFile(0, "stdin")
	// Stray prints and reads must not corrupt the stream (as in T2).
	os.Stdout, os.Stdin = os.Stderr, nil
	restore := func() { os.Stdout, os.Stdin = out, in }
	return stdio{in: polled, out: out}, restore, nil
}

type stdio struct {
	in  *os.File
	out *os.File
}

func (s stdio) Read(p []byte) (int, error)  { return s.in.Read(p) }
func (s stdio) Write(p []byte) (int, error) { return s.out.Write(p) }
func (s stdio) Close() error                { return s.out.Close() }
