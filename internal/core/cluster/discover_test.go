package cluster_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/theo-mrn/vigie/internal/core/cluster"
	"github.com/theo-mrn/vigie/internal/core/cluster/clustertest"
)

// k3sStyle is a kubeconfig named like k3s writes them: every name is
// "default", so two such files collide on every name.
func k3sStyle(server, token string) string {
	return `apiVersion: v1
kind: Config
current-context: default
clusters:
- name: default
  cluster: {server: ` + server + `}
users:
- name: default
  user: {token: ` + token + `}
contexts:
- name: default
  context: {cluster: default, user: default}
`
}

// fakeHome makes an empty home directory with a ~/.kube and no KUBECONFIG,
// so discovery only sees the files a test writes.
func fakeHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home) // os.UserHomeDir on Windows
	t.Setenv("KUBECONFIG", "")
	if err := os.Mkdir(filepath.Join(home, ".kube"), 0o700); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(home, ".kube")
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func contextNames(t *testing.T, kc *cluster.Kubeconfig) map[string]cluster.ContextInfo {
	t.Helper()
	ctxs, err := kc.Contexts()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]cluster.ContextInfo{}
	for _, c := range ctxs {
		out[c.Name] = c
	}
	return out
}

func TestKubeconfigDiscoversFilesApart(t *testing.T) {
	kube := fakeHome(t)
	write(t, filepath.Join(kube, "config"), k3sStyle("https://main.invalid", "main-token"))
	write(t, filepath.Join(kube, "wl-config"), k3sStyle("https://wl.invalid", "wl-token"))
	write(t, filepath.Join(kube, "configs", "lab.yaml"), k3sStyle("https://lab.invalid", "lab-token"))
	// Not kubeconfigs, or not matched: skipped.
	write(t, filepath.Join(kube, "config.backup-20261129"), k3sStyle("https://stale.invalid", "stale"))
	write(t, filepath.Join(kube, "notes.yaml"), "just: notes\n")
	write(t, filepath.Join(kube, ".hidden.yaml"), k3sStyle("https://hidden.invalid", "hidden"))

	kc := cluster.NewKubeconfig(cluster.LoadOptions{})
	got := contextNames(t, kc)
	if len(got) != 3 {
		t.Fatalf("contexts = %v, want default, default@wl-config, default@lab.yaml", got)
	}
	main, wl, lab := got["default"], got["default@wl-config"], got["default@lab.yaml"]
	if main.Source != "" || !main.Current {
		t.Fatalf("main context = %+v", main)
	}
	if wl.Source != filepath.Join(kube, "wl-config") || wl.Current {
		t.Fatalf("discovered context = %+v", wl)
	}
	if lab.Source == "" {
		t.Fatalf("configs/ file not discovered: %+v", got)
	}
	if name, _ := kc.InitialContext(); name != "default" {
		t.Fatalf("initial context = %q, want the main kubeconfig's", name)
	}

	// Same names in every file, yet each context keeps its own server and
	// credentials: discovered files are never merged.
	for name, want := range map[string][2]string{
		"default":           {"https://main.invalid", "main-token"},
		"default@wl-config": {"https://wl.invalid", "wl-token"},
		"default@lab.yaml":  {"https://lab.invalid", "lab-token"},
	} {
		ep, err := kc.Endpoint(name)
		if err != nil {
			t.Fatalf("Endpoint(%s): %v", name, err)
		}
		if ep.Server != want[0] || ep.REST.BearerToken != want[1] || ep.Context != name {
			t.Errorf("Endpoint(%s) = %s %q, want %s %q", name, ep.Server, ep.REST.BearerToken, want[0], want[1])
		}
	}

	// --context accepts the listed name of a discovered context.
	kc = cluster.NewKubeconfig(cluster.LoadOptions{Context: "default@wl-config", Namespace: "apps"})
	if name, err := kc.InitialContext(); err != nil || name != "default@wl-config" {
		t.Fatalf("InitialContext = %q, %v", name, err)
	}
	if ep, _ := kc.Endpoint("default@wl-config"); ep.Namespace != "apps" {
		t.Fatalf("namespace override on a discovered context: %q", ep.Namespace)
	}
}

func TestKubeconfigDiscoveryKeepsUniqueNames(t *testing.T) {
	kube := fakeHome(t)
	write(t, filepath.Join(kube, "config"), readFile(t, clustertest.WriteKubeconfig(t, "kind-vigie-dev", "theomorin")))
	write(t, filepath.Join(kube, "wl-config"), readFile(t, clustertest.WriteKubeconfig(t, "kind-wl")))
	got := contextNames(t, cluster.NewKubeconfig(cluster.LoadOptions{}))
	for _, n := range []string{"kind-vigie-dev", "theomorin", "kind-wl"} {
		if _, ok := got[n]; !ok {
			t.Fatalf("missing %s in %v", n, got)
		}
	}
}

func TestKubeconfigWithoutMainFile(t *testing.T) {
	kube := fakeHome(t)
	write(t, filepath.Join(kube, "k3s.yaml"), k3sStyle("https://k3s.invalid", "t"))
	kc := cluster.NewKubeconfig(cluster.LoadOptions{})
	if name, err := kc.InitialContext(); err != nil || name != "default" {
		t.Fatalf("InitialContext = %q, %v (want the only file's current-context)", name, err)
	}
}

func TestKubeconfigDiscoveryRules(t *testing.T) {
	kube := fakeHome(t)
	write(t, filepath.Join(kube, "config"), k3sStyle("https://main.invalid", "m"))
	write(t, filepath.Join(kube, "wl-config"), k3sStyle("https://wl.invalid", "w"))
	extra := filepath.Join(t.TempDir(), "elsewhere.conf")
	write(t, extra, readFile(t, clustertest.WriteKubeconfig(t, "elsewhere")))

	cases := []struct {
		name string
		env  string
		opts cluster.LoadOptions
		want int
	}{
		{"discovery off", "", cluster.LoadOptions{Discover: []string{}}, 1},
		{"explicit kubeconfig", "", cluster.LoadOptions{Kubeconfig: filepath.Join(kube, "config")}, 1},
		{"KUBECONFIG set: the user chose the files", filepath.Join(kube, "config"), cluster.LoadOptions{}, 1},
		{"configured globs apply even with KUBECONFIG", filepath.Join(kube, "config"), cluster.LoadOptions{Discover: []string{extra}}, 2},
		{"main file is not listed twice", "", cluster.LoadOptions{Discover: []string{"~/.kube/*"}}, 2},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("KUBECONFIG", c.env)
			if got := contextNames(t, cluster.NewKubeconfig(c.opts)); len(got) != c.want {
				t.Fatalf("contexts = %v, want %d", got, c.want)
			}
		})
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
