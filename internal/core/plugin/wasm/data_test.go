package wasm

import (
	"bytes"
	"context"
	"os"
	"testing"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
)

// The probe's memory is the same when Vigie copies its data, and the probe
// works (the other tests run it).
func TestWithoutData(t *testing.T) {
	code, err := os.ReadFile(probe)
	if err != nil {
		t.Fatal(err)
	}
	stripped, segs, err := withoutData(code)
	if err != nil {
		t.Fatal(err)
	}
	if len(segs) == 0 || len(stripped) >= len(code) {
		t.Fatalf("%d segments, %d bytes of %d left", len(segs), len(stripped), len(code))
	}
	if _, again, err := withoutData(stripped); err == nil || again != nil {
		t.Fatalf("data left: %v", err)
	}
	ctx := context.Background()
	memory := func(code []byte, segs []segment) []byte {
		t.Helper()
		rt := wazero.NewRuntime(ctx)
		defer func() { _ = rt.Close(ctx) }()
		wasi_snapshot_preview1.MustInstantiate(ctx, rt)
		// No start function: nothing runs before the comparison.
		mod, err := rt.InstantiateWithConfig(ctx, code, wazero.NewModuleConfig().WithStartFunctions())
		if err != nil {
			t.Fatal(err)
		}
		if err := writeData(mod.Memory(), segs); err != nil {
			t.Fatal(err)
		}
		b, _ := mod.Memory().Read(0, mod.Memory().Size())
		return bytes.Clone(b)
	}
	if !bytes.Equal(memory(code, nil), memory(stripped, segs)) {
		t.Fatal("memory differs")
	}
}
