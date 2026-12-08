package audit

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/theo-mrn/vigie/internal/core/contrib"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

func openTest(t *testing.T, opts Options) *File {
	t.Helper()
	if opts.Path == "" {
		opts.Path = filepath.Join(t.TempDir(), "state", "vigie", "audit.log")
	}
	l, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return l
}

func readLines(t *testing.T, path string) []map[string]any {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out []map[string]any
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("invalid JSON line %q: %v", sc.Text(), err)
		}
		out = append(out, m)
	}
	return out
}

func TestRecordFormatAndPermissions(t *testing.T) {
	paris := time.FixedZone("CET", 3600)
	l := openTest(t, Options{OSUser: "alice", Version: "1.2.3"})
	e := Entry{
		Time:     time.Date(2026, 12, 6, 10, 0, 0, 123456789, paris),
		K8sUser:  "alice@corp",
		Context:  "prod-eu",
		Cluster:  "eks-prod",
		ActionID: "pod.delete",
		Title:    "Delete pod",
		Source:   contrib.Plugin("argo"),
		Targets:  []resource.Ref{{Kind: "pods", Namespace: "web", Name: "api-1"}},
		Params:   map[string]string{"replicas": "3", "value": "s3cr3t", "dbPassword": "hunter2", "X-Token": "t"},
		Result:   ResultError,
		Error:    "forbidden",

		DurationMS: 42,
	}
	if err := l.Record(context.Background(), e); err != nil {
		t.Fatal(err)
	}
	lines := readLines(t, l.Path())
	if len(lines) != 1 {
		t.Fatalf("got %d lines", len(lines))
	}
	got := lines[0]
	want := map[string]any{
		"time": "2026-12-06T09:00:00.123456789Z", "osUser": "alice", "k8sUser": "alice@corp",
		"context": "prod-eu", "cluster": "eks-prod", "actionID": "pod.delete", "title": "Delete pod",
		"source": "plugin:argo", "targets": []any{map[string]any{"kind": "pods", "namespace": "web", "name": "api-1"}},
		"params": map[string]any{"replicas": "3", "value": Redacted, "dbPassword": Redacted, "X-Token": Redacted},
		"result": "error", "error": "forbidden", "durationMs": float64(42), "version": "1.2.3",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %v\nwant %v", got, want)
	}
	raw, _ := os.ReadFile(l.Path())
	if strings.Contains(string(raw), "s3cr3t") || strings.Contains(string(raw), "hunter2") {
		t.Fatal("secret value leaked into the audit log")
	}
	if e.Params["value"] != "s3cr3t" {
		t.Fatal("Record mutated the caller's params")
	}

	st, err := os.Stat(l.Path())
	if err != nil {
		t.Fatal(err)
	}
	if posixModes && st.Mode().Perm() != 0o600 {
		t.Fatalf("file mode %v, want 0600", st.Mode().Perm())
	}
	dst, err := os.Stat(filepath.Dir(l.Path()))
	if err != nil {
		t.Fatal(err)
	}
	if posixModes && dst.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode %v, want 0700", dst.Mode().Perm())
	}
}

func TestRecordDefaults(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	l := openTest(t, Options{Clock: func() time.Time { return now }, OSUser: "bob"})
	if err := l.Record(context.Background(), Entry{Context: "c", ActionID: "a", Result: ResultOK}); err != nil {
		t.Fatal(err)
	}
	got, err := l.Recent(1)
	if err != nil || len(got) != 1 {
		t.Fatalf("Recent: %v %v", got, err)
	}
	e := got[0]
	if !e.Time.Equal(now) || e.OSUser != "bob" || e.Version == "" || e.Source != contrib.Builtin || e.Targets == nil {
		t.Fatalf("defaults not filled: %+v", e)
	}
}

func TestRecordCancelledContextStillWrites(t *testing.T) {
	l := openTest(t, Options{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := l.Record(ctx, Entry{ActionID: "a", Result: ResultCancelled}); err != nil {
		t.Fatal(err)
	}
	if got, _ := l.Recent(10); len(got) != 1 {
		t.Fatalf("got %d entries", len(got))
	}
}

func TestExistingFileIsRestricted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.log")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	l := openTest(t, Options{Path: path})
	if err := l.Record(context.Background(), Entry{ActionID: "a"}); err != nil {
		t.Fatal(err)
	}
	st, _ := os.Stat(path)
	if posixModes && st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", st.Mode().Perm())
	}
}

func TestRedactParams(t *testing.T) {
	tests := []struct {
		name   string
		secret bool
	}{
		{"value", true}, {"Value", true}, {"data", true}, {"stringData", true}, {"key", true},
		{"password", true}, {"db_password", true}, {"apiToken", true}, {"clientSecret", true},
		{"aws-credentials", true}, {"private_key", true}, {"replicas", false}, {"container", false},
		{"namespace", false}, {"keys", false}, {"image", false},
	}
	for _, tt := range tests {
		if got := IsSecretParam(tt.name); got != tt.secret {
			t.Errorf("IsSecretParam(%q) = %v, want %v", tt.name, got, tt.secret)
		}
	}
	got := RedactParams(map[string]string{"image": "nginx", "pin": "1234"}, func(n string) bool { return n == "pin" })
	if got["image"] != "nginx" || got["pin"] != Redacted {
		t.Fatalf("got %v", got)
	}
	if RedactParams(nil, nil) != nil {
		t.Fatal("nil params must stay nil")
	}
}

func TestConcurrentRecords(t *testing.T) {
	// Two File values on the same path stand for two Vigie processes.
	path := filepath.Join(t.TempDir(), "audit.log")
	a := openTest(t, Options{Path: path, MaxBytes: -1})
	b := openTest(t, Options{Path: path, MaxBytes: -1})
	const workers, per = 8, 50
	var wg sync.WaitGroup
	for w := range workers {
		l := a
		if w%2 == 1 {
			l = b
		}
		wg.Go(func() {
			for i := range per {
				e := Entry{ActionID: fmt.Sprintf("w%d", w), Title: strconv.Itoa(i), Params: map[string]string{"pad": strings.Repeat("x", 500)}}
				if err := l.Record(context.Background(), e); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	wg.Wait()
	lines := readLines(t, path) // fails on any interleaved/torn line
	if len(lines) != workers*per {
		t.Fatalf("got %d lines, want %d", len(lines), workers*per)
	}
}

func TestRotation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.log")
	// Each entry is ~200 bytes; 1 KiB holds a handful.
	l := openTest(t, Options{Path: path, MaxBytes: 1024, Keep: 2})
	const total = 40
	for i := range total {
		if err := l.Record(context.Background(), Entry{ActionID: "a", Title: strconv.Itoa(i)}); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{path, path + ".1", path + ".2"} {
		st, err := os.Stat(p)
		if err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		if st.Size() > 1024 {
			t.Fatalf("%s is %d bytes, above MaxBytes", p, st.Size())
		}
		if posixModes && st.Mode().Perm() != 0o600 {
			t.Fatalf("%s mode %v", p, st.Mode().Perm())
		}
	}
	if _, err := os.Stat(path + ".3"); !os.IsNotExist(err) {
		t.Fatalf("Keep=2 left a third rotated file: %v", err)
	}
	// Newest first, contiguous across files.
	got, err := l.Recent(1000)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) == 0 || len(got) >= total {
		t.Fatalf("got %d entries", len(got))
	}
	for i, e := range got {
		if want := strconv.Itoa(total - 1 - i); e.Title != want {
			t.Fatalf("entry %d title %q, want %q", i, e.Title, want)
		}
	}
	// The same view without a writer.
	again, err := ReadRecent(path, 1000)
	if err != nil || !reflect.DeepEqual(again, got) {
		t.Fatalf("ReadRecent differs: %v", err)
	}
}

func TestRotationByAnotherProcessIsFollowed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.log")
	a := openTest(t, Options{Path: path, MaxBytes: 1024, Keep: 3})
	b := openTest(t, Options{Path: path, MaxBytes: 1024, Keep: 3})
	if err := a.Record(context.Background(), Entry{ActionID: "first"}); err != nil {
		t.Fatal(err)
	}
	// b rotates the file a has open.
	for range 20 {
		if err := b.Record(context.Background(), Entry{ActionID: "b", Title: strings.Repeat("y", 100)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.Record(context.Background(), Entry{ActionID: "last"}); err != nil {
		t.Fatal(err)
	}
	got, err := a.Recent(1)
	if err != nil || len(got) != 1 || got[0].ActionID != "last" {
		t.Fatalf("a wrote into a rotated file: %+v %v", got, err)
	}
}

func TestRecent(t *testing.T) {
	l := openTest(t, Options{MaxBytes: -1})
	if got, err := l.Recent(5); err != nil || len(got) != 0 {
		t.Fatalf("empty log: %v %v", got, err)
	}
	// Large entries force reads across chunk boundaries.
	big := strings.Repeat("z", readChunk/3)
	for i := range 10 {
		if err := l.Record(context.Background(), Entry{ActionID: strconv.Itoa(i), Title: big}); err != nil {
			t.Fatal(err)
		}
	}
	// A torn/garbage line is skipped.
	f, err := os.OpenFile(l.Path(), os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("{not json\n\n")
	_ = f.Close()
	if err := l.Record(context.Background(), Entry{ActionID: "10"}); err != nil {
		t.Fatal(err)
	}

	for _, n := range []int{0, 1, 3, 11, 50} {
		got, err := l.Recent(n)
		if err != nil {
			t.Fatal(err)
		}
		if want := min(n, 11); len(got) != want {
			t.Fatalf("Recent(%d) returned %d", n, len(got))
		}
		for i, e := range got {
			if e.ActionID != strconv.Itoa(10-i) {
				t.Fatalf("Recent(%d)[%d] = %s", n, i, e.ActionID)
			}
		}
	}
}

func TestCloseAndNop(t *testing.T) {
	l := openTest(t, Options{})
	if err := l.Record(context.Background(), Entry{ActionID: "a"}); err != nil {
		t.Fatal(err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if err := l.Close(); err != nil {
		t.Fatal("second Close:", err)
	}
	if err := l.Record(context.Background(), Entry{}); err == nil {
		t.Fatal("Record after Close must fail")
	}
	if got, err := l.Recent(5); err != nil || len(got) != 1 {
		t.Fatalf("Recent after Close: %v %v", got, err)
	}

	n := Nop()
	if err := n.Record(context.Background(), Entry{}); err != nil {
		t.Fatal(err)
	}
	if got, err := n.Recent(3); err != nil || got != nil {
		t.Fatal("Nop.Recent")
	}
	if !strings.HasSuffix(DefaultPath(), filepath.Join("vigie", "audit.log")) {
		t.Fatal(DefaultPath())
	}
}
