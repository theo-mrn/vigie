package wasm

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	experimentalsys "github.com/tetratelabs/wazero/experimental/sys"
	"github.com/tetratelabs/wazero/experimental/sysfs"
	"github.com/tetratelabs/wazero/sys"

	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

// Grant is one fs: permission: a file, or a directory and everything under
// it.
type Grant struct {
	// Path is the absolute path on this machine.
	Path string
	// Write allows creating, changing and deleting; reading is implied.
	Write bool
	// Home is true when the permission was relative to "~".
	Home bool
}

// ParseGrants returns the file grants of a permission set. Other
// permissions are ignored.
func ParseGrants(perms protocol.PermissionSet, home string) ([]Grant, error) {
	var out []Grant
	for _, p := range perms.Permissions() {
		if p.Kind != protocol.PermFSRead && p.Kind != protocol.PermFSWrite {
			continue
		}
		g := Grant{Path: p.Path, Write: p.Kind == protocol.PermFSWrite}
		if rest, ok := strings.CutPrefix(p.Path, "~"); ok {
			if home == "" {
				return nil, fmt.Errorf("permission %s: the home directory is unknown", p)
			}
			g.Home, g.Path = true, filepath.Join(home, filepath.FromSlash(rest))
		}
		g.Path = filepath.Clean(filepath.FromSlash(g.Path))
		out = append(out, g)
	}
	return out, nil
}

// guestPath is a host path as the module sees it: slash-separated and
// without a Windows volume name.
func guestPath(p string) string {
	p = filepath.ToSlash(strings.TrimPrefix(p, filepath.VolumeName(p)))
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return path.Clean(p)
}

// mount is a directory pre-opened for the module.
type mount struct {
	guest string
	fs    *scopedFS
}

// openMounts opens the directories holding the granted paths. A granted
// directory is mounted itself; a granted file, or a path that does not
// exist yet, through its parent, of which the module sees nothing else. A
// path whose parent does not exist is left out: the module finds nothing
// there, as it would without Vigie.
func openMounts(grants []Grant) ([]mount, error) {
	var out []mount
	for _, g := range grants {
		dir := g.Path
		if st, err := os.Stat(dir); err != nil || !st.IsDir() {
			dir = filepath.Dir(dir)
		}
		guest := guestPath(dir)
		if slices.ContainsFunc(out, func(m mount) bool { return m.guest == guest }) {
			continue
		}
		root, err := os.OpenRoot(dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			for _, m := range out {
				_ = m.fs.root.Close()
			}
			return nil, fmt.Errorf("open granted directory: %w", err)
		}
		out = append(out, mount{guest: guest, fs: &scopedFS{root: root, rules: rulesFor(dir, grants)}})
	}
	return out, nil
}

// rule allows a subtree of a mount ("." is all of it).
type rule struct {
	path  string
	write bool
}

// rulesFor projects every grant on a mounted directory. The module resolves
// a path on the longest matching mount only, so each mount has to know
// every grant that reaches into it.
func rulesFor(dir string, grants []Grant) []rule {
	var out []rule
	for _, g := range grants {
		if rel, err := filepath.Rel(g.Path, dir); err == nil && filepath.IsLocal(rel) {
			out = append(out, rule{path: ".", write: g.Write})
		} else if rel, err := filepath.Rel(dir, g.Path); err == nil && filepath.IsLocal(rel) {
			out = append(out, rule{path: filepath.ToSlash(rel), write: g.Write})
		}
	}
	return out
}

// scopedFS is a directory as a module sees it: only what rules allow. All
// accesses go through os.Root, so neither ".." nor a symbolic link leads
// out of the directory, whatever happens to it meanwhile.
type scopedFS struct {
	experimentalsys.UnimplementedFS
	root  *os.Root
	rules []rule
}

func cleanName(name string) string {
	return path.Clean(strings.TrimPrefix(name, "/"))
}

// allowed reports whether name may be read, or written.
func (s *scopedFS) allowed(name string, write bool) bool {
	return slices.ContainsFunc(s.rules, func(r rule) bool {
		if write && !r.write {
			return false
		}
		return r.path == "." || name == r.path || strings.HasPrefix(name, r.path+"/")
	})
}

// check returns the errno refusing an access, 0 when it is allowed. What
// cannot be read does not exist for the module.
func (s *scopedFS) check(name string, write bool) experimentalsys.Errno {
	switch {
	case !s.allowed(name, false):
		return experimentalsys.ENOENT
	case write && !s.allowed(name, true):
		return experimentalsys.EROFS
	default:
		return 0
	}
}

const writeFlags = experimentalsys.O_RDWR | experimentalsys.O_WRONLY | experimentalsys.O_APPEND |
	experimentalsys.O_CREAT | experimentalsys.O_TRUNC

// OpenFile implements experimentalsys.FS.
func (s *scopedFS) OpenFile(name string, flag experimentalsys.Oflag, perm fs.FileMode) (experimentalsys.File, experimentalsys.Errno) {
	name = cleanName(name)
	write := flag&writeFlags != 0
	if name == "." && !s.allowed(name, false) {
		// The mount of a single granted file: an empty directory.
		return hiddenDir{}, 0
	}
	if errno := s.check(name, write); errno != 0 {
		return nil, errno
	}
	// AdaptFS turns an fs.File into a WASI file; opener makes it open with
	// the requested flags, which fs.FS cannot express.
	o := &opener{root: s.root, flag: osFlags(flag), perm: perm & 0o777}
	f, errno := (&sysfs.AdaptFS{FS: o}).OpenFile(name, flag, perm)
	if errno != 0 {
		return nil, toErrno(o.err)
	}
	return &file{File: f, f: o.opened}, 0
}

// opener is an fs.FS opening files of root with given flags. It keeps the
// last file and error for what fs.FS loses.
type opener struct {
	root   *os.Root
	flag   int
	perm   fs.FileMode
	opened *os.File
	err    error
}

func (o *opener) Open(name string) (fs.File, error) {
	f, err := o.root.OpenFile(name, o.flag, o.perm)
	if err != nil {
		o.err = err
		return nil, err
	}
	o.opened = f
	return f, nil
}

// file adds to an adapted file the operations fs.File has no room for.
type file struct {
	experimentalsys.File
	f *os.File
}

func (f *file) Truncate(size int64) experimentalsys.Errno { return toErrno(f.f.Truncate(size)) }
func (f *file) Sync() experimentalsys.Errno               { return toErrno(f.f.Sync()) }
func (f *file) Datasync() experimentalsys.Errno           { return toErrno(f.f.Sync()) }

// hiddenDir stands for a mounted directory the module may not list: it
// looks empty, without any information about the real one.
type hiddenDir struct {
	experimentalsys.UnimplementedFile
}

func (hiddenDir) IsDir() (bool, experimentalsys.Errno)                          { return true, 0 }
func (hiddenDir) Readdir(int) ([]experimentalsys.Dirent, experimentalsys.Errno) { return nil, 0 }
func (hiddenDir) Close() experimentalsys.Errno                                  { return 0 }
func (hiddenDir) Stat() (sys.Stat_t, experimentalsys.Errno) {
	return sys.Stat_t{Mode: fs.ModeDir | 0o500, Nlink: 1}, 0
}

// Stat implements experimentalsys.FS.
func (s *scopedFS) Stat(name string) (sys.Stat_t, experimentalsys.Errno) {
	return s.stat(name, s.root.Stat)
}

// Lstat implements experimentalsys.FS.
func (s *scopedFS) Lstat(name string) (sys.Stat_t, experimentalsys.Errno) {
	return s.stat(name, s.root.Lstat)
}

func (s *scopedFS) stat(name string, stat func(string) (fs.FileInfo, error)) (sys.Stat_t, experimentalsys.Errno) {
	name = cleanName(name)
	if name == "." && !s.allowed(name, false) {
		return hiddenDir{}.Stat()
	}
	if errno := s.check(name, false); errno != 0 {
		return sys.Stat_t{}, errno
	}
	info, err := stat(name)
	if err != nil {
		return sys.Stat_t{}, toErrno(err)
	}
	return sys.NewStat_t(info), 0
}

// Mkdir implements experimentalsys.FS.
func (s *scopedFS) Mkdir(name string, perm fs.FileMode) experimentalsys.Errno {
	name = cleanName(name)
	if errno := s.check(name, true); errno != 0 {
		return errno
	}
	return toErrno(s.root.Mkdir(name, perm&0o777))
}

// Rename implements experimentalsys.FS.
func (s *scopedFS) Rename(from, to string) experimentalsys.Errno {
	from, to = cleanName(from), cleanName(to)
	for _, name := range []string{from, to} {
		if errno := s.check(name, true); errno != 0 {
			return errno
		}
	}
	return toErrno(s.root.Rename(from, to))
}

// Rmdir implements experimentalsys.FS.
func (s *scopedFS) Rmdir(name string) experimentalsys.Errno { return s.remove(name, true) }

// Unlink implements experimentalsys.FS.
func (s *scopedFS) Unlink(name string) experimentalsys.Errno { return s.remove(name, false) }

func (s *scopedFS) remove(name string, dir bool) experimentalsys.Errno {
	name = cleanName(name)
	if errno := s.check(name, true); errno != 0 {
		return errno
	}
	info, err := s.root.Lstat(name)
	switch {
	case err != nil:
		return toErrno(err)
	case dir && !info.IsDir():
		return experimentalsys.ENOTDIR
	case !dir && info.IsDir():
		return experimentalsys.EISDIR
	}
	return toErrno(s.root.Remove(name))
}

// Symbolic and hard links stay unimplemented (ENOSYS): a module must not
// create new ways to reach a file.

// toErrno converts an error of os.Root; one that is not an operating
// system error means the path left the directory.
func toErrno(err error) experimentalsys.Errno {
	errno := experimentalsys.UnwrapOSError(err)
	var sysErr syscall.Errno
	if errno == experimentalsys.EIO && !errors.As(err, &sysErr) {
		return experimentalsys.EPERM
	}
	return errno
}

func osFlags(f experimentalsys.Oflag) int {
	flag := os.O_RDONLY
	switch {
	case f&experimentalsys.O_RDWR != 0:
		flag = os.O_RDWR
	case f&experimentalsys.O_WRONLY != 0:
		flag = os.O_WRONLY
	}
	for _, m := range []struct {
		wasi experimentalsys.Oflag
		os   int
	}{
		{experimentalsys.O_APPEND, os.O_APPEND},
		{experimentalsys.O_CREAT, os.O_CREATE},
		{experimentalsys.O_EXCL, os.O_EXCL},
		{experimentalsys.O_SYNC, os.O_SYNC},
		{experimentalsys.O_TRUNC, os.O_TRUNC},
	} {
		if f&m.wasi != 0 {
			flag |= m.os
		}
	}
	return flag
}
