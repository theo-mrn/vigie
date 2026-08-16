//go:build wasip1

package sdk

import (
	"io"
	"os"
)

// stdioTransport is the T3 (WASM) hook. Until Vigie's wazero host defines
// exported/imported functions for the transport, a wasip1 build speaks the
// very same framed messages over WASI stdin/stdout, which wazero wires to
// the host. Only this file changes when the dedicated transport lands:
// plugin code is identical for T2 and T3.
func stdioTransport() (io.ReadWriteCloser, func(), error) {
	return wasiStdio{}, func() {}, nil
}

type wasiStdio struct{}

func (wasiStdio) Read(p []byte) (int, error)  { return os.Stdin.Read(p) }
func (wasiStdio) Write(p []byte) (int, error) { return os.Stdout.Write(p) }
func (wasiStdio) Close() error                { return os.Stdout.Close() }
