// Package logging sends every internal log to a file.
//
// Nothing may ever be written to stdout/stderr while the TUI runs: it would
// corrupt the screen. That includes klog, used by client-go, which is
// redirected to the same file (ARCHITECTURE.md §11).
package logging

import (
	"flag"
	"fmt"
	"io"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/adrg/xdg"
	"k8s.io/klog/v2"
)

// DefaultPath returns $XDG_STATE_HOME/vigie/vigie.log.
func DefaultPath() string { return filepath.Join(xdg.StateHome, "vigie", "vigie.log") }

// Options configures Setup.
type Options struct {
	Path  string // log file; "" = DefaultPath()
	Level slog.Level
}

// Setup opens the log file, installs it as the default slog logger, and
// redirects klog and the standard log package to it. The returned closer
// must be called on exit.
func Setup(opts Options) (io.Closer, error) {
	path := opts.Path
	if path == "" {
		path = DefaultPath()
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create log directory: %w", err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open log file: %w", err)
	}
	logger := slog.New(slog.NewTextHandler(f, &slog.HandlerOptions{Level: opts.Level}))
	slog.SetDefault(logger)
	log.SetOutput(f)
	redirectKlog(f)
	return f, nil
}

// Discard silences every logger (tests, or when the log file cannot be opened).
func Discard() {
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	log.SetOutput(io.Discard)
	redirectKlog(io.Discard)
}

func redirectKlog(w io.Writer) {
	fs := flag.NewFlagSet("klog", flag.ContinueOnError)
	klog.InitFlags(fs)
	_ = fs.Set("logtostderr", "false")
	_ = fs.Set("alsologtostderr", "false")
	_ = fs.Set("stderrthreshold", "FATAL")
	_ = fs.Set("one_output", "true")
	_ = fs.Set("skip_headers", "true")
	klog.SetOutput(w)
	klog.LogToStderr(false)
}

// ParseLevel parses "debug", "info", "warn" or "error".
func ParseLevel(s string) (slog.Level, error) {
	var l slog.Level
	if err := l.UnmarshalText([]byte(strings.ToUpper(s))); err != nil {
		return slog.LevelInfo, fmt.Errorf("invalid log level %q: %w", s, err)
	}
	return l, nil
}
