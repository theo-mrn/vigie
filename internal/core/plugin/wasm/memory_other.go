//go:build !unix

package wasm

import "context"

// withMemory leaves the memory of modules in the Go heap.
func withMemory(ctx context.Context) context.Context { return ctx }
