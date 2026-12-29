package protocol

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
)

// Version is the value of the "jsonrpc" member of every message.
const Version = "2.0"

// ID identifies a request and its response. JSON-RPC allows integers and
// strings; Vigie always sends integers but accepts both. The zero ID is
// invalid (absent).
type ID struct {
	num   int64
	str   string
	isStr bool
	valid bool
}

// NumberID returns an integer ID.
func NumberID(n int64) ID { return ID{num: n, valid: true} }

// StringID returns a string ID.
func StringID(s string) ID { return ID{str: s, isStr: true, valid: true} }

// IsValid reports whether the ID is set.
func (id ID) IsValid() bool { return id.valid }

// String renders the ID for logs: `7` or `"abc"`.
func (id ID) String() string {
	switch {
	case !id.valid:
		return "null"
	case id.isStr:
		return strconv.Quote(id.str)
	default:
		return strconv.FormatInt(id.num, 10)
	}
}

// MarshalJSON implements json.Marshaler. An invalid ID encodes as null.
func (id ID) MarshalJSON() ([]byte, error) {
	switch {
	case !id.valid:
		return []byte("null"), nil
	case id.isStr:
		return json.Marshal(id.str)
	default:
		return strconv.AppendInt(nil, id.num, 10), nil
	}
}

// UnmarshalJSON implements json.Unmarshaler. It accepts integers (no
// fraction, no exponent outside the int64 range) and strings; null leaves
// the ID invalid.
func (id *ID) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	*id = ID{}
	switch {
	case bytes.Equal(data, []byte("null")):
		return nil
	case len(data) > 0 && data[0] == '"':
		var s string
		if err := json.Unmarshal(data, &s); err != nil {
			return fmt.Errorf("protocol: invalid string id: %w", err)
		}
		*id = StringID(s)
		return nil
	default:
		n, err := strconv.ParseInt(string(data), 10, 64)
		if err != nil {
			// Accept integral floats such as 7.0 or 1e3 for interoperability.
			f, ferr := strconv.ParseFloat(string(data), 64)
			if ferr != nil || f != math.Trunc(f) || math.Abs(f) > 1<<53 {
				return fmt.Errorf("protocol: id must be an integer or a string, got %s", truncate(data, 32))
			}
			n = int64(f)
		}
		*id = NumberID(n)
		return nil
	}
}

// MessageKind classifies a message.
type MessageKind int

const (
	// KindInvalid is the zero value: not a valid message.
	KindInvalid MessageKind = iota
	// KindRequest is a call expecting a response (has method and id).
	KindRequest
	// KindNotification is a one-way message (has method, no id).
	KindNotification
	// KindResponse answers a request (has id, and result or error).
	KindResponse
)

// String implements fmt.Stringer.
func (k MessageKind) String() string {
	switch k {
	case KindRequest:
		return "request"
	case KindNotification:
		return "notification"
	case KindResponse:
		return "response"
	default:
		return "invalid"
	}
}

// Message is one JSON-RPC 2.0 message: a request, a notification or a
// response. Use [NewRequest], [NewNotification], [NewResponse] and
// [NewErrorResponse] to build valid messages, and [DecodeMessage] to parse
// one strictly.
type Message struct {
	// ID is set on requests and responses. A response to a request whose
	// id could not be read carries an invalid ID (encoded as null).
	ID ID
	// Method is set on requests and notifications.
	Method string
	// Params is the raw params object of a request or notification
	// (nil when absent).
	Params json.RawMessage
	// Result is the raw result of a successful response ("null" included).
	Result json.RawMessage
	// Error is the error of a failed response.
	Error *Error

	kind MessageKind
}

// Kind returns the kind of the message.
func (m *Message) Kind() MessageKind { return m.kind }

// NewRequest builds a request. params may be nil (no params member).
func NewRequest(id ID, method string, params any) (*Message, error) {
	raw, err := marshalParams(params)
	if err != nil {
		return nil, err
	}
	return &Message{ID: id, Method: method, Params: raw, kind: KindRequest}, nil
}

// NewNotification builds a notification. params may be nil.
func NewNotification(method string, params any) (*Message, error) {
	raw, err := marshalParams(params)
	if err != nil {
		return nil, err
	}
	return &Message{Method: method, Params: raw, kind: KindNotification}, nil
}

// NewResponse builds a successful response; a nil result encodes as null.
func NewResponse(id ID, result any) (*Message, error) {
	raw, err := json.Marshal(result)
	if err != nil {
		return nil, fmt.Errorf("protocol: marshal result: %w", err)
	}
	return &Message{ID: id, Result: raw, kind: KindResponse}, nil
}

// NewErrorResponse builds a failed response. id may be invalid when the
// request id could not be determined.
func NewErrorResponse(id ID, e *Error) *Message {
	return &Message{ID: id, Error: e, kind: KindResponse}
}

func marshalParams(params any) (json.RawMessage, error) {
	if params == nil {
		return nil, nil
	}
	if raw, ok := params.(json.RawMessage); ok {
		return raw, nil
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, fmt.Errorf("protocol: marshal params: %w", err)
	}
	if bytes.Equal(raw, []byte("null")) {
		return nil, nil
	}
	return raw, nil
}

// presentRaw is a raw JSON member that remembers whether it was present,
// so that "id": null and an absent id can be told apart.
type presentRaw struct {
	raw     json.RawMessage
	present bool
}

// UnmarshalJSON implements json.Unmarshaler (called for null too).
func (p *presentRaw) UnmarshalJSON(b []byte) error {
	p.raw = append(json.RawMessage(nil), b...)
	p.present = true
	return nil
}

// MarshalJSON implements json.Marshaler.
func (p presentRaw) MarshalJSON() ([]byte, error) { return p.raw, nil }

// IsZero lets omitzero drop an absent member.
func (p presentRaw) IsZero() bool { return !p.present }

// wireMessage is the encoding/json view of a message.
type wireMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      presentRaw      `json:"id,omitzero"`
	Method  *string         `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *Error          `json:"error,omitempty"`
}

// MarshalJSON implements json.Marshaler.
func (m *Message) MarshalJSON() ([]byte, error) {
	w := wireMessage{JSONRPC: Version, Params: m.Params}
	kind := m.kind
	if kind == KindInvalid {
		kind = classify(m.Method != "", m.ID.valid, m.Result != nil || m.Error != nil)
	}
	switch kind {
	case KindRequest, KindNotification:
		method := m.Method
		w.Method = &method
		if kind == KindRequest {
			id, _ := m.ID.MarshalJSON()
			w.ID = presentRaw{raw: id, present: true}
		}
	case KindResponse:
		id, _ := m.ID.MarshalJSON()
		w.ID = presentRaw{raw: id, present: true}
		if m.Error != nil {
			w.Error = m.Error
		} else {
			w.Result = m.Result
			if w.Result == nil {
				w.Result = json.RawMessage("null")
			}
		}
	default:
		return nil, fmt.Errorf("protocol: cannot encode an invalid message")
	}
	return json.Marshal(w)
}

func classify(hasMethod, hasID, hasOutcome bool) MessageKind {
	switch {
	case hasMethod && hasID:
		return KindRequest
	case hasMethod:
		return KindNotification
	case hasOutcome:
		return KindResponse
	default:
		return KindInvalid
	}
}

// DecodeMessage parses one message strictly. On failure it returns an
// [*Error] with [CodeParseError] (not JSON) or [CodeInvalidRequest] (valid
// JSON but not a valid message, including batches, which the protocol does
// not support) and, when it could be read, the request ID so the caller can
// answer it.
func DecodeMessage(data []byte) (*Message, ID, error) {
	trimmed := bytes.TrimLeft(data, " \t\r\n")
	if len(trimmed) > 0 && trimmed[0] == '[' {
		if !json.Valid(trimmed) {
			return nil, ID{}, NewError(CodeParseError, "invalid JSON")
		}
		return nil, ID{}, NewError(CodeInvalidRequest, "batch requests are not supported")
	}
	// Messages can be large: do not go through them once more than needed.
	var w wireMessage
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&w); err != nil {
		var syntax *json.SyntaxError
		if errors.As(err, &syntax) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, ID{}, NewError(CodeParseError, "invalid JSON")
		}
		return nil, ID{}, NewError(CodeInvalidRequest, "invalid message: "+err.Error())
	}
	if rest := trimmed[dec.InputOffset():]; len(bytes.TrimLeft(rest, " \t\r\n")) > 0 {
		return nil, ID{}, NewError(CodeParseError, "invalid JSON")
	}
	var id ID
	if w.ID.present {
		if err := id.UnmarshalJSON(w.ID.raw); err != nil {
			return nil, ID{}, NewError(CodeInvalidRequest, err.Error())
		}
	}
	if w.JSONRPC != Version {
		return nil, id, NewError(CodeInvalidRequest, `"jsonrpc" must be "2.0"`)
	}
	m := &Message{ID: id, Params: w.Params, Result: w.Result, Error: w.Error}
	if w.Method != nil {
		if *w.Method == "" {
			return nil, id, NewError(CodeInvalidRequest, "empty method")
		}
		if w.Result != nil || w.Error != nil {
			return nil, id, NewError(CodeInvalidRequest, "a request cannot carry result or error")
		}
		if len(w.Params) > 0 && w.Params[0] != '{' && w.Params[0] != '[' {
			return nil, id, NewError(CodeInvalidRequest, "params must be an object or an array")
		}
		m.Method = *w.Method
		switch {
		case !w.ID.present:
			m.kind = KindNotification
		case !id.valid:
			return nil, id, NewError(CodeInvalidRequest, "request id must not be null")
		default:
			m.kind = KindRequest
		}
		return m, id, nil
	}
	if !w.ID.present {
		return nil, id, NewError(CodeInvalidRequest, "message has neither method nor id")
	}
	if (w.Result != nil) == (w.Error != nil) {
		return nil, id, NewError(CodeInvalidRequest, "a response carries exactly one of result and error")
	}
	if !id.valid && w.Error == nil {
		return nil, id, NewError(CodeInvalidRequest, "a successful response needs an id")
	}
	if len(w.Params) > 0 {
		return nil, id, NewError(CodeInvalidRequest, "a response cannot carry params")
	}
	m.kind = KindResponse
	return m, id, nil
}

func truncate(b []byte, n int) string {
	if len(b) <= n {
		return string(b)
	}
	return string(b[:n]) + "…"
}
