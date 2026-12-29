// Package wasm runs WebAssembly plugins (tier T3, docs/plugin-protocol.md
// §2.2) with wazero, a pure Go runtime: no cgo, one .wasm for every
// platform.
//
// A module is a WASI preview 1 command speaking the same framed protocol
// as native plugins on its standard streams, so it plugs into the plugin
// host as a [host.Launcher]. What differs is the isolation, which is real
// here: the module lives in its own linear memory and reaches the outside
// only through the functions Vigie imports into it. It gets:
//
//   - stdin, stdout and stderr, wired to the host;
//   - the VIGIE_* environment variables, plus HOME when it holds a
//     "~"-relative fs: permission, and GOGC for the Go runtime;
//   - the files covered by its granted fs: permissions (see [Grant]);
//   - a clock, sleep and cryptographic randomness.
//
// It gets no sockets (network access goes through the net/fetch host API,
// checked against network: permissions), no processes and no other file,
// the plugin's own directory included.
package wasm

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime/pprof"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/experimental/sysfs"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
	"github.com/tetratelabs/wazero/sys"

	"github.com/theo-mrn/vigie/internal/core/plugin/host"
)

const (
	pageSize = 64 << 10
	// DefaultMemoryLimit bounds the linear memory of a module.
	DefaultMemoryLimit = 256 << 20
	// maxModuleSize bounds the module file read in memory.
	maxModuleSize = 256 << 20
)

// Launcher starts a WebAssembly plugin. It implements [host.Launcher].
type Launcher struct {
	// Path is the .wasm module.
	Path string
	// Grants are the files the module may access, from its granted fs:
	// permissions ([ParseGrants]).
	Grants []Grant
	// Home is the user's home directory, given to the module as HOME when a
	// grant is relative to it.
	Home string
	// CacheDir keeps compiled modules across runs ("": no cache on disk).
	CacheDir string
	// MemoryLimit bounds the module's memory in bytes (0: DefaultMemoryLimit).
	MemoryLimit int
}

var _ host.Launcher = Launcher{}

// Launch implements [host.Launcher]: it compiles the module (from the cache
// when possible) and starts it. Only the VIGIE_* variables of env are
// passed on.
func (l Launcher) Launch(env []string) (host.Process, error) {
	code, err := readModule(l.Path)
	if err != nil {
		return nil, err
	}
	mounts, err := openMounts(l.Grants)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	p := &process{cancel: cancel, mounts: mounts, done: make(chan struct{})}
	if err := p.compile(ctx, l, code); err != nil {
		p.release()
		return nil, err
	}
	if err := p.start(ctx, strings.TrimSuffix(filepath.Base(l.Path), ".wasm"), l.config(env, mounts)); err != nil {
		p.release()
		return nil, err
	}
	return p, nil
}

func readModule(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open module: %w", err)
	}
	defer func() { _ = f.Close() }()
	size := int64(0)
	if st, err := f.Stat(); err == nil {
		size = min(st.Size(), maxModuleSize) + bytes.MinRead // which spares copies: modules are read at each start
	}
	buf := bytes.NewBuffer(make([]byte, 0, size))
	if _, err := buf.ReadFrom(io.LimitReader(f, maxModuleSize+1)); err != nil {
		return nil, fmt.Errorf("read module: %w", err)
	}
	code := buf.Bytes()
	if len(code) > maxModuleSize {
		return nil, fmt.Errorf("module larger than %d MiB", maxModuleSize>>20)
	}
	if !strings.HasPrefix(string(code[:min(len(code), 4)]), "\x00asm") {
		return nil, errors.New("not a WebAssembly module (build it with GOOS=wasip1 GOARCH=wasm)")
	}
	return code, nil
}

func (l Launcher) limit() int {
	if l.MemoryLimit <= 0 {
		return DefaultMemoryLimit
	}
	return l.MemoryLimit
}

// config is everything the module can see of the machine.
func (l Launcher) config(env []string, mounts []mount) wazero.ModuleConfig {
	fsc := wazero.NewFSConfig()
	for _, m := range mounts {
		// WithSysFSMount is the documented way to mount an experimental FS.
		fsc = fsc.(sysfs.FSConfig).WithSysFSMount(m.fs, m.guest)
	}
	cfg := wazero.NewModuleConfig().
		WithName("").
		WithArgs("plugin"). // argv[0]: some languages expect one
		WithFSConfig(fsc).
		WithSysWalltime().WithSysNanotime().WithSysNanosleep().
		WithRandSource(rand.Reader).
		WithEnv("GOGC", "50"). // linear memory never shrinks: modules built with Go collect sooner
		// Near the limit, they collect harder rather than running out of memory.
		WithEnv("GOMEMLIMIT", strconv.Itoa(l.limit()*3/4))
	for _, kv := range env {
		if name, value, ok := strings.Cut(kv, "="); ok && strings.HasPrefix(name, "VIGIE_") {
			cfg = cfg.WithEnv(name, value)
		}
	}
	if slices.ContainsFunc(l.Grants, func(g Grant) bool { return g.Home }) {
		cfg = cfg.WithEnv("HOME", guestPath(l.Home))
	}
	return cfg
}

// process is a running module. It implements [host.Process].
type process struct {
	cancel context.CancelFunc
	mounts []mount
	cache  wazero.CompilationCache
	rt     wazero.Runtime
	mod    wazero.CompiledModule

	stream *stream
	stderr *io.PipeReader
	done   chan struct{}
	err    error

	data []segment // copied in memory before the module starts (see withoutData)

	mu     sync.Mutex
	killed bool
	stop   api.MutableGlobal // see interruptible; nil: not started, or wazero does it
}

func (p *process) compile(ctx context.Context, l Launcher, code []byte) error {
	limit := l.limit()
	cfg := wazero.NewRuntimeConfig().WithMemoryLimitPages(uint32(limit / pageSize)) //nolint:gosec // far below
	// Kill has to stop a busy loop.
	if c, err := interruptible(code); err == nil {
		code = c
	} else {
		cfg = cfg.WithCloseOnContextDone(true) // slow
	}
	if c, segs, err := withoutData(code); err == nil {
		code, p.data = c, segs
	}
	if l.CacheDir != "" {
		// A cache that cannot be used only costs the compilation time.
		if c, err := wazero.NewCompilationCacheWithDir(l.CacheDir); err == nil {
			p.cache = c
			cfg = cfg.WithCompilationCache(c)
		}
	}
	p.rt = wazero.NewRuntimeWithConfig(ctx, cfg)
	if _, err := wasi_snapshot_preview1.Instantiate(ctx, p.rt); err != nil {
		return fmt.Errorf("WASI: %w", err)
	}
	mod, err := p.rt.CompileModule(ctx, code)
	if err != nil {
		return fmt.Errorf("compile module: %w", err)
	}
	for _, f := range mod.ImportedFunctions() {
		if m, name, _ := f.Import(); m != wasi_snapshot_preview1.ModuleName {
			return fmt.Errorf("module imports %s.%s: only WASI preview 1 is available to plugins", m, name)
		}
	}
	if _, ok := mod.ExportedFunctions()["_start"]; !ok {
		return errors.New("module has no _start function: build it as a WASI command, not as a library")
	}
	p.mod = mod
	return nil
}

// start wires the standard streams and runs the module in the background.
//
// stdin is an operating system pipe on purpose: wazero can poll it, so a
// module waiting for input in non-blocking mode (the Go SDK does) keeps
// running its other goroutines and timers. The other streams need no
// polling.
func (p *process) start(ctx context.Context, name string, cfg wazero.ModuleConfig) error {
	inR, inW, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("stdin pipe: %w", err)
	}
	outR, outW := io.Pipe()
	errR, errW := io.Pipe()
	p.stream, p.stderr = &stream{r: outR, w: inW}, errR
	cfg = cfg.WithStdin(inR).WithStdout(outW).WithStderr(errW)
	go func() {
		defer close(p.done)
		// CPU profiles tell the plugins apart (go tool pprof -tags).
		pprof.Do(ctx, pprof.Labels("plugin", name), func(ctx context.Context) { p.err = p.run(ctx, cfg) })
		p.cancel()
		_ = outW.Close()
		_ = errW.Close()
		_ = inR.Close()
		_ = inW.Close()
		p.release()
	}()
	return nil
}

func (p *process) run(ctx context.Context, cfg wazero.ModuleConfig) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("module crashed the runtime: %v", r)
		}
	}()
	mod, err := p.rt.InstantiateModule(withMemory(ctx), p.mod, cfg.WithStartFunctions())
	if err != nil {
		return err
	}
	err = writeData(mod.Memory(), p.data)
	p.data = nil // what wazero would have kept
	if err != nil {
		return err
	}
	if p.started(mod) {
		return errKilled
	}
	_, err = mod.ExportedFunction("_start").Call(ctx)
	if err != nil && p.wasKilled() {
		return errKilled
	}
	var exit *sys.ExitError
	if errors.As(err, &exit) {
		switch exit.ExitCode() {
		case 0:
			return nil
		case sys.ExitCodeContextCanceled, sys.ExitCodeDeadlineExceeded:
			return errKilled
		}
		return fmt.Errorf("exit status %d", exit.ExitCode())
	}
	return err
}

var errKilled = errors.New("killed")

// started notes how to stop the module. It reports whether it was killed
// before.
func (p *process) started(mod api.Module) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stop, _ = mod.ExportedGlobal(stopGlobal).(api.MutableGlobal)
	return p.killed
}

func (p *process) wasKilled() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.killed
}

// release frees what the module used.
func (p *process) release() {
	p.cancel()
	ctx := context.Background()
	if p.rt != nil {
		_ = p.rt.Close(ctx)
	}
	if p.cache != nil {
		_ = p.cache.Close(ctx)
	}
	for _, m := range p.mounts {
		_ = m.fs.root.Close()
	}
}

func (p *process) Stream() io.ReadWriteCloser { return p.stream }
func (p *process) Stderr() io.Reader          { return p.stderr }

func (p *process) Wait() error {
	<-p.done
	return p.err
}

// Kill stops the module: its loops end (see interruptible), and the closed
// streams interrupt a module waiting on them.
func (p *process) Kill() {
	p.mu.Lock()
	p.killed = true
	if p.stop != nil {
		p.stop.Set(1)
	}
	p.mu.Unlock()
	p.cancel()
	_ = p.stream.Close()
	_ = p.stderr.Close()
}

// stream joins the module's stdout (read) and stdin (write).
type stream struct {
	r    io.ReadCloser
	w    io.WriteCloser
	once sync.Once
}

func (s *stream) Read(b []byte) (int, error)  { return s.r.Read(b) }
func (s *stream) Write(b []byte) (int, error) { return s.w.Write(b) }
func (s *stream) Close() error {
	s.once.Do(func() {
		_ = s.w.Close()
		_ = s.r.Close()
	})
	return nil
}
