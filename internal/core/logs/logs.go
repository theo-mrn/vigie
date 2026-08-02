// Package logs streams container logs from one or several pods, merged into
// a per-stream ring buffer (ARCHITECTURE.md §5.6).
package logs

import (
	"time"

	"github.com/theo-mrn/vigie/internal/core/resource"
)

// DefaultTailLines is the number of past lines fetched per container.
const DefaultTailLines = 200

// Request selects what to stream.
type Request struct {
	// Targets are pods ("pods"), containers ("containers", Name "<pod>/<container>")
	// or workloads (deployments, statefulsets, daemonsets, replicasets, jobs,
	// services): a workload streams every pod it selects and follows pods
	// created later (automatic reconnection when a pod is recreated).
	Targets []resource.Ref
	// Container restricts pod targets to one container ("" = every container).
	Container string
	// Previous streams the previous (crashed) instance of the containers.
	Previous bool
	// TailLines is the number of past lines per container (0 = DefaultTailLines,
	// negative = all).
	TailLines int64
	// Since limits past lines to this duration (0 = no limit).
	Since time.Duration
	// BufferLines is the ring buffer size (0 = config logs.bufferLines).
	BufferLines int
}

// Line is one log line.
type Line struct {
	Seq       uint64    // strictly increasing within a stream
	Time      time.Time // from the API server timestamps (zero if unknown)
	Pod       string
	Container string
	// Source is a stable small index of the (pod, container) pair, for
	// colored prefixes.
	Source int
	Text   string
	// System marks messages from Vigie itself ("pod api-x2 deleted, waiting
	// for a new pod…"), not from the container.
	System bool
}

// SourceState is the state of one (pod, container) stream.
type SourceState int

const (
	SourceConnecting SourceState = iota
	SourceStreaming
	SourceEnded // container terminated or pod deleted
	SourceError
)

// Source describes one (pod, container) stream.
type Source struct {
	Index     int
	Namespace string
	Pod       string
	Container string
	State     SourceState
	Err       string
}

// Stream is a running log stream. It never blocks its producers: the ring
// buffer drops the oldest lines when full.
type Stream interface {
	// Notify signals (coalesced, 1-slot) that new lines or source states are
	// available. It is closed when the stream is closed.
	Notify() <-chan struct{}
	// Since returns the lines with Seq > seq still in the buffer, and the
	// highest Seq returned (or seq when nothing is new). dropped reports that
	// lines after seq were overwritten before being read.
	Since(seq uint64) (lines []Line, last uint64, dropped bool)
	// Sources lists the (pod, container) streams and their state.
	Sources() []Source
	// Close stops every underlying request. Safe to call several times.
	Close()
}
