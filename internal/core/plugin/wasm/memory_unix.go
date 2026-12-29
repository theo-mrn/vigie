//go:build unix

package wasm

import (
	"context"

	"github.com/tetratelabs/wazero/experimental"
	"golang.org/x/sys/unix"
)

// withMemory has the memory of modules mapped apart from the Go heap: it
// grows without being copied, and the garbage collector does not count it
// as live data, for which it lets as much garbage pile up.
func withMemory(ctx context.Context) context.Context {
	return experimental.WithMemoryAllocator(ctx, experimental.MemoryAllocatorFunc(
		func(_, most uint64) experimental.LinearMemory { return &mapping{most: int(most)} })) //nolint:gosec // at most 4 GiB
}

type mapping struct {
	most   int
	data   []byte // the addresses reserved
	usable int    // the pages of it that can be used
}

// Reallocate implements experimental.LinearMemory.
func (m *mapping) Reallocate(size uint64) []byte {
	n := int(size) //nolint:gosec // at most 4 GiB
	if n > m.most {
		return nil
	}
	if m.data == nil {
		data, err := unix.Mmap(-1, 0, max(m.most, 1), unix.PROT_NONE, unix.MAP_PRIVATE|unix.MAP_ANON)
		if err != nil {
			return nil
		}
		m.data = data
	}
	if n > m.usable {
		if err := unix.Mprotect(m.data[:n], unix.PROT_READ|unix.PROT_WRITE); err != nil {
			return nil
		}
		m.usable = n
	}
	return m.data[:n:n]
}

// Free implements experimental.LinearMemory.
func (m *mapping) Free() {
	if m.data != nil {
		_ = unix.Munmap(m.data)
		m.data = nil
	}
}
