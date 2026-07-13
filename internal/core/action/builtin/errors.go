package builtin

import (
	"context"
	"errors"
	"fmt"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	streamhttp "k8s.io/streaming/pkg/httpstream"
)

// userError is an error whose text is written for the user; the original
// error stays reachable with errors.Is/As.
type userError struct {
	msg   string
	cause error
}

func (e *userError) Error() string { return e.msg }
func (e *userError) Unwrap() error { return e.cause }

// op describes an API operation for error messages: "delete pods in payments".
type op struct {
	verb      string // delete, patch, get, create…
	resource  string // pods, deployments.apps
	namespace string // "" for cluster-scoped
	name      string // object name, if any
}

func (o op) scope() string {
	if o.namespace == "" {
		return "cluster-wide"
	}
	return "in " + o.namespace
}

func (o op) object() string {
	if o.name == "" {
		return o.resource
	}
	if o.namespace == "" {
		return o.resource + " " + o.name
	}
	return o.resource + " " + o.namespace + "/" + o.name
}

// friendly turns an API error into user-facing text:
//
//	forbidden: you cannot delete pods in payments
//	pods payments/api-1 not found (deleted meanwhile?)
func friendly(err error, o op) error {
	if err == nil {
		return nil
	}
	var ue *userError
	if errors.As(err, &ue) {
		return err
	}
	var msg string
	switch {
	case apierrors.IsForbidden(err):
		msg = fmt.Sprintf("forbidden: you cannot %s %s %s", o.verb, o.resource, o.scope())
	case apierrors.IsUnauthorized(err):
		msg = "unauthorized: your credentials were rejected (expired token?)"
	case apierrors.IsNotFound(err):
		msg = fmt.Sprintf("%s not found (deleted meanwhile?)", o.object())
	case isFieldConflict(err):
		msg = fmt.Sprintf("conflict: %s", conflictText(err))
	case apierrors.IsConflict(err):
		msg = fmt.Sprintf("%s was modified meanwhile: nothing was changed, try again", o.object())
	case apierrors.IsInvalid(err):
		msg = fmt.Sprintf("invalid %s: %s", o.object(), invalidText(err))
	case apierrors.IsTooManyRequests(err):
		msg = fmt.Sprintf("%s refused for now (too many requests or disruption budget): %s", o.object(), apiMessage(err))
	case apierrors.IsMethodNotSupported(err):
		msg = fmt.Sprintf("the API server does not support %s on %s", o.verb, o.resource)
	case errors.Is(err, context.DeadlineExceeded) || apierrors.IsTimeout(err) || apierrors.IsServerTimeout(err):
		msg = fmt.Sprintf("timed out: %s %s", o.verb, o.object())
	case errors.Is(err, context.Canceled):
		msg = fmt.Sprintf("cancelled: %s %s", o.verb, o.object())
	default:
		return fmt.Errorf("%s %s: %w", o.verb, o.object(), err)
	}
	return &userError{msg: msg, cause: err}
}

// isFieldConflict reports a server-side apply ownership conflict.
func isFieldConflict(err error) bool {
	var se apierrors.APIStatus
	if !errors.As(err, &se) || !apierrors.IsConflict(err) {
		return false
	}
	d := se.Status().Details
	if d == nil {
		return false
	}
	for _, c := range d.Causes {
		if c.Type == metav1.CauseTypeFieldManagerConflict {
			return true
		}
	}
	return false
}

// conflictText lists the conflicting fields of an apply conflict.
func conflictText(err error) string {
	var se apierrors.APIStatus
	if !errors.As(err, &se) || se.Status().Details == nil {
		return apiMessage(err)
	}
	var parts []string
	for _, c := range se.Status().Details.Causes {
		if c.Type == metav1.CauseTypeFieldManagerConflict {
			parts = append(parts, fmt.Sprintf("%s (%s)", c.Field, c.Message))
		}
	}
	if len(parts) == 0 {
		return apiMessage(err)
	}
	return strings.Join(parts, "; ")
}

// invalidText summarizes a validation error.
func invalidText(err error) string {
	var se apierrors.APIStatus
	if errors.As(err, &se) && se.Status().Details != nil && len(se.Status().Details.Causes) > 0 {
		var parts []string
		for _, c := range se.Status().Details.Causes {
			if c.Field != "" {
				parts = append(parts, c.Field+": "+c.Message)
			} else {
				parts = append(parts, c.Message)
			}
		}
		return strings.Join(parts, "; ")
	}
	return apiMessage(err)
}

func apiMessage(err error) string {
	var se apierrors.APIStatus
	if errors.As(err, &se) && se.Status().Message != "" {
		return se.Status().Message
	}
	return err.Error()
}

// shouldFallback reports whether a WebSocket upgrade failed in a way that
// SPDY may still work (kubectl's rule).
func shouldFallback(err error) bool {
	return streamhttp.IsUpgradeFailure(err) || streamhttp.IsHTTPSProxyError(err)
}

// userErrorf builds a user-facing error.
func userErrorf(format string, args ...any) error {
	return &userError{msg: fmt.Sprintf(format, args...)}
}
