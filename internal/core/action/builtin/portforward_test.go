package builtin

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/theo-mrn/vigie/internal/core/resource"
)

func pfFixture(t *testing.T) *fixture {
	api := runningPod("payments", "api-b", map[string]string{"app": "api"},
		corev1.Container{Name: "app", Ports: []corev1.ContainerPort{{Name: "metrics", ContainerPort: 9090, Protocol: corev1.ProtocolUDP}, {Name: "http", ContainerPort: 8080}}},
		corev1.Container{Name: "admin", Ports: []corev1.ContainerPort{{Name: "admin", ContainerPort: 9000}}})
	notReady := runningPod("payments", "api-a", map[string]string{"app": "api"})
	notReady.Status.Conditions[0].Status = corev1.ConditionFalse
	svc := &corev1.Service{
		ObjectMeta: meta("payments", "api", nil),
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{"app": "api"},
			Ports: []corev1.ServicePort{
				{Name: "web", Port: 80, TargetPort: intstr.FromString("http")},
				{Name: "adm", Port: 9001, TargetPort: intstr.FromInt32(9000)},
			},
		},
	}
	lonely := &corev1.Service{
		ObjectMeta: meta("payments", "lonely", nil),
		Spec:       corev1.ServiceSpec{Selector: map[string]string{"app": "none"}, Ports: []corev1.ServicePort{{Port: 80}}},
	}
	noPorts := runningPod("payments", "noports", nil, corev1.Container{Name: "c"})
	return newFixture(t, []runtime.Object{api, notReady, svc, lonely, noPorts}, nil)
}

func TestPortForwardPod(t *testing.T) {
	f := pfFixture(t)
	pods := f.kind(resource.Pods)
	p := f.plan(IDPortForward, target(pods, nil, ref("payments", "api-b")))
	wantContains(t, p.Preview.Summary, "127.0.0.1:8080 → pod payments/api-b:8080", "Listens on 127.0.0.1 only", "audit")
	if !p.Action.Audit || p.Action.Writes {
		t.Fatalf("descriptor = %+v", p.Action)
	}
	res, err := f.run(IDPortForward, target(pods, nil, ref("payments", "api-b")))
	if err != nil {
		t.Fatal(err)
	}
	wantContains(t, res.Message, "Forwarding 127.0.0.1:8080 → api-b:8080 (pf-1)")
	r := f.fwd.reqs[0]
	if r.Namespace != "payments" || r.Pod != "api-b" || r.RemotePort != 8080 || r.LocalPort != 8080 || r.Context != testCtx || r.Dial == nil {
		t.Fatalf("request = %+v", r)
	}

	// Named remote port and explicit local port.
	if _, err := f.run(IDPortForward, target(pods, map[string]string{"remotePort": "admin", "localPort": "19000"}, ref("payments", "api-b"))); err != nil {
		t.Fatal(err)
	}
	if r := f.fwd.reqs[1]; r.RemotePort != 9000 || r.LocalPort != 19000 {
		t.Fatalf("request = %+v", r)
	}
	// Container row: that container's first port.
	row := resource.ContainerRef(resource.Ref{Kind: resource.Pods.ID(), Namespace: "payments", Name: "api-b"}, "admin")
	if _, err := f.run(IDPortForward, target(resource.Containers, nil, row)); err != nil {
		t.Fatal(err)
	}
	if r := f.fwd.reqs[2]; r.RemotePort != 9000 {
		t.Fatalf("container row request = %+v", r)
	}
	// The dialer needs a REST config, which fake sessions lack.
	if _, err := r.Dial(); err == nil {
		t.Fatal("Dial without REST config: want an error")
	}
}

func TestPortForwardLocalFallback(t *testing.T) {
	f := pfFixture(t)
	f.fwd.fail = 1
	res, err := f.run(IDPortForward, target(f.kind(resource.Pods), nil, ref("payments", "api-b")))
	if err != nil {
		t.Fatal(err)
	}
	if len(f.fwd.reqs) != 2 || f.fwd.reqs[1].LocalPort != 0 {
		t.Fatalf("requests = %+v", f.fwd.reqs)
	}
	wantContains(t, res.Message, "127.0.0.1:49152")

	// A user-chosen port does not fall back.
	f.fwd.fail = 1
	_, err = f.run(IDPortForward, target(f.kind(resource.Pods), map[string]string{"localPort": "8081"}, ref("payments", "api-b")))
	wantErrContains(t, err, "port-forward failed")
}

func TestPortForwardService(t *testing.T) {
	f := pfFixture(t)
	svcs := f.kind(resource.Services)
	res, err := f.run(IDPortForward, target(svcs, nil, ref("payments", "api")))
	if err != nil {
		t.Fatal(err)
	}
	wantContains(t, res.Message, "Forwarding 127.0.0.1:80 → svc/api:80 → api-b:8080")
	if r := f.fwd.reqs[0]; r.Pod != "api-b" || r.RemotePort != 8080 || r.LocalPort != 80 || r.Target.Name != "api" {
		t.Fatalf("request = %+v", r)
	}
	if _, err := f.run(IDPortForward, target(svcs, map[string]string{"remotePort": "9001", "localPort": "0"}, ref("payments", "api"))); err != nil {
		t.Fatal(err)
	}
	if r := f.fwd.reqs[1]; r.RemotePort != 9000 || r.LocalPort != 0 {
		t.Fatalf("request = %+v", r)
	}
}

func TestPortForwardErrors(t *testing.T) {
	f := pfFixture(t)
	ctx := context.Background()
	_, err := f.exec.Plan(ctx, IDPortForward, target(f.kind(resource.Services), nil, ref("payments", "lonely")))
	wantErrContains(t, err, "has no ready pod")
	_, err = f.exec.Plan(ctx, IDPortForward, target(f.kind(resource.Services), map[string]string{"remotePort": "443"}, ref("payments", "api")))
	wantErrContains(t, err, `no port "443"`)
	_, err = f.exec.Plan(ctx, IDPortForward, target(f.kind(resource.Pods), nil, ref("payments", "noports")))
	wantErrContains(t, err, "declares no TCP port")
	_, err = f.exec.Plan(ctx, IDPortForward, target(f.kind(resource.Pods), map[string]string{"remotePort": "nope"}, ref("payments", "api-b")))
	wantErrContains(t, err, `no port named "nope"`)
	_, err = f.exec.Plan(ctx, IDPortForward, target(f.kind(resource.Pods), map[string]string{"localPort": "99999"}, ref("payments", "api-b")))
	wantErrContains(t, err, "not a port number")
	if (&portForwardAction{}).Applies(resource.Deployments) {
		t.Fatal("deployments: not applicable")
	}
}
