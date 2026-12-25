package builtin

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/remotecommand"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

const (
	cpFromPod  = "from-pod"
	cpToPod    = "to-pod"
	maxCPBytes = 256 << 20 // 256 MiB transfer safety cap
)

var _ action.ParamResolver = (*podCPAction)(nil)

// podCPAction copies files or directories between the local machine and a
// running pod container using tar over pods/exec (non-TTY).
type podCPAction struct{ env *env }

func (a *podCPAction) Descriptor() action.Descriptor {
	return descriptor(action.Descriptor{
		ID: IDPodCP, Title: "Copy files", Key: "", Writes: true, Audit: true,
		Params: []action.Param{
			{Name: "direction", Prompt: "Direction", Choices: []string{cpFromPod, cpToPod}, Default: cpFromPod},
			{Name: "container", Prompt: "Container", Default: Auto},
			{Name: "podPath", Prompt: "Path in container (absolute, e.g. /tmp/app.log)"},
			{Name: "localPath", Prompt: "Local path (e.g. ./app.log)"},
		},
	})
}

func (a *podCPAction) Applies(k resource.Kind) bool {
	return is(k, resource.Pods) && k.Can("get")
}

// ResolveParams implements action.ParamResolver: offers running containers as
// choices and picks the default with defaultContainer.
func (a *podCPAction) ResolveParams(ctx context.Context, t action.Target) ([]action.Param, error) {
	params := a.Descriptor().Params
	if len(t.Refs) == 0 {
		return params, errNoTarget(IDPodCP)
	}
	sess, err := a.env.session(ctx, t)
	if err != nil {
		return params, err
	}
	pod, rowContainer, err := cachedPod(ctx, sess, t)
	if err != nil {
		return params, err
	}
	var running []string
	for _, name := range containerNames(pod) {
		if containerRunning(pod, name) {
			running = append(running, name)
		}
	}
	if len(running) == 0 {
		return params, nil
	}
	params[1].Choices = running
	params[1].Default = defaultContainer(pod, running, rowContainer, t.Params["container"])
	return params, nil
}

type cpSpec struct {
	pt           podTarget
	direction    string
	podPath      string // raw validated path (preserves trailing slash)
	cleanPodPath string // path.Clean(podPath)
	localPath    string // expanded local path
}

func (a *podCPAction) resolve(ctx context.Context, t action.Target) (cpSpec, error) {
	if len(t.Refs) == 0 {
		return cpSpec{}, errNoTarget(IDPodCP)
	}
	dir := strings.TrimSpace(t.Params["direction"])
	if dir == "" {
		dir = cpFromPod
	}
	if dir != cpFromPod && dir != cpToPod {
		return cpSpec{}, userErrorf("invalid direction %q (must be %s or %s)", dir, cpFromPod, cpToPod)
	}
	podPath := strings.TrimSpace(t.Params["podPath"])
	if podPath == "" || !strings.HasPrefix(podPath, "/") {
		return cpSpec{}, userErrorf("podPath %q must be an absolute path starting with '/'", podPath)
	}
	localRaw := strings.TrimSpace(t.Params["localPath"])
	if localRaw == "" {
		return cpSpec{}, userErrorf("localPath must not be empty")
	}
	localPath := expandHome(localRaw)
	pt, err := resolvePod(ctx, a.env, t)
	if err != nil {
		return cpSpec{}, err
	}
	if err := checkExecutable(pt); err != nil {
		return cpSpec{}, err
	}
	return cpSpec{
		pt:           pt,
		direction:    dir,
		podPath:      podPath,
		cleanPodPath: path.Clean(podPath),
		localPath:    localPath,
	}, nil
}

func (a *podCPAction) Preview(ctx context.Context, t action.Target) (action.Preview, error) {
	spec, err := a.resolve(ctx, t)
	if err != nil {
		return action.Preview{}, err
	}
	remote := fmt.Sprintf("%s/%s (%s):%s", spec.pt.pod.Namespace, spec.pt.pod.Name, spec.pt.container, spec.podPath)
	if spec.direction == cpFromPod {
		lines := []string{fmt.Sprintf("Copy from pod: %s -> %s", remote, spec.localPath)}
		if _, err := os.Stat(spec.localPath); err == nil {
			lines = append(lines, fmt.Sprintf("Warning: local path %s already exists and may be overwritten.", spec.localPath))
		}
		return action.Preview{Summary: strings.Join(lines, "\n")}, nil
	}
	if _, err := os.Stat(spec.localPath); err != nil {
		return action.Preview{}, userErrorf("local path %s is not accessible: %v", spec.localPath, err)
	}
	lines := []string{
		fmt.Sprintf("Copy to pod: %s -> %s", spec.localPath, remote),
		"Warning: writes directly into the running container filesystem (changes are lost when the container restarts).",
	}
	return action.Preview{Summary: strings.Join(lines, "\n")}, nil
}

func (a *podCPAction) Run(ctx context.Context, t action.Target) (action.Result, error) {
	spec, err := a.resolve(ctx, t)
	if err != nil {
		return action.Result{}, err
	}
	if spec.direction == cpFromPod {
		return a.copyFromPod(ctx, spec)
	}
	return a.copyToPod(ctx, spec)
}

func (a *podCPAction) copyFromPod(ctx context.Context, spec cpSpec) (action.Result, error) {
	srcDir, srcBase := path.Dir(spec.cleanPodPath), path.Base(spec.cleanPodPath)
	if spec.cleanPodPath == "/" {
		srcDir, srcBase = "/", "."
	}
	cmd := []string{"tar", "cf", "-", "-C", srcDir, srcBase}
	opts := &corev1.PodExecOptions{
		Container: spec.pt.container,
		Command:   cmd,
		Stdout:    true,
		Stderr:    true,
		TTY:       false,
	}
	exec, err := a.env.Exec(spec.pt.sess, spec.pt.pod.Namespace, spec.pt.pod.Name, opts)
	if err != nil {
		return action.Result{}, fmt.Errorf("exec tar in %s/%s: %w", spec.pt.pod.Namespace, spec.pt.pod.Name, err)
	}
	pr, pw := io.Pipe()
	var stderr bytes.Buffer
	execErrCh := make(chan error, 1)
	go func() {
		err := exec.StreamWithContext(ctx, remotecommand.StreamOptions{
			Stdout: pw,
			Stderr: &stderr,
			Tty:    false,
		})
		_ = pw.CloseWithError(err)
		execErrCh <- err
	}()
	files, total, extractErr := extractTar(pr, spec.localPath, srcBase)
	if extractErr != nil {
		_ = pr.CloseWithError(extractErr)
	}
	execErr := <-execErrCh
	if execErr != nil && (extractErr == nil || errors.Is(extractErr, execErr)) {
		return action.Result{}, cpExecError(execErr, stderr.String(), spec.pt, "copy from")
	}
	if extractErr != nil {
		return action.Result{}, fmt.Errorf("extract from %s/%s:%s: %w", spec.pt.pod.Namespace, spec.pt.pod.Name, spec.cleanPodPath, extractErr)
	}
	return action.Result{
		Message: fmt.Sprintf("Copied %d file(s) (%s) from %s/%s:%s to %s",
			files, humanBytes(total), spec.pt.pod.Namespace, spec.pt.pod.Name, spec.cleanPodPath, spec.localPath),
	}, nil
}

func (a *podCPAction) copyToPod(ctx context.Context, spec cpSpec) (action.Result, error) {
	info, err := os.Stat(spec.localPath)
	if err != nil {
		return action.Result{}, userErrorf("local path %s is not accessible: %v", spec.localPath, err)
	}
	destDir := spec.cleanPodPath
	archiveName := ""
	if !info.IsDir() {
		if strings.HasSuffix(spec.podPath, "/") {
			archiveName = filepath.Base(spec.localPath)
		} else {
			destDir = path.Dir(spec.cleanPodPath)
			archiveName = path.Base(spec.cleanPodPath)
		}
	}
	cmd := []string{"tar", "xf", "-", "-C", destDir}
	opts := &corev1.PodExecOptions{
		Container: spec.pt.container,
		Command:   cmd,
		Stdin:     true,
		Stderr:    true,
		TTY:       false,
	}
	exec, err := a.env.Exec(spec.pt.sess, spec.pt.pod.Namespace, spec.pt.pod.Name, opts)
	if err != nil {
		return action.Result{}, fmt.Errorf("exec tar in %s/%s: %w", spec.pt.pod.Namespace, spec.pt.pod.Name, err)
	}
	pr, pw := io.Pipe()
	type writeRes struct {
		files int
		total int64
		err   error
	}
	writeCh := make(chan writeRes, 1)
	go func() {
		files, total, werr := writeTar(pw, spec.localPath, info, archiveName)
		_ = pw.CloseWithError(werr)
		writeCh <- writeRes{files: files, total: total, err: werr}
	}()
	var stderr bytes.Buffer
	execErr := exec.StreamWithContext(ctx, remotecommand.StreamOptions{
		Stdin:  pr,
		Stderr: &stderr,
		Tty:    false,
	})
	_ = pr.CloseWithError(execErr)
	wr := <-writeCh
	if execErr != nil && (wr.err == nil || errors.Is(wr.err, execErr)) {
		return action.Result{}, cpExecError(execErr, stderr.String(), spec.pt, "copy to")
	}
	if wr.err != nil {
		return action.Result{}, fmt.Errorf("archive %s: %w", spec.localPath, wr.err)
	}
	return action.Result{
		Message: fmt.Sprintf("Copied %d file(s) (%s) from %s to %s/%s:%s",
			wr.files, humanBytes(wr.total), spec.localPath, spec.pt.pod.Namespace, spec.pt.pod.Name, spec.cleanPodPath),
	}, nil
}

func cpExecError(err error, stderr string, pt podTarget, verb string) error {
	if msg := strings.TrimSpace(stderr); msg != "" {
		return userErrorf("%s %s/%s failed: %s", verb, pt.pod.Namespace, pt.pod.Name, msg)
	}
	return friendly(err, op{verb: verb, resource: "pods", namespace: pt.pod.Namespace, name: pt.pod.Name})
}

// extractTar safely extracts a tar stream to localPath with zip-slip, symlink
// escape, and total size protections (maxCPBytes).
func extractTar(r io.Reader, localPath, srcBase string) (int, int64, error) {
	destIsDir := strings.HasSuffix(localPath, string(os.PathSeparator)) || strings.HasSuffix(localPath, "/")
	if !destIsDir {
		if info, err := os.Stat(localPath); err == nil && info.IsDir() {
			destIsDir = true
		}
	}

	destRoot := localPath
	if destIsDir {
		if err := os.MkdirAll(destRoot, 0o750); err != nil {
			return 0, 0, err
		}
	}

	tr := tar.NewReader(r)
	var files int
	var total int64
	rootInitialized := destIsDir
	stripPrefix := ""
	singleFileDest := false
	var absRoot string
	var realRoot string

	initRoot := func(root string) error {
		abs, err := filepath.Abs(root)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(abs, 0o750); err != nil {
			return err
		}
		real, err := filepath.EvalSymlinks(abs)
		if err != nil {
			return err
		}
		absRoot, realRoot = abs, real
		rootInitialized = true
		return nil
	}
	if destIsDir {
		if err := initRoot(destRoot); err != nil {
			return 0, 0, err
		}
	}

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return files, total, err
		}
		cleanName, err := sanitizeTarPath(hdr.Name)
		if err != nil {
			return files, total, err
		}
		if cleanName == "." && hdr.Typeflag == tar.TypeDir {
			if !rootInitialized {
				if err := initRoot(destRoot); err != nil {
					return files, total, err
				}
			}
			continue
		}
		if !rootInitialized {
			if hdr.Typeflag == tar.TypeReg && cleanName == srcBase {
				singleFileDest = true
				if err := initRoot(filepath.Dir(localPath)); err != nil {
					return files, total, err
				}
			} else {
				if srcBase != "" && srcBase != "." && (cleanName == srcBase || strings.HasPrefix(cleanName, srcBase+"/")) {
					stripPrefix = srcBase
				}
				if err := initRoot(destRoot); err != nil {
					return files, total, err
				}
			}
		}

		var rel string
		switch {
		case singleFileDest:
			if cleanName != srcBase {
				return files, total, fmt.Errorf("unexpected extra entry %q in single-file archive", hdr.Name)
			}
			rel = filepath.Base(localPath)
		case stripPrefix != "":
			if cleanName == stripPrefix && hdr.Typeflag == tar.TypeDir {
				continue
			}
			trimmed, ok := strings.CutPrefix(cleanName, stripPrefix+"/")
			if !ok {
				return files, total, fmt.Errorf("tar entry %q outside expected root %q", hdr.Name, stripPrefix)
			}
			rel = trimmed
		default:
			rel = cleanName
		}
		rel = filepath.FromSlash(rel)
		target := filepath.Join(absRoot, rel) // #nosec G305 -- validated by sanitizeTarPath and withinRoot below
		if !withinRoot(absRoot, target) {
			return files, total, fmt.Errorf("tar entry %q escapes destination directory", hdr.Name)
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o750); err != nil {
				return files, total, err
			}
			if err := ensureParentWithinRoot(realRoot, target); err != nil {
				return files, total, err
			}
		case tar.TypeReg:
			if hdr.Size < 0 {
				return files, total, fmt.Errorf("tar entry %q has negative size", hdr.Name)
			}
			if hdr.Size > maxCPBytes-total {
				return files, total, fmt.Errorf("transfer exceeds maximum allowed size (%s)", humanBytes(maxCPBytes))
			}
			parent := filepath.Dir(target)
			if err := os.MkdirAll(parent, 0o750); err != nil {
				return files, total, err
			}
			if err := ensureParentWithinRoot(realRoot, parent); err != nil {
				return files, total, fmt.Errorf("tar entry %q escapes destination via symlink", hdr.Name)
			}
			if st, err := os.Lstat(target); err == nil && st.Mode()&os.ModeSymlink != 0 {
				return files, total, fmt.Errorf("tar entry %q refuses to overwrite symlink", hdr.Name)
			}
			f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o640) // #nosec G302,G305 -- target validated above
			if err != nil {
				return files, total, err
			}
			remaining := maxCPBytes - total
			n, copyErr := io.Copy(f, io.LimitReader(tr, remaining+1)) // #nosec G110 -- bounded by remaining+1
			closeErr := f.Close()
			if copyErr != nil {
				return files, total, copyErr
			}
			if closeErr != nil {
				return files, total, closeErr
			}
			if n > remaining {
				_ = os.Remove(target)
				return files, total, fmt.Errorf("transfer exceeds maximum allowed size (%s)", humanBytes(maxCPBytes))
			}
			total += n
			files++
		case tar.TypeSymlink:
			if err := validateSymlink(absRoot, target, hdr.Linkname); err != nil {
				return files, total, fmt.Errorf("tar symlink %q -> %q: %w", hdr.Name, hdr.Linkname, err)
			}
			parent := filepath.Dir(target)
			if err := os.MkdirAll(parent, 0o750); err != nil {
				return files, total, err
			}
			if err := ensureParentWithinRoot(realRoot, parent); err != nil {
				return files, total, fmt.Errorf("tar symlink %q escapes destination via parent symlink", hdr.Name)
			}
			_ = os.Remove(target)
			if err := os.Symlink(hdr.Linkname, target); err != nil {
				return files, total, err
			}
		case tar.TypeLink:
			linkClean, err := sanitizeTarPath(hdr.Linkname)
			if err != nil {
				return files, total, fmt.Errorf("tar hardlink %q -> %q: %w", hdr.Name, hdr.Linkname, err)
			}
			if stripPrefix != "" {
				trimmed, ok := strings.CutPrefix(linkClean, stripPrefix+"/")
				if !ok {
					return files, total, fmt.Errorf("tar hardlink %q escapes destination directory", hdr.Linkname)
				}
				linkClean = trimmed
			}
			linkTarget := filepath.Join(absRoot, filepath.FromSlash(linkClean)) // #nosec G305 -- validated above
			if !withinRoot(absRoot, linkTarget) {
				return files, total, fmt.Errorf("tar hardlink %q escapes destination directory", hdr.Linkname)
			}
			parent := filepath.Dir(target)
			if err := os.MkdirAll(parent, 0o750); err != nil {
				return files, total, err
			}
			if err := ensureParentWithinRoot(realRoot, parent); err != nil {
				return files, total, fmt.Errorf("tar hardlink %q escapes destination via parent symlink", hdr.Name)
			}
			_ = os.Remove(target)
			if err := os.Link(linkTarget, target); err != nil {
				return files, total, err
			}
		}
	}
	return files, total, nil
}

// writeTar streams a local file or directory into w, skipping symlinks that
// escape root and enforcing maxCPBytes.
func writeTar(w io.Writer, localPath string, info os.FileInfo, archiveName string) (int, int64, error) {
	tw := tar.NewWriter(w)
	var files int
	var total int64

	if !info.IsDir() {
		name := archiveName
		if name == "" {
			name = filepath.Base(localPath)
		}
		if info.Size() > maxCPBytes {
			return 0, 0, fmt.Errorf("file %s exceeds maximum allowed size (%s)", localPath, humanBytes(maxCPBytes))
		}
		n, err := addFileToTar(tw, localPath, info, name)
		if err != nil {
			return 0, 0, err
		}
		if err := tw.Close(); err != nil {
			return 0, 0, err
		}
		return 1, n, nil
	}

	absRoot, err := filepath.Abs(localPath)
	if err != nil {
		return 0, 0, err
	}
	walkErr := filepath.WalkDir(absRoot, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == absRoot {
			return nil
		}
		rel, err := filepath.Rel(absRoot, p)
		if err != nil {
			return err
		}
		tarName := filepath.ToSlash(rel)
		fi, err := d.Info()
		if err != nil {
			return err
		}
		switch {
		case d.Type()&os.ModeSymlink != 0:
			link, err := os.Readlink(p)
			if err != nil {
				return err
			}
			if err := validateSymlink(absRoot, p, link); err != nil {
				// Skip symlinks escaping the local root directory.
				return nil
			}
			hdr := &tar.Header{
				Name:     tarName,
				Mode:     0o777,
				Typeflag: tar.TypeSymlink,
				Linkname: link,
				ModTime:  fi.ModTime(),
			}
			return tw.WriteHeader(hdr)
		case d.IsDir():
			hdr := &tar.Header{
				Name:     tarName + "/",
				Mode:     0o750,
				Typeflag: tar.TypeDir,
				ModTime:  fi.ModTime(),
			}
			return tw.WriteHeader(hdr)
		case fi.Mode().IsRegular():
			if fi.Size() > maxCPBytes-total {
				return fmt.Errorf("transfer exceeds maximum allowed size (%s)", humanBytes(maxCPBytes))
			}
			n, err := addFileToTar(tw, p, fi, tarName)
			if err != nil {
				return err
			}
			total += n
			files++
		}
		return nil
	})
	if walkErr != nil {
		return files, total, walkErr
	}
	if err := tw.Close(); err != nil {
		return files, total, err
	}
	return files, total, nil
}

func addFileToTar(tw *tar.Writer, filePath string, info os.FileInfo, tarName string) (int64, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	hdr := &tar.Header{
		Name:     tarName,
		Size:     info.Size(),
		Mode:     int64(info.Mode().Perm()),
		Typeflag: tar.TypeReg,
		ModTime:  info.ModTime(),
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return 0, err
	}
	n, err := io.Copy(tw, io.LimitReader(f, info.Size()))
	if err != nil {
		return n, err
	}
	return n, nil
}

func sanitizeTarPath(name string) (string, error) {
	if name == "" {
		return "", errors.New("empty tar entry path")
	}
	if strings.HasPrefix(name, "/") || strings.HasPrefix(name, `\`) || filepath.IsAbs(name) {
		return "", fmt.Errorf("absolute tar entry path %q is not allowed", name)
	}
	normalized := strings.ReplaceAll(name, `\`, "/")
	for seg := range strings.SplitSeq(normalized, "/") {
		if seg == ".." {
			return "", fmt.Errorf("tar entry path %q contains '..'", name)
		}
	}
	clean := path.Clean(normalized)
	if clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") {
		return "", fmt.Errorf("tar entry path %q escapes destination directory", name)
	}
	return clean, nil
}

func validateSymlink(absRoot, linkPath, linkTarget string) error {
	if linkTarget == "" {
		return errors.New("empty symlink target")
	}
	if strings.HasPrefix(linkTarget, "/") || strings.HasPrefix(linkTarget, `\`) || filepath.IsAbs(linkTarget) {
		return errors.New("absolute symlink target escapes destination")
	}
	resolved := filepath.Join(filepath.Dir(linkPath), filepath.FromSlash(strings.ReplaceAll(linkTarget, `\`, "/")))
	if !withinRoot(absRoot, resolved) {
		return errors.New("symlink target escapes destination")
	}
	return nil
}

func withinRoot(absRoot, target string) bool {
	rel, err := filepath.Rel(absRoot, target)
	if err != nil || filepath.IsAbs(rel) {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)))
}

func ensureParentWithinRoot(realRoot, dir string) error {
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return err
	}
	if !withinRoot(realRoot, realDir) {
		return errors.New("resolved path escapes destination root")
	}
	return nil
}

func humanBytes(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/float64(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/float64(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}
