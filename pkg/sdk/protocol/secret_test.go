package protocol

import (
	"encoding/json"
	"strings"
	"testing"
)

const secretJSON = `{"apiVersion":"v1","kind":"Secret","metadata":{"name":"db","namespace":"prod",
"annotations":{"kubectl.kubernetes.io/last-applied-configuration":"{\"data\":{\"password\":\"aHVudGVyMg==\"}}","team":"core"},
"managedFields":[{"manager":"kubectl"}]},"data":{"password":"aHVudGVyMg==","user":"YWRtaW4="},"stringData":{"token":"t0k3n"},"type":"Opaque"}`

func TestPrepareObjectMasksSecrets(t *testing.T) {
	out, err := PrepareObject(json.RawMessage(secretJSON), "secrets", false)
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	for _, leaked := range []string{"aHVudGVyMg==", "YWRtaW4=", "t0k3n", "last-applied", "managedFields"} {
		if strings.Contains(s, leaked) {
			t.Fatalf("%q leaked: %s", leaked, s)
		}
	}
	var obj struct {
		Data     map[string]string `json:"data"`
		Metadata struct {
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(out, &obj); err != nil {
		t.Fatal(err)
	}
	if obj.Data["password"] != MaskedValue || obj.Data["user"] != MaskedValue || obj.Metadata.Annotations["team"] != "core" {
		t.Fatalf("keys must be kept, values masked: %s", s)
	}
	if !HasMaskedValue(out) {
		t.Fatal("HasMaskedValue")
	}
}

func TestPrepareObjectRevealAndOtherKinds(t *testing.T) {
	out, err := PrepareObject(json.RawMessage(secretJSON), "secrets", true)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "aHVudGVyMg==") || strings.Contains(string(out), "managedFields") {
		t.Fatalf("reveal: %s", out)
	}
	// Masked by content even when read under another kind ID.
	out, _ = PrepareObject(json.RawMessage(secretJSON), "things.example.com", false)
	if strings.Contains(string(out), "aHVudGVyMg==") {
		t.Fatal("content says Secret: must be masked")
	}
	// A ConfigMap is not masked; numbers survive exactly.
	cm := `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"c","generation":9007199254740993},"data":{"k":"v"}}`
	out, _ = PrepareObject(json.RawMessage(cm), "configmaps", false)
	if !strings.Contains(string(out), `"k":"v"`) || !strings.Contains(string(out), "9007199254740993") {
		t.Fatalf("configmap: %s", out)
	}
	// Unexpected shapes are replaced, never passed through.
	weird := `{"apiVersion":"v1","kind":"Secret","metadata":{"name":"w"},"data":"c2VjcmV0"}`
	out, _ = PrepareObject(json.RawMessage(weird), "secrets", false)
	if strings.Contains(string(out), "c2VjcmV0") {
		t.Fatalf("weird: %s", out)
	}
	if _, err := PrepareObject(json.RawMessage(`[1]`), "pods", false); err == nil {
		t.Fatal("not an object")
	}
	if out, err := PrepareObject(nil, "pods", false); err != nil || out != nil {
		t.Fatal("empty object")
	}
}

func TestHasMaskedValue(t *testing.T) {
	for in, want := range map[string]bool{
		`{"data":{"a":"••••••"}}`:                               true,
		`{"data":{"a":"\u2022\u2022\u2022\u2022\u2022\u2022"}}`: true,
		`[{"op":"replace","path":"/data/a","value":"••••••"}]`:  true,
		`{"••••••":1}`:                                          true,
		`{"data":{"a":"aGk="}}`:                                 false,
		`{"data":{"a":"•••"}}`:                                  false,
		`not json`:                                              false,
	} {
		if HasMaskedValue(json.RawMessage(in)) != want {
			t.Errorf("%s: want %v", in, want)
		}
	}
}
