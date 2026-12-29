package protocol

import (
	"encoding/json"
	"testing"
)

func TestWriteFingerprint(t *testing.T) {
	fp := func(method, params string) string {
		t.Helper()
		s, err := WriteFingerprint(method, json.RawMessage(params))
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	base := fp(MethodK8sPatch, `{"kind":"pods","name":"a","patch":{"x":1,"y":2},"dryRun":true}`)
	if got := fp(MethodK8sPatch, `{"patch":{"y":2,"x":1},"name":"a","kind":"pods","context":"c","reason":"r","runToken":"t"}`); got != base {
		t.Error("key order, reason, dryRun, runToken and context must not matter")
	}
	for name, other := range map[string]string{
		"method": fp(MethodK8sApply, `{"kind":"pods","name":"a","patch":{"x":1,"y":2}}`),
		"target": fp(MethodK8sPatch, `{"kind":"pods","name":"b","patch":{"x":1,"y":2}}`),
		"patch":  fp(MethodK8sPatch, `{"kind":"pods","name":"a","patch":{"x":1,"y":3}}`),
		"force":  fp(MethodK8sPatch, `{"kind":"pods","name":"a","patch":{"x":1,"y":2},"force":true}`),
		// Beyond the precision of a float64.
		"number": fp(MethodK8sPatch, `{"kind":"pods","name":"a","patch":{"x":1,"y":2.00000000000000000001}}`),
	} {
		if other == base {
			t.Errorf("another %s has the same fingerprint", name)
		}
	}
	if _, err := WriteFingerprint(MethodK8sPatch, nil); err == nil {
		t.Error("absent params must be an error")
	}
}
