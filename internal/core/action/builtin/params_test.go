package builtin

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// resolve runs the ParamResolver of an action.
func (f *fixture) resolve(id string, t action.Target) []action.Param {
	f.t.Helper()
	a, ok := f.reg.Get(id)
	if !ok {
		f.t.Fatalf("no action %s", id)
	}
	r, ok := a.(action.ParamResolver)
	if !ok {
		f.t.Fatalf("%s has no ParamResolver", id)
	}
	ps, err := r.ResolveParams(context.Background(), t)
	if err != nil {
		f.t.Fatalf("ResolveParams(%s): %v", id, err)
	}
	return ps
}

// warm waits for the session cache to hold a kind in a scope.
func (f *fixture) warm(k resource.Kind, ns string) {
	f.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !f.sess.Cache().HasSynced(f.kind(k), ns) {
		if time.Now().After(deadline) {
			f.t.Fatalf("cache of %s/%s not synced", k.ID(), ns)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func param(t *testing.T, ps []action.Param, name string) action.Param {
	t.Helper()
	for _, p := range ps {
		if p.Name == name {
			return p
		}
	}
	t.Fatalf("no parameter %s in %+v", name, ps)
	return action.Param{}
}

func TestResolveScale(t *testing.T) {
	for _, warm := range []bool{false, true} {
		f := newFixture(t, []runtime.Object{deployment("payments", "api", 3)}, nil)
		replicas, updates := int32(3), []int32{}
		scaleReactors(f, &replicas, &updates)
		deps := f.kind(resource.Deployments)
		if warm {
			f.warm(resource.Deployments, "payments")
		}
		p := param(t, f.resolve(IDScale, target(deps, nil, ref("payments", "api"))), "replicas")
		if p.Default != "3" || !strings.Contains(p.Prompt, "currently 3") {
			t.Fatalf("warm=%v: replicas = %+v", warm, p)
		}
		// The sentinel stays accepted.
		pl := f.plan(IDScale, target(deps, map[string]string{"replicas": Current}, ref("payments", "api")))
		wantContains(t, pl.Preview.Summary, "No change")
	}
}

func TestResolveSecretKeys(t *testing.T) {
	for _, warm := range []bool{false, true} {
		f := copyFixture(t)
		secrets := f.kind(resource.Secrets)
		if warm {
			f.warm(resource.Secrets, "payments")
		}
		tests := []struct {
			name, secret, passed, want string
			choices                    []string
		}{
			{"first key", "db", "", "password", []string{"password", "user"}},
			{"passed key", "db", "user", "user", []string{"password", "user"}},
			{"unknown passed key", "db", "nope", "password", []string{"password", "user"}},
			{"auto", "single", Auto, "token", []string{"token"}},
		}
		for _, tt := range tests {
			var params map[string]string
			if tt.passed != "" {
				params = map[string]string{"key": tt.passed}
			}
			p := param(t, f.resolve(IDCopySecret, target(secrets, params, ref("payments", tt.secret))), "key")
			if p.Default != tt.want || !slices.Equal(p.Choices, tt.choices) {
				t.Errorf("warm=%v %s: key = %+v", warm, tt.name, p)
			}
			for _, c := range append(p.Choices, p.Default, p.Prompt) {
				if strings.Contains(c, testSecret) {
					t.Fatalf("secret value leaked in parameters: %+v", p)
				}
			}
		}
	}
}

func TestResolveShellContainer(t *testing.T) {
	multi := runningPod("payments", "multi", nil,
		corev1.Container{Name: "app"}, corev1.Container{Name: "sidecar"})
	annotated := runningPod("payments", "annotated", nil,
		corev1.Container{Name: "app"}, corev1.Container{Name: "main"})
	annotated.Annotations = map[string]string{DefaultContainerAnnotation: "main"}
	annotated.Spec.InitContainers = []corev1.Container{{Name: "init"}}
	f := newFixture(t, []runtime.Object{multi, annotated}, nil)
	pods := f.kind(resource.Pods)
	tests := []struct {
		name    string
		t       action.Target
		want    string
		choices []string
	}{
		{"first container", target(pods, nil, ref("payments", "multi")), "app", []string{"app", "sidecar"}},
		{"annotation", target(pods, nil, ref("payments", "annotated")), "main", []string{"app", "main", "init"}},
		{"passed", target(pods, map[string]string{"container": "sidecar"}, ref("payments", "multi")), "sidecar", []string{"app", "sidecar"}},
		{"auto sentinel", target(pods, map[string]string{"container": Auto}, ref("payments", "annotated")), "main", []string{"app", "main", "init"}},
		{"container row", target(resource.Containers, nil,
			resource.ContainerRef(resource.Ref{Kind: resource.Pods.ID(), Namespace: "payments", Name: "multi"}, "sidecar")),
			"sidecar", []string{"app", "sidecar"}},
	}
	for _, tt := range tests {
		p := param(t, f.resolve(IDShell, tt.t), "container")
		if p.Default != tt.want || !slices.Equal(p.Choices, tt.choices) {
			t.Errorf("%s: container = %+v", tt.name, p)
		}
	}
}

func TestResolvePortForward(t *testing.T) {
	f := pfFixture(t)
	pods, svcs := f.kind(resource.Pods), f.kind(resource.Services)
	tests := []struct {
		name          string
		t             action.Target
		remote, local string
		choices       []string
	}{
		{"pod: TCP ports of every container", target(pods, nil, ref("payments", "api-b")),
			"8080/TCP (http)", "8080", []string{"8080/TCP (http)", "9000/TCP (admin)"}},
		{"pod: passed port", target(pods, map[string]string{"remotePort": "9000"}, ref("payments", "api-b")),
			"9000/TCP (admin)", "9000", []string{"8080/TCP (http)", "9000/TCP (admin)"}},
		{"container row", target(resource.Containers, nil,
			resource.ContainerRef(resource.Ref{Kind: resource.Pods.ID(), Namespace: "payments", Name: "api-b"}, "admin")),
			"9000/TCP (admin)", "9000", []string{"9000/TCP (admin)"}},
		{"service ports", target(svcs, nil, ref("payments", "api")),
			"80/TCP (web)", "80", []string{"80/TCP (web)", "9001/TCP (adm)"}},
		{"no port", target(pods, nil, ref("payments", "noports")), "", Auto, nil},
	}
	for _, tt := range tests {
		ps := f.resolve(IDPortForward, tt.t)
		r, l := param(t, ps, "remotePort"), param(t, ps, "localPort")
		if r.Default != tt.remote || l.Default != tt.local || !slices.Equal(r.Choices, tt.choices) {
			t.Errorf("%s: remote = %+v, local = %+v", tt.name, r, l)
		}
	}
	// A choice is a valid parameter value.
	if _, err := f.run(IDPortForward, target(pods, map[string]string{"remotePort": "9000/TCP (admin)", "localPort": "19000"},
		ref("payments", "api-b"))); err != nil {
		t.Fatal(err)
	}
	if r := f.fwd.reqs[len(f.fwd.reqs)-1]; r.RemotePort != 9000 || r.LocalPort != 19000 {
		t.Fatalf("request = %+v", r)
	}
	if _, err := f.run(IDPortForward, target(svcs, map[string]string{"remotePort": "9001/TCP (adm)"}, ref("payments", "api"))); err != nil {
		t.Fatal(err)
	}
	if r := f.fwd.reqs[len(f.fwd.reqs)-1]; r.RemotePort != 9000 || r.LocalPort != 9001 {
		t.Fatalf("service request = %+v", r)
	}
}

func TestNormalizePort(t *testing.T) {
	for in, want := range map[string]string{
		"8080/TCP (http)": "8080", "80/TCP": "80", " 443/tcp ": "443", "http": "http", "auto": "auto", "": "", "80/": "80/",
	} {
		if got := normalizePort(in); got != want {
			t.Errorf("normalizePort(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestResolveDrain(t *testing.T) {
	bare := runningPod("payments", "bare", nil)
	bare.Spec.NodeName = "node-1"
	scratch := runningPod("payments", "scratch", nil)
	scratch.OwnerReferences = controller("ReplicaSet", "rs")
	scratch.Spec.Volumes = []corev1.Volume{{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}}
	managed := runningPod("payments", "managed", nil)
	managed.OwnerReferences = controller("ReplicaSet", "rs")
	f := newFixture(t, []runtime.Object{node("node-1", false), bare, scratch, managed}, nil)
	ps := f.resolve(IDDrain, target(f.kind(resource.Nodes), nil, resource.Ref{Name: "node-1"}))
	ed, force, timeout := param(t, ps, "deleteEmptyDirData"), param(t, ps, "force"), param(t, ps, "timeout")
	if ed.Default != "false" || !slices.Equal(ed.Choices, yesNo) || !strings.Contains(ed.Prompt, "1 pod") {
		t.Errorf("deleteEmptyDirData = %+v", ed)
	}
	if force.Default != "false" || !slices.Equal(force.Choices, yesNo) || !strings.Contains(force.Prompt, "1 pod") {
		t.Errorf("force = %+v", force)
	}
	if timeout.Default != DefaultDrainTimeout.String() || timeout.Choices != nil {
		t.Errorf("timeout = %+v", timeout)
	}
}

func TestResolveErrors(t *testing.T) {
	f := pfFixture(t)
	a, _ := f.reg.Get(IDShell)
	r := a.(action.ParamResolver)
	static := a.Descriptor().Params
	ps, err := r.ResolveParams(context.Background(), target(f.kind(resource.Pods), nil, ref("payments", "ghost")))
	if err == nil || len(ps) != len(static) || ps[0].Default != Auto {
		t.Fatalf("missing pod: params %+v, err %v", ps, err)
	}
	if _, err := r.ResolveParams(context.Background(), action.Target{Context: testCtx, Kind: resource.Pods}); err == nil {
		t.Fatal("no target: want an error")
	}
	// Unknown context.
	tg := target(f.kind(resource.Pods), nil, ref("payments", "api-b"))
	tg.Context = "nope"
	if _, err := r.ResolveParams(context.Background(), tg); err == nil {
		t.Fatal("unknown context: want an error")
	}
	// Service with no TCP port.
	udp := &corev1.Service{ObjectMeta: meta("payments", "dns", nil), Spec: corev1.ServiceSpec{
		Selector: map[string]string{"app": "dns"}, Ports: []corev1.ServicePort{{Port: 53, Protocol: corev1.ProtocolUDP, TargetPort: intstr.FromInt32(53)}}}}
	f2 := newFixture(t, []runtime.Object{udp}, nil)
	pfps := f2.resolve(IDPortForward, target(f2.kind(resource.Services), nil, ref("payments", "dns")))
	if p := param(t, pfps, "remotePort"); p.Choices != nil {
		t.Fatalf("UDP service ports must not be offered: %+v", p)
	}
}
