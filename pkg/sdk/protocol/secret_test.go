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
	out, err := PrepareObject(json.RawMessage(secretJSON), "secrets", nil)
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

func TestPrepareObjectRevealsByType(t *testing.T) {
	set, err := ParsePermissions([]string{"k8s:secrets:type=helm.sh/release.v1"})
	if err != nil {
		t.Fatal(err)
	}
	secret := func(typ string) json.RawMessage {
		return json.RawMessage(`{"apiVersion":"v1","kind":"Secret","metadata":{"name":"s"},"data":{"k":"c2VjcmV0"}` + typ + `}`)
	}
	for typ, revealed := range map[string]bool{
		`,"type":"helm.sh/release.v1"`:   true,
		`,"type":"Opaque"`:               false,
		``:                               false,
		`,"type":["helm.sh/release.v1"]`: false,
		`,"type":"Opaque","Type":"helm.sh/release.v1"`: false,
		`,"metadata":{"type":"helm.sh/release.v1"}`:    false,
	} {
		out, err := PrepareObject(secret(typ), "secrets", set.RevealSecret)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(out), "c2VjcmV0") != revealed {
			t.Errorf("type %s: %s", typ, out)
		}
	}
}

func TestPrepareObjectRevealAndOtherKinds(t *testing.T) {
	out, err := PrepareObject(json.RawMessage(secretJSON), "secrets", func(string) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "aHVudGVyMg==") || strings.Contains(string(out), "managedFields") {
		t.Fatalf("reveal: %s", out)
	}
	// Masked by content even when read under another kind ID.
	out, _ = PrepareObject(json.RawMessage(secretJSON), "things.example.com", nil)
	if strings.Contains(string(out), "aHVudGVyMg==") {
		t.Fatal("content says Secret: must be masked")
	}
	// A ConfigMap is not masked; numbers survive exactly.
	cm := `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"c","generation":9007199254740993},"data":{"k":"v"}}`
	out, _ = PrepareObject(json.RawMessage(cm), "configmaps", nil)
	if !strings.Contains(string(out), `"k":"v"`) || !strings.Contains(string(out), "9007199254740993") {
		t.Fatalf("configmap: %s", out)
	}
	// Unexpected shapes are replaced, never passed through.
	weird := `{"apiVersion":"v1","kind":"Secret","metadata":{"name":"w"},"data":"c2VjcmV0"}`
	out, _ = PrepareObject(json.RawMessage(weird), "secrets", nil)
	if strings.Contains(string(out), "c2VjcmV0") {
		t.Fatalf("weird: %s", out)
	}
	if _, err := PrepareObject(json.RawMessage(`[1]`), "pods", nil); err == nil {
		t.Fatal("not an object")
	}
	if out, err := PrepareObject(nil, "pods", nil); err != nil || out != nil {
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

// The content may come from a cache: it is left as it is.
func TestPrepareContentLeavesItsArgument(t *testing.T) {
	var content map[string]any
	if err := json.Unmarshal([]byte(secretJSON), &content); err != nil {
		t.Fatal(err)
	}
	before, _ := json.Marshal(content)
	out, err := json.Marshal(PrepareContent(content, "secrets", nil))
	if err != nil {
		t.Fatal(err)
	}
	if after, _ := json.Marshal(content); string(after) != string(before) {
		t.Errorf("modified:\n%s\n%s", before, after)
	}
	if want, err := PrepareObject(json.RawMessage(secretJSON), "secrets", nil); err != nil || string(out) != string(want) {
		t.Errorf("got %s, want %s", out, want)
	}
}
