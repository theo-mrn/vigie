package render

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/theo-mrn/vigie/internal/core/resource"
)

// TestEveryBuiltinKindHasARenderer checks that each well-known kind gets a
// dedicated renderer, not the generic fallback.
func TestEveryBuiltinKindHasARenderer(t *testing.T) {
	reg := NewRegistry()
	for _, k := range resource.Builtins() {
		if _, generic := reg.For(k).(genericRenderer); generic {
			t.Errorf("kind %s has no dedicated renderer", k.ID())
		}
	}
}

// TestColumnsInvariants checks every registered renderer: cells == columns
// for every fixture and for a foreign object (fallback path), unique stable
// IDs, no NAMESPACE column, AGE columns typed ColumnAge.
func TestColumnsInvariants(t *testing.T) {
	all := allFixtures(t)
	foreign := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "foreign", CreationTimestamp: mt("2026-12-06T11:00:00Z")}}
	for id, r := range builtinRenderers() {
		t.Run(id, func(t *testing.T) {
			cols := r.Columns()
			if len(cols) == 0 {
				t.Fatal("no columns")
			}
			seen := map[string]bool{}
			for _, c := range cols {
				if c.ID == "" || seen[c.ID] {
					t.Errorf("column %q: empty or duplicate ID", c.Title)
				}
				seen[c.ID] = true
				if c.Title == "NAMESPACE" {
					t.Errorf("NAMESPACE column must not be rendered (the TUI adds it)")
				}
				if c.Title == "AGE" && c.Type != ColumnAge {
					t.Errorf("AGE column must be ColumnAge")
				}
				if c.MinWidth <= 0 {
					t.Errorf("column %s: MinWidth must be > 0", c.ID)
				}
				if c.Source != "builtin" {
					t.Errorf("column %s: Source = %q", c.ID, c.Source)
				}
			}
			n := 0
			for _, f := range all {
				if f.Kind.ID() != id {
					continue
				}
				n++
				row := r.Row(f.Obj, testNow)
				if len(row.Cells) != len(cols) {
					t.Errorf("%s: %d cells for %d columns", f.Name, len(row.Cells), len(cols))
				}
				if row.Name != f.Name || row.Created.IsZero() {
					t.Errorf("%s: bad identity %q %v", f.Name, row.Name, row.Created)
				}
				for i, c := range cols {
					if c.Type == ColumnAge && row.Cells[i].Text != FormatAge(row.Created, testNow) {
						t.Errorf("%s: AGE cell %q is not FormatAge(Created)", f.Name, row.Cells[i].Text)
					}
				}
				d := r.Details(f.Obj)
				if len(d.Sections) == 0 || d.Sections[0].Title != "Metadata" {
					t.Errorf("%s: details must start with Metadata, got %+v", f.Name, d.Sections)
				}
			}
			if n == 0 && id != "events.events.k8s.io" {
				t.Errorf("no fixture for %s", id)
			}
			// Foreign object: fallback keeps the invariant.
			if id != resource.ConfigMaps.ID() && id != resource.CRDs.ID() {
				row := r.Row(foreign, testNow)
				if len(row.Cells) != len(cols) {
					t.Errorf("fallback: %d cells for %d columns", len(row.Cells), len(cols))
				}
				_ = r.Details(foreign)
			}
			// Nil object never panics.
			if row := r.Row(nil, testNow); len(row.Cells) != len(cols) {
				t.Errorf("nil: %d cells for %d columns", len(row.Cells), len(cols))
			}
			_ = r.Details(nil)
		})
	}
}

type rowCase struct {
	kind   string
	name   string
	want   map[string]string // column ID → text
	health Health
}

func TestBuiltinRows(t *testing.T) {
	all := allFixtures(t)
	reg := NewRegistry()
	cases := []rowCase{
		// Workloads.
		{"deployments.apps", "api", map[string]string{"name": "api", "ready": "3/3", "up-to-date": "3", "available": "3", "age": "3d",
			"containers": "api,envoy", "images": "ghcr.io/acme/api:1.4.2,envoyproxy/envoy:v1.31", "selector": "app=api"}, HealthOK},
		{"deployments.apps", "rolling", map[string]string{"ready": "3/4", "up-to-date": "2", "available": "3", "age": "5m"}, HealthWarn},
		{"deployments.apps", "stuck", map[string]string{"ready": "0/2", "available": "0"}, HealthBad},
		{"deployments.apps", "idle", map[string]string{"ready": "0/0", "age": "30d"}, HealthDone},
		{"statefulsets.apps", "postgres", map[string]string{"ready": "2/3", "containers": "postgres", "images": "postgres:17"}, HealthWarn},
		{"daemonsets.apps", "node-exporter", map[string]string{"desired": "3", "current": "3", "ready": "3", "up-to-date": "3",
			"available": "3", "node-selector": "kubernetes.io/os=linux", "selector": "app=node-exporter"}, HealthOK},
		{"replicasets.apps", "api-7f9c", map[string]string{"desired": "3", "current": "3", "ready": "3",
			"selector": "app=api,pod-template-hash=7f9c"}, HealthOK},
		{"replicasets.apps", "api-old", map[string]string{"desired": "0", "current": "0", "ready": "0"}, HealthDone},
		{"jobs.batch", "migrate", map[string]string{"status": "Complete", "completions": "1/1", "duration": "42s", "age": "60m"}, HealthDone},
		{"jobs.batch", "broken", map[string]string{"status": "Failed", "completions": "0/1", "duration": "120m"}, HealthBad},
		{"jobs.batch", "running", map[string]string{"status": "Running", "completions": "2/5", "duration": "10m"}, HealthOK},
		{"jobs.batch", "paused", map[string]string{"status": "Suspended", "completions": "0/1 of 3", "duration": ""}, HealthWarn},
		{"cronjobs.batch", "backup", map[string]string{"schedule": "0 3 * * *", "timezone": "Europe/Paris", "suspend": "False",
			"active": "1", "last-schedule": "9h", "age": "30d", "containers": "backup"}, HealthOK},
		{"cronjobs.batch", "report", map[string]string{"timezone": "<none>", "suspend": "True", "active": "0", "last-schedule": "<none>"}, HealthUnknown},
		// Network.
		{"services", "api", map[string]string{"type": "ClusterIP", "cluster-ip": "10.96.12.34", "external-ip": "<none>",
			"ports": "80/TCP,9090/TCP", "selector": "app=api,tier=backend"}, HealthUnknown},
		{"services", "web", map[string]string{"type": "NodePort", "ports": "80:30080/TCP", "external-ip": "<none>"}, HealthUnknown},
		{"services", "lb-pending", map[string]string{"type": "LoadBalancer", "external-ip": "<pending>", "ports": "443:31443/TCP",
			"selector": "<none>", "age": "60s"}, HealthWarn},
		{"services", "lb", map[string]string{"external-ip": "203.0.113.10,lb.example.com"}, HealthUnknown},
		{"services", "external", map[string]string{"type": "ExternalName", "cluster-ip": "<none>", "external-ip": "db.example.com", "ports": "<none>"}, HealthUnknown},
		{"services", "headless", map[string]string{"cluster-ip": "None", "ports": "5432/TCP"}, HealthUnknown},
		{"ingresses.networking.k8s.io", "api", map[string]string{"class": "nginx", "hosts": "api.example.com", "address": "203.0.113.20", "ports": "80, 443"}, HealthOK},
		{"ingresses.networking.k8s.io", "many", map[string]string{"class": "<none>", "hosts": "a.example.com,b.example.com,c.example.com,d.example.com + 2 more...",
			"address": "", "ports": "80"}, HealthWarn},
		{"endpoints", "api", map[string]string{"endpoints": "10.244.1.5:8080,10.244.2.6:8080,10.244.3.7:8080 + 1 more..."}, HealthOK},
		{"endpoints", "lb-pending", map[string]string{"endpoints": "<none>"}, HealthWarn},
		{"networkpolicies.networking.k8s.io", "api-allow-web", map[string]string{"pod-selector": "app=api"}, HealthUnknown},
		{"networkpolicies.networking.k8s.io", "default-deny", map[string]string{"pod-selector": "<none>"}, HealthUnknown},
		// Config and storage.
		{"configmaps", "api-config", map[string]string{"data": "3"}, HealthUnknown},
		{"secrets", "db", map[string]string{"type": "Opaque", "data": "3"}, HealthUnknown},
		{"secrets", "api-token", map[string]string{"type": "kubernetes.io/service-account-token", "data": "0"}, HealthUnknown},
		{"serviceaccounts", "api", map[string]string{"secrets": "1"}, HealthUnknown},
		{"persistentvolumeclaims", "data-postgres-0", map[string]string{"status": "Bound", "volume": "pvc-1234", "capacity": "10Gi",
			"access-modes": "RWO,ROX", "storageclass": "fast", "volumeattributesclass": "<unset>", "age": "5d", "volumemode": "Filesystem"}, HealthOK},
		{"persistentvolumeclaims", "waiting", map[string]string{"status": "Pending", "volume": "", "capacity": "", "access-modes": "",
			"storageclass": "nfs", "volumeattributesclass": "gold", "volumemode": "<unset>"}, HealthWarn},
		{"persistentvolumes", "pvc-1234", map[string]string{"capacity": "10Gi", "access-modes": "RWO", "reclaim-policy": "Delete",
			"status": "Bound", "claim": "payments/data-postgres-0", "storageclass": "fast", "volumeattributesclass": "<unset>", "reason": ""}, HealthOK},
		{"persistentvolumes", "old-volume", map[string]string{"reclaim-policy": "Retain", "status": "Released", "claim": "", "storageclass": ""}, HealthWarn},
		{"storageclasses.storage.k8s.io", "fast", map[string]string{"name": "fast (default)", "provisioner": "ebs.csi.aws.com",
			"reclaimpolicy": "Delete", "volumebindingmode": "WaitForFirstConsumer", "allowvolumeexpansion": "True"}, HealthUnknown},
		{"storageclasses.storage.k8s.io", "nfs", map[string]string{"name": "nfs", "reclaimpolicy": "Delete", "volumebindingmode": "Immediate",
			"allowvolumeexpansion": "False"}, HealthUnknown},
		// Cluster.
		{"nodes", "cp-1", map[string]string{"status": "Ready", "roles": "control-plane,master", "version": "v1.37.1", "age": "91d",
			"internal-ip": "192.168.1.10", "external-ip": "<none>", "os-image": "Ubuntu 24.04 LTS", "kernel-version": "6.8.0-45-generic",
			"container-runtime": "containerd://2.0.1"}, HealthOK},
		{"nodes", "worker-1", map[string]string{"status": "Ready,SchedulingDisabled", "roles": "worker", "external-ip": "198.51.100.11",
			"os-image": "<unknown>"}, HealthWarn},
		{"nodes", "worker-2", map[string]string{"status": "NotReady", "roles": "<none>"}, HealthBad},
		{"nodes", "worker-3", map[string]string{"status": "Unknown", "age": "30s"}, HealthBad},
		{"namespaces", "payments", map[string]string{"status": "Active"}, HealthOK},
		{"namespaces", "old", map[string]string{"status": "Terminating"}, HealthWarn},
		{"events", "api-7f9c-x2.17a", map[string]string{"last-seen": "2m", "type": "Warning", "reason": "BackOff", "object": "pod/api-7f9c-x2",
			"subobject": "spec.containers{api}", "source": "kubelet, worker-1", "message": "Back-off restarting failed container api",
			"first-seen": "60m", "count": "12", "name": "api-7f9c-x2.17a"}, HealthWarn},
		{"events", "api.17b", map[string]string{"last-seen": "5m", "type": "Normal", "object": "deployment/api",
			"source": "deployment-controller", "first-seen": "30m", "count": "4"}, HealthUnknown},
		{"events", "cp-1.17c", map[string]string{"last-seen": "10m", "object": "node/cp-1", "source": "kubelet, cp-1",
			"first-seen": "10m", "count": "1"}, HealthUnknown},
		{"events.events.k8s.io", "web.17d", map[string]string{"last-seen": "3m", "type": "Warning", "reason": "FailedScheduling",
			"object": "pod/web-1", "source": "default-scheduler, default-scheduler-cp-1", "message": "0/3 nodes are available",
			"first-seen": "20m", "count": "3"}, HealthWarn},
		// RBAC.
		{"roles.rbac.authorization.k8s.io", "pod-reader", map[string]string{"created-at": "2026-12-03T12:00:00Z"}, HealthUnknown},
		{"rolebindings.rbac.authorization.k8s.io", "read-pods", map[string]string{"role": "Role/pod-reader", "age": "3d",
			"users": "jane", "groups": "devs", "serviceaccounts": "payments/api"}, HealthUnknown},
		{"clusterroles.rbac.authorization.k8s.io", "god-mode", map[string]string{"created-at": "2026-12-03T12:00:00Z"}, HealthUnknown},
		{"clusterrolebindings.rbac.authorization.k8s.io", "admins", map[string]string{"role": "ClusterRole/cluster-admin",
			"users": "", "groups": "system:masters", "serviceaccounts": "argocd/argocd"}, HealthUnknown},
		// CRDs.
		{"customresourcedefinitions.apiextensions.k8s.io", "certificates.cert-manager.io", map[string]string{
			"group": "cert-manager.io", "version": "v1", "scope": "Namespaced", "created-at": "2026-10-01T12:00:00Z",
			"kind": "Certificate", "versions": "v1,v1beta1", "age": "66d"}, HealthOK},
	}
	for _, tc := range cases {
		t.Run(tc.kind+"/"+tc.name, func(t *testing.T) {
			f := findFixture(t, all, tc.kind, tc.name)
			r := reg.For(f.Kind)
			cols := r.Columns()
			row := r.Row(f.Obj, testNow)
			got := cellsByID(cols, row)
			for id, want := range tc.want {
				c, ok := got[id]
				if !ok {
					t.Errorf("no column %q", id)
					continue
				}
				if c.Text != want {
					t.Errorf("%s = %q, want %q", id, c.Text, want)
				}
			}
			if row.Health != tc.health {
				t.Errorf("health = %v, want %v", row.Health, tc.health)
			}
		})
	}
}

func TestColumnTitlesMatchKubectl(t *testing.T) {
	titles := func(r Renderer, wide bool) string {
		var out []string
		for _, c := range r.Columns() {
			if c.Wide == wide {
				out = append(out, c.Title)
			}
		}
		return strings.Join(out, ",")
	}
	cases := []struct {
		r          Renderer
		std, wides string
	}{
		{podRenderer{}, "NAME,READY,STATUS,RESTARTS,AGE", "IP,NODE,NOMINATED NODE,READINESS GATES"},
		{deploymentRenderer{}, "NAME,READY,UP-TO-DATE,AVAILABLE,AGE", "CONTAINERS,IMAGES,SELECTOR"},
		{statefulSetRenderer{}, "NAME,READY,AGE", "CONTAINERS,IMAGES"},
		{daemonSetRenderer{}, "NAME,DESIRED,CURRENT,READY,UP-TO-DATE,AVAILABLE,NODE SELECTOR,AGE", "CONTAINERS,IMAGES,SELECTOR"},
		{replicaSetRenderer{}, "NAME,DESIRED,CURRENT,READY,AGE", "CONTAINERS,IMAGES,SELECTOR"},
		{jobRenderer{}, "NAME,STATUS,COMPLETIONS,DURATION,AGE", "CONTAINERS,IMAGES,SELECTOR"},
		{cronJobRenderer{}, "NAME,SCHEDULE,TIMEZONE,SUSPEND,ACTIVE,LAST SCHEDULE,AGE", "CONTAINERS,IMAGES,SELECTOR"},
		{serviceRenderer{}, "NAME,TYPE,CLUSTER-IP,EXTERNAL-IP,PORT(S),AGE", "SELECTOR"},
		{ingressRenderer{}, "NAME,CLASS,HOSTS,ADDRESS,PORTS,AGE", ""},
		{endpointsRenderer{}, "NAME,ENDPOINTS,AGE", ""},
		{networkPolicyRenderer{}, "NAME,POD-SELECTOR,AGE", ""},
		{configMapRenderer{}, "NAME,DATA,AGE", ""},
		{secretRenderer{}, "NAME,TYPE,DATA,AGE", ""},
		{serviceAccountRenderer{}, "NAME,SECRETS,AGE", ""},
		{pvcRenderer{}, "NAME,STATUS,VOLUME,CAPACITY,ACCESS MODES,STORAGECLASS,VOLUMEATTRIBUTESCLASS,AGE", "VOLUMEMODE"},
		{pvRenderer{}, "NAME,CAPACITY,ACCESS MODES,RECLAIM POLICY,STATUS,CLAIM,STORAGECLASS,VOLUMEATTRIBUTESCLASS,REASON,AGE", "VOLUMEMODE"},
		{storageClassRenderer{}, "NAME,PROVISIONER,RECLAIMPOLICY,VOLUMEBINDINGMODE,ALLOWVOLUMEEXPANSION,AGE", ""},
		{nodeRenderer{}, "NAME,STATUS,ROLES,AGE,VERSION", "INTERNAL-IP,EXTERNAL-IP,OS-IMAGE,KERNEL-VERSION,CONTAINER-RUNTIME"},
		{namespaceRenderer{}, "NAME,STATUS,AGE", ""},
		{eventRenderer{}, "LAST SEEN,TYPE,REASON,OBJECT,MESSAGE", "SUBOBJECT,SOURCE,FIRST SEEN,COUNT,NAME"},
		{roleRenderer{}, "NAME,CREATED AT", ""},
		{bindingRenderer{}, "NAME,ROLE,AGE", "USERS,GROUPS,SERVICEACCOUNTS"},
	}
	for _, tc := range cases {
		if got := titles(tc.r, false); got != tc.std {
			t.Errorf("%T columns = %s, want %s", tc.r, got, tc.std)
		}
		if got := titles(tc.r, true); got != tc.wides {
			t.Errorf("%T wide columns = %s, want %s", tc.r, got, tc.wides)
		}
	}
}

// TestRenderersAcceptUnstructured converts every typed fixture to
// unstructured (dynamic informers, plugins) and expects the same cells.
func TestRenderersAcceptUnstructured(t *testing.T) {
	reg := NewRegistry()
	for _, f := range allFixtures(t) {
		if _, isU := f.Obj.(*unstructured.Unstructured); isU {
			continue
		}
		m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(f.Obj)
		if err != nil {
			t.Fatal(err)
		}
		u := &unstructured.Unstructured{Object: m}
		u.SetGroupVersionKind(f.GVK)
		r := reg.For(f.Kind)
		typed, dyn := r.Row(f.Obj, testNow), r.Row(u, testNow)
		if len(typed.Cells) != len(dyn.Cells) || typed.Health != dyn.Health {
			t.Errorf("%s/%s: typed and unstructured rows differ", f.Kind.ID(), f.Name)
			continue
		}
		for i := range typed.Cells {
			if typed.Cells[i] != dyn.Cells[i] {
				t.Errorf("%s/%s: cell %d %+v != %+v", f.Kind.ID(), f.Name, i, typed.Cells[i], dyn.Cells[i])
			}
		}
	}
}

func TestEventHealthAndAttrs(t *testing.T) {
	ev := &corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Name: "e", Namespace: "ns", CreationTimestamp: mt("2026-12-06T11:00:00Z")},
		Type:           corev1.EventTypeWarning,
		Reason:         "Unhealthy",
		InvolvedObject: corev1.ObjectReference{Kind: "Pod"},
	}
	r := eventRenderer{}
	c := cellsByID(r.Columns(), r.Row(ev, testNow))
	if c["object"].Text != "pod" {
		t.Errorf("object without name = %q", c["object"].Text)
	}
	if c["last-seen"].Text != "<unknown>" || c["first-seen"].Text != "<unknown>" || c["count"].Text != "1" {
		t.Errorf("timestamps/count fallback: %+v", c)
	}
	if c["type"].Health != HealthWarn {
		t.Errorf("Warning type must be Warn")
	}
}

func TestNodeRolesAndPressure(t *testing.T) {
	n := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "n", Labels: map[string]string{
			"node-role.kubernetes.io/worker": "", "node-role.kubernetes.io/": "", "kubernetes.io/role": "worker",
		}},
		Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{
			{Type: corev1.NodeReady, Status: corev1.ConditionTrue},
			{Type: corev1.NodeDiskPressure, Status: corev1.ConditionTrue},
		}},
	}
	if got := nodeRoles(n); got != "worker" {
		t.Errorf("roles = %q", got)
	}
	if s, h := nodeStatus(n); s != "Ready" || h != HealthWarn {
		t.Errorf("status = %q %v", s, h)
	}
}
