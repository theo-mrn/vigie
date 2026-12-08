package images

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"

	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/core/security"
)

// The test binary doubles as a fake trivy: when VIGIE_FAKE_TRIVY is set it
// behaves like `trivy` instead of running the tests.
func TestMain(m *testing.M) {
	if mode := os.Getenv("VIGIE_FAKE_TRIVY"); mode != "" {
		os.Exit(fakeTrivy(mode, os.Args[1:]))
	}
	os.Exit(m.Run())
}

func fakeTrivy(mode string, args []string) int {
	if log := os.Getenv("VIGIE_FAKE_TRIVY_LOG"); log != "" {
		f, err := os.OpenFile(log, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err == nil {
			fmt.Fprintln(f, strings.Join(args, " "))
			_ = f.Close()
		}
	}
	if slices.Equal(args, []string{"--version"}) {
		fmt.Println("Version: 9.9.9\nVulnerability DB:\n  Version: 2")
		return 0
	}
	want := []string{"image", "--format", "json", "--quiet", "--scanners", "vuln", "--"}
	if len(args) != len(want)+1 || !slices.Equal(args[:len(want)], want) {
		fmt.Fprintf(os.Stderr, "unexpected args %q", args)
		return 2
	}
	if os.Getenv("KUBECONFIG_LEAK_CHECK") != "" {
		fmt.Fprint(os.Stderr, "unexpected env")
		return 3
	}
	switch mode {
	case "fail":
		fmt.Fprint(os.Stderr, "FATAL image not found")
		return 1
	case "sleep":
		time.Sleep(10 * time.Second)
		return 0
	}
	data, err := os.ReadFile(os.Getenv("VIGIE_FAKE_TRIVY_OUT"))
	if err != nil {
		fmt.Fprint(os.Stderr, err)
		return 1
	}
	_, _ = os.Stdout.Write(data)
	return 0
}

func fixturePath(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate test file")
	}
	return filepath.Join(filepath.Dir(file), "..", "..", "..", "..", "testdata", "security", "trivy", "alpine-3.18.0.json")
}

func TestParseTrivyJSON(t *testing.T) {
	data, err := os.ReadFile(fixturePath(t))
	if err != nil {
		t.Fatal(err)
	}
	vs, err := ParseTrivyJSON(data)
	if err != nil {
		t.Fatal(err)
	}
	counts := CountVulns(vs)
	if len(vs) != 8 || counts[security.SeverityCritical] != 2 || counts[security.SeverityHigh] != 2 ||
		counts[security.SeverityMedium] != 2 || counts[security.SeverityLow] != 2 {
		t.Fatalf("vulns = %d, counts = %v", len(vs), counts)
	}
	first := vs[0]
	if first.ID != "CVE-2022-48174" || first.Severity != security.SeverityCritical || first.Package == "" ||
		first.Installed == "" || first.Fixed != "1.36.1-r1" || first.Title == "" || !strings.HasPrefix(first.URL, "https://") {
		t.Fatalf("first = %+v", first)
	}
	for i := 1; i < len(vs); i++ {
		if vs[i].Severity > vs[i-1].Severity {
			t.Fatalf("not sorted: %v after %v", vs[i].Severity, vs[i-1].Severity)
		}
	}
	if _, err := ParseTrivyJSON([]byte("{not json")); err == nil {
		t.Fatal("invalid JSON accepted")
	}
	if vs, err := ParseTrivyJSON([]byte(`{"Results":[{"Target":"x","Vulnerabilities":null}]}`)); err != nil || len(vs) != 0 {
		t.Fatalf("clean image = %v %v", vs, err)
	}
}

func TestParseImageID(t *testing.T) {
	const d = "sha256:0123456789abcdef0123456789abcdef"
	cases := []struct{ in, digest, pinned string }{
		{"docker.io/library/busybox@" + d, d, "docker.io/library/busybox@" + d},
		{"docker-pullable://busybox@" + d, d, "busybox@" + d},
		{d, d, ""},
		{"", "", ""},
		{"busybox:latest", "", ""},
		{"busybox@sha256:XYZ", "", ""},
	}
	for _, c := range cases {
		if dg, p := ParseImageID(c.in); dg != c.digest || p != c.pinned {
			t.Errorf("ParseImageID(%q) = %q, %q; want %q, %q", c.in, dg, p, c.digest, c.pinned)
		}
	}
	img := Image{Image: "busybox:latest"}
	if img.Key() != "busybox:latest" || img.Target() != "busybox:latest" {
		t.Fatalf("image = %+v", img)
	}
	img.Digest, img.Pinned = d, "busybox@"+d
	if img.Key() != d || img.Target() != "busybox@"+d {
		t.Fatalf("pinned image = %+v", img)
	}
}

type fakeEnv struct {
	log string
	cli *CLI
	now *time.Time
	mu  *sync.Mutex
}

func newFakeCLI(t *testing.T, mode string, opts CLIOptions) *fakeEnv {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "calls.log")
	t.Setenv("VIGIE_FAKE_TRIVY", mode)
	t.Setenv("VIGIE_FAKE_TRIVY_LOG", log)
	t.Setenv("VIGIE_FAKE_TRIVY_OUT", fixturePath(t))
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	opts.Binary = exe
	if opts.CacheDir == "" {
		opts.CacheDir = filepath.Join(dir, "cache")
	}
	opts.Now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	return &fakeEnv{log: log, cli: NewCLI(opts), now: &now, mu: &mu}
}

func (f *fakeEnv) advance(d time.Duration) { f.mu.Lock(); *f.now = f.now.Add(d); f.mu.Unlock() }

func (f *fakeEnv) calls(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(f.log)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

const testDigest = "sha256:02bb6f428431fbc2809c5d1b41eab5a68350194fb508869a33cb1af4444c9b11"

func TestCLIScanCacheAndTTL(t *testing.T) {
	f := newFakeCLI(t, "ok", CLIOptions{CacheTTL: time.Hour})
	if f.cli.Describe() != "trivy" {
		t.Fatalf("describe before probe = %q", f.cli.Describe())
	}
	if v, err := f.cli.ProbeVersion(t.Context()); err != nil || v != "9.9.9" || f.cli.Describe() != "trivy 9.9.9" {
		t.Fatalf("version = %q %v (%q)", v, err, f.cli.Describe())
	}
	img := Image{Container: "app", Image: "alpine:3.18.0", Digest: testDigest, Pinned: "docker.io/library/alpine@" + testDigest}
	if _, ok := f.cli.Cached(img); ok {
		t.Fatal("cached before any scan")
	}
	r, err := f.cli.Scan(t.Context(), img)
	if err != nil {
		t.Fatal(err)
	}
	if r.Source != SourceCLI || r.Container != "app" || r.Digest != testDigest || r.Counts[security.SeverityCritical] != 2 || len(r.Vulns) != 8 || r.Err != "" {
		t.Fatalf("report = %+v", r)
	}
	calls := f.calls(t)
	if len(calls) != 2 || calls[1] != "image --format json --quiet --scanners vuln -- docker.io/library/alpine@"+testDigest {
		t.Fatalf("calls = %q", calls)
	}
	// Disk cache: file named after the digest, 0600.
	file := filepath.Join(f.cli.opts.CacheDir, "sha256-02bb6f428431fbc2809c5d1b41eab5a68350194fb508869a33cb1af4444c9b11.json")
	st, err := os.Stat(file)
	if err != nil || (posixModes && st.Mode().Perm() != 0o600) {
		t.Fatalf("cache file: %v %v", st, err)
	}
	// Second scan served from memory, a fresh CLI serves it from disk.
	if _, err := f.cli.Scan(t.Context(), img); err != nil || len(f.calls(t)) != 2 {
		t.Fatalf("rescanned: %v %d", err, len(f.calls(t)))
	}
	other := NewCLI(CLIOptions{Binary: f.cli.opts.Binary, CacheDir: f.cli.opts.CacheDir, CacheTTL: time.Hour, Now: f.cli.opts.Now})
	img2 := img
	img2.Container = "sidecar"
	if _, ok := other.Peek(img2); ok {
		t.Fatal("peek read the disk")
	}
	c, ok := other.Cached(img2)
	if !ok || c.Container != "sidecar" || c.Counts[security.SeverityHigh] != 2 {
		t.Fatalf("disk cache = %+v %v", c, ok)
	}
	if _, ok := other.Peek(img2); !ok {
		t.Fatal("disk hit not kept in memory")
	}
	// TTL: stale results are rescanned.
	f.advance(2 * time.Hour)
	if _, ok := f.cli.Cached(img); ok {
		t.Fatal("stale result served")
	}
	if _, err := f.cli.Scan(t.Context(), img); err != nil || len(f.calls(t)) != 3 {
		t.Fatalf("stale not rescanned: %v %d", err, len(f.calls(t)))
	}
}

func TestCLIScanWithoutDigestNotCachedOnDisk(t *testing.T) {
	f := newFakeCLI(t, "ok", CLIOptions{})
	img := Image{Container: "app", Image: "alpine:3.18.0"}
	if _, err := f.cli.Scan(t.Context(), img); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(f.cli.opts.CacheDir)
	if len(entries) != 0 {
		t.Fatalf("cache dir = %v", entries)
	}
	if calls := f.calls(t); len(calls) != 1 || !strings.HasSuffix(calls[0], "-- alpine:3.18.0") {
		t.Fatalf("calls = %q", calls)
	}
	if _, ok := f.cli.Peek(img); !ok {
		t.Fatal("result not kept in memory")
	}
}

func TestCLIFailuresAndTimeout(t *testing.T) {
	f := newFakeCLI(t, "fail", CLIOptions{})
	img := Image{Container: "app", Image: "nope:1", Digest: testDigest}
	r, err := f.cli.Scan(t.Context(), img)
	if err == nil || !strings.Contains(r.Err, "image not found") || r.Source != SourceCLI {
		t.Fatalf("failed scan = %+v %v", r, err)
	}
	if _, ok := f.cli.Cached(img); ok {
		t.Fatal("failure cached")
	}

	s := newFakeCLI(t, "sleep", CLIOptions{Timeout: 200 * time.Millisecond})
	start := time.Now()
	if _, err := s.cli.Scan(t.Context(), Image{Image: "slow:1"}); err == nil || !errors.Is(err, context.DeadlineExceeded) && !strings.Contains(err.Error(), "deadline") {
		t.Fatalf("timeout err = %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("timeout not enforced")
	}
	if _, err := s.cli.Scan(t.Context(), Image{Image: "--config=/etc/passwd"}); err == nil {
		t.Fatal("option-like image accepted")
	}
}

func TestCLIConcurrentScansDeduplicated(t *testing.T) {
	f := newFakeCLI(t, "ok", CLIOptions{Concurrency: 5})
	if cap(f.cli.sem) != MaxConcurrency {
		t.Fatalf("concurrency = %d", cap(f.cli.sem))
	}
	img := Image{Container: "app", Image: "alpine:3.18.0", Digest: testDigest}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if _, err := f.cli.Scan(t.Context(), img); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if n := len(f.calls(t)); n != 1 {
		t.Fatalf("trivy ran %d times", n)
	}
}

func TestCLIAbsentOrDisabled(t *testing.T) {
	absent := NewCLI(CLIOptions{Binary: filepath.Join(t.TempDir(), "no-trivy")})
	if absent.Available() || absent.Describe() != "" {
		t.Fatal("absent scanner available")
	}
	if _, err := absent.Scan(t.Context(), Image{Image: "busybox:1.36"}); !errors.Is(err, ErrScannerNotFound) {
		t.Fatalf("err = %v", err)
	}
	if _, err := absent.ProbeVersion(t.Context()); !errors.Is(err, ErrScannerNotFound) {
		t.Fatalf("probe err = %v", err)
	}
	disabled := NewCLI(CLIOptions{Enabled: TrivyDisabled})
	if disabled.Available() {
		t.Fatal("disabled scanner available")
	}
	if _, err := disabled.Scan(t.Context(), Image{Image: "busybox:1.36"}); !errors.Is(err, ErrScannerDisabled) {
		t.Fatalf("err = %v", err)
	}
}

func vulnReport(name, kind, owner, container string, rv string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "aquasecurity.github.io/v1alpha1", "kind": "VulnerabilityReport",
		"metadata": map[string]any{
			"name": name, "namespace": "payments", "uid": "uid-" + name, "resourceVersion": rv,
			"labels": map[string]any{
				LabelResourceKind: kind, LabelResourceName: owner, LabelResourceNamespace: "payments",
				LabelContainerName: container,
			},
		},
		"report": map[string]any{
			"updateTimestamp": "2026-01-01T10:00:00Z",
			"registry":        map[string]any{"server": "index.docker.io"},
			"artifact":        map[string]any{"repository": "library/busybox", "tag": "latest", "digest": testDigest},
			"summary":         map[string]any{"criticalCount": int64(1), "highCount": int64(1)},
			"vulnerabilities": []any{
				map[string]any{"vulnerabilityID": "CVE-2024-0002", "resource": "libcrypto3", "installedVersion": "3.0", "fixedVersion": "3.1", "severity": "HIGH", "title": "t2", "primaryLink": "https://avd/2"},
				map[string]any{"vulnerabilityID": "CVE-2024-0001", "resource": "busybox", "installedVersion": "1.36", "severity": "CRITICAL", "title": "t1", "links": []any{"https://nvd/1"}},
				map[string]any{"vulnerabilityID": "CVE-2024-0003", "resource": "zlib", "installedVersion": "1", "severity": "UNKNOWN"},
			},
		},
	}}
}

func TestFromVulnerabilityReport(t *testing.T) {
	r, own, err := FromVulnerabilityReport(vulnReport("replicaset-risky-abc-risky", "ReplicaSet", "risky-abc", "risky", "1"))
	if err != nil {
		t.Fatal(err)
	}
	if own != (Owner{Kind: "ReplicaSet", Namespace: "payments", Name: "risky-abc", Container: "risky"}) {
		t.Fatalf("owner = %+v", own)
	}
	if r.Image != "busybox:latest" || r.Digest != testDigest || r.Source != SourceOperator || r.Container != "risky" ||
		!r.Scanned.Equal(time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)) {
		t.Fatalf("report = %+v", r)
	}
	if len(r.Vulns) != 3 || r.Vulns[0].ID != "CVE-2024-0001" || r.Vulns[0].URL != "https://nvd/1" || r.Vulns[1].Fixed != "3.1" ||
		r.Vulns[2].Severity != security.SeverityInfo {
		t.Fatalf("vulns = %+v", r.Vulns)
	}
	if r.Counts[security.SeverityCritical] != 1 || r.Counts[security.SeverityHigh] != 1 || r.Total() != 3 {
		t.Fatalf("counts = %v", r.Counts)
	}
	bad := vulnReport("x", "", "", "", "1")
	if _, _, err := FromVulnerabilityReport(bad); err == nil {
		t.Fatal("report without owner labels accepted")
	}
	if got := imageName("ghcr.io", "acme/api", "", testDigest); got != "ghcr.io/acme/api@"+testDigest {
		t.Fatalf("image name = %q", got)
	}
}

func TestOperatorCache(t *testing.T) {
	c := NewOperatorCache()
	objs := []k8sruntime.Object{
		vulnReport("a", "ReplicaSet", "risky-abc", "risky", "1"),
		vulnReport("b", "StatefulSet", "db", "db", "1"),
		vulnReport("bad", "", "", "", "1"),
	}
	x := c.Index(objs)
	if x.Len() != 2 || len(x.ByOwner("ReplicaSet", "payments", "risky-abc")) != 1 || len(x.ByOwner("StatefulSet", "payments", "nope")) != 0 {
		t.Fatalf("index = %+v", x.All())
	}
	if c.Index(objs) != x {
		t.Fatal("unchanged reports re-indexed")
	}
	x2 := c.Index(objs[:1])
	if x2 == x || x2.Len() != 1 || len(c.entries) != 1 {
		t.Fatalf("index after delete = %d (%d entries)", x2.Len(), len(c.entries))
	}
	var nilIndex *OperatorIndex
	if nilIndex.Len() != 0 || nilIndex.ByOwner("a", "b", "c") != nil || nilIndex.All() != nil {
		t.Fatal("nil index")
	}
}

func TestReportFindings(t *testing.T) {
	target := resource.Ref{Kind: "deployments.apps", Namespace: "payments", Name: "risky"}
	r, _, err := FromVulnerabilityReport(vulnReport("a", "ReplicaSet", "risky-abc", "risky", "1"))
	if err != nil {
		t.Fatal(err)
	}
	dup := r
	dup.Container = "other"
	clean := Report{Image: "nginx:1.27", Source: SourceCLI, Counts: map[security.Severity]int{security.SeverityInfo: 3}}
	broken := Report{Image: "x:1", Err: "boom"}
	fs := ReportFindings(target, []Report{r, dup, clean, broken})
	if len(fs) != 1 {
		t.Fatalf("findings = %+v", fs)
	}
	f := fs[0]
	if f.RuleID != RuleVulnerableImage || f.Severity != security.SeverityCritical || f.Target != target || f.Source != SourceOperator ||
		f.Title != "image busybox:latest: 1 critical, 1 high, 1 info CVEs" || !strings.Contains(f.Detail, "CVE-2024-0001") {
		t.Fatalf("finding = %+v", f)
	}
}
