package bundle

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/theo-mrn/vigie/internal/core/logs"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// fake assembles a made-up credential at run time, so that secret scanners do
// not report this file: none of these values has ever been valid anywhere.
func fake(parts ...string) string { return strings.Join(parts, "") }

func TestRedactTextZeroSecretLeakage(t *testing.T) {
	cases := []struct{ before, secret, after string }{
		{"Authorization: Bearer ", fake("super-secret-", "bearer-token-value"), ""},
		{"dsn=postgres://appuser:", fake("postgres-", "pass-123"), "@db.internal:5432/pay"},
		{"-----BEGIN RSA PRIVATE KEY-----\n", fake("MIIEvgIBADANBgkqhkiG", "9w0BAQEFAASCBK"), "\n-----END RSA PRIVATE KEY-----"},
		{"aws=", fake("AKIA", "IOSFODNN7EXAMPLE"), ""},
		{"gh=", fake("ghp_", "1234567890abcdefghij1234567890"), ""},
		{"slack=", fake("xoxb-", "1234567890-abcdef"), ""},
		{"openai=", fake("sk-", "1234567890abcdefghijklmno"), ""},
		{"jwt=", fake("eyJhbGciOiJIUzI1NiJ9", ".", "eyJzdWIiOiIxMjM0NTY3ODkwIn0", ".", "dozjgNryP4J3jVmNHl0w5N_XgL0n3I9PlFUP0THsR8U"), ""},
		{"--password=", fake("my-top-", "secret-pw"), ""},
	}
	lines := make([]string, 0, len(cases))
	for _, c := range cases {
		lines = append(lines, c.before+c.secret+c.after)
	}
	out := RedactText(strings.Join(lines, "\n"))
	for _, c := range cases {
		if strings.Contains(out, c.secret) {
			t.Errorf("secret %q leaked in redacted output:\n%s", c.secret, out)
		}
	}
}

func TestSanitizeObjectYAMLAndBundleExport(t *testing.T) {
	envSecret := fake("env-", "secret-val")
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:   "pay",
			Name:        "api-1",
			Annotations: map[string]string{"auth-token": "ann-secret-val", "note": "ok"},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name: "app",
				Args: []string{"--token=arg-secret-val"},
				Env: []corev1.EnvVar{
					{Name: "DB_PASSWORD", Value: envSecret},
					{Name: "LOG_LEVEL", Value: "info"},
				},
			}},
		},
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{{Name: "app", RestartCount: 2}},
		},
	}
	yml, err := SanitizeObjectYAML(pod, schema.GroupVersionKind{Version: "v1", Kind: "Pod"})
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{"ann-secret-val", "arg-secret-val", envSecret} {
		if strings.Contains(yml, leak) {
			t.Errorf("secret %q leaked in sanitized YAML:\n%s", leak, yml)
		}
	}
	if !strings.Contains(yml, "LOG_LEVEL") || !strings.Contains(yml, "info") {
		t.Fatalf("harmless env lost in sanitized YAML:\n%s", yml)
	}

	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "pay", Name: "cfg"},
		Data:       map[string]string{"API_TOKEN": "cm-secret-val", "MODE": "prod"},
	}
	cmYAML, err := SanitizeObjectYAML(cm, schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(cmYAML, "cm-secret-val") {
		t.Fatalf("ConfigMap secret leaked:\n%s", cmYAML)
	}

	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "pay", Name: "s1"},
		Data:       map[string][]byte{"pass": []byte("raw-secret-bytes")},
	}
	secYAML, err := SanitizeObjectYAML(sec, schema.GroupVersionKind{Version: "v1", Kind: "Secret"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(secYAML, "raw-secret-bytes") {
		t.Fatalf("Secret value leaked:\n%s", secYAML)
	}

	opener := func(_ context.Context, _, _ string, opts *corev1.PodLogOptions) (io.ReadCloser, error) {
		if opts.Previous {
			return io.NopCloser(strings.NewReader("Authorization: Bearer log-secret-prev\npanic: boom\n")), nil
		}
		return io.NopCloser(strings.NewReader("starting\n")), nil
	}
	cl := FetchLogs(context.Background(), logs.LogOpenerFunc(opener), []*corev1.Pod{pod}, 50)
	if len(cl) != 2 {
		t.Fatalf("expected current + previous logs, got %d", len(cl))
	}
	in := Input{
		Context:     "prod",
		GeneratedAt: time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC),
		Ref:         resource.Ref{Kind: resource.Pods.ID(), Namespace: "pay", Name: "api-1"},
		YAML:        yml,
		Logs:        cl,
		Events:      []EventEntry{{Time: time.Now(), Type: "Warning", Reason: "BackOff", Message: "token=ev-secret-val"}},
	}
	md := RenderMarkdown(in)
	for _, leak := range []string{"log-secret-prev", "ev-secret-val", envSecret} {
		if strings.Contains(md, leak) {
			t.Errorf("secret %q leaked in markdown:\n%s", leak, md)
		}
	}

	tgz := filepath.Join(t.TempDir(), "bundle.tar.gz")
	if err := WriteFile(tgz, md, in); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(tgz)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	names := map[string]bool{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		names[hdr.Name] = true
	}
	for _, want := range []string{"summary.md", "object.yaml", "events.txt", "logs/api-1_app_current.log", "logs/api-1_app_previous.log"} {
		if !names[want] {
			t.Errorf("archive missing %s (got %v)", want, names)
		}
	}
}
