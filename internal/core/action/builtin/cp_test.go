package builtin

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/remotecommand"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/cluster"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

type cpFakeExec struct {
	opts     *corev1.PodExecOptions
	stdout   []byte
	stderr   string
	received []byte
	err      error
}

func (e *cpFakeExec) Stream(o remotecommand.StreamOptions) error {
	return e.StreamWithContext(context.Background(), o)
}

func (e *cpFakeExec) StreamWithContext(_ context.Context, o remotecommand.StreamOptions) error {
	if o.Stdin != nil {
		b, err := io.ReadAll(o.Stdin)
		if err != nil {
			return err
		}
		e.received = b
	}
	if o.Stdout != nil && len(e.stdout) > 0 {
		if _, err := o.Stdout.Write(e.stdout); err != nil {
			return err
		}
	}
	if o.Stderr != nil && e.stderr != "" {
		_, _ = io.WriteString(o.Stderr, e.stderr)
	}
	return e.err
}

func cpFixture(t *testing.T, objs []runtime.Object) (*fixture, *cpFakeExec) {
	t.Helper()
	fe := &cpFakeExec{}
	f := newFixture(t, objs, func(d *Deps) {
		d.Exec = func(_ *cluster.Session, _, _ string, opts *corev1.PodExecOptions) (remotecommand.Executor, error) {
			fe.opts = opts
			return fe, nil
		}
	})
	return f, fe
}

func makeTarBytes(t *testing.T, entries []tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		typ := e.typ
		if typ == 0 {
			typ = tar.TypeReg
		}
		hdr := &tar.Header{
			Name:     e.name,
			Mode:     0o644,
			Typeflag: typ,
			Linkname: e.linkname,
			Size:     int64(len(e.body)),
		}
		if typ == tar.TypeDir {
			hdr.Mode = 0o755
			hdr.Size = 0
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if typ == tar.TypeReg && len(e.body) > 0 {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

type tarEntry struct {
	name     string
	body     string
	typ      byte
	linkname string
}

func TestPodCPFromPodFileAndDir(t *testing.T) {
	pod := runningPod("payments", "api-1", nil)
	f, fe := cpFixture(t, []runtime.Object{pod})
	pods := f.kind(resource.Pods)

	// Single file to explicit local file path.
	dstFile := filepath.Join(t.TempDir(), "copied.log")
	fe.stdout = makeTarBytes(t, []tarEntry{{name: "app.log", body: "hello log\n"}})
	res, err := f.run(IDPodCP, target(pods, map[string]string{
		"direction": "from-pod",
		"podPath":   "/tmp/app.log",
		"localPath": dstFile,
	}, ref("payments", "api-1")))
	if err != nil {
		t.Fatalf("from-pod file: %v", err)
	}
	if fe.opts.TTY || !fe.opts.Stderr || !fe.opts.Stdout {
		t.Fatalf("exec opts = %+v", fe.opts)
	}
	if strings.Join(fe.opts.Command, " ") != "tar cf - -C /tmp app.log" {
		t.Fatalf("command = %v", fe.opts.Command)
	}
	got, err := os.ReadFile(dstFile)
	if err != nil || string(got) != "hello log\n" {
		t.Fatalf("copied file = %q, err %v", got, err)
	}
	wantContains(t, res.Message, "Copied 1 file(s)", "10 B")

	// Directory to new local directory.
	dstDir := filepath.Join(t.TempDir(), "out")
	fe.stdout = makeTarBytes(t, []tarEntry{
		{name: "data/", typ: tar.TypeDir},
		{name: "data/a.txt", body: "alpha"},
		{name: "data/sub/", typ: tar.TypeDir},
		{name: "data/sub/b.txt", body: "beta"},
	})
	res, err = f.run(IDPodCP, target(pods, map[string]string{
		"direction": "from-pod",
		"podPath":   "/var/data",
		"localPath": dstDir,
	}, ref("payments", "api-1")))
	if err != nil {
		t.Fatalf("from-pod dir: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(dstDir, "a.txt")); err != nil || string(b) != "alpha" {
		t.Fatalf("a.txt = %q, err %v", b, err)
	}
	if b, err := os.ReadFile(filepath.Join(dstDir, "sub", "b.txt")); err != nil || string(b) != "beta" {
		t.Fatalf("sub/b.txt = %q, err %v", b, err)
	}
	wantContains(t, res.Message, "Copied 2 file(s)")

	// Preview warns when local path already exists.
	p := f.plan(IDPodCP, target(pods, map[string]string{
		"direction": "from-pod",
		"podPath":   "/tmp/app.log",
		"localPath": dstFile,
	}, ref("payments", "api-1")))
	wantContains(t, p.Preview.Summary, "already exists and may be overwritten")
}

func TestPodCPToPodFileAndDir(t *testing.T) {
	pod := runningPod("payments", "api-1", nil)
	f, fe := cpFixture(t, []runtime.Object{pod})
	pods := f.kind(resource.Pods)

	// Single file to non-trailing-slash podPath renames entry to path.Base(podPath).
	srcDir := t.TempDir()
	srcFile := filepath.Join(srcDir, "local.conf")
	if err := os.WriteFile(srcFile, []byte("k=v\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := f.plan(IDPodCP, target(pods, map[string]string{
		"direction": "to-pod",
		"podPath":   "/etc/app.conf",
		"localPath": srcFile,
	}, ref("payments", "api-1")))
	wantContains(t, p.Preview.Summary, "Copy to pod", "writes directly into the running container")

	res, err := f.run(IDPodCP, target(pods, map[string]string{
		"direction": "to-pod",
		"podPath":   "/etc/app.conf",
		"localPath": srcFile,
	}, ref("payments", "api-1")))
	if err != nil {
		t.Fatalf("to-pod file: %v", err)
	}
	if strings.Join(fe.opts.Command, " ") != "tar xf - -C /etc" {
		t.Fatalf("command = %v", fe.opts.Command)
	}
	if !fe.opts.Stdin || fe.opts.TTY || !fe.opts.Stderr {
		t.Fatalf("opts = %+v", fe.opts)
	}
	tr := tar.NewReader(bytes.NewReader(fe.received))
	hdr, err := tr.Next()
	if err != nil || hdr.Name != "app.conf" {
		t.Fatalf("tar entry = %+v, err %v", hdr, err)
	}
	body, _ := io.ReadAll(tr)
	if string(body) != "k=v\n" {
		t.Fatalf("tar body = %q", body)
	}
	wantContains(t, res.Message, "Copied 1 file(s)")

	// Directory with an escaping symlink: escaping symlink is skipped.
	subDir := filepath.Join(srcDir, "bundle")
	if err := os.MkdirAll(subDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "ok.txt"), []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../etc/passwd", filepath.Join(subDir, "escape")); err != nil {
		t.Fatal(err)
	}
	if _, err := f.run(IDPodCP, target(pods, map[string]string{
		"direction": "to-pod",
		"podPath":   "/app/data",
		"localPath": subDir,
	}, ref("payments", "api-1"))); err != nil {
		t.Fatalf("to-pod dir: %v", err)
	}
	if strings.Join(fe.opts.Command, " ") != "tar xf - -C /app/data" {
		t.Fatalf("command = %v", fe.opts.Command)
	}
	var names []string
	tr = tar.NewReader(bytes.NewReader(fe.received))
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, h.Name)
	}
	if len(names) != 1 || names[0] != "ok.txt" {
		t.Fatalf("expected escaping symlink skipped, got entries %v", names)
	}
}

func TestPodCPSecurityRejections(t *testing.T) {
	t.Run("zip-slip dotdot", func(t *testing.T) {
		data := makeTarBytes(t, []tarEntry{{name: "../evil.txt", body: "pwn"}})
		_, _, err := extractTar(bytes.NewReader(data), t.TempDir()+"/", "evil.txt")
		wantErrContains(t, err, "..")
	})

	t.Run("absolute path in tar", func(t *testing.T) {
		data := makeTarBytes(t, []tarEntry{{name: "/etc/passwd", body: "pwn"}})
		_, _, err := extractTar(bytes.NewReader(data), t.TempDir()+"/", "passwd")
		wantErrContains(t, err, "absolute")
	})

	t.Run("symlink escape", func(t *testing.T) {
		data := makeTarBytes(t, []tarEntry{
			{name: "dir/", typ: tar.TypeDir},
			{name: "dir/bad", typ: tar.TypeSymlink, linkname: "../../outside"},
		})
		_, _, err := extractTar(bytes.NewReader(data), t.TempDir()+"/", "dir")
		wantErrContains(t, err, "escapes destination")
	})

	t.Run("hardlink escape", func(t *testing.T) {
		data := makeTarBytes(t, []tarEntry{
			{name: "dir/hl", typ: tar.TypeLink, linkname: "../outside"},
		})
		_, _, err := extractTar(bytes.NewReader(data), t.TempDir()+"/", "dir")
		wantErrContains(t, err, "..")
	})

	t.Run("size cap exceeded", func(t *testing.T) {
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		hdr := &tar.Header{
			Name:     "huge.bin",
			Mode:     0o644,
			Typeflag: tar.TypeReg,
			Size:     maxCPBytes + 1,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		_, _, err := extractTar(bytes.NewReader(buf.Bytes()), filepath.Join(t.TempDir(), "huge.bin"), "huge.bin")
		wantErrContains(t, err, "exceeds maximum allowed size")
	})
}

func TestPodCPErrorsAndResolveParams(t *testing.T) {
	pod := runningPod("payments", "api-1", nil, corev1.Container{Name: "app"}, corev1.Container{Name: "not-running"})
	pod.Status.ContainerStatuses[1].State = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}
	f, fe := cpFixture(t, []runtime.Object{pod})
	pods := f.kind(resource.Pods)

	act, _ := f.reg.Get(IDPodCP)
	params, err := act.(action.ParamResolver).ResolveParams(context.Background(), target(pods, nil, ref("payments", "api-1")))
	if err != nil {
		t.Fatal(err)
	}
	if len(params[1].Choices) != 1 || params[1].Choices[0] != "app" {
		t.Fatalf("expected only running container in choices, got %v", params[1].Choices)
	}

	_, err = f.exec.Plan(context.Background(), IDPodCP, target(pods, map[string]string{
		"direction": "from-pod",
		"podPath":   "relative/path",
		"localPath": "/tmp/x",
	}, ref("payments", "api-1")))
	wantErrContains(t, err, "absolute path starting with '/'")

	_, err = f.exec.Plan(context.Background(), IDPodCP, target(pods, map[string]string{
		"direction": "to-pod",
		"podPath":   "/tmp/x",
		"localPath": filepath.Join(t.TempDir(), "missing.txt"),
	}, ref("payments", "api-1")))
	wantErrContains(t, err, "not accessible")

	// Exec failure surfaces stderr.
	fe.err = errors.New("exit status 2")
	fe.stderr = "tar: /no/such: No such file or directory\n"
	_, err = f.run(IDPodCP, target(pods, map[string]string{
		"direction": "from-pod",
		"podPath":   "/no/such",
		"localPath": filepath.Join(t.TempDir(), "out"),
	}, ref("payments", "api-1")))
	wantErrContains(t, err, "No such file or directory")
}
