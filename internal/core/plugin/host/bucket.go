package host

import (
	"sync"
	"time"
)

// bucket is a token bucket (protocol §14: host API and ui/notify rates,
// stderr bytes). It is safe for concurrent use.
type bucket struct {
	mu     sync.Mutex
	rate   float64 // tokens per second
	burst  float64
	tokens float64
	last   time.Time
	now    func() time.Time
}

func newBucket(perSecond float64, burst int, now func() time.Time) *bucket {
	if now == nil {
		now = time.Now
	}
	if burst < 1 {
		burst = 1
	}
	return &bucket{rate: perSecond, burst: float64(burst), tokens: float64(burst), last: now(), now: now}
}

// take consumes n tokens. When not enough are available it consumes
// nothing and returns how long to wait before retrying.
func (b *bucket) take(n float64) (ok bool, retryAfter time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	if el := now.Sub(b.last).Seconds(); el > 0 {
		b.tokens = min(b.burst, b.tokens+el*b.rate)
	}
	b.last = now
	if b.tokens >= n {
		b.tokens -= n
		return true, 0
	}
	if b.rate <= 0 {
		return false, time.Second
	}
	wait := time.Duration((n - b.tokens) / b.rate * float64(time.Second))
	return false, max(wait, time.Millisecond)
}
