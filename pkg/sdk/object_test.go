package sdk

import (
	"encoding/json"
	"testing"

	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

const objJSON = `{"apiVersion":"argoproj.io/v1alpha1","kind":"Application",
"metadata":{"name":"payments","namespace":"argocd","uid":"a1","resourceVersion":"42",
"labels":{"app.kubernetes.io/name":"payments","team":"core","n":3},"annotations":{"example.com/owner":"jane"}},
"spec":{"sources":[{"repoURL":"https://git.example/repo","targetRevision":"main"},{"chart":"x"}]},
"status":{"sync":{"status":"OutOfSync","revision":"abc"},"health":{"status":"Healthy"},
"replicas":3,"ratio":0.5,"big":12345678901234567890,"suspended":false,"nothing":null,"conditions":[]}}`

func TestObjectFieldAndLookup(t *testing.T) {
	o, err := NewObject("applications.argoproj.io", []byte(objJSON))
	if err != nil {
		t.Fatal(err)
	}
	if o.Name != "payments" || o.Namespace != "argocd" || o.UID != "a1" || o.ResourceVersion != "42" {
		t.Fatalf("ref: %+v", o.Ref())
	}
	for path, want := range map[string]string{
		"status.sync.status":                        "OutOfSync",
		"status.health.status":                      "Healthy",
		"spec.sources[0].repoURL":                   "https://git.example/repo",
		"spec.sources[1].chart":                     "x",
		"metadata.labels['app.kubernetes.io/name']": "payments",
		`metadata.annotations["example.com/owner"]`: "jane",
		"status.replicas":                           "3",
		"status.ratio":                              "0.5",
		"status.big":                                "12345678901234567890",
		"status.suspended":                          "false",
		"status.nothing":                            "",
		"status.conditions":                         "[]",
		"status.sync":                               `{"revision":"abc","status":"OutOfSync"}`,
		"status.missing":                            "",
		"spec.sources[2].chart":                     "",
		"spec.sources[-1]":                          "",
		"spec.sources.chart":                        "",
		"status.sync.status.deeper":                 "",
		"status[0]":                                 "",
		"":                                          "",
		"status..sync":                              "",
		"status.":                                   "",
		".status":                                   "",
		"spec.sources[x]":                           "",
		"spec.sources[0":                            "",
		"spec.sources[0]x":                          "",
	} {
		if got := o.Field(path); got != want {
			t.Errorf("Field(%q) = %q, want %q", path, got, want)
		}
	}
	if !o.Has("status.nothing") || o.Has("status.missing") {
		t.Error("Has")
	}
	if l := o.Labels(); l["team"] != "core" || len(l) != 2 {
		t.Errorf("Labels: %v (non-string values are skipped)", l)
	}
	if a := o.Annotations(); a["example.com/owner"] != "jane" {
		t.Errorf("Annotations: %v", a)
	}
}

func TestObjectWithoutContent(t *testing.T) {
	o := FromWire(protocol.Object{Ref: protocol.Ref{Kind: "pods", Name: "x"}})
	if o.HasContent() || o.Field("metadata.name") != "" || o.Labels() != nil {
		t.Fatal("no content")
	}
	if err := o.Decode(&struct{}{}); err == nil {
		t.Fatal("Decode without content")
	}
	var zero Object
	if zero.Field("a") != "" {
		t.Fatal("zero object")
	}
}

func TestObjectDecode(t *testing.T) {
	o, _ := NewObject("applications.argoproj.io", []byte(objJSON))
	type app struct {
		Status struct {
			Sync struct {
				Status string `json:"status"`
			} `json:"sync"`
		} `json:"status"`
	}
	a, err := DecodeAs[app](o)
	if err != nil || a.Status.Sync.Status != "OutOfSync" {
		t.Fatalf("%+v %v", a, err)
	}
	if _, err := DecodeAs[int](o); err == nil {
		t.Fatal("decode into int")
	}
	w := o.Wire()
	if w.Name != "payments" || !json.Valid(w.Raw) || string(o.Raw()) != string(w.Raw) {
		t.Fatal("Wire")
	}
	if _, err := NewObject("pods", []byte("nope")); err == nil {
		t.Fatal("invalid JSON")
	}
}
