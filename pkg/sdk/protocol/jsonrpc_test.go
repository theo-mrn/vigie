package protocol

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestIDJSON(t *testing.T) {
	for in, want := range map[string]ID{
		`7`:     NumberID(7),
		`-3`:    NumberID(-3),
		`7.0`:   NumberID(7),
		`1e3`:   NumberID(1000),
		`"abc"`: StringID("abc"),
		`""`:    StringID(""),
		`null`:  {},
	} {
		var id ID
		if err := json.Unmarshal([]byte(in), &id); err != nil {
			t.Fatalf("%s: %v", in, err)
		}
		if id != want {
			t.Fatalf("%s: got %v, want %v", in, id, want)
		}
	}
	for _, in := range []string{`7.5`, `true`, `{}`, `[1]`, `1e300`} {
		var id ID
		if err := json.Unmarshal([]byte(in), &id); err == nil {
			t.Fatalf("%s: want an error", in)
		}
	}
	for id, want := range map[ID]string{NumberID(7): `7`, StringID("a\"b"): `"a\"b"`, {}: `null`} {
		got, _ := json.Marshal(id)
		if string(got) != want {
			t.Fatalf("got %s, want %s", got, want)
		}
		if id.String() != want {
			t.Fatalf("String: got %s, want %s", id.String(), want)
		}
	}
}

func TestMessageEncoding(t *testing.T) {
	req, _ := NewRequest(NumberID(1), "k8s/get", K8sGetParams{Kind: "pods", Name: "x"})
	notif, _ := NewNotification("exit", nil)
	ok, _ := NewResponse(NumberID(1), nil)
	res, _ := NewResponse(StringID("a"), UIConfirmResult{Confirmed: true})
	failed := NewErrorResponse(ID{}, NewError(CodeParseError, "invalid JSON"))
	for m, want := range map[*Message]string{
		req:    `{"jsonrpc":"2.0","id":1,"method":"k8s/get","params":{"kind":"pods","name":"x"}}`,
		notif:  `{"jsonrpc":"2.0","method":"exit"}`,
		ok:     `{"jsonrpc":"2.0","id":1,"result":null}`,
		res:    `{"jsonrpc":"2.0","id":"a","result":{"confirmed":true}}`,
		failed: `{"jsonrpc":"2.0","id":null,"error":{"code":-32700,"message":"invalid JSON"}}`,
	} {
		got, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want {
			t.Fatalf("got  %s\nwant %s", got, want)
		}
		back, _, err := DecodeMessage(got)
		if err != nil {
			t.Fatalf("decode %s: %v", got, err)
		}
		if back.Kind() != m.Kind() {
			t.Fatalf("kind: got %v, want %v", back.Kind(), m.Kind())
		}
	}
}

func TestDecodeMessageRejects(t *testing.T) {
	cases := map[string]struct {
		in   string
		code Code
	}{
		"not json":            {`{"jsonrpc":`, CodeParseError},
		"batch":               {`[{"jsonrpc":"2.0","method":"exit"}]`, CodeInvalidRequest},
		"bad batch json":      {`[{"jsonrpc"`, CodeParseError},
		"empty batch":         {`[]`, CodeInvalidRequest},
		"scalar":              {`42`, CodeInvalidRequest},
		"wrong version":       {`{"jsonrpc":"1.0","id":1,"method":"x"}`, CodeInvalidRequest},
		"missing version":     {`{"id":1,"method":"x"}`, CodeInvalidRequest},
		"unknown member":      {`{"jsonrpc":"2.0","id":1,"method":"x","extra":1}`, CodeInvalidRequest},
		"empty method":        {`{"jsonrpc":"2.0","id":1,"method":""}`, CodeInvalidRequest},
		"null request id":     {`{"jsonrpc":"2.0","id":null,"method":"x"}`, CodeInvalidRequest},
		"fractional id":       {`{"jsonrpc":"2.0","id":1.5,"method":"x"}`, CodeInvalidRequest},
		"scalar params":       {`{"jsonrpc":"2.0","id":1,"method":"x","params":3}`, CodeInvalidRequest},
		"request with result": {`{"jsonrpc":"2.0","id":1,"method":"x","result":1}`, CodeInvalidRequest},
		"result and error":    {`{"jsonrpc":"2.0","id":1,"result":1,"error":{"code":1,"message":"m"}}`, CodeInvalidRequest},
		"response no outcome": {`{"jsonrpc":"2.0","id":1}`, CodeInvalidRequest},
		"nothing":             {`{"jsonrpc":"2.0"}`, CodeInvalidRequest},
		"null id success":     {`{"jsonrpc":"2.0","id":null,"result":1}`, CodeInvalidRequest},
		"response params":     {`{"jsonrpc":"2.0","id":1,"result":1,"params":{}}`, CodeInvalidRequest},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, _, err := DecodeMessage([]byte(tc.in))
			if CodeOf(err) != tc.code {
				t.Fatalf("got %v, want %v", err, tc.code)
			}
		})
	}
}

func TestDecodeMessageReturnsIDOfInvalidRequest(t *testing.T) {
	_, id, err := DecodeMessage([]byte(`{"jsonrpc":"1.0","id":9,"method":"x"}`))
	if err == nil || id != NumberID(9) {
		t.Fatalf("want the id back with the error, got %v %v", id, err)
	}
}

func TestDecodeMessageKinds(t *testing.T) {
	for in, want := range map[string]MessageKind{
		`{"jsonrpc":"2.0","id":1,"method":"x"}`:                                 KindRequest,
		`{"jsonrpc":"2.0","id":"s","method":"x","params":[1]}`:                  KindRequest,
		`{"jsonrpc":"2.0","method":"x","params":{}}`:                            KindNotification,
		`{"jsonrpc":"2.0","id":1,"result":null}`:                                KindResponse,
		`{"jsonrpc":"2.0","id":null,"error":{"code":-32700,"message":"parse"}}`: KindResponse,
		` {"jsonrpc":"2.0","id":1,"result":{"a":[1,2]}} `:                       KindResponse,
	} {
		m, _, err := DecodeMessage([]byte(in))
		if err != nil {
			t.Fatalf("%s: %v", in, err)
		}
		if m.Kind() != want {
			t.Fatalf("%s: got %v, want %v", in, m.Kind(), want)
		}
	}
}

func TestErrorHelpers(t *testing.T) {
	e := Errorf(CodeNotFound, "pod %s", "x").WithData(ErrorData{Reason: "gone"})
	if e.Error() != "NotFound: pod x" || e.Data.Reason != "gone" {
		t.Fatalf("got %q %+v", e.Error(), e.Data)
	}
	if !IsCode(e, CodeNotFound) || CodeOf(nil) != 0 {
		t.Fatal("CodeOf")
	}
	if Code(-1).String() != "Code(-1)" || CodeRejected.String() != "Rejected" {
		t.Fatal("Code.String")
	}
	if NewError(CodeTimeout, "").Error() != "Timeout" {
		t.Fatal("empty message")
	}
	for _, c := range Codes() {
		if strings.HasPrefix(c.String(), "Code(") {
			t.Fatalf("code %d has no name", c)
		}
	}
}
