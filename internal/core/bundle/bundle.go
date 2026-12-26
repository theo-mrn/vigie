package bundle

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/theo-mrn/vigie/internal/core/logs"
	"github.com/theo-mrn/vigie/internal/core/problems"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/core/security"
)

// Defaults for bounded log snapshot collection.
const (
	DefaultTailLines  int64 = 200
	MaxLogBytesPerCtr int64 = 512 << 10
	MaxBundlePodLogs        = 5
)

// EventEntry holds a sanitized Kubernetes event summary.
type EventEntry struct {
	Time    time.Time
	Type    string
	Reason  string
	Count   string
	Message string
}

// ContainerLog holds a sanitized bounded tail of one container's logs.
type ContainerLog struct {
	Namespace string
	Pod       string
	Container string
	Previous  bool
	Text      string
	Err       string
}

// Input holds all data compiled into an incident bundle.
type Input struct {
	Context     string
	Cluster     string
	GeneratedAt time.Time
	Ref         resource.Ref
	YAML        string
	Problems    []problems.Problem
	Findings    []security.Finding
	Events      []EventEntry
	Logs        []ContainerLog
}

// Result is returned by Engine.ExportIncidentBundle.
type Result struct {
	Input    Input
	Markdown string
}

// SanitizeObjectYAML deep-copies obj, scrubs sensitive env literals, args,
// ConfigMap keys/values, and annotations, renders masked YAML via
// render.ToYAML (masking Secret data/stringData and dropping managedFields),
// and applies a final RedactText pass.
func SanitizeObjectYAML(obj runtime.Object, gvk schema.GroupVersionKind) (string, error) {
	if obj == nil {
		return "", nil
	}
	cp := obj.DeepCopyObject()
	if m, err := meta.Accessor(cp); err == nil {
		anns := m.GetAnnotations()
		if len(anns) > 0 {
			clean := make(map[string]string, len(anns))
			for k, v := range anns {
				if isSensitiveName(k) {
					clean[k] = Redacted
				} else {
					clean[k] = RedactText(v)
				}
			}
			m.SetAnnotations(clean)
		}
	}
	scrubObject(cp)
	raw, err := render.ToYAML(cp, gvk)
	if err != nil {
		return "", fmt.Errorf("render sanitized YAML: %w", err)
	}
	return RedactText(raw), nil
}

func scrubObject(obj runtime.Object) {
	switch o := obj.(type) {
	case *corev1.Pod:
		scrubPodSpec(&o.Spec)
	case *appsv1.Deployment:
		scrubPodSpec(&o.Spec.Template.Spec)
	case *appsv1.StatefulSet:
		scrubPodSpec(&o.Spec.Template.Spec)
	case *appsv1.DaemonSet:
		scrubPodSpec(&o.Spec.Template.Spec)
	case *appsv1.ReplicaSet:
		scrubPodSpec(&o.Spec.Template.Spec)
	case *batchv1.Job:
		scrubPodSpec(&o.Spec.Template.Spec)
	case *batchv1.CronJob:
		scrubPodSpec(&o.Spec.JobTemplate.Spec.Template.Spec)
	case *corev1.ConfigMap:
		for k, v := range o.Data {
			if isSensitiveName(k) {
				o.Data[k] = Redacted
			} else {
				o.Data[k] = RedactText(v)
			}
		}
		for k := range o.BinaryData {
			if isSensitiveName(k) {
				o.BinaryData[k] = []byte(Redacted)
			}
		}
	}
}

func scrubPodSpec(spec *corev1.PodSpec) {
	for i := range spec.InitContainers {
		scrubContainer(&spec.InitContainers[i])
	}
	for i := range spec.Containers {
		scrubContainer(&spec.Containers[i])
	}
	for i := range spec.EphemeralContainers {
		c := &spec.EphemeralContainers[i]
		for j := range c.Env {
			if c.Env[j].Value != "" && isSensitiveName(c.Env[j].Name) {
				c.Env[j].Value = Redacted
			} else if c.Env[j].Value != "" {
				c.Env[j].Value = RedactText(c.Env[j].Value)
			}
		}
		for j := range c.Command {
			c.Command[j] = RedactText(c.Command[j])
		}
		for j := range c.Args {
			c.Args[j] = RedactText(c.Args[j])
		}
	}
}

func scrubContainer(c *corev1.Container) {
	for i := range c.Env {
		if c.Env[i].Value != "" && isSensitiveName(c.Env[i].Name) {
			c.Env[i].Value = Redacted
		} else if c.Env[i].Value != "" {
			c.Env[i].Value = RedactText(c.Env[i].Value)
		}
	}
	for i := range c.Command {
		c.Command[i] = RedactText(c.Command[i])
	}
	for i := range c.Args {
		c.Args[i] = RedactText(c.Args[i])
	}
}

// FetchLogs retrieves bounded, sanitized, redacted one-shot log snapshots
// (Follow: false) for current and previous containers of up to MaxBundlePodLogs pods.
func FetchLogs(ctx context.Context, opener logs.LogOpener, pods []*corev1.Pod, tailLines int64) []ContainerLog {
	if opener == nil || len(pods) == 0 {
		return nil
	}
	if tailLines <= 0 {
		tailLines = DefaultTailLines
	}
	var out []ContainerLog
	limit := min(len(pods), MaxBundlePodLogs)
	for _, pod := range pods[:limit] {
		if pod == nil {
			continue
		}
		for _, c := range pod.Spec.Containers {
			out = append(out, fetchOneLog(ctx, opener, pod.Namespace, pod.Name, c.Name, tailLines, false))
			if hasRestarted(pod, c.Name) {
				prev := fetchOneLog(ctx, opener, pod.Namespace, pod.Name, c.Name, tailLines, true)
				if prev.Err == "" && strings.TrimSpace(prev.Text) != "" {
					out = append(out, prev)
				}
			}
		}
	}
	return out
}

func hasRestarted(pod *corev1.Pod, container string) bool {
	for _, st := range pod.Status.ContainerStatuses {
		if st.Name == container && (st.RestartCount > 0 || st.LastTerminationState.Terminated != nil) {
			return true
		}
	}
	return false
}

func fetchOneLog(ctx context.Context, opener logs.LogOpener, ns, pod, ctr string, tail int64, previous bool) ContainerLog {
	cl := ContainerLog{Namespace: ns, Pod: pod, Container: ctr, Previous: previous}
	opts := &corev1.PodLogOptions{
		Container:  ctr,
		Follow:     false,
		Previous:   previous,
		TailLines:  &tail,
		Timestamps: true,
		LimitBytes: ptrInt64(MaxLogBytesPerCtr),
	}
	rc, err := opener.OpenLogs(ctx, ns, pod, opts)
	if err != nil {
		cl.Err = RedactText(err.Error())
		return cl
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, MaxLogBytesPerCtr))
	if err != nil {
		cl.Err = RedactText(err.Error())
		return cl
	}
	var lines []string
	sc := bufio.NewScanner(strings.NewReader(string(data)))
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		lines = append(lines, RedactText(logs.Sanitize(sc.Bytes())))
	}
	cl.Text = strings.Join(lines, "\n")
	return cl
}

func ptrInt64(v int64) *int64 { return &v }

// RenderMarkdown formats an incident bundle as clean, shareable Markdown.
func RenderMarkdown(in Input) string {
	var b strings.Builder
	target := in.Ref.Name
	if in.Ref.Namespace != "" {
		target = in.Ref.Namespace + "/" + in.Ref.Name
	}
	fmt.Fprintf(&b, "# Incident Bundle: %s (%s)\n\n", target, in.Ref.Kind)
	fmt.Fprintf(&b, "> **Secret-free export:** Secret values, sensitive env/annotation/ConfigMap entries, bearer tokens, URL credentials, JWTs, API keys and private keys are automatically redacted by Vigie.\n\n")
	fmt.Fprintf(&b, "- **Context:** `%s`\n", in.Context)
	if in.Cluster != "" {
		fmt.Fprintf(&b, "- **Cluster:** `%s`\n", in.Cluster)
	}
	if !in.GeneratedAt.IsZero() {
		fmt.Fprintf(&b, "- **Generated:** `%s`\n", in.GeneratedAt.UTC().Format(time.RFC3339))
	}
	b.WriteByte('\n')

	b.WriteString("## Problems\n\n")
	if len(in.Problems) == 0 {
		b.WriteString("_No active problems reported._\n\n")
	} else {
		for _, p := range in.Problems {
			fmt.Fprintf(&b, "- **[%s] %s** — `%s`: %s\n", p.Severity, p.Status, p.Ref.Name, RedactText(p.Message))
		}
		b.WriteByte('\n')
	}

	b.WriteString("## Security Findings\n\n")
	if len(in.Findings) == 0 {
		b.WriteString("_No security findings reported._\n\n")
	} else {
		for _, f := range in.Findings {
			fmt.Fprintf(&b, "- **[%s] `%s`** %s — %s\n", f.Severity, f.RuleID, f.Title, RedactText(f.Detail))
		}
		b.WriteByte('\n')
	}

	b.WriteString("## Recent Events\n\n")
	if len(in.Events) == 0 {
		b.WriteString("_No recent events._\n\n")
	} else {
		b.WriteString("```text\n")
		for _, ev := range in.Events {
			ts := "-"
			if !ev.Time.IsZero() {
				ts = ev.Time.UTC().Format(time.RFC3339)
			}
			fmt.Fprintf(&b, "%s  %-7s  %-20s  %s\n", ts, ev.Type, ev.Reason, RedactText(ev.Message))
		}
		b.WriteString("```\n\n")
	}

	b.WriteString("## Recent Logs\n\n")
	if len(in.Logs) == 0 {
		b.WriteString("_No container logs collected._\n\n")
	} else {
		for _, cl := range in.Logs {
			label := fmt.Sprintf("%s/%s (%s)", cl.Namespace, cl.Pod, cl.Container)
			if cl.Previous {
				label += " [previous]"
			}
			fmt.Fprintf(&b, "### %s\n\n", label)
			if cl.Err != "" {
				fmt.Fprintf(&b, "_Error: %s_\n\n", RedactText(cl.Err))
				continue
			}
			if strings.TrimSpace(cl.Text) == "" {
				b.WriteString("_Empty output._\n\n")
				continue
			}
			b.WriteString("```text\n")
			b.WriteString(RedactText(cl.Text))
			if !strings.HasSuffix(cl.Text, "\n") {
				b.WriteByte('\n')
			}
			b.WriteString("```\n\n")
		}
	}

	b.WriteString("## Sanitized Object YAML\n\n")
	b.WriteString("```yaml\n")
	b.WriteString(RedactText(in.YAML))
	if !strings.HasSuffix(in.YAML, "\n") {
		b.WriteByte('\n')
	}
	b.WriteString("```\n")
	return b.String()
}

// WriteFile writes the incident bundle as Markdown or, when path ends with
// .tar.gz or .tgz, as a compressed archive containing summary.md, object.yaml,
// events.txt, and logs/*.log with private file permissions (0o600).
func WriteFile(path, markdown string, in Input) error {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return fmt.Errorf("create bundle directory: %w", err)
		}
	}
	lower := strings.ToLower(path)
	if strings.HasSuffix(lower, ".tar.gz") || strings.HasSuffix(lower, ".tgz") {
		return writeTarGz(path, markdown, in)
	}
	if err := os.WriteFile(path, []byte(markdown), 0o600); err != nil {
		return fmt.Errorf("write bundle file: %w", err)
	}
	return nil
}

func writeTarGz(path, markdown string, in Input) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("create archive: %w", err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	add := func(name, content string) error {
		b := []byte(content)
		hdr := &tar.Header{
			Name:    name,
			Mode:    0o600,
			Size:    int64(len(b)),
			ModTime: in.GeneratedAt,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		_, err := tw.Write(b)
		return err
	}
	var evBuf strings.Builder
	for _, ev := range in.Events {
		fmt.Fprintf(&evBuf, "%s\t%s\t%s\t%s\n", ev.Time.UTC().Format(time.RFC3339), ev.Type, ev.Reason, RedactText(ev.Message))
	}
	writeErr := add("summary.md", markdown)
	if writeErr == nil {
		writeErr = add("object.yaml", RedactText(in.YAML))
	}
	if writeErr == nil {
		writeErr = add("events.txt", evBuf.String())
	}
	if writeErr == nil {
		for _, cl := range in.Logs {
			if cl.Err != "" || cl.Text == "" {
				continue
			}
			suffix := "current"
			if cl.Previous {
				suffix = "previous"
			}
			name := fmt.Sprintf("logs/%s_%s_%s.log", safeSegment(cl.Pod), safeSegment(cl.Container), suffix)
			if err := add(name, RedactText(cl.Text)+"\n"); err != nil {
				writeErr = err
				break
			}
		}
	}
	closeErr := tw.Close()
	gzErr := gz.Close()
	fileErr := f.Close()
	if writeErr != nil {
		return fmt.Errorf("write archive entry: %w", writeErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close tar writer: %w", closeErr)
	}
	if gzErr != nil {
		return fmt.Errorf("close gzip writer: %w", gzErr)
	}
	if fileErr != nil {
		return fmt.Errorf("close archive file: %w", fileErr)
	}
	return nil
}

func safeSegment(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "item"
	}
	return b.String()
}
