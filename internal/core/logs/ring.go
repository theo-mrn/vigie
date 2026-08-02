package logs

import "sync"

// Buffer limits.
const (
	// DefaultBufferLines is the ring buffer size used when neither the request
	// nor the configuration sets one (config logs.bufferLines default).
	DefaultBufferLines = 10_000
	// DefaultBufferBytes bounds the text held by a ring buffer, whatever its
	// line count, so that a stream of very long lines stays bounded.
	DefaultBufferBytes = 64 << 20
)

// lineOverhead approximates the memory of a Line besides its text, for the
// byte budget.
const lineOverhead = 96

// Ring is a fixed-size buffer of log lines. Append assigns strictly
// increasing sequence numbers (starting at 1) and drops the oldest lines
// when the buffer is full (line count or byte budget); it never blocks on
// readers. The lines in the buffer always have contiguous sequence numbers.
// It is safe for concurrent use.
type Ring struct {
	mu       sync.Mutex
	buf      []Line
	head     int // index of the oldest line
	n        int // lines in the buffer
	next     uint64
	bytes    int
	maxBytes int
}

// NewRing returns a ring holding at most lines lines (<= 0 means
// DefaultBufferLines) and about maxBytes bytes of text (<= 0 means
// DefaultBufferBytes). The newest line is always kept.
func NewRing(lines, maxBytes int) *Ring {
	if lines <= 0 {
		lines = DefaultBufferLines
	}
	if maxBytes <= 0 {
		maxBytes = DefaultBufferBytes
	}
	return &Ring{buf: make([]Line, lines), next: 1, maxBytes: maxBytes}
}

// Cap returns the maximum number of lines.
func (r *Ring) Cap() int { return len(r.buf) }

// Len returns the number of lines currently held.
func (r *Ring) Len() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.n
}

// Last returns the sequence number of the newest line (0 when empty).
func (r *Ring) Last() uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.next - 1
}

// Append stores lines, assigning their Seq, and returns the Seq of the last
// one (or the current last Seq when lines is empty).
func (r *Ring) Append(lines ...Line) uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range lines {
		l := lines[i]
		l.Seq = r.next
		r.next++
		size := len(l.Text) + len(l.Pod) + len(l.Container) + lineOverhead
		if r.n == len(r.buf) {
			r.evictLocked()
		}
		r.buf[(r.head+r.n)%len(r.buf)] = l
		r.n++
		r.bytes += size
		for r.bytes > r.maxBytes && r.n > 1 {
			r.evictLocked()
		}
	}
	return r.next - 1
}

func (r *Ring) evictLocked() {
	old := &r.buf[r.head]
	r.bytes -= len(old.Text) + len(old.Pod) + len(old.Container) + lineOverhead
	*old = Line{} // release the strings
	r.head = (r.head + 1) % len(r.buf)
	r.n--
}

// Since returns a copy of the lines with Seq > seq still in the buffer and
// the highest Seq returned (seq when nothing is new). dropped reports that
// some lines after seq were overwritten before being read.
func (r *Ring) Since(seq uint64) (lines []Line, last uint64, dropped bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	newest := r.next - 1
	if seq >= newest {
		return nil, seq, false
	}
	first := r.next - uint64(r.n) //nolint:gosec // r.n is a non-negative line count
	if seq+1 < first {
		dropped = true
		seq = first - 1
	}
	count := int(newest - seq) //nolint:gosec // at most r.n
	if count == 0 {
		return nil, seq, dropped
	}
	out := make([]Line, count)
	start := (r.head + r.n - count) % len(r.buf)
	if end := start + count; end <= len(r.buf) {
		copy(out, r.buf[start:end])
	} else {
		k := copy(out, r.buf[start:])
		copy(out[k:], r.buf[:count-k])
	}
	return out, newest, dropped
}
