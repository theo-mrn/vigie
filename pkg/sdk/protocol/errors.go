package protocol

import (
	"context"
	"errors"
	"fmt"
)

// Code is a JSON-RPC error code.
//
// Codes -32768 to -32000 are reserved by JSON-RPC; Vigie uses the
// "implementation-defined server error" range -32000 to -32099 for its own
// codes, plus -32800 (request cancelled) as in the Language Server Protocol.
type Code int

// Standard JSON-RPC 2.0 codes.
const (
	// CodeParseError: the frame body is not valid JSON.
	CodeParseError Code = -32700
	// CodeInvalidRequest: valid JSON but not a valid message (batches included).
	CodeInvalidRequest Code = -32600
	// CodeMethodNotFound: unknown method, or a hook for a contribution the
	// plugin did not register.
	CodeMethodNotFound Code = -32601
	// CodeInvalidParams: params do not match the method's shape.
	CodeInvalidParams Code = -32602
	// CodeInternalError: the callee failed (a plugin bug, a panic…).
	CodeInternalError Code = -32603
)

// Vigie-specific codes.
const (
	// CodePermissionDenied: the plugin was not granted the permission the
	// method needs (data.permission names it).
	CodePermissionDenied Code = -32001
	// CodeNotInitialized: a request other than initialize arrived before
	// the handshake completed, or after shutdown.
	CodeNotInitialized Code = -32002
	// CodeNotFound: the object, watch or storage key does not exist.
	CodeNotFound Code = -32003
	// CodeForbidden: the user's own RBAC denies the operation (the API
	// server answered 403). A plugin never does more than the user.
	CodeForbidden Code = -32004
	// CodeTimeout: the operation exceeded its deadline.
	CodeTimeout Code = -32005
	// CodeReadOnly: the session is read-only; writes are refused.
	CodeReadOnly Code = -32006
	// CodeRejected: the user declined the confirmation of a write.
	CodeRejected Code = -32007
	// CodeRateLimited: the plugin exceeded a rate limit (data.retryAfterMs).
	CodeRateLimited Code = -32008
	// CodeInvalidTarget: unknown kind, unknown or closed context, object not
	// of the expected kind, or a target outside the request's scope.
	CodeInvalidTarget Code = -32009
	// CodeConflict: the object changed meanwhile (resourceVersion conflict)
	// or a server-side apply field conflict.
	CodeConflict Code = -32010
	// CodeMessageTooLarge: the message (or the result it would produce)
	// exceeds the size limit.
	CodeMessageTooLarge Code = -32011
	// CodeUnsupportedProtocol: no protocol version in common.
	CodeUnsupportedProtocol Code = -32012
	// CodeLimitExceeded: a quota is exhausted (watches, storage size…).
	CodeLimitExceeded Code = -32013
	// CodeBlocked: a guard rail forbids the operation (protected context,
	// masked Secret value written back…). data.reason explains.
	CodeBlocked Code = -32014
	// CodeUnavailable: the cluster or the session is unreachable.
	CodeUnavailable Code = -32015
	// CodeCancelled: the request was cancelled ($/cancelRequest, context
	// switch, shutdown). Same value as LSP's RequestCancelled.
	CodeCancelled Code = -32800
)

var codeNames = map[Code]string{
	CodeParseError:          "ParseError",
	CodeInvalidRequest:      "InvalidRequest",
	CodeMethodNotFound:      "MethodNotFound",
	CodeInvalidParams:       "InvalidParams",
	CodeInternalError:       "InternalError",
	CodePermissionDenied:    "PermissionDenied",
	CodeNotInitialized:      "NotInitialized",
	CodeNotFound:            "NotFound",
	CodeForbidden:           "Forbidden",
	CodeTimeout:             "Timeout",
	CodeReadOnly:            "ReadOnly",
	CodeRejected:            "Rejected",
	CodeRateLimited:         "RateLimited",
	CodeInvalidTarget:       "InvalidTarget",
	CodeConflict:            "Conflict",
	CodeMessageTooLarge:     "MessageTooLarge",
	CodeUnsupportedProtocol: "UnsupportedProtocol",
	CodeLimitExceeded:       "LimitExceeded",
	CodeBlocked:             "Blocked",
	CodeUnavailable:         "Unavailable",
	CodeCancelled:           "Cancelled",
}

// String returns the symbolic name of the code ("PermissionDenied"), or
// "Code(n)" for codes this package does not define.
func (c Code) String() string {
	if n, ok := codeNames[c]; ok {
		return n
	}
	return fmt.Sprintf("Code(%d)", int(c))
}

// Codes returns every code defined by the protocol.
func Codes() []Code {
	return []Code{
		CodeParseError, CodeInvalidRequest, CodeMethodNotFound, CodeInvalidParams, CodeInternalError,
		CodePermissionDenied, CodeNotInitialized, CodeNotFound, CodeForbidden, CodeTimeout,
		CodeReadOnly, CodeRejected, CodeRateLimited, CodeInvalidTarget, CodeConflict,
		CodeMessageTooLarge, CodeUnsupportedProtocol, CodeLimitExceeded, CodeBlocked,
		CodeUnavailable, CodeCancelled,
	}
}

// Error is a JSON-RPC error object. It implements the error interface, so
// handlers can return it directly and callers can inspect it with
// errors.As or [CodeOf].
type Error struct {
	Code    Code   `json:"code"`
	Message string `json:"message"`
	// Data carries structured details; see [ErrorData].
	Data *ErrorData `json:"data,omitempty"`
}

// ErrorData is the structured "data" member of Vigie errors. Every field is
// optional.
type ErrorData struct {
	// Permission is the permission that was missing (PermissionDenied).
	Permission string `json:"permission,omitempty"`
	// Reason is a short machine-friendly reason ("protected-context",
	// "masked-secret-value", "watch-limit"…).
	Reason string `json:"reason,omitempty"`
	// RetryAfterMs suggests when to retry (RateLimited).
	RetryAfterMs int64 `json:"retryAfterMs,omitempty"`
	// Limit is the limit that was exceeded (MessageTooLarge, LimitExceeded).
	Limit int64 `json:"limit,omitempty"`
}

// NewError returns an error with the given code and message.
func NewError(code Code, message string) *Error {
	return &Error{Code: code, Message: message}
}

// Errorf returns an error with the given code and a formatted message.
func Errorf(code Code, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

// WithData returns a copy of e carrying data.
func (e *Error) WithData(data ErrorData) *Error {
	c := *e
	c.Data = &data
	return &c
}

// Error implements the error interface.
func (e *Error) Error() string {
	if e.Message == "" {
		return e.Code.String()
	}
	return e.Code.String() + ": " + e.Message
}

// Is reports whether target is an *Error with the same code, so that
// errors.Is(err, protocol.NewError(protocol.CodeNotFound, "")) works.
func (e *Error) Is(target error) bool {
	var t *Error
	if errors.As(target, &t) {
		return t.Code == e.Code
	}
	return false
}

// CodeOf returns the protocol code of err: the code of a wrapped *Error,
// [CodeCancelled] for context.Canceled, [CodeTimeout] for
// context.DeadlineExceeded, 0 for nil and [CodeInternalError] otherwise.
func CodeOf(err error) Code {
	if err == nil {
		return 0
	}
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	switch {
	case errors.Is(err, context.Canceled):
		return CodeCancelled
	case errors.Is(err, context.DeadlineExceeded):
		return CodeTimeout
	default:
		return CodeInternalError
	}
}

// IsCode reports whether err carries the given protocol code.
func IsCode(err error, code Code) bool { return CodeOf(err) == code }

// ToError converts any error into an *Error suitable for a response:
// *Error values pass through, errors wrapping one keep its code and data
// with the whole text as message ("web: Forbidden: …"), context errors become [CodeCancelled] or
// [CodeTimeout], anything else becomes [CodeInternalError] with the error
// text as message.
func ToError(err error) *Error {
	var e *Error
	if errors.As(err, &e) {
		if text := err.Error(); text != e.Error() {
			return &Error{Code: e.Code, Message: text, Data: e.Data}
		}
		return e
	}
	switch code := CodeOf(err); code {
	case CodeCancelled:
		return NewError(code, "request cancelled")
	case CodeTimeout:
		return NewError(code, "deadline exceeded")
	default:
		return NewError(CodeInternalError, err.Error())
	}
}
