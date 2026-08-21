package host

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

// Stderr limits (protocol §2.1, §14).
const (
	// StderrBytesPerSecond is the stderr volume logged per plugin; the
	// excess is dropped (and counted).
	StderrBytesPerSecond = 64 << 10
	// StderrMaxLine truncates longer stderr lines.
	StderrMaxLine = 4 << 10
	// DefaultLogLines is the number of stderr lines kept for PluginLogs.
	DefaultLogLines = 500
)

// logCapture reads a plugin's stderr: each line goes to slog with the
// plugin name, sanitized and truncated, within a byte budget, and the last
// lines are kept in a ring for the Plugins view. It outlives restarts.
type logCapture struct {
	name   string
	log    *slog.Logger
	bucket *bucket

	mu      sync.Mutex
	ring    []string
	next    int
	full    bool
	dropped int64
}

func newLogCapture(name string, log *slog.Logger, lines int) *logCapture {
	if lines <= 0 {
		lines = DefaultLogLines
	}
	return &logCapture{
		name: name, log: log,
		bucket: newBucket(StderrBytesPerSecond, StderrBytesPerSecond, nil),
		ring:   make([]string, lines),
	}
}

// consume reads r until it ends.
func (c *logCapture) consume(r io.Reader) {
	br := bufio.NewReaderSize(r, StderrMaxLine)
	for {
		line, err := br.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			// Overlong line: keep the first StderrMaxLine bytes, skip the rest.
			c.line(line, true)
			for errors.Is(err, bufio.ErrBufferFull) {
				_, err = br.ReadSlice('\n')
			}
			if err != nil {
				c.flushDropped()
				return
			}
			continue
		}
		if len(line) > 0 {
			c.line(line, false)
		}
		if err != nil {
			c.flushDropped()
			return
		}
	}
}

func (c *logCapture) line(b []byte, truncated bool) {
	if ok, _ := c.bucket.take(float64(len(b))); !ok {
		c.mu.Lock()
		c.dropped++
		c.mu.Unlock()
		return
	}
	c.flushDropped()
	s := protocol.SanitizeLine(strings.TrimRight(string(b), "\r\n"), StderrMaxLine)
	if truncated {
		s += " …(truncated)"
	}
	if s == "" {
		return
	}
	c.add(s)
	level, msg := parseRecord(s)
	c.log.Log(context.Background(), level, "plugin: "+msg, "plugin", c.name)
}

func (c *logCapture) flushDropped() {
	c.mu.Lock()
	n := c.dropped
	c.dropped = 0
	c.mu.Unlock()
	if n > 0 {
		msg := "stderr rate limit: lines dropped"
		c.add(msg)
		c.log.Warn("plugin: "+msg, "plugin", c.name, "dropped", n)
	}
}

// note records a host-side message in the ring (crash, restart…).
func (c *logCapture) note(msg string) {
	c.add("[vigie " + time.Now().Format(time.TimeOnly) + "] " + msg)
}

func (c *logCapture) add(s string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ring[c.next] = s
	c.next = (c.next + 1) % len(c.ring)
	if c.next == 0 {
		c.full = true
	}
}

// lines returns the last n lines, oldest first.
func (c *logCapture) lines(n int) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var all []string
	if c.full {
		all = append(all, c.ring[c.next:]...)
	}
	all = append(all, c.ring[:c.next]...)
	if n > 0 && len(all) > n {
		all = all[len(all)-n:]
	}
	return all
}

// parseRecord extracts the level and message of a JSON log record written
// by the Go SDK; other lines are logged at Info as they are.
func parseRecord(s string) (slog.Level, string) {
	if !strings.HasPrefix(s, "{") {
		return slog.LevelInfo, s
	}
	var rec struct {
		Level string `json:"level"`
		Msg   string `json:"msg"`
	}
	if err := json.Unmarshal([]byte(s), &rec); err != nil || rec.Msg == "" {
		return slog.LevelInfo, s
	}
	var l slog.Level
	if err := l.UnmarshalText([]byte(rec.Level)); err != nil {
		l = slog.LevelInfo
	}
	return l, protocol.SanitizeLine(rec.Msg, StderrMaxLine)
}
