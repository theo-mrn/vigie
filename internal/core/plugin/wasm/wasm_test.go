package wasm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/theo-mrn/vigie/internal/core/plugin/host"
	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

// probe is the test module and cache the compilation cache shared by tests.
var probe, cache string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "vigie-wasm-test-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	probe, cache = filepath.Join(dir, "probe.wasm"), filepath.Join(dir, "cache")
	cmd := exec.Command("go", "build", "-o", probe, "./testdata/probe")
	cmd.Env = append(os.Environ(), "GOOS=wasip1", "GOARCH=wasm", "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "build probe: %v\n%s", err, out)
		os.Exit(1)
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	if code == 0 {
		if err := goleak.Find(); err != nil {
			fmt.Fprintln(os.Stderr, "goleak:", err)
			code = 1
		}
	}
	os.Exit(code)
}

// module is a running probe.
type module struct {
	t    *testing.T
	p    host.Process
	conn *protocol.Conn
	mu   sync.Mutex
	logs strings.Builder
	read chan struct{}
}

func start(t *testing.T, l Launcher) *module {
	t.Helper()
	l.Path, l.CacheDir = probe, cache
	p, err := l.Launch([]string{"PATH=/bin", "KUBECONFIG=/k", "HOME=/real", "TOKEN=x", "VIGIE_PLUGIN=probe"})
	if err != nil {
		t.Fatal(err)
	}
	m := &module{t: t, p: p, read: make(chan struct{})}
	go func() {
		defer close(m.read)
		buf := make([]byte, 4096)
		for {
			n, err := p.Stderr().Read(buf)
			m.mu.Lock()
			m.logs.Write(buf[:n])
			m.mu.Unlock()
			if err != nil {
				return
			}
		}
	}()
	m.conn = protocol.NewConn(p.Stream(), protocol.ConnOptions{MaxConcurrentRequests: 8})
	t.Cleanup(func() {
		p.Kill()
		_ = m.conn.Close()
		_ = p.Wait()
		<-m.read
	})
	var res protocol.InitializeResult
	err = m.conn.Call(t.Context(), protocol.MethodInitialize, protocol.InitializeParams{
		Protocol: protocol.ProtocolVersion, SupportedProtocols: protocol.SupportedVersions(),
		Plugin: protocol.PluginInfo{Name: "probe", Version: "0.0.1"}, Limits: protocol.DefaultLimits(),
	}, &res)
	if err != nil {
		t.Fatalf("initialize: %v\n%s", err, m.stderr())
	}
	if err := m.conn.Notify(t.Context(), protocol.MethodInitialized, struct{}{}); err != nil {
		t.Fatal(err)
	}
	return m
}

func (m *module) stderr() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.logs.String()
}

func (m *module) try(ctx context.Context, args ...string) (string, error) {
	raw, err := json.Marshal(map[string]any{"args": args})
	if err != nil {
		return "", err
	}
	var res protocol.ColumnsComputeResult
	err = m.conn.Call(ctx, protocol.MethodColumnsCompute, protocol.ColumnsComputeParams{
		Column: "probe.col", Kind: "pods",
		Objects: []protocol.Object{{Ref: protocol.Ref{Kind: "pods", Name: "x", UID: "u"}, Raw: raw}},
	}, &res)
	return res.Values["u"].Text, err
}

func (m *module) run(args ...string) string {
	m.t.Helper()
	out, err := m.try(m.t.Context(), args...)
	if err != nil {
		m.t.Fatalf("%v: %v\n%s", args, err, m.stderr())
	}
	return out
}

func (m *module) want(want string, args ...string) {
	m.t.Helper()
	if got := m.run(args...); got != want {
		m.t.Errorf("%v = %q, want %q", args, got, want)
	}
}

// refused checks that an operation fails with one of the given reasons.
func (m *module) refused(args []string, reasons ...string) {
	m.t.Helper()
	got := m.run(args...)
	if !strings.HasPrefix(got, "error: ") {
		m.t.Errorf("%v succeeded: %q", args, got)
		return
	}
	for _, r := range reasons {
		if strings.Contains(strings.ToLower(got), r) {
			return
		}
	}
	m.t.Errorf("%v = %q, want one of %q", args, got, reasons)
}

func TestNothingByDefault(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	go func() {
		if c, err := ln.Accept(); err == nil {
			t.Error("the module opened a connection")
			_ = c.Close()
		}
	}()
	m := start(t, Launcher{})
	m.want("GOGC=50;GOMEMLIMIT=201326592;VIGIE_PLUGIN=probe", "env")
	for _, p := range []string{"/etc/hosts", probe, "probe.wasm", "/", "."} {
		m.refused([]string{"read", p}, "no such file", "bad file", "not found", "is a directory")
	}
	m.refused([]string{"write", "/tmp/x", "x"}, "no such file", "bad file", "not found")
	m.refused([]string{"dial", ln.Addr().String()}, "refused", "not implemented", "not supported", "unreachable")
	m.refused([]string{"exec", "/bin/ls"}, "bad file", "not implemented", "not supported")
	m.want("ok", "log", "hello from the module")
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(m.stderr(), "stray print\nhello from the module") {
		if time.Now().After(deadline) {
			t.Fatalf("stderr = %q", m.stderr())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestFileGrants(t *testing.T) {
	home, outside := t.TempDir(), t.TempDir()
	write := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(home, ".kube", "config"), "token")
	write(filepath.Join(home, ".app", "config"), "conf")
	write(filepath.Join(home, ".app", "credentials"), "hunter2")
	write(filepath.Join(home, "data", "a.txt"), "aaa")
	write(filepath.Join(home, "data", "sub", "b.txt"), "b")
	write(filepath.Join(outside, "secret"), "outside")
	if err := os.Symlink(filepath.Join(outside, "secret"), filepath.Join(home, "data", "link")); err != nil {
		t.Skip("no symbolic links:", err)
	}
	if err := os.Symlink(outside, filepath.Join(home, "data", "dirlink")); err != nil {
		t.Fatal(err)
	}
	perms, err := protocol.ParsePermissions([]string{
		"fs:read:~/.app/config", "fs:read:~/data", "fs:write:~/data/out", "fs:write:~/cache", "fs:read:/vigie-nowhere/at/all", "clipboard",
	})
	if err != nil {
		t.Fatal(err)
	}
	grants, err := ParseGrants(perms, home)
	if err != nil {
		t.Fatal(err)
	}
	m := start(t, Launcher{Grants: grants, Home: home})
	g := guestPath(home)
	m.want("GOGC=50;GOMEMLIMIT=201326592;VIGIE_PLUGIN=probe;HOME="+g, "env")

	// A granted file: that file, and no trace of its neighbours.
	m.want("conf", "read", g+"/.app/config")
	m.want("[]", "ls", g+"/.app")
	m.refused([]string{"read", g + "/.app/credentials"}, "no such file", "not found")
	m.refused([]string{"stat", g + "/.app/credentials"}, "no such file", "not found")
	m.refused([]string{"write", g + "/.app/config", "x"}, "read-only")
	m.refused([]string{"read", g + "/.kube/config"}, "no such file", "not found")
	m.refused([]string{"read", g + "/data/../.kube/config"}, "no such file", "not found", "not permitted")

	// A granted directory, read-only but for one subtree.
	m.want("aaa", "read", g+"/data/a.txt")
	m.want("3", "stat", g+"/data/a.txt")
	m.want("[a.txt dirlink link sub]", "ls", g+"/data")
	m.refused([]string{"write", g + "/data/a.txt", "x"}, "read-only")
	m.refused([]string{"write", g + "/data/new", "x"}, "read-only")
	m.refused([]string{"append", g + "/data/a.txt", "x"}, "read-only")
	m.refused([]string{"remove", g + "/data/a.txt"}, "read-only")
	m.refused([]string{"rename", g + "/data/a.txt", g + "/data/z"}, "read-only")
	m.refused([]string{"mkdir", g + "/data/d"}, "read-only")

	// Symbolic links do not lead out, and the module cannot make any.
	m.refused([]string{"read", g + "/data/link"}, "not permitted")
	m.refused([]string{"read", g + "/data/dirlink/secret"}, "not permitted")
	m.refused([]string{"symlink", outside, g + "/cache/out"}, "not implemented", "no such file")

	// Directories that do not exist yet can be created when writable.
	for _, dir := range []string{"/data/out", "/cache"} {
		d := g + dir
		m.want("ok", "mkdir", d)
		m.refused([]string{"symlink", outside, d + "/out"}, "not implemented")
		m.want("ok", "write", d+"/f", "one")
		m.want("ok", "append", d+"/f", "-two")
		m.want("one-two", "read", d+"/f")
		m.want("ok", "write", d+"/f", "3")
		m.want("3", "read", d+"/f")
		m.want("ok", "rename", d+"/f", d+"/g")
		m.want("[g]", "ls", d)
		m.want("ok", "remove", d+"/g")
		m.want("[]", "ls", d)
	}
	if b, err := os.ReadFile(filepath.Join(home, "data", "a.txt")); err != nil || string(b) != "aaa" {
		t.Errorf("a.txt = %q, %v", b, err)
	}
}

// A hook that waits must not stop the others: stdin is polled.
func TestConcurrentHooks(t *testing.T) {
	m := start(t, Launcher{})
	began := time.Now()
	var slow atomic.Int32
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if got, err := m.try(t.Context(), "sleep", "300ms"); err != nil || got != "slept" {
				t.Errorf("sleep = %q, %v", got, err)
			}
			slow.Add(1)
		})
	}
	m.want("1", "args")
	if n := slow.Load(); n != 0 {
		t.Errorf("a quick hook waited for %d slow ones", n)
	}
	wg.Wait()
	if d := time.Since(began); d > 1100*time.Millisecond {
		t.Errorf("4 concurrent 300ms hooks took %s", d)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := m.try(ctx, "sleep", "1m"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("cancelled hook: %v", err)
	}
}

func waitExit(t *testing.T, p host.Process) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- p.Wait() }()
	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("the module did not stop")
		return nil
	}
}

func TestLifetime(t *testing.T) {
	t.Run("clean exit", func(t *testing.T) {
		m := start(t, Launcher{})
		if err := m.conn.Call(t.Context(), protocol.MethodShutdown, nil, nil); err != nil {
			t.Fatal(err)
		}
		if err := m.conn.Notify(t.Context(), protocol.MethodExit, nil); err != nil {
			t.Fatal(err)
		}
		if err := waitExit(t, m.p); err != nil {
			t.Error(err)
		}
	})
	t.Run("exit status", func(t *testing.T) {
		m := start(t, Launcher{})
		if _, err := m.try(t.Context(), "exit"); err == nil {
			t.Error("the call succeeded")
		}
		if err := waitExit(t, m.p); err == nil || err.Error() != "exit status 3" {
			t.Errorf("Wait = %v", err)
		}
	})
	t.Run("kill an idle module", func(t *testing.T) {
		m := start(t, Launcher{})
		m.p.Kill()
		m.p.Kill()
		if err := waitExit(t, m.p); err == nil {
			t.Error("no error")
		}
	})
	t.Run("kill a busy loop", func(t *testing.T) {
		m := start(t, Launcher{})
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()
		if _, err := m.try(ctx, "spin"); err == nil {
			t.Error("the loop ended")
		}
		m.p.Kill()
		if err := waitExit(t, m.p); err == nil || err.Error() != "killed" {
			t.Errorf("Wait = %v", err)
		}
	})
	t.Run("memory limit", func(t *testing.T) {
		m := start(t, Launcher{MemoryLimit: 64 << 20})
		if out, err := m.try(t.Context(), "alloc"); err == nil {
			t.Errorf("allocated %s MiB", out)
		}
		if err := waitExit(t, m.p); err == nil {
			t.Error("no error")
		}
		_, _ = io.Copy(io.Discard, m.p.Stderr())
	})
}

func TestLaunchErrors(t *testing.T) {
	dir := t.TempDir()
	file := func(name string, content []byte) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, content, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	header := []byte("\x00asm\x01\x00\x00\x00")
	// (import "env" "f" (func)): one type, one import.
	imports := append(append([]byte{}, header...), 1, 4, 1, 0x60, 0, 0, 2, 9, 1, 3, 'e', 'n', 'v', 1, 'f', 0, 0)
	for _, tc := range []struct{ name, path, want string }{
		{"missing", filepath.Join(dir, "none.wasm"), "open module"},
		{"native", file("native", []byte("\x7fELF....")), "not a WebAssembly module"},
		{"empty", file("empty", nil), "not a WebAssembly module"},
		{"truncated", file("truncated", []byte("\x00asm\x01")), "compile module"},
		{"library", file("library", header), "no _start"},
		{"imports", file("imports", imports), "only WASI preview 1"},
	} {
		_, err := Launcher{Path: tc.path}.Launch(nil)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", tc.name, err, tc.want)
		}
	}
}
