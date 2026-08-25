package install

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

type entry struct {
	name     string
	body     string
	mode     int64
	typ      byte
	linkname string
	size     int64 // announced size override (tar)
}

func file(name, body string, mode int64) entry {
	return entry{name: name, body: body, mode: mode, typ: tar.TypeReg}
}

func makeTarGz(t *testing.T, entries ...entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Mode: e.mode, Typeflag: e.typ, Linkname: e.linkname, Size: int64(len(e.body))}
		if e.typ != tar.TypeReg {
			h.Size = 0
		}
		if e.size != 0 {
			h.Size = e.size
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if e.typ == tar.TypeReg {
			if _, err := tw.Write([]byte(e.body)); err != nil && e.size == 0 {
				t.Fatal(err)
			}
		}
	}
	// Close errors are expected for deliberately inconsistent sizes.
	_ = tw.Close()
	_ = gz.Close()
	return buf.Bytes()
}

func makeZip(t *testing.T, entries ...entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		h := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
		mode := fs.FileMode(e.mode)
		switch e.typ {
		case tar.TypeDir:
			mode |= fs.ModeDir
		case tar.TypeSymlink:
			mode |= fs.ModeSymlink
		}
		h.SetMode(mode)
		w, err := zw.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		body := e.body
		if e.typ == tar.TypeSymlink {
			body = e.linkname
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func extractBytes(t *testing.T, data []byte, format string, lim Limits) (string, error) {
	t.Helper()
	dir := t.TempDir()
	src := filepath.Join(dir, "archive."+format)
	if err := os.WriteFile(src, data, 0o600); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(dir, "out")
	return dest, Extract(src, dest, format, lim)
}

func assertPerm(t *testing.T, path string, want fs.FileMode) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode() & (fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky); got != want {
		t.Errorf("%s: mode %v, want %v", path, got, want)
	}
}

func TestExtractTarGzSanitizesModes(t *testing.T) {
	data := makeTarGz(t,
		entry{name: "bin/", typ: tar.TypeDir, mode: 0o777},
		file("bin/demo", "#!/bin/true", 0o4777), // setuid + world-writable
		file("vigie-plugin.yaml", "name: demo", 0o666),
		file("./README.md", "hi", 0o644),
	)
	dest, err := extractBytes(t, data, FormatTarGz, Limits{})
	if err != nil {
		t.Fatal(err)
	}
	assertPerm(t, filepath.Join(dest, "bin"), 0o700)
	assertPerm(t, filepath.Join(dest, "bin", "demo"), 0o700)
	assertPerm(t, filepath.Join(dest, "vigie-plugin.yaml"), 0o600)
	if b, _ := os.ReadFile(filepath.Join(dest, "README.md")); string(b) != "hi" {
		t.Errorf("README = %q", b)
	}
}

func TestExtractZipSanitizesModes(t *testing.T) {
	data := makeZip(t,
		file("bin/demo.exe", "MZ", 0o755),
		file("vigie-plugin.yaml", "name: demo", 0o644),
	)
	dest, err := extractBytes(t, data, FormatZip, Limits{})
	if err != nil {
		t.Fatal(err)
	}
	assertPerm(t, filepath.Join(dest, "bin", "demo.exe"), 0o700)
	assertPerm(t, filepath.Join(dest, "vigie-plugin.yaml"), 0o600)
}

func TestExtractRefusesUnsafeEntries(t *testing.T) {
	cases := []struct {
		name    string
		entries []entry
		want    string
	}{
		{"tar-slip", []entry{file("../evil", "x", 0o644)}, "path traversal"},
		{"tar-slip nested", []entry{file("bin/../../evil", "x", 0o644)}, "path traversal"},
		{"absolute", []entry{file("/etc/passwd", "x", 0o644)}, "absolute path"},
		{"backslash", []entry{file(`..\evil`, "x", 0o644)}, "invalid characters"},
		{"drive", []entry{file("C:/evil", "x", 0o644)}, "invalid characters"},
		{"symlink escaping", []entry{{name: "link", typ: tar.TypeSymlink, linkname: "/etc/passwd"}}, "links are not allowed"},
		{"symlink inside", []entry{file("a", "x", 0o644), {name: "b", typ: tar.TypeSymlink, linkname: "a"}}, "links are not allowed"},
		{"hardlink", []entry{{name: "h", typ: tar.TypeLink, linkname: "/etc/shadow"}}, "links are not allowed"},
		{"device", []entry{{name: "dev", typ: tar.TypeChar}}, "unsupported entry type"},
		{"fifo", []entry{{name: "fifo", typ: tar.TypeFifo}}, "unsupported entry type"},
		{"duplicate", []entry{file("a", "1", 0o644), file("a", "2", 0o644)}, "duplicate entry"},
		{"symlink then write through", []entry{{name: "d", typ: tar.TypeSymlink, linkname: "/tmp"}, file("d/x", "x", 0o644)}, "links are not allowed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dest, err := extractBytes(t, makeTarGz(t, tc.entries...), FormatTarGz, Limits{})
			if !errors.Is(err, ErrUnsafeArchive) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			// Nothing escaped the destination.
			if _, err := os.Lstat(filepath.Join(filepath.Dir(dest), "evil")); err == nil {
				t.Fatal("file written outside the destination")
			}
		})
	}
}

func TestExtractZipRefusesUnsafeEntries(t *testing.T) {
	cases := []struct {
		name    string
		entries []entry
		want    string
	}{
		{"zip-slip", []entry{file("../../evil", "x", 0o644)}, "path traversal"},
		{"absolute", []entry{file("/abs", "x", 0o644)}, "absolute path"},
		{"symlink", []entry{{name: "l", typ: tar.TypeSymlink, linkname: "../../etc", mode: 0o777}}, "links are not allowed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := extractBytes(t, makeZip(t, tc.entries...), FormatZip, Limits{})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestExtractLimits(t *testing.T) {
	big := strings.Repeat("a", 2048)
	t.Run("file too large", func(t *testing.T) {
		_, err := extractBytes(t, makeTarGz(t, file("big", big, 0o644)), FormatTarGz, Limits{MaxFile: 1024})
		if !errors.Is(err, ErrUnsafeArchive) || !strings.Contains(err.Error(), "exceeds") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("total too large (bomb)", func(t *testing.T) {
		_, err := extractBytes(t, makeTarGz(t, file("a", big, 0o644), file("b", big, 0o644)), FormatTarGz, Limits{MaxTotal: 3000})
		if !errors.Is(err, ErrUnsafeArchive) || !strings.Contains(err.Error(), "expands beyond") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("zip file too large", func(t *testing.T) {
		_, err := extractBytes(t, makeZip(t, file("big", big, 0o644)), FormatZip, Limits{MaxFile: 1024})
		if err == nil || !strings.Contains(err.Error(), "exceeds") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("too many entries", func(t *testing.T) {
		var es []entry
		for i := range 5 {
			es = append(es, file(strings.Repeat("f", i+1), "x", 0o644))
		}
		_, err := extractBytes(t, makeTarGz(t, es...), FormatTarGz, Limits{MaxEntries: 3})
		if !errors.Is(err, ErrUnsafeArchive) || !strings.Contains(err.Error(), "entries") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("truncated entry", func(t *testing.T) {
		_, err := extractBytes(t, makeTarGz(t, entry{name: "x", body: "short", typ: tar.TypeReg, size: 100}), FormatTarGz, Limits{})
		if err == nil {
			t.Fatal("truncated archive accepted")
		}
	})
	t.Run("not gzip", func(t *testing.T) {
		_, err := extractBytes(t, []byte("plain text"), FormatTarGz, Limits{})
		if !errors.Is(err, ErrUnsafeArchive) {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestCopyDirRefusesSymlinksAndSkipsVCS(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "vigie-plugin.yaml"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(src, ".git", "objects"), 0o755); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "copy")
	if err := CopyDir(src, dst, Limits{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dst, ".git")); err == nil {
		t.Error(".git copied")
	}
	if err := os.Symlink("/etc/passwd", filepath.Join(src, "link")); err != nil {
		t.Fatal(err)
	}
	err := CopyDir(src, filepath.Join(t.TempDir(), "copy2"), Limits{})
	if !errors.Is(err, ErrUnsafeArchive) {
		t.Fatalf("err = %v", err)
	}
}

func TestFormatOf(t *testing.T) {
	for name, want := range map[string]string{"a.tar.gz": FormatTarGz, "a.tgz": FormatTarGz, "a.zip": FormatZip, "a.tar": "", "checksums.txt": ""} {
		if got := FormatOf(name); got != want {
			t.Errorf("FormatOf(%q) = %q, want %q", name, got, want)
		}
	}
}
