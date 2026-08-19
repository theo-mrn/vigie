package install

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// Limits bound what a package may contain. Archives exceeding them are
// refused, never truncated.
type Limits struct {
	// MaxDownload bounds a downloaded archive or layer.
	MaxDownload int64
	// MaxFile bounds one extracted file.
	MaxFile int64
	// MaxTotal bounds the sum of extracted file sizes.
	MaxTotal int64
	// MaxEntries bounds the number of archive entries.
	MaxEntries int
}

// DefaultLimits are generous for a plugin (a few static binaries) and
// small enough to stop decompression bombs.
var DefaultLimits = Limits{
	MaxDownload: 256 << 20,
	MaxFile:     256 << 20,
	MaxTotal:    512 << 20,
	MaxEntries:  4096,
}

func (l Limits) orDefault() Limits {
	if l.MaxDownload <= 0 {
		l.MaxDownload = DefaultLimits.MaxDownload
	}
	if l.MaxFile <= 0 {
		l.MaxFile = DefaultLimits.MaxFile
	}
	if l.MaxTotal <= 0 {
		l.MaxTotal = DefaultLimits.MaxTotal
	}
	if l.MaxEntries <= 0 {
		l.MaxEntries = DefaultLimits.MaxEntries
	}
	return l
}

// ErrUnsafeArchive is wrapped by every refusal of an archive entry.
var ErrUnsafeArchive = errors.New("unsafe archive")

// Archive formats.
const (
	FormatTarGz = "tar.gz"
	FormatZip   = "zip"
)

// FormatOf returns the archive format of a file name ("" if unsupported).
func FormatOf(name string) string {
	switch {
	case strings.HasSuffix(name, ".tar.gz"), strings.HasSuffix(name, ".tgz"):
		return FormatTarGz
	case strings.HasSuffix(name, ".zip"):
		return FormatZip
	default:
		return ""
	}
}

// Extract unpacks the archive at src into dest (created 0700, must be
// empty or absent). Only regular files and directories are accepted:
// symbolic links, hard links, devices and FIFOs are refused, as are
// absolute names, ".." components, backslashes, duplicates and entries
// beyond the limits. Directories are created 0700, files 0600, or 0700
// when any executable bit was set (setuid, setgid and sticky bits are
// dropped).
func Extract(src, dest, format string, lim Limits) error {
	lim = lim.orDefault()
	if err := os.MkdirAll(dest, 0o700); err != nil {
		return err
	}
	x := &extractor{dest: dest, lim: lim}
	switch format {
	case FormatTarGz:
		return x.tarGz(src)
	case FormatZip:
		return x.zip(src)
	default:
		return fmt.Errorf("unsupported archive format %q (want .tar.gz or .zip)", format)
	}
}

type extractor struct {
	dest    string
	lim     Limits
	entries int
	total   int64
}

func unsafeEntry(name, format string, args ...any) error {
	return fmt.Errorf("%w: %q: %s", ErrUnsafeArchive, clipName(name), fmt.Sprintf(format, args...))
}

func clipName(s string) string {
	if len(s) > 120 {
		return s[:120] + "…"
	}
	return s
}

// target validates an entry name and returns its destination path ("" for
// the archive root itself).
func (x *extractor) target(name string) (string, error) {
	switch {
	case name == "":
		return "", unsafeEntry(name, "empty name")
	case !utf8.ValidString(name) || strings.ContainsAny(name, "\x00\\:"):
		return "", unsafeEntry(name, "invalid characters in name")
	case strings.HasPrefix(name, "/") || filepath.IsAbs(name) || filepath.VolumeName(name) != "":
		return "", unsafeEntry(name, "absolute path")
	}
	for seg := range strings.SplitSeq(strings.TrimSuffix(name, "/"), "/") {
		if seg == ".." {
			return "", unsafeEntry(name, "path traversal")
		}
	}
	clean := path.Clean(name)
	if clean == "." {
		return "", nil
	}
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return "", unsafeEntry(name, "path traversal")
	}
	p := filepath.Join(x.dest, filepath.FromSlash(clean))
	rel, err := filepath.Rel(x.dest, p)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", unsafeEntry(name, "path traversal")
	}
	return p, nil
}

func (x *extractor) count(name string, size int64) error {
	x.entries++
	if x.entries > x.lim.MaxEntries {
		return unsafeEntry(name, "more than %d entries", x.lim.MaxEntries)
	}
	if size > x.lim.MaxFile {
		return unsafeEntry(name, "file of %d bytes exceeds the %d bytes limit", size, x.lim.MaxFile)
	}
	if size < 0 {
		return unsafeEntry(name, "negative size")
	}
	if x.total+size > x.lim.MaxTotal {
		return unsafeEntry(name, "archive expands beyond %d bytes", x.lim.MaxTotal)
	}
	return nil
}

func (x *extractor) mkdir(p string) error {
	if p == "" {
		return nil
	}
	if err := os.MkdirAll(p, 0o700); err != nil {
		return err
	}
	// MkdirAll does not change an existing directory's mode, and
	// directories are always ours here.
	return os.Chmod(p, 0o700) //nolint:gosec // a directory: 0700 is owner-only
}

// file writes one regular file of the announced size. O_EXCL refuses
// duplicates (an entry replacing an earlier one).
func (x *extractor) file(name, p string, mode fs.FileMode, size int64, r io.Reader) error {
	if p == "" {
		return unsafeEntry(name, "file at the archive root")
	}
	if err := x.count(name, size); err != nil {
		return err
	}
	if err := x.mkdir(filepath.Dir(p)); err != nil {
		return err
	}
	perm := fs.FileMode(0o600)
	if mode&0o111 != 0 {
		perm = 0o700
	}
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			return unsafeEntry(name, "duplicate entry")
		}
		return err
	}
	n, err := io.Copy(f, io.LimitReader(r, size+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("extract %s: %w", clipName(name), err)
	}
	if n != size {
		return unsafeEntry(name, "size mismatch (%d bytes announced, %d read)", size, n)
	}
	x.total += n
	return nil
}

func (x *extractor) tarGz(src string) error {
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("%w: not a gzip stream: %w", ErrUnsafeArchive, err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("%w: corrupt tar: %w", ErrUnsafeArchive, err)
		}
		p, err := x.target(h.Name)
		if err != nil {
			return err
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if err := x.count(h.Name, 0); err != nil {
				return err
			}
			if err := x.mkdir(p); err != nil {
				return err
			}
		case tar.TypeReg, tar.TypeRegA: //nolint:staticcheck // old archivers still write TypeRegA
			perm := fs.FileMode(h.Mode & 0o777) // masked to the permission bits
			if err := x.file(h.Name, p, perm, h.Size, tr); err != nil {
				return err
			}
		case tar.TypeSymlink, tar.TypeLink:
			return unsafeEntry(h.Name, "links are not allowed (target %q)", clipName(h.Linkname))
		default:
			return unsafeEntry(h.Name, "unsupported entry type %q", string(h.Typeflag))
		}
	}
}

func (x *extractor) zip(src string) error {
	zr, err := zip.OpenReader(src)
	if err != nil {
		return fmt.Errorf("%w: corrupt zip: %w", ErrUnsafeArchive, err)
	}
	defer zr.Close()
	for _, zf := range zr.File {
		p, err := x.target(zf.Name)
		if err != nil {
			return err
		}
		mode := zf.Mode()
		switch {
		case mode.IsDir():
			if err := x.count(zf.Name, 0); err != nil {
				return err
			}
			if err := x.mkdir(p); err != nil {
				return err
			}
		case mode.IsRegular():
			if zf.UncompressedSize64 > uint64(x.lim.MaxFile) { //nolint:gosec // MaxFile is positive (orDefault)
				return unsafeEntry(zf.Name, "file of %d bytes exceeds the %d bytes limit", zf.UncompressedSize64, x.lim.MaxFile)
			}
			rc, err := zf.Open()
			if err != nil {
				return fmt.Errorf("%w: %w", ErrUnsafeArchive, err)
			}
			err = x.file(zf.Name, p, mode.Perm(), int64(zf.UncompressedSize64), rc) //nolint:gosec // bounded just above
			_ = rc.Close()
			if err != nil {
				return err
			}
		case mode&fs.ModeSymlink != 0:
			return unsafeEntry(zf.Name, "links are not allowed")
		default:
			return unsafeEntry(zf.Name, "unsupported entry type %s", mode.Type())
		}
	}
	return nil
}
