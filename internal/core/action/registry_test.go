package action

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/theo-mrn/vigie/internal/core/resource"
)

// fakeAction is a configurable Action for tests.
type fakeAction struct {
	desc  Descriptor
	kinds []string // kind IDs it applies to; empty = all

	previewFn func(ctx context.Context, t Target) (Preview, error)
	runFn     func(ctx context.Context, t Target) (Result, error)

	previews atomic.Int32
	runs     atomic.Int32
	mu       sync.Mutex
	lastRun  Target
}

func (f *fakeAction) Descriptor() Descriptor { return f.desc }

func (f *fakeAction) Applies(k resource.Kind) bool {
	return len(f.kinds) == 0 || slices.Contains(f.kinds, k.ID())
}

func (f *fakeAction) Preview(ctx context.Context, t Target) (Preview, error) {
	f.previews.Add(1)
	if f.previewFn != nil {
		return f.previewFn(ctx, t)
	}
	return Preview{Summary: fmt.Sprintf("%s %d object(s)", f.desc.ID, len(t.Refs))}, nil
}

func (f *fakeAction) Run(ctx context.Context, t Target) (Result, error) {
	f.runs.Add(1)
	f.mu.Lock()
	f.lastRun = t
	f.mu.Unlock()
	if f.runFn != nil {
		return f.runFn(ctx, t)
	}
	return Result{Message: "done"}, nil
}

func (f *fakeAction) lastTarget() Target {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastRun
}

func ids(as []Action) []string {
	out := make([]string, len(as))
	for i, a := range as {
		out[i] = a.Descriptor().ID
	}
	return out
}

func TestRegistry(t *testing.T) {
	r := NewRegistry()
	for _, a := range []*fakeAction{
		{desc: Descriptor{ID: "pod.delete"}, kinds: []string{"pods"}},
		{desc: Descriptor{ID: "copy.name"}},
		{desc: Descriptor{ID: "deploy.scale"}, kinds: []string{"deployments.apps"}},
		{desc: Descriptor{ID: "pod.logs"}, kinds: []string{"pods"}},
	} {
		if err := r.Register(a); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.Register(&fakeAction{desc: Descriptor{ID: "copy.name"}}); !errors.Is(err, ErrDuplicateAction) {
		t.Fatalf("duplicate: %v", err)
	}
	if err := r.Register(nil); !errors.Is(err, ErrInvalidAction) {
		t.Fatalf("nil: %v", err)
	}
	if err := r.Register(&fakeAction{}); !errors.Is(err, ErrInvalidAction) {
		t.Fatalf("empty id: %v", err)
	}

	tests := []struct {
		kind resource.Kind
		want []string
	}{
		{resource.Pods, []string{"pod.delete", "copy.name", "pod.logs"}},
		{resource.Deployments, []string{"copy.name", "deploy.scale"}},
		{resource.Nodes, []string{"copy.name"}},
	}
	for _, tt := range tests {
		if got := ids(r.For(tt.kind)); !slices.Equal(got, tt.want) {
			t.Errorf("For(%s) = %v, want %v", tt.kind.ID(), got, tt.want)
		}
	}
	if a, ok := r.Get("deploy.scale"); !ok || a.Descriptor().ID != "deploy.scale" {
		t.Fatal("Get")
	}
	if _, ok := r.Get("nope"); ok {
		t.Fatal("Get unknown")
	}

	r.Unregister("copy.name")
	r.Unregister("never-registered")
	if got := ids(r.For(resource.Pods)); !slices.Equal(got, []string{"pod.delete", "pod.logs"}) {
		t.Fatalf("after Unregister: %v", got)
	}
	// The ID is free again and goes to the end.
	if err := r.Register(&fakeAction{desc: Descriptor{ID: "copy.name"}}); err != nil {
		t.Fatal(err)
	}
	if got := ids(r.For(resource.Pods)); !slices.Equal(got, []string{"pod.delete", "pod.logs", "copy.name"}) {
		t.Fatalf("after re-Register: %v", got)
	}
}

func TestRegistryConcurrent(t *testing.T) {
	r := NewRegistry()
	var wg sync.WaitGroup
	for w := range 8 {
		wg.Go(func() {
			for i := range 100 {
				id := fmt.Sprintf("a.%d.%d", w, i)
				if err := r.Register(&fakeAction{desc: Descriptor{ID: id}}); err != nil {
					t.Error(err)
					return
				}
				_ = r.For(resource.Pods)
				if _, ok := r.Get(id); !ok {
					t.Error("missing", id)
				}
				if i%2 == 0 {
					r.Unregister(id)
				}
			}
		})
	}
	wg.Wait()
	if got := len(r.For(resource.Pods)); got != 8*50 {
		t.Fatalf("got %d actions, want %d", got, 8*50)
	}
}
