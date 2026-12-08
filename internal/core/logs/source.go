package logs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// errClass tells how a failed log request is retried.
type errClass int

const (
	// errTransient: network or server trouble, retried a bounded number of times.
	errTransient errClass = iota
	// errWaiting: the container is not running yet, retried until it is.
	errWaiting
	// errPermanent: forbidden, container or previous instance not found…
	errPermanent
)

// waitingMarkers are the kubelet messages of a container that will start.
var waitingMarkers = []string{"is waiting to start", "PodInitializing", "ContainerCreating", "is not available"}

func classify(err error) errClass {
	switch {
	case apierrors.IsForbidden(err), apierrors.IsUnauthorized(err), apierrors.IsNotFound(err),
		apierrors.IsMethodNotSupported(err), apierrors.IsInvalid(err):
		return errPermanent
	case apierrors.IsBadRequest(err):
		msg := err.Error()
		for _, m := range waitingMarkers {
			if strings.Contains(msg, m) {
				return errWaiting
			}
		}
		return errPermanent // previous terminated container not found, unknown container…
	default:
		return errTransient
	}
}

// containerDone reports whether a container has terminated for good (it
// will not be restarted), from the pod status in the cache.
func containerDone(pod *corev1.Pod, container string) bool {
	if pod == nil {
		return false
	}
	if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
		return true
	}
	for i := range pod.Status.EphemeralContainerStatuses {
		if st := &pod.Status.EphemeralContainerStatuses[i]; st.Name == container {
			return st.State.Terminated != nil
		}
	}
	for i := range pod.Status.InitContainerStatuses {
		st := &pod.Status.InitContainerStatuses[i]
		if st.Name != container {
			continue
		}
		for j := range pod.Spec.InitContainers {
			c := &pod.Spec.InitContainers[j]
			if c.Name == container && c.RestartPolicy != nil && *c.RestartPolicy == corev1.ContainerRestartPolicyAlways {
				return false // sidecar: restarted like a regular container
			}
		}
		return st.State.Terminated != nil && st.State.Terminated.ExitCode == 0
	}
	for i := range pod.Status.ContainerStatuses {
		st := &pod.Status.ContainerStatuses[i]
		if st.Name != container || st.State.Terminated == nil {
			continue
		}
		switch pod.Spec.RestartPolicy {
		case corev1.RestartPolicyNever:
			return true
		case corev1.RestartPolicyOnFailure:
			return st.State.Terminated.ExitCode == 0
		}
	}
	return false
}

// kubeletNoLogPrefix starts the body the kubelet sends (with status 200)
// instead of a log when the container's log file no longer exists.
const kubeletNoLogPrefix = "unable to retrieve container logs for "

// errLogGone: the kubelet has no log file for the container (yet).
var errLogGone = errors.New("container log not available")

// stream runs one (pod, container) source until it ends or ctx is done:
// connect, read lines, reconnect after EOF (container restart, API server
// timeout) from the last line time so that no line is duplicated.
func (s *Streamer) stream(ctx context.Context, r *run, first *corev1.PodLogOptions) {
	bo := s.opts.Backoff
	delay := bo.Initial
	failures := 0
	opts := first
	var last time.Time // time of the newest line received
	for {
		s.setState(r.idx, r.id, SourceConnecting, "")
		rc, err := s.opts.Opener.OpenLogs(ctx, r.key.ns, r.key.pod, opts)
		if ctx.Err() != nil {
			if rc != nil {
				_ = rc.Close()
			}
			return
		}
		if err != nil {
			switch classify(err) {
			case errPermanent:
				s.fail(r, err)
				return
			case errWaiting:
				s.setState(r.idx, r.id, SourceConnecting, waitingReason(err))
				if !s.wait(ctx, r, delay) {
					return
				}
				delay = min(delay*2, bo.Max)
			case errTransient:
				failures++
				if failures >= bo.Attempts {
					s.fail(r, fmt.Errorf("giving up after %d attempts: %w", failures, err))
					return
				}
				if failures == 1 {
					s.systemf(r.key, r.idx, "%s/%s: %v, retrying…", r.key.pod, r.key.container, err)
				}
				s.setState(r.idx, r.id, SourceConnecting, err.Error())
				if !s.wait(ctx, r, delay) {
					return
				}
				delay = min(delay*2, bo.Max)
			}
			continue
		}

		s.setState(r.idx, r.id, SourceStreaming, "")
		n, readErr := s.consume(ctx, r, rc, &last)
		_ = rc.Close()
		if ctx.Err() != nil {
			return
		}
		if n > 0 {
			failures, delay = 0, bo.Initial
		}
		if s.opts.Previous {
			if errors.Is(readErr, errLogGone) {
				// The kubelet dropped the previous instance's file (it
				// does while the container restarts): retry, bounded.
				failures++
				if failures >= bo.Attempts {
					s.fail(r, fmt.Errorf("giving up after %d attempts: %w", failures, readErr))
					return
				}
				if failures == 1 {
					s.systemf(r.key, r.idx, "%s/%s: previous log not available yet, retrying…", r.key.pod, r.key.container)
				}
				s.setState(r.idx, r.id, SourceConnecting, readErr.Error())
				if !s.wait(ctx, r, delay) {
					return
				}
				delay = min(delay*2, bo.Max)
				// The container may have restarted or stopped meanwhile.
				if p := r.pod.Load(); p != nil {
					opts = s.firstOptions(p, r.key.container)
				}
				continue
			}
			s.setState(r.idx, r.id, SourceEnded, "")
			return // the previous instance's log is finite
		}
		switch {
		case readErr != nil:
			failures++
			if failures >= bo.Attempts {
				s.fail(r, fmt.Errorf("giving up after %d attempts: %w", failures, readErr))
				return
			}
			s.systemf(r.key, r.idx, "%s/%s: stream interrupted (%v), reconnecting…", r.key.pod, r.key.container, readErr)
		case containerDone(r.pod.Load(), r.key.container):
			s.setState(r.idx, r.id, SourceEnded, "container terminated")
			s.systemf(r.key, r.idx, "%s/%s: container terminated", r.key.pod, r.key.container)
			return
		case n == 0:
			delay = min(delay*2, bo.Max) // nothing new: back off
		}
		if !last.IsZero() {
			opts = &corev1.PodLogOptions{
				Container: first.Container, Follow: true, Timestamps: true,
				SinceTime: &metav1.Time{Time: last},
			}
		}
		if !s.wait(ctx, r, delay) {
			return
		}
	}
}

// waitingReason shortens a "waiting to start" error for Source.Err.
func waitingReason(err error) string {
	var st apierrors.APIStatus
	if errors.As(err, &st) {
		if msg := st.Status().Message; msg != "" {
			return msg
		}
	}
	return err.Error()
}

// fail marks a source in error and says so in the stream.
func (s *Streamer) fail(r *run, err error) {
	msg := waitingReason(err)
	if s.setState(r.idx, r.id, SourceError, msg) {
		s.systemf(r.key, r.idx, "%s/%s: %s", r.key.pod, r.key.container, msg)
	}
}

// wait sleeps for d, or until the pod changes; it returns false when ctx is done.
func (s *Streamer) wait(ctx context.Context, r *run, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-r.kick:
		return true
	case <-t.C:
		return true
	}
}

// consume reads lines from rc into the ring buffer until EOF (nil error),
// a read error, or ctx cancellation. last is the time of the newest line:
// lines not newer than its value on entry are duplicates of a previous
// connection and are skipped. It returns the number of lines appended.
func (s *Streamer) consume(ctx context.Context, r *run, rc io.ReadCloser, last *time.Time) (int, error) {
	stop := context.AfterFunc(ctx, func() { _ = rc.Close() })
	defer stop()
	cutoff := *last
	lr := newLineReader(rc, s.opts.MaxLineBytes+timestampMaxLen)
	n := 0
	for {
		raw, discarded, err := lr.next()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return n, nil
			}
			return n, fmt.Errorf("read: %w", err)
		}
		t, text := SplitTimestamp(raw)
		if n == 0 && t.IsZero() && strings.HasPrefix(string(text), kubeletNoLogPrefix) {
			// Not a log line: the kubelet answers 200 with this text when
			// the container's log file is gone.
			return 0, fmt.Errorf("%w: %s", errLogGone, strings.TrimSpace(string(text)))
		}
		if !t.IsZero() {
			if !cutoff.IsZero() && !t.After(cutoff) {
				continue
			}
			if t.After(*last) {
				*last = t
			}
		}
		s.appendLines(Line{
			Time: t, Pod: r.key.pod, Container: r.key.container, Source: r.idx,
			Text: cleanText(text, discarded, s.opts.MaxLineBytes),
		})
		n++
	}
}
