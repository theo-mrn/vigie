// Package cachetest makes the fake clients of client-go safe to use under
// the cache.
package cachetest

import (
	"sync"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/watch"
	k8stesting "k8s.io/client-go/testing"
)

// FakeClient is a typed or dynamic fake client.
type FakeClient interface {
	PrependWatchReactor(resource string, reaction k8stesting.WatchReactionFunc)
	Tracker() k8stesting.ObjectTracker
}

// CopyWatched makes the watches of c deliver copies, and returns c.
//
// An object written between the List and the Watch of an informer is
// delivered by the fake client as the very one it stores, while the cache
// modifies what it receives (an API server hands over freshly decoded
// objects): a data race with every later read through the client.
func CopyWatched[C FakeClient](c C) C {
	c.PrependWatchReactor("*", func(a k8stesting.Action) (bool, watch.Interface, error) {
		var opts metav1.ListOptions
		if w, ok := a.(k8stesting.WatchActionImpl); ok {
			opts = w.ListOptions
		}
		w, err := c.Tracker().Watch(a.GetResource(), a.GetNamespace(), opts)
		if err != nil {
			return true, nil, err
		}
		return true, copyEvents(w), nil
	})
	return c
}

type copier struct {
	in   watch.Interface
	out  chan watch.Event
	done chan struct{}
	stop sync.Once
}

func copyEvents(in watch.Interface) *copier {
	w := &copier{in: in, out: make(chan watch.Event), done: make(chan struct{})}
	go func() {
		defer close(w.out)
		for e := range in.ResultChan() {
			if e.Object != nil {
				e.Object = e.Object.DeepCopyObject()
			}
			select {
			case w.out <- e:
			case <-w.done:
				return
			}
		}
	}()
	return w
}

func (w *copier) ResultChan() <-chan watch.Event { return w.out }

func (w *copier) Stop() {
	w.stop.Do(func() {
		close(w.done)
		w.in.Stop()
	})
}
