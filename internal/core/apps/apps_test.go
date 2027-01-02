package apps

import (
	"net/url"
	"slices"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	"github.com/theo-mrn/vigie/internal/core/problems"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

var t0 = time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)

func meta(name, owner, ownerKind string) metav1.ObjectMeta {
	m := metav1.ObjectMeta{Name: name, Namespace: "shop", UID: types.UID(name + "-uid"), Labels: map[string]string{"app": "api"}}
	if owner != "" {
		yes := true
		api := "apps/v1"
		switch ownerKind {
		case "Job":
			api = "batch/v1"
		case "Cluster":
			api = "postgresql.cnpg.io/v1"
		}
		m.OwnerReferences = []metav1.OwnerReference{{APIVersion: api, Kind: ownerKind, Name: owner, UID: types.UID(owner + "-uid"), Controller: &yes}}
	}
	return m
}

func rs(name string, at time.Time, image string) *appsv1.ReplicaSet {
	r := &appsv1.ReplicaSet{ObjectMeta: meta(name, "api", "Deployment")}
	r.CreationTimestamp = metav1.NewTime(at)
	r.Spec.Template.Spec.Containers = []corev1.Container{{Name: "c", Image: image}}
	return r
}

// login is an address with a user and a password, as applications get them.
func login(scheme, host string) string {
	return (&url.URL{Scheme: scheme, User: url.UserPassword("user", "pass"), Host: host}).String()
}

func shop() Input {
	api := &appsv1.Deployment{ObjectMeta: meta("api", "", "")}
	api.Status.ReadyReplicas = 1
	two := int32(2)
	api.Spec.Replicas = &two
	api.Spec.Template.Labels = map[string]string{"app": "api"}
	api.Spec.Template.Spec = corev1.PodSpec{
		Volumes: []corev1.Volume{{VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "conf"}}}}},
		Containers: []corev1.Container{{Name: "c", Image: "ghcr.io/x/api:2", Env: []corev1.EnvVar{
			{Name: "DATABASE_URL", Value: login("postgres", "db.shop.svc:5432") + "/x"},
			{Name: "SELF_URL", Value: "http://api:80"},
			{Name: "MODE", Value: "db"},
			{Name: "TOKEN", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "tok"}}}},
		}}},
	}
	db := &appsv1.StatefulSet{ObjectMeta: meta("db", "", "")}
	db.Status.ReadyReplicas = 1
	db.Spec.Template.Labels = map[string]string{"app": "db"}

	crashed := &corev1.Pod{ObjectMeta: meta("api-1", "api-new", "ReplicaSet")}
	crashed.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "c", RestartCount: 3, LastTerminationState: corev1.ContainerState{
		Terminated: &corev1.ContainerStateTerminated{ExitCode: 2, Reason: "Error", FinishedAt: metav1.NewTime(t0.Add(2 * time.Minute))}}}}
	ready := &corev1.Pod{ObjectMeta: meta("api-2", "api-new", "ReplicaSet")}
	ready.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	cnpg := &corev1.Pod{ObjectMeta: meta("pg-1", "pg", "Cluster")}
	cnpg.Labels = nil

	svc := func(name string, typ corev1.ServiceType) *corev1.Service {
		s := &corev1.Service{ObjectMeta: meta(name, "", "")}
		s.Spec.Type, s.Spec.Selector = typ, map[string]string{"app": name}
		return s
	}
	ing := &networkingv1.Ingress{ObjectMeta: meta("web", "", "")}
	ing.Spec.Rules = []networkingv1.IngressRule{{Host: "shop.example", IngressRuleValue: networkingv1.IngressRuleValue{HTTP: &networkingv1.HTTPIngressRuleValue{
		Paths: []networkingv1.HTTPIngressPath{{Backend: networkingv1.IngressBackend{Service: &networkingv1.IngressServiceBackend{Name: "api"}}}}}}}}
	route := &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"name": "r", "namespace": "shop"},
		"spec":     map[string]any{"hostnames": []any{"r.example"}, "rules": []any{map[string]any{"backendRefs": []any{map[string]any{"name": "api"}}}}},
	}}
	ev := &corev1.Event{Type: corev1.EventTypeWarning, Reason: "BackOff", Message: "Back-off\nrestarting", Count: 4,
		FirstTimestamp: metav1.NewTime(t0.Add(3 * time.Minute)), LastTimestamp: metav1.NewTime(t0.Add(9 * time.Minute)),
		InvolvedObject: corev1.ObjectReference{Kind: "Pod", Namespace: "shop", Name: "api-1"}}
	return Input{
		Pods:         []*corev1.Pod{crashed, ready, cnpg, {ObjectMeta: meta("bare", "", "")}, {ObjectMeta: meta("job-1", "job", "Job")}},
		ReplicaSets:  []*appsv1.ReplicaSet{rs("api-new", t0, "ghcr.io/x/api:2"), rs("api-old", t0.Add(-time.Hour), "ghcr.io/x/api:1")},
		Deployments:  []*appsv1.Deployment{api},
		StatefulSets: []*appsv1.StatefulSet{db},
		Services:     []*corev1.Service{svc("api", corev1.ServiceTypeLoadBalancer), svc("db", corev1.ServiceTypeClusterIP)},
		Ingresses:    []*networkingv1.Ingress{ing},
		HTTPRoutes:   []*unstructured.Unstructured{route},
		Events:       []*corev1.Event{ev},
		Problems: []problems.Problem{{
			Ref:      resource.Ref{Kind: resource.Pods.ID(), Namespace: "shop", Name: "api-1"},
			Owner:    &resource.Ref{Kind: resource.Deployments.ID(), Namespace: "shop", Name: "api"},
			Severity: problems.Critical, Status: "CrashLoopBackOff",
		}},
	}
}

func TestBuild(t *testing.T) {
	rep := Build(shop())
	if len(rep.Apps) != 3 || rep.Loose != 2 {
		t.Fatalf("apps = %d, loose = %d", len(rep.Apps), rep.Loose)
	}
	api := rep.Apps[0]
	if api.Ref.Name != "api" || api.Severity() != problems.Critical || api.Ready != 1 || api.Desired != 2 {
		t.Fatalf("first app = %+v", api)
	}
	if len(api.Pods) != 2 || api.Pods[0].Status != "CrashLoopBackOff" || api.Pods[0].Restarts != 3 || !api.Pods[1].Ready {
		t.Fatalf("pods = %+v", api.Pods)
	}
	var uses []string
	for _, u := range api.Uses {
		uses = append(uses, u.Ref.Kind+"/"+u.Ref.Name)
	}
	if want := []string{"configmaps/conf", "secrets/tok", "services/db"}; !slices.Equal(uses, want) {
		t.Fatalf("uses = %v, want %v (not itself, not the bare word of MODE)", uses, want)
	}
	if u := api.Uses[2]; !u.Guessed || u.Via != "DATABASE_URL" {
		t.Fatalf("call = %+v", u)
	}
	var marks []string
	for _, m := range api.Marks {
		marks = append(marks, m.Text+"|"+m.Detail)
	}
	if len(marks) != 4 || marks[1] != "New version rolled out|image api:1 to api:2" || marks[2] != "api-1 restarted|c: Error (exit 2)" {
		t.Fatalf("marks = %q", marks)
	}
	if i := slices.IndexFunc(rep.Apps, func(a App) bool { return a.Ref.Name == "pg" }); i < 0 || rep.Apps[i].Desired != 1 || rep.Apps[i].Ready != 0 {
		t.Fatalf("an operator's resource is an application: %+v", rep.Apps)
	}
	if len(rep.Entries) != 3 {
		t.Fatalf("entries = %+v", rep.Entries)
	}
	for _, e := range rep.Entries {
		if len(e.Services) != 1 || rep.Services[e.Services[0]].Ref.Name != "api" {
			t.Fatalf("entry %+v does not lead to api", e)
		}
	}
	if s := rep.Services[0]; !slices.Equal(s.Apps, []int{0}) {
		t.Fatalf("service api selects %v", s.Apps)
	}
}

func TestBuildEmpty(t *testing.T) {
	if rep := Build(Input{}); len(rep.Apps) != 0 || rep.Loose != 0 {
		t.Fatalf("%+v", rep)
	}
}

func TestHosts(t *testing.T) {
	for _, c := range []struct {
		name, value string
		want        []string
	}{
		{"X", "http://a.b:80/p", []string{"a.b"}},
		{"X", login("amqp", "mq:5672"), []string{"mq"}},
		{"KAFKA", "k1:9092,k2:9092", []string{"k1", "k2"}},
		{"DB_HOST", "db", []string{"db"}},
		{"MODE", "db", nil},
		{"X", "a:b", nil},
		{"X", "", nil},
	} {
		if got := hosts(c.name, c.value); !slices.Equal(got, c.want) {
			t.Errorf("hosts(%q, %q) = %v, want %v", c.name, c.value, got, c.want)
		}
	}
}

func TestHistory(t *testing.T) {
	owner := resource.Ref{Kind: "deployments.apps", Namespace: "shop", Name: "api"}
	p := func(sev problems.Severity, since time.Time) []problems.Problem {
		return []problems.Problem{{Ref: resource.Ref{Kind: "pods", Namespace: "shop", Name: "api-1"}, Owner: &owner, Severity: sev, Status: "X", Since: since}}
	}
	at := func(m int) time.Time { return t0.Add(time.Duration(m) * time.Minute) }
	var h History
	h.Observe(at(0), "shop", p(problems.Critical, at(-30)))
	h.Observe(at(1), "shop", p(problems.Critical, at(-30)))
	h.Observe(at(2), "shop", nil)
	h.Observe(at(3), "shop", p(problems.Warning, at(-30))) // clamped to the last end
	h.Observe(at(3), "other", nil)                         // says nothing about shop
	rep := Report{Apps: []App{{Ref: owner}}}
	h.Fill(&rep, "shop")
	got := rep.Apps[0].Spans
	want := []Span{{From: at(-30), To: at(2), Severity: problems.Critical, Status: "X"}, {From: at(2), Severity: problems.Warning, Status: "X"}}
	if !slices.Equal(got, want) {
		t.Fatalf("spans = %+v", got)
	}
	if o := rep.Observed; len(o) != 1 || !o[0].From.Equal(at(0)) || !o[0].To.Equal(at(3)) {
		t.Fatalf("observed = %+v", o)
	}
	h.Observe(at(30), "shop", nil) // a pause: a second period
	h.Fill(&rep, "shop")
	if len(rep.Observed) != 2 || rep.Apps[0].Spans[1].To.IsZero() {
		t.Fatalf("after a pause: %+v %+v", rep.Observed, rep.Apps[0].Spans)
	}
	h.Observe(at(30+25*60), "shop", nil)
	h.Fill(&rep, "shop")
	if len(rep.Apps[0].Spans) != 0 || len(rep.Observed) != 1 {
		t.Fatalf("more than a day later: %+v %+v", rep.Observed, rep.Apps[0].Spans)
	}
}
