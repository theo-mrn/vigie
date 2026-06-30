package logs

import (
	"fmt"
	"strings"
	"sync"
	"testing"

	"go.uber.org/goleak"
)

func TestMain(m *testing.M) {
	// Pooled API connections (integration tests) live in client-go's
	// process-wide transport cache; they are not stream goroutines.
	goleak.VerifyTestMain(m,
		goleak.IgnoreAnyFunction("golang.org/x/net/http2.(*ClientConn).readLoop"),
		goleak.IgnoreAnyFunction("net/http.(*persistConn).readLoop"),
		goleak.IgnoreAnyFunction("net/http.(*persistConn).writeLoop"),
	)
}

func texts(lines []Line) []string {
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = l.Text
	}
	return out
}

func appendN(r *Ring, from, to int) {
	for i := from; i <= to; i++ {
		r.Append(Line{Text: fmt.Sprint(i)})
	}
}

func TestRingSinceSemantics(t *testing.T) {
	r := NewRing(4, 0)
	if lines, last, dropped := r.Since(0); lines != nil || last != 0 || dropped {
		t.Fatalf("empty: %v %d %v", lines, last, dropped)
	}
	appendN(r, 1, 3)
	lines, last, dropped := r.Since(0)
	if got := strings.Join(texts(lines), ","); got != "1,2,3" || last != 3 || dropped {
		t.Fatalf("since 0 = %q %d %v", got, last, dropped)
	}
	if lines[0].Seq != 1 || lines[2].Seq != 3 {
		t.Fatalf("seqs = %d..%d", lines[0].Seq, lines[2].Seq)
	}
	if lines, last, dropped := r.Since(3); lines != nil || last != 3 || dropped {
		t.Fatalf("since newest: %v %d %v", lines, last, dropped)
	}
	if lines, last, _ := r.Since(99); lines != nil || last != 99 {
		t.Fatalf("since future: %v %d", lines, last)
	}
	// Wrap: 1..3 then 4..7 in a 4-line ring keeps 4..7.
	appendN(r, 4, 7)
	if r.Len() != 4 || r.Last() != 7 || r.Cap() != 4 {
		t.Fatalf("len=%d last=%d cap=%d", r.Len(), r.Last(), r.Cap())
	}
	lines, last, dropped = r.Since(2)
	if got := strings.Join(texts(lines), ","); got != "4,5,6,7" || last != 7 || !dropped {
		t.Fatalf("since 2 = %q %d %v", got, last, dropped)
	}
	lines, last, dropped = r.Since(3) // 4 is still there: nothing lost
	if got := strings.Join(texts(lines), ","); got != "4,5,6,7" || last != 7 || dropped {
		t.Fatalf("since 3 = %q %d %v", got, last, dropped)
	}
	lines, _, dropped = r.Since(5)
	if got := strings.Join(texts(lines), ","); got != "6,7" || dropped {
		t.Fatalf("since 5 = %q %v", got, dropped)
	}
	// Since returns a copy.
	lines[0].Text = "mutated"
	if again, _, _ := r.Since(5); again[0].Text != "6" {
		t.Fatal("Since must return a copy")
	}
}

func TestRingByteBudget(t *testing.T) {
	r := NewRing(100, 3*(lineOverhead+10))
	for i := range 10 {
		r.Append(Line{Text: fmt.Sprintf("%010d", i)})
	}
	if r.Len() != 3 {
		t.Fatalf("len = %d, want 3 (byte budget)", r.Len())
	}
	// A single line larger than the budget is still kept.
	r.Append(Line{Text: strings.Repeat("x", 10_000)})
	if r.Len() != 1 || r.Last() != 11 {
		t.Fatalf("len = %d last = %d", r.Len(), r.Last())
	}
	lines, _, dropped := r.Since(0)
	if len(lines) != 1 || lines[0].Seq != 11 || !dropped {
		t.Fatalf("since 0 = %d lines, dropped=%v", len(lines), dropped)
	}
}

func TestRingDefaults(t *testing.T) {
	if NewRing(0, 0).Cap() != DefaultBufferLines {
		t.Fatal("default capacity")
	}
}

func TestRingConcurrent(t *testing.T) {
	r := NewRing(64, 0)
	const writers, per = 4, 2000
	var wg sync.WaitGroup
	for w := range writers {
		wg.Go(func() {
			for i := range per {
				r.Append(Line{Text: fmt.Sprint(w, i)})
			}
		})
	}
	done := make(chan struct{})
	var readErr error
	go func() {
		defer close(done)
		var seq uint64
		for seq < writers*per {
			lines, last, _ := r.Since(seq)
			for i, l := range lines {
				if i > 0 && l.Seq != lines[i-1].Seq+1 {
					readErr = fmt.Errorf("non contiguous seqs %d then %d", lines[i-1].Seq, l.Seq)
					return
				}
				if l.Seq <= seq {
					readErr = fmt.Errorf("seq %d not after %d", l.Seq, seq)
					return
				}
			}
			seq = last
		}
	}()
	wg.Wait()
	<-done
	if readErr != nil {
		t.Fatal(readErr)
	}
	if r.Last() != writers*per {
		t.Fatalf("last = %d", r.Last())
	}
}

func BenchmarkRingAppend(b *testing.B) {
	r := NewRing(DefaultBufferLines, 0)
	l := Line{Pod: "api-7d4f9", Container: "api", Text: strings.Repeat("x", 120)}
	b.ReportAllocs()
	for b.Loop() {
		r.Append(l)
	}
}

func BenchmarkRingSince100(b *testing.B) {
	r := NewRing(DefaultBufferLines, 0)
	for range DefaultBufferLines {
		r.Append(Line{Text: strings.Repeat("x", 120)})
	}
	last := r.Last()
	b.ReportAllocs()
	for b.Loop() {
		r.Append(Line{Text: "y"})
		last++
		if lines, _, _ := r.Since(last - 100); len(lines) != 100 {
			b.Fatal(len(lines))
		}
	}
}

func BenchmarkRingSinceFull(b *testing.B) {
	r := NewRing(DefaultBufferLines, 0)
	for range DefaultBufferLines {
		r.Append(Line{Text: strings.Repeat("x", 120)})
	}
	b.ReportAllocs()
	for b.Loop() {
		if lines, _, _ := r.Since(0); len(lines) != DefaultBufferLines {
			b.Fatal(len(lines))
		}
	}
}
