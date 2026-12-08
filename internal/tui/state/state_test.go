package state

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRoundTrip(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "vigie")
	wide := true
	in := State{
		History:  []string{"kind:pods", "view:security", "kind:pods", ""},
		Layout:   Layout{Split: 0.4, SplitV: 0.6, Orientation: "vertical"},
		Wide:     &wide,
		LastKind: map[string]string{"prod": "deployments.apps"},
	}
	if err := Save(dir, in); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(Path(dir))
	if err != nil || (posixModes && fi.Mode().Perm() != 0o600) {
		t.Fatalf("mode %v, %v", fi.Mode(), err)
	}
	if di, _ := os.Stat(dir); posixModes && di.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode %v", di.Mode())
	}
	out, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if out.Version != Version || strings.Join(out.History, ",") != "kind:pods,view:security" ||
		out.Layout != in.Layout || out.Wide == nil || !*out.Wide || out.LastKind["prod"] != "deployments.apps" {
		t.Fatalf("round trip: %+v", out)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Fatalf("temporary files left: %v", entries)
	}
}

func TestMissingAndDisabled(t *testing.T) {
	for _, dir := range []string{"", t.TempDir()} {
		s, err := Load(dir)
		if err != nil || s.Version != Version || len(s.History) != 0 {
			t.Fatalf("Load(%q) = %+v, %v", dir, s, err)
		}
	}
	if err := Save("", State{}); err != nil {
		t.Fatal(err)
	}
}

func TestCorruption(t *testing.T) {
	for name, data := range map[string]string{
		"json":   "{not json",
		"type":   `{"history": 3}`,
		"huge":   strings.Repeat(" ", MaxFileSize+1),
		"binary": "\x00\x01\x02",
	} {
		dir := t.TempDir()
		if err := os.WriteFile(Path(dir), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		s, err := Load(dir)
		if name == "huge" && err == nil {
			t.Errorf("%s: oversized file must be reported", name)
		}
		if name != "huge" && !errors.Is(err, ErrCorrupt) {
			t.Errorf("%s: error %v must wrap ErrCorrupt", name, err)
		}
		if s.Version != Version || len(s.History) != 0 {
			t.Errorf("%s: corrupt file must give a fresh state: %+v", name, s)
		}
	}
	// Empty file: fresh, no error.
	dir := t.TempDir()
	_ = os.WriteFile(Path(dir), nil, 0o600)
	if _, err := Load(dir); err != nil {
		t.Fatal(err)
	}
}

func TestSanitize(t *testing.T) {
	var hist []string
	for i := range MaxHistory + 20 {
		hist = append(hist, fmt.Sprintf("kind:%d", i))
	}
	kinds := map[string]string{"": "x", "ok": ""}
	for i := range MaxContexts + 10 {
		kinds[fmt.Sprintf("ctx%d", i)] = "pods"
	}
	s := State{
		History:  append(hist, strings.Repeat("x", 300)),
		Layout:   Layout{Split: 2, SplitV: math.NaN(), Orientation: "diagonal"},
		LastKind: kinds,
	}
	s.sanitize()
	if len(s.History) != MaxHistory || s.Layout.Split != 0.85 || s.Layout.SplitV != 0 || s.Layout.Orientation != "" {
		t.Fatalf("sanitize: %d %+v", len(s.History), s.Layout)
	}
	if len(s.LastKind) > MaxContexts || s.LastKind[""] != "" {
		t.Fatalf("lastKind not bounded: %d", len(s.LastKind))
	}
}

func TestSaverDropsStaleSnapshots(t *testing.T) {
	dir := t.TempDir()
	sv := NewSaver(dir)
	if err := sv.Save(2, State{History: []string{"new"}}); err != nil {
		t.Fatal(err)
	}
	if err := sv.Save(1, State{History: []string{"old"}}); err != nil {
		t.Fatal(err)
	}
	s, _ := Load(dir)
	if len(s.History) != 1 || s.History[0] != "new" {
		t.Fatalf("stale snapshot written: %v", s.History)
	}
	var nilSaver *Saver
	if nilSaver.Dir() != "" || nilSaver.Save(1, State{}) != nil || NewSaver("").Save(1, State{}) != nil {
		t.Fatal("disabled savers must do nothing")
	}
}
