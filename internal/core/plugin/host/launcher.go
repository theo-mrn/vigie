package host

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
)

// Process is a running plugin: its protocol stream (the plugin's stdout to
// read, its stdin to write), its stderr, and its lifetime.
type Process interface {
	// Stream is the protocol stream. Closing it closes both directions.
	Stream() io.ReadWriteCloser
	// Stderr is the plugin's log stream, read until it ends (nil: none).
	Stderr() io.Reader
	// Wait blocks until the process has exited. It may be called several
	// times and from several goroutines.
	Wait() error
	// Kill stops the process forcibly. It is idempotent.
	Kill()
}

// Launcher starts plugin processes.
type Launcher interface {
	Launch(env []string) (Process, error)
}

// ExecLauncher starts a native plugin executable (tier T2): no arguments,
// working directory = the plugin directory, the given (filtered)
// environment, stdin/stdout = protocol, stderr = logs.
type ExecLauncher struct {
	// Path is the absolute path of the entrypoint.
	Path string
	// Dir is the working directory (the plugin's installation directory).
	Dir string
}

// Launch implements Launcher.
func (l ExecLauncher) Launch(env []string) (Process, error) {
	if l.Path == "" {
		return nil, errors.New("plugin has no entrypoint for this platform")
	}
	var closers []io.Closer
	closeAll := func() {
		for _, c := range closers {
			_ = c.Close()
		}
	}
	pipe := func() (*os.File, *os.File, error) {
		r, w, err := os.Pipe()
		if err == nil {
			closers = append(closers, r, w)
		}
		return r, w, err
	}
	inR, inW, err := pipe()
	if err != nil {
		return nil, fmt.Errorf("stdin pipe: %w", err)
	}
	outR, outW, err := pipe()
	if err != nil {
		closeAll()
		return nil, fmt.Errorf("stdout pipe: %w", err)
	}
	errR, errW, err := pipe()
	if err != nil {
		closeAll()
		return nil, fmt.Errorf("stderr pipe: %w", err)
	}
	// The path comes from an installed, consented plugin; no shell is involved.
	cmd := exec.Command(l.Path) //nolint:gosec // G204: entrypoint of a granted plugin, argv only
	cmd.Dir = l.Dir
	cmd.Env = env
	cmd.Stdin, cmd.Stdout, cmd.Stderr = inR, outW, errW
	setProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		closeAll()
		return nil, fmt.Errorf("start %s: %w", l.Path, err)
	}
	// The child holds its ends; the parent keeps only its own.
	_ = inR.Close()
	_ = outW.Close()
	_ = errW.Close()
	p := &execProcess{cmd: cmd, stream: &pipeStream{r: outR, w: inW}, stderr: errR, done: make(chan struct{})}
	go func() {
		p.err = cmd.Wait()
		_ = errR.Close()
		close(p.done)
	}()
	return p, nil
}

type execProcess struct {
	cmd    *exec.Cmd
	stream *pipeStream
	stderr *os.File
	done   chan struct{}
	err    error
}

func (p *execProcess) Stream() io.ReadWriteCloser { return p.stream }
func (p *execProcess) Stderr() io.Reader          { return p.stderr }

func (p *execProcess) Wait() error {
	<-p.done
	return p.err
}

func (p *execProcess) Kill() {
	select {
	case <-p.done:
		return
	default:
	}
	killProcess(p.cmd)
}

// pipeStream joins the plugin's stdout (read) and stdin (write).
type pipeStream struct {
	r    io.ReadCloser
	w    io.WriteCloser
	once sync.Once
}

func (s *pipeStream) Read(b []byte) (int, error)  { return s.r.Read(b) }
func (s *pipeStream) Write(b []byte) (int, error) { return s.w.Write(b) }
func (s *pipeStream) Close() error {
	s.once.Do(func() {
		_ = s.w.Close()
		_ = s.r.Close()
	})
	return nil
}

// ServeFunc serves a plugin in-process on rwc until it ends or ctx is
// cancelled; logs go to stderr (never to the real stderr: it would corrupt
// the terminal). pkg/sdk's Plugin.ServeConn fits, with a logger writing to
// stderr.
type ServeFunc func(ctx context.Context, rwc io.ReadWriteCloser, stderr io.Writer) error

// InProcessLauncher runs a plugin built with pkg/sdk inside Vigie, over an
// in-memory pipe that carries the very same protocol (dogfooding,
// ARCHITECTURE.md §9.1). A panic in the plugin is contained and reported
// as a crash.
type InProcessLauncher struct {
	Serve ServeFunc
}

// Launch implements Launcher. The environment is ignored.
func (l InProcessLauncher) Launch(_ []string) (Process, error) {
	if l.Serve == nil {
		return nil, errors.New("in-process plugin without a Serve function")
	}
	hostR, pluginW := io.Pipe()
	pluginR, hostW := io.Pipe()
	errR, errW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	p := &inProcess{
		stream: &pipeStream{r: hostR, w: hostW},
		stderr: errR,
		cancel: cancel,
		done:   make(chan struct{}),
	}
	pluginSide := &pipeStream{r: pluginR, w: pluginW}
	p.closePlugin = func() {
		_ = pluginSide.Close()
		_ = errW.Close()
	}
	go func() {
		defer close(p.done)
		defer p.closePlugin()
		defer func() {
			if r := recover(); r != nil {
				p.err = fmt.Errorf("plugin panicked: %v", r)
			}
		}()
		p.err = l.Serve(ctx, pluginSide, errW)
	}()
	return p, nil
}

type inProcess struct {
	stream      *pipeStream
	stderr      io.Reader
	cancel      context.CancelFunc
	closePlugin func()
	done        chan struct{}
	err         error
}

func (p *inProcess) Stream() io.ReadWriteCloser { return p.stream }
func (p *inProcess) Stderr() io.Reader          { return p.stderr }

func (p *inProcess) Wait() error {
	<-p.done
	return p.err
}

func (p *inProcess) Kill() {
	p.cancel()
	p.closePlugin()
}

// Environment variables passed to plugins (protocol §2.1).
const (
	EnvPlugin   = "VIGIE_PLUGIN"
	EnvLogLevel = "VIGIE_PLUGIN_LOG_LEVEL"
	EnvVersion  = "VIGIE_VERSION"
	envKube     = "KUBECONFIG"
)

// envAllowed are the only variables a plugin inherits (protocol §2.1):
// never KUBECONFIG, cloud credentials or tokens.
var envAllowed = map[string]bool{
	"PATH": true, "HOME": true, "USER": true, "LANG": true, "TZ": true, "TMPDIR": true,
}

// envAllowedWindows are needed for any process to start on Windows.
var envAllowedWindows = map[string]bool{
	"SYSTEMROOT": true, "SYSTEMDRIVE": true, "COMSPEC": true, "PATHEXT": true,
	"TEMP": true, "TMP": true, "USERPROFILE": true, "APPDATA": true, "LOCALAPPDATA": true, "WINDIR": true,
}

// EnvOptions configures FilterEnv.
type EnvOptions struct {
	Plugin       string
	VigieVersion string
	LogLevel     string // debug | info | warn | error ("" = info)
	// Kubeconfig, when non-empty, is passed as KUBECONFIG: only for plugins
	// granted the dangerous "kubeconfig" permission.
	Kubeconfig string
}

// FilterEnv returns the environment of a plugin process: the allowlisted
// variables of environ (PATH, HOME, USER, LANG, LC_*, TZ, TMPDIR, XDG_*),
// the VIGIE_* variables, and KUBECONFIG only when opts.Kubeconfig is set.
func FilterEnv(environ []string, opts EnvOptions) []string {
	out := make([]string, 0, 16)
	for _, kv := range environ {
		name, _, ok := strings.Cut(kv, "=")
		if !ok || name == "" {
			continue
		}
		upper := strings.ToUpper(name)
		switch {
		case envAllowed[name], strings.HasPrefix(name, "LC_"), strings.HasPrefix(name, "XDG_"):
		case runtime.GOOS == "windows" && envAllowedWindows[upper]:
		default:
			continue
		}
		out = append(out, kv)
	}
	level := opts.LogLevel
	if level == "" {
		level = "info"
	}
	out = append(out, EnvPlugin+"="+opts.Plugin, EnvLogLevel+"="+level, EnvVersion+"="+opts.VigieVersion)
	if opts.Kubeconfig != "" {
		out = append(out, envKube+"="+opts.Kubeconfig)
	}
	return out
}
