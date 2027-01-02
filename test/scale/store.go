package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
)

type object interface {
	runtime.Object
	metav1.Object
}

type kind struct {
	gv             schema.GroupVersion
	name, resource string
	short          []string
	cluster        bool // not in a namespace
	typed          bool // known to client-go: served in protobuf too
	unwatched      bool
	objects        []object
}

func (k *kind) empty() object {
	if k.typed {
		if o, err := scheme.Scheme.New(k.gv.WithKind(k.name)); err == nil {
			o.GetObjectKind().SetGroupVersionKind(k.gv.WithKind(k.name))
			return o.(object)
		}
	}
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(k.gv.WithKind(k.name))
	return u
}

type store struct {
	mu       sync.RWMutex
	version  int
	kinds    map[string]*kind // by "group/version/resource"
	order    []*kind
	watchers map[chan object]*kind
	pods     *kind
	sample   []*corev1.Pod // the pods of the alerts of Falco
}

func (s *store) add(gv, name, plural string, objs ...object) *kind {
	g, _ := schema.ParseGroupVersion(gv)
	k := &kind{gv: g, name: name, resource: plural, objects: objs, typed: scheme.Scheme.Recognizes(g.WithKind(name))}
	for _, o := range objs {
		s.version++
		o.SetUID(types.UID(fmt.Sprintf("00000000-0000-4000-8000-%012d", s.version)))
		o.SetResourceVersion(strconv.Itoa(s.version))
		o.GetObjectKind().SetGroupVersionKind(g.WithKind(name))
	}
	s.kinds[gv+"/"+plural] = k
	s.order = append(s.order, k)
	return k
}

func (s *store) groups() metav1.APIGroupList {
	out := metav1.APIGroupList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "APIGroupList"}}
	seen := map[string]bool{"": true}
	for _, k := range s.order {
		if !seen[k.gv.Group] {
			seen[k.gv.Group] = true
			v := metav1.GroupVersionForDiscovery{GroupVersion: k.gv.String(), Version: k.gv.Version}
			out.Groups = append(out.Groups, metav1.APIGroup{Name: k.gv.Group, Versions: []metav1.GroupVersionForDiscovery{v}, PreferredVersion: v})
		}
	}
	return out
}

func (s *store) resources(gv string) metav1.APIResourceList {
	out := metav1.APIResourceList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "APIResourceList"}, GroupVersion: gv}
	for _, k := range s.order {
		if k.gv.String() != gv {
			continue
		}
		verbs := metav1.Verbs{"get", "list", "watch", "create", "update", "patch", "delete"}
		if k.unwatched {
			verbs = verbs[:2]
		}
		out.APIResources = append(out.APIResources, metav1.APIResource{
			Name: k.resource, SingularName: strings.ToLower(k.name), Kind: k.name, Namespaced: !k.cluster, ShortNames: k.short, Verbs: verbs,
		})
		if k.resource == "pods" && gv == "v1" {
			out.APIResources = append(out.APIResources, metav1.APIResource{Name: "pods/log", Kind: "Pod", Namespaced: true, Verbs: verbs[:1]})
		}
	}
	return out
}

func (s *store) subscribe(k *kind) (<-chan object, []object, int, func()) {
	ch := make(chan object, 1024)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.watchers[ch] = k
	return ch, slices.Clone(k.objects), s.version, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.watchers, ch)
	}
}

// churn changes n pods a second.
func (s *store) churn(ctx context.Context, n int) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		s.mu.Lock()
		for range n {
			i := rand.IntN(len(s.pods.objects)) //nolint:gosec // no secret here
			p := s.pods.objects[i].(*corev1.Pod).DeepCopy()
			s.version++
			p.ResourceVersion = strconv.Itoa(s.version)
			p.Status.ContainerStatuses[0].RestartCount++
			s.pods.objects[i] = p
			for ch, k := range s.watchers {
				if k != s.pods {
					continue
				}
				select {
				case ch <- p:
				default: // too slow: it misses one
				}
			}
		}
		s.mu.Unlock()
	}
}

func fieldsOf(o object) fields.Set {
	f := fields.Set{"metadata.name": o.GetName(), "metadata.namespace": o.GetNamespace()}
	switch o := o.(type) {
	case *corev1.Pod:
		f["spec.nodeName"], f["status.phase"] = o.Spec.NodeName, string(o.Status.Phase)
	case *corev1.Secret:
		f["type"] = string(o.Type)
	case *corev1.Event:
		f["involvedObject.name"], f["involvedObject.namespace"] = o.InvolvedObject.Name, o.InvolvedObject.Namespace
		f["involvedObject.kind"], f["involvedObject.uid"], f["type"] = o.InvolvedObject.Kind, string(o.InvolvedObject.UID), o.Type
	}
	return f
}

const (
	perWorkload  = 5 // pods of a Deployment
	podsPerNode  = 50
	namespaces   = 50
	customPerApp = 5 // one custom resource of each kind for so many Deployments
)

func ns(i int) string { return fmt.Sprintf("team-%02d", i%namespaces) }

func at(ago time.Duration) metav1.Time { return metav1.NewTime(time.Now().Add(-ago)) }

// meta0 looks like what Helm, a controller and kubectl leave on an object.
func meta0(namespace, name string, ls map[string]string) metav1.ObjectMeta {
	return metav1.ObjectMeta{
		Namespace: namespace, Name: name, Labels: ls, CreationTimestamp: at(time.Duration(len(name)*97%700) * time.Hour),
		Annotations: map[string]string{"checksum/config": strings.Repeat("9f", 32), "prometheus.io/scrape": "true", "prometheus.io/port": "8080"},
		ManagedFields: []metav1.ManagedFieldsEntry{
			{Manager: "kube-controller-manager", Operation: "Update", APIVersion: "v1", FieldsType: "FieldsV1", FieldsV1: metav1.NewFieldsV1(`{"f:metadata":{"f:labels":{` + strings.Repeat(`"f:app.kubernetes.io/name":{},`, 30) + `".":{}}}}`)},
		},
	}
}

func container(name, image string, i int) corev1.Container {
	no := false
	c := corev1.Container{
		Name: name, Image: image, Ports: []corev1.ContainerPort{{Name: "http", ContainerPort: 8080, Protocol: corev1.ProtocolTCP}},
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{"cpu": *resource.NewMilliQuantity(int64(50+i%5*100), resource.DecimalSI), "memory": *resource.NewQuantity(int64(64+i%4*64)<<20, resource.BinarySI)},
			Limits:   corev1.ResourceList{"memory": *resource.NewQuantity(int64(256+i%4*64)<<20, resource.BinarySI)},
		},
		ReadinessProbe:  &corev1.Probe{PeriodSeconds: 10, ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/healthz"}}},
		SecurityContext: &corev1.SecurityContext{AllowPrivilegeEscalation: &no, Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}},
		VolumeMounts:    []corev1.VolumeMount{{Name: "config", MountPath: "/etc/app"}, {Name: "kube-api-access", MountPath: "/var/run/secrets/kubernetes.io/serviceaccount", ReadOnly: true}},
	}
	for e := range 10 {
		c.Env = append(c.Env, corev1.EnvVar{Name: fmt.Sprintf("SETTING_%d", e), Value: "https://service.example.com/some/path"})
	}
	return c
}

func podSpec(i int) corev1.PodSpec {
	return corev1.PodSpec{
		ServiceAccountName: "default",
		Containers:         []corev1.Container{container("app", fmt.Sprintf("registry.example.com/team/app-%d:1.%d", i%300, i%9), i), container("proxy", "registry.example.com/mesh/proxy:2.4", 1)},
		Volumes: []corev1.Volume{
			{Name: "config", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "config"}}}},
			{Name: "kube-api-access", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		},
	}
}

func digest(i int) string { return fmt.Sprintf("sha256:%064x", i+1) }

func pod(namespace, name string, i, nodes int, ls map[string]string, spec corev1.PodSpec, owner metav1.OwnerReference) *corev1.Pod {
	m := meta0(namespace, name, ls)
	m.OwnerReferences = []metav1.OwnerReference{owner}
	spec = *spec.DeepCopy()
	spec.NodeName = fmt.Sprintf("node-%03d", i%nodes)
	token := fmt.Sprintf("kube-api-access-%05x", i) // each pod has its own
	spec.Volumes[1].Name = token
	for c := range spec.Containers {
		spec.Containers[c].VolumeMounts[1].Name = token
	}
	p := &corev1.Pod{ObjectMeta: m, Spec: spec, Status: corev1.PodStatus{
		Phase: corev1.PodRunning, PodIP: fmt.Sprintf("10.%d.%d.%d", i>>16&255, i>>8&255, i&255), HostIP: "192.168.0.1", QOSClass: corev1.PodQOSBurstable,
	}}
	started := m.CreationTimestamp
	p.Status.StartTime = &started
	for _, t := range []corev1.PodConditionType{corev1.PodScheduled, corev1.PodInitialized, corev1.ContainersReady, corev1.PodReady} {
		p.Status.Conditions = append(p.Status.Conditions, corev1.PodCondition{Type: t, Status: corev1.ConditionTrue, LastTransitionTime: started})
	}
	for j, c := range spec.Containers {
		image, _, _ := strings.Cut(c.Image, ":")
		p.Status.ContainerStatuses = append(p.Status.ContainerStatuses, corev1.ContainerStatus{
			Name: c.Name, Ready: true, Image: c.Image, ImageID: image + "@" + digest(i%300*(1-j)), ContainerID: "containerd://" + strings.Repeat("ab", 32),
			State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: started}},
		})
	}
	if i%200 == 7 { // a few that fail
		p.Status.ContainerStatuses[0].Ready = false
		p.Status.ContainerStatuses[0].RestartCount = 40
		p.Status.ContainerStatuses[0].State = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}
		p.Status.Conditions[2].Status, p.Status.Conditions[3].Status = corev1.ConditionFalse, corev1.ConditionFalse
	}
	return p
}

func newStore(pods int) *store {
	s := &store{kinds: map[string]*kind{}, watchers: map[chan object]*kind{}}
	nodes := max(1, pods/podsPerNode)
	apps := max(1, (pods-nodes)/perWorkload)
	yes := true

	var nsObjs, nodeObjs, nodeMetrics, accounts []object
	for i := range namespaces {
		nsObjs = append(nsObjs, &corev1.Namespace{ObjectMeta: meta0("", ns(i), map[string]string{"kubernetes.io/metadata.name": ns(i)}), Status: corev1.NamespaceStatus{Phase: corev1.NamespaceActive}})
		accounts = append(accounts, &corev1.ServiceAccount{ObjectMeta: meta0(ns(i), "default", nil)})
	}
	nsObjs = append(nsObjs, &corev1.Namespace{ObjectMeta: meta0("", "falco", nil), Status: corev1.NamespaceStatus{Phase: corev1.NamespaceActive}})
	capacity := corev1.ResourceList{"cpu": resource.MustParse("32"), "memory": resource.MustParse("128Gi"), "pods": resource.MustParse("110")}
	for i := range nodes {
		name := fmt.Sprintf("node-%03d", i)
		nodeObjs = append(nodeObjs, &corev1.Node{ObjectMeta: meta0("", name, map[string]string{"kubernetes.io/hostname": name}), Status: corev1.NodeStatus{
			Capacity: capacity, Allocatable: capacity, Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
			NodeInfo: corev1.NodeSystemInfo{KubeletVersion: "v1.36.1", OSImage: "Debian GNU/Linux 13", ContainerRuntimeVersion: "containerd://2.2.0"},
		}})
		nodeMetrics = append(nodeMetrics, metrics("NodeMetrics", "", name, nil, 9000+i, 40000+i))
	}
	s.add("v1", "Namespace", "namespaces", nsObjs...).cluster = true
	s.add("v1", "Node", "nodes", nodeObjs...).cluster = true
	s.add("v1", "ServiceAccount", "serviceaccounts", accounts...)

	var deploys, sets, podObjs, podMetrics, services, configs, secrets, events []object
	replicas := int32(perWorkload)
	for a := range apps {
		name, space := fmt.Sprintf("app-%04d", a), ns(a)
		ls := map[string]string{"app.kubernetes.io/name": name, "app.kubernetes.io/instance": name, "app.kubernetes.io/managed-by": "Helm"}
		tpl := corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: ls}, Spec: podSpec(a)}
		sel := &metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/name": name}}
		deploys = append(deploys, &appsv1.Deployment{ObjectMeta: meta0(space, name, ls), Spec: appsv1.DeploymentSpec{Replicas: &replicas, Selector: sel, Template: tpl},
			Status: appsv1.DeploymentStatus{Replicas: replicas, ReadyReplicas: replicas, AvailableReplicas: replicas, UpdatedReplicas: replicas}})
		for rev, hash := range []string{"6d4b75cb6d", "7c9f8b5d4f"} { // the old one and the current one
			m, n := meta0(space, name+"-"+hash, ls), replicas*int32(rev)
			m.OwnerReferences = []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "Deployment", Name: name, Controller: &yes}}
			sets = append(sets, &appsv1.ReplicaSet{ObjectMeta: m, Spec: appsv1.ReplicaSetSpec{Replicas: &n, Selector: sel, Template: tpl}, Status: appsv1.ReplicaSetStatus{Replicas: n, ReadyReplicas: n}})
		}
		for p := range perWorkload {
			i := a*perWorkload + p
			pl := map[string]string{"pod-template-hash": "7c9f8b5d4f"}
			for k, v := range ls {
				pl[k] = v
			}
			po := pod(space, fmt.Sprintf("%s-7c9f8b5d4f-%05d", name, i), i, nodes, pl, tpl.Spec, metav1.OwnerReference{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: name + "-7c9f8b5d4f", Controller: &yes})
			podObjs = append(podObjs, po)
			podMetrics = append(podMetrics, metrics("PodMetrics", space, po.Name, po.Spec.Containers, 5+i%90, 40+i%100))
			if i%4 == 0 {
				events = append(events, &corev1.Event{ObjectMeta: meta0(space, po.Name+".17f", nil), Type: "Normal", Reason: "Pulled", Message: "Container image already present on machine", Count: 3, LastTimestamp: at(time.Hour),
					InvolvedObject: corev1.ObjectReference{Kind: "Pod", APIVersion: "v1", Namespace: space, Name: po.Name}})
			}
		}
		services = append(services, &corev1.Service{ObjectMeta: meta0(space, name, ls), Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeClusterIP, ClusterIP: "10.96.0.1", Selector: sel.MatchLabels, Ports: []corev1.ServicePort{{Port: 80}}}})
		configs = append(configs, &corev1.ConfigMap{ObjectMeta: meta0(space, name, ls), Data: map[string]string{"app.yaml": strings.Repeat("key: value\n", 100)}})
		secrets = append(secrets, &corev1.Secret{ObjectMeta: meta0(space, name, ls), Type: corev1.SecretTypeOpaque, Data: map[string][]byte{"token": bytes.Repeat([]byte("x"), 200)}})
		if a%customPerApp == 0 {
			secrets = append(secrets, helmRelease(space, name))
		}
	}
	s.version++
	for i := range nodes {
		ls := map[string]string{"app.kubernetes.io/name": "falco"}
		po := pod("falco", fmt.Sprintf("falco-%05d", i), i, nodes, ls, podSpec(0), metav1.OwnerReference{APIVersion: "apps/v1", Kind: "DaemonSet", Name: "falco", Controller: &yes})
		podObjs = append(podObjs, po)
		podMetrics = append(podMetrics, metrics("PodMetrics", "falco", po.Name, po.Spec.Containers, 20, 90))
	}
	for i := 0; i < len(podObjs); i += max(1, len(podObjs)/50) {
		s.sample = append(s.sample, podObjs[i].(*corev1.Pod))
	}
	s.pods = s.add("v1", "Pod", "pods", podObjs...)
	s.pods.short = []string{"po"}
	s.add("v1", "Service", "services", services...).short = []string{"svc"}
	s.add("v1", "ConfigMap", "configmaps", configs...).short = []string{"cm"}
	s.add("v1", "Secret", "secrets", secrets...)
	s.add("v1", "Event", "events", events...)
	s.add("v1", "PersistentVolumeClaim", "persistentvolumeclaims")
	s.add("v1", "PersistentVolume", "persistentvolumes").cluster = true
	s.add("apps/v1", "Deployment", "deployments", deploys...).short = []string{"deploy"}
	s.add("apps/v1", "ReplicaSet", "replicasets", sets...).short = []string{"rs"}
	s.add("apps/v1", "StatefulSet", "statefulsets").short = []string{"sts"}
	s.add("apps/v1", "DaemonSet", "daemonsets", &appsv1.DaemonSet{ObjectMeta: meta0("falco", "falco", nil)}).short = []string{"ds"}
	s.add("batch/v1", "Job", "jobs")
	s.add("batch/v1", "CronJob", "cronjobs")
	s.add("networking.k8s.io/v1", "Ingress", "ingresses")
	s.add("networking.k8s.io/v1", "NetworkPolicy", "networkpolicies")
	s.add("discovery.k8s.io/v1", "EndpointSlice", "endpointslices")
	s.add("rbac.authorization.k8s.io/v1", "Role", "roles")
	s.add("rbac.authorization.k8s.io/v1", "RoleBinding", "rolebindings")
	s.add("rbac.authorization.k8s.io/v1", "ClusterRole", "clusterroles").cluster = true
	s.add("rbac.authorization.k8s.io/v1", "ClusterRoleBinding", "clusterrolebindings").cluster = true
	s.custom(apps / customPerApp)
	for _, k := range []*kind{s.add("metrics.k8s.io/v1beta1", "PodMetrics", "pods", podMetrics...), s.add("metrics.k8s.io/v1beta1", "NodeMetrics", "nodes", nodeMetrics...)} {
		k.unwatched, k.cluster = true, k.name == "NodeMetrics"
	}
	s.adopt()
	return s
}

// adopt completes the owner references with the UIDs, known once every
// object was added.
func (s *store) adopt() {
	uids := map[string]types.UID{}
	for _, k := range s.order {
		for _, o := range k.objects {
			uids[k.name+"/"+o.GetNamespace()+"/"+o.GetName()] = o.GetUID()
		}
	}
	for _, k := range s.order {
		for _, o := range k.objects {
			refs := o.GetOwnerReferences()
			for i := range refs {
				refs[i].UID = uids[refs[i].Kind+"/"+o.GetNamespace()+"/"+refs[i].Name]
			}
			if len(refs) > 0 {
				o.SetOwnerReferences(refs)
			}
		}
	}
}

func metrics(kind, namespace, name string, cs []corev1.Container, cpu, mem int) object {
	usage := map[string]any{"cpu": fmt.Sprintf("%dm", cpu), "memory": fmt.Sprintf("%dMi", mem)}
	m := map[string]any{"name": name}
	if namespace != "" {
		m["namespace"] = namespace
	}
	o := map[string]any{"metadata": m, "timestamp": time.Now().UTC().Format(time.RFC3339), "window": "15s"}
	if kind == "NodeMetrics" {
		o["usage"] = usage
	} else {
		var list []any
		for _, c := range cs {
			list = append(list, map[string]any{"name": c.Name, "usage": usage})
		}
		o["containers"] = list
	}
	return &unstructured.Unstructured{Object: o}
}

// custom adds n objects of each of the operators the official plugins know.
func (s *store) custom(n int) {
	soon := time.Now().Add(40 * 24 * time.Hour).UTC().Format(time.RFC3339)
	ready := []any{map[string]any{"type": "Ready", "status": "True", "reason": "Ready", "message": "ok", "lastTransitionTime": at(time.Hour).UTC().Format(time.RFC3339)}}
	var crds []object
	for _, c := range []struct {
		gv, kind, plural string
		n                int
		spec, status     map[string]any
	}{
		{"cert-manager.io/v1", "Certificate", "certificates", n, map[string]any{"secretName": "tls", "dnsNames": []any{"app.example.com"}, "issuerRef": map[string]any{"name": "ca", "kind": "ClusterIssuer"}}, map[string]any{"conditions": ready, "notAfter": soon, "renewalTime": soon}},
		{"argoproj.io/v1alpha1", "Application", "applications", n, map[string]any{"project": "default", "destination": map[string]any{"namespace": "x", "server": "https://kubernetes.default.svc"}, "source": map[string]any{"repoURL": "https://git.example.com/apps.git", "path": "app", "targetRevision": "main"}}, map[string]any{"sync": map[string]any{"status": "Synced", "revision": strings.Repeat("ab", 20)}, "health": map[string]any{"status": "Healthy"}}},
		{"external-secrets.io/v1", "ExternalSecret", "externalsecrets", n, map[string]any{"refreshInterval": "1h", "secretStoreRef": map[string]any{"name": "vault", "kind": "ClusterSecretStore"}, "target": map[string]any{"name": "app"}}, map[string]any{"conditions": ready, "refreshTime": at(time.Minute).UTC().Format(time.RFC3339)}},
		{"postgresql.cnpg.io/v1", "Cluster", "clusters", n / 20, map[string]any{"instances": int64(3)}, map[string]any{"currentPrimary": "db-1", "targetPrimary": "db-1", "instances": int64(3), "readyInstances": int64(3), "phase": "Cluster in healthy state"}},
	} {
		var objs []object
		for i := range c.n {
			o := &unstructured.Unstructured{Object: map[string]any{"spec": runtime.DeepCopyJSON(c.spec), "status": runtime.DeepCopyJSON(c.status)}}
			o.SetNamespace(ns(i * customPerApp))
			o.SetName(fmt.Sprintf("app-%04d", i*customPerApp))
			o.SetCreationTimestamp(at(100 * time.Hour))
			objs = append(objs, o)
		}
		s.add(c.gv, c.kind, c.plural, objs...)
		group, v, _ := strings.Cut(c.gv, "/")
		crd := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{
			"group": group, "scope": "Namespaced", "names": map[string]any{"kind": c.kind, "plural": c.plural, "singular": strings.ToLower(c.kind), "listKind": c.kind + "List"},
			"versions": []any{map[string]any{"name": v, "served": true, "storage": true, "additionalPrinterColumns": []any{map[string]any{"name": "Age", "type": "date", "jsonPath": ".metadata.creationTimestamp"}}}},
		}}}
		crd.SetName(c.plural + "." + group)
		crds = append(crds, crd)
	}
	s.add("apiextensions.k8s.io/v1", "CustomResourceDefinition", "customresourcedefinitions", crds...).cluster = true
}

// helmRelease is a release as Helm stores it.
func helmRelease(namespace, name string) *corev1.Secret {
	data, _ := json.Marshal(map[string]any{
		"name": name, "namespace": namespace, "version": 1, "manifest": strings.Repeat("# a manifest\n", 200),
		"info":  map[string]any{"status": "deployed", "last_deployed": at(50 * time.Hour).Format(time.RFC3339), "description": "Install complete"},
		"chart": map[string]any{"metadata": map[string]any{"name": "app", "version": "1.2.3", "appVersion": "1.0"}},
	})
	var z bytes.Buffer
	w := gzip.NewWriter(&z)
	_, _ = w.Write(data)
	_ = w.Close()
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "sh.helm.release.v1." + name + ".v1", CreationTimestamp: at(50 * time.Hour),
			Labels: map[string]string{"owner": "helm", "name": name, "status": "deployed", "version": "1"}},
		Type: "helm.sh/release.v1", Data: map[string][]byte{"release": []byte(base64.StdEncoding.EncodeToString(z.Bytes()))},
	}
}

// falcoLog is the alerts a Falco pod saw.
func falcoLog(name string, pods []*corev1.Pod) string {
	var b strings.Builder
	for i, p := range pods {
		if (i+len(name)+int(name[len(name)-1]))%10 != 0 {
			continue
		}
		_, _ = fmt.Fprintf(&b, `{"output":"Terminal shell in container","priority":"Warning","rule":"Terminal shell in container","time":%q,"output_fields":{"k8s.ns.name":%q,"k8s.pod.name":%q,"container.name":"app"}}`+"\n",
			time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano), p.Namespace, p.Name)
	}
	return b.String()
}
