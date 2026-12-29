package wasm

import (
	"context"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
)

// module builds a module exporting "f" (func (result i32)), with a body.
func moduleOf(globals bool, body ...byte) []byte {
	m := []byte("\x00asm\x01\x00\x00\x00")
	section := func(id byte, content ...byte) { m = append(append(m, id, byte(len(content))), content...) }
	section(1, 1, 0x60, 0, 1, 0x7f)
	section(3, 1, 0)
	section(5, 1, 0, 1)
	if globals {
		section(6, 1, 0x7f, 0, 0x41, 42, 0x0b)
	}
	section(7, 1, 1, 'f', 0, 0)
	body = append([]byte{0}, body...) // no local variables
	section(10, append([]byte{1, byte(len(body))}, body...)...)
	section(0, append([]byte{11}, ".debug_infoxx"...)...)
	return m
}

func TestInterruptible(t *testing.T) {
	ctx := context.Background()
	rt := wazero.NewRuntimeWithConfig(ctx, wazero.NewRuntimeConfig())
	defer func() { _ = rt.Close(ctx) }()
	load := func(t *testing.T, code []byte) (api.Function, api.MutableGlobal) {
		t.Helper()
		out, err := interruptible(code)
		if err != nil {
			t.Fatal(err)
		}
		mod, err := rt.InstantiateWithConfig(ctx, out, wazero.NewModuleConfig().WithName(""))
		if err != nil {
			t.Fatal(err)
		}
		stop, ok := mod.ExportedGlobal(stopGlobal).(api.MutableGlobal)
		if !ok {
			t.Fatal("no variable")
		}
		return mod.ExportedFunction("f"), stop
	}
	t.Run("results do not change", func(t *testing.T) {
		// loop (result i32) i32.const 7 end
		for _, globals := range []bool{false, true} {
			f, _ := load(t, moduleOf(globals, 0x03, 0x7f, 0x41, 7, 0x0b, 0x0b))
			if got, err := f.Call(ctx); err != nil || got[0] != 7 {
				t.Errorf("got %v, %v", got, err)
			}
		}
		// The global that was there keeps its index.
		f, _ := load(t, moduleOf(true, 0x23, 0, 0x0b))
		if got, err := f.Call(ctx); err != nil || got[0] != 42 {
			t.Errorf("got %v, %v", got, err)
		}
	})
	t.Run("an endless loop stops", func(t *testing.T) {
		f, stop := load(t, moduleOf(false, 0x03, 0x40, 0x0c, 0, 0x0b, 0x00, 0x0b)) // loop br 0 end unreachable
		ended := make(chan error, 1)
		go func() { _, err := f.Call(ctx); ended <- err }()
		select {
		case err := <-ended:
			t.Fatalf("ended alone: %v", err)
		case <-time.After(50 * time.Millisecond):
		}
		runtime.GC() // does not wait for the module
		stop.Set(1)
		select {
		case err := <-ended:
			if err == nil {
				t.Error("no error")
			}
		case <-time.After(10 * time.Second):
			t.Fatal("still running")
		}
	})
	t.Run("calls without end stop", func(t *testing.T) {
		// f(n) = n == 0 ? 0 : f(n-1) + f(n-1), from 60: no loop, nor a deep stack.
		code := []byte("\x00asm\x01\x00\x00\x00")
		section := func(id byte, content ...byte) { code = append(append(code, id, byte(len(content))), content...) }
		section(1, 2, 0x60, 0, 1, 0x7f, 0x60, 1, 0x7f, 1, 0x7f)
		section(3, 2, 0, 1)
		section(5, 1, 0, 1)
		section(7, 1, 1, 'f', 0, 0)
		half := []byte{0x20, 0, 0x41, 1, 0x6b, 0x10, 1} // local.get 0, i32.const 1, i32.sub, call 1
		f := append([]byte{0, 0x20, 0, 0x45, 0x04, 0x7f, 0x41, 0, 0x05}, half...)
		f = append(append(f, half...), 0x6a, 0x0b, 0x0b)
		section(10, append(append([]byte{2, 6, 0, 0x41, 60, 0x10, 1, 0x0b}, byte(len(f))), f...)...)
		fn, stop := load(t, code)
		ended := make(chan error, 1)
		go func() { _, err := fn.Call(ctx); ended <- err }()
		time.Sleep(20 * time.Millisecond)
		runtime.GC()
		stop.Set(1)
		select {
		case err := <-ended:
			if err == nil {
				t.Error("no error")
			}
		case <-time.After(10 * time.Second):
			t.Fatal("still running")
		}
	})
	t.Run("invalid", func(t *testing.T) {
		good := moduleOf(true, 0x03, 0x40, 0x0b, 0x41, 1, 0x0b)
		for n := range good { // never out of bounds; some are valid: sections are optional
			_, _ = interruptible(good[:n])
		}
		if _, err := interruptible(good[:len(good)-17]); err == nil {
			t.Error("truncated code: no error")
		}
		for _, body := range [][]byte{{0x12, 0}, {0xfe, 0}, {0xfc, 99}, {0xfd, 0x80, 2}, {0x0e, 0xff, 0xff, 0xff, 0xff, 0x0f}} {
			if _, err := interruptible(moduleOf(false, body...)); err == nil {
				t.Errorf("% x: no error", body)
			}
		}
	})
}

// BenchmarkInterruptible is what it adds to the start of a plugin.
func BenchmarkInterruptible(b *testing.B) {
	code, err := os.ReadFile(probe)
	if err != nil {
		b.Fatal(err)
	}
	b.SetBytes(int64(len(code)))
	for b.Loop() {
		if _, err := interruptible(code); err != nil {
			b.Fatal(err)
		}
	}
}
