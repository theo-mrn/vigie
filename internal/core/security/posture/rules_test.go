package posture

import (
	"errors"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"

	vres "github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/core/security"
)

const absent = security.Severity(-1)

// hardenedPod triggers no rule at all.
func hardenedPod() *corev1.Pod {
	spec, _ := restrictedPod()
	q := corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("64Mi")}
	for _, list := range [][]corev1.Container{spec.InitContainers, spec.Containers} {
		for i := range list {
			c := &list[i]
			c.Image = "registry.example.com/team/app:1.2.3@sha256:0123456789abcdef"
			c.SecurityContext.ReadOnlyRootFilesystem = ptr.To(true)
			c.Resources = corev1.ResourceRequirements{Requests: q, Limits: q}
		}
	}
	spec.Containers[0].LivenessProbe = &corev1.Probe{}
	spec.Containers[0].ReadinessProbe = &corev1.Probe{}
	spec.AutomountServiceAccountToken = ptr.To(false)
	spec.ServiceAccountName = "app"
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "shop", UID: "uid-web"},
		Spec:       *spec,
	}
}

func testOptions() Options {
	return Options{
		AllowedRegistries: []string{"registry.example.com/"},
		NetworkPolicies: NetworkPolicyListerFunc(func(ns string) ([]*networkingv1.NetworkPolicy, error) {
			switch ns {
			case "secured":
				return []*networkingv1.NetworkPolicy{{ObjectMeta: metav1.ObjectMeta{Name: "deny"}}}, nil
			case "unknown":
				return nil, errors.New("not synced")
			}
			return nil, nil
		}),
	}
}

func ruleByID(t *testing.T, opts Options, id string) security.Rule {
	t.Helper()
	for _, r := range DefaultRules(opts) {
		if r.ID() == id {
			return r
		}
	}
	t.Fatalf("rule %s not found", id)
	return nil
}

func findingsOf(rules []security.Rule, k vres.Kind, obj runtime.Object) []security.Finding {
	var out []security.Finding
	for _, r := range rules {
		if r.Applies(k) {
			out = append(out, r.Check(k, obj)...)
		}
	}
	return out
}

func TestHardenedPodIsClean(t *testing.T) {
	p := hardenedPod()
	if fs := findingsOf(DefaultRules(testOptions()), vres.Pods, p); len(fs) != 0 {
		for _, f := range fs {
			t.Errorf("unexpected %s: %s", f.RuleID, f.Detail)
		}
	}
	if l, vs := Level(&p.Spec, &p.ObjectMeta); l != LevelRestricted {
		t.Fatalf("level %v: %v", l, vs)
	}
}

func TestPodRules(t *testing.T) {
	app := func(p *corev1.Pod) *corev1.Container { return &p.Spec.Containers[0] }
	hostPath := func(path string, ro bool) func(p *corev1.Pod) {
		return func(p *corev1.Pod) {
			p.Spec.Volumes = append(p.Spec.Volumes, corev1.Volume{Name: "h", VolumeSource: corev1.VolumeSource{
				HostPath: &corev1.HostPathVolumeSource{Path: path}}})
			app(p).VolumeMounts = append(app(p).VolumeMounts, corev1.VolumeMount{Name: "h", MountPath: "/h", ReadOnly: ro})
		}
	}
	addCaps := func(caps ...corev1.Capability) func(p *corev1.Pod) {
		return func(p *corev1.Pod) { app(p).SecurityContext.Capabilities.Add = caps }
	}
	image := func(img string) func(p *corev1.Pod) { return func(p *corev1.Pod) { app(p).Image = img } }
	none := func(*corev1.Pod) {}

	tests := []struct {
		rule   string
		name   string
		mutate func(p *corev1.Pod)
		want   security.Severity
		opts   *Options
	}{
		{RulePrivileged, "privileged", func(p *corev1.Pod) { app(p).SecurityContext.Privileged = ptr.To(true) }, security.SeverityCritical, nil},
		{RulePrivileged, "privileged init", func(p *corev1.Pod) { p.Spec.InitContainers[0].SecurityContext.Privileged = ptr.To(true) }, security.SeverityCritical, nil},
		{RulePrivileged, "privileged false", func(p *corev1.Pod) { app(p).SecurityContext.Privileged = ptr.To(false) }, absent, nil},
		{RuleHostPID, "hostPID", func(p *corev1.Pod) { p.Spec.HostPID = true }, security.SeverityHigh, nil},
		{RuleHostPID, "clean", none, absent, nil},
		{RuleHostNetwork, "hostNetwork", func(p *corev1.Pod) { p.Spec.HostNetwork = true }, security.SeverityHigh, nil},
		{RuleHostNetwork, "clean", none, absent, nil},
		{RuleHostIPC, "hostIPC", func(p *corev1.Pod) { p.Spec.HostIPC = true }, security.SeverityHigh, nil},
		{RuleHostIPC, "clean", none, absent, nil},
		{RuleHostPath, "root", hostPath("/", true), security.SeverityCritical, nil},
		{RuleHostPath, "docker socket", hostPath("/var/run/docker.sock", false), security.SeverityCritical, nil},
		{RuleHostPath, "containerd dir", hostPath("/run/containerd/containerd.sock", false), security.SeverityCritical, nil},
		{RuleHostPath, "parent of socket", hostPath("/var/run/", true), security.SeverityCritical, nil},
		{RuleHostPath, "etc", hostPath("/etc", true), security.SeverityHigh, nil},
		{RuleHostPath, "under etc", hostPath("/etc/kubernetes/pki", true), security.SeverityHigh, nil},
		{RuleHostPath, "proc", hostPath("/proc", true), security.SeverityHigh, nil},
		{RuleHostPath, "root home", hostPath("/root", true), security.SeverityHigh, nil},
		{RuleHostPath, "kubelet", hostPath("/var/lib/kubelet/pods", false), security.SeverityHigh, nil},
		{RuleHostPath, "var/log", hostPath("/var/log", false), security.SeverityMedium, nil},
		{RuleHostPath, "data dir", hostPath("/data/app", false), security.SeverityMedium, nil},
		{RuleHostPath, "etcetera is not etc", hostPath("/etcetera", false), security.SeverityMedium, nil},
		{RuleHostPath, "none", none, absent, nil},
		{RuleDangerousCaps, "SYS_ADMIN", addCaps("SYS_ADMIN"), security.SeverityCritical, nil},
		{RuleDangerousCaps, "CAP_ prefix and case", addCaps("cap_sys_module"), security.SeverityCritical, nil},
		{RuleDangerousCaps, "ALL", addCaps("ALL"), security.SeverityCritical, nil},
		{RuleDangerousCaps, "NET_ADMIN", addCaps("NET_ADMIN"), security.SeverityHigh, nil},
		{RuleDangerousCaps, "SYS_PTRACE", addCaps("SYS_PTRACE"), security.SeverityHigh, nil},
		{RuleDangerousCaps, "DAC_READ_SEARCH", addCaps("DAC_READ_SEARCH"), security.SeverityHigh, nil},
		{RuleDangerousCaps, "NET_RAW", addCaps("NET_RAW"), security.SeverityMedium, nil},
		{RuleDangerousCaps, "NET_BIND_SERVICE", addCaps("NET_BIND_SERVICE"), absent, nil},
		{RuleRunAsRoot, "no runAsNonRoot", func(p *corev1.Pod) { p.Spec.SecurityContext.RunAsNonRoot = nil }, security.SeverityMedium, nil},
		{RuleRunAsRoot, "pod uid 0", func(p *corev1.Pod) { p.Spec.SecurityContext.RunAsUser = ptr.To[int64](0) }, security.SeverityHigh, nil},
		{RuleRunAsRoot, "container uid 0 overrides pod", func(p *corev1.Pod) {
			p.Spec.SecurityContext.RunAsUser = ptr.To[int64](1000)
			app(p).SecurityContext.RunAsUser = ptr.To[int64](0)
		}, security.SeverityHigh, nil},
		{RuleRunAsRoot, "container uid overrides pod 0", func(p *corev1.Pod) {
			p.Spec.SecurityContext.RunAsUser = ptr.To[int64](0)
			app(p).SecurityContext.RunAsUser = ptr.To[int64](1000)
			p.Spec.InitContainers[0].SecurityContext.RunAsUser = ptr.To[int64](1000)
		}, absent, nil},
		{RuleRunAsRoot, "container runAsNonRoot false", func(p *corev1.Pod) { app(p).SecurityContext.RunAsNonRoot = ptr.To(false) }, security.SeverityMedium, nil},
		{RuleRunAsRoot, "uid set, no runAsNonRoot", func(p *corev1.Pod) {
			p.Spec.SecurityContext.RunAsNonRoot = nil
			p.Spec.SecurityContext.RunAsUser = ptr.To[int64](1000)
		}, absent, nil},
		{RuleRunAsRoot, "windows", func(p *corev1.Pod) {
			p.Spec.SecurityContext.RunAsNonRoot = nil
			p.Spec.OS = &corev1.PodOS{Name: corev1.Windows}
		}, absent, nil},
		{RulePrivilegeEscalation, "unset", func(p *corev1.Pod) { app(p).SecurityContext.AllowPrivilegeEscalation = nil }, security.SeverityMedium, nil},
		{RulePrivilegeEscalation, "true", func(p *corev1.Pod) { app(p).SecurityContext.AllowPrivilegeEscalation = ptr.To(true) }, security.SeverityMedium, nil},
		{RulePrivilegeEscalation, "no securityContext", func(p *corev1.Pod) { app(p).SecurityContext = nil }, security.SeverityMedium, nil},
		{RulePrivilegeEscalation, "false", none, absent, nil},
		{RuleWritableRootFS, "unset", func(p *corev1.Pod) { app(p).SecurityContext.ReadOnlyRootFilesystem = nil }, security.SeverityLow, nil},
		{RuleWritableRootFS, "false on init", func(p *corev1.Pod) {
			p.Spec.InitContainers[0].SecurityContext.ReadOnlyRootFilesystem = ptr.To(false)
		}, security.SeverityLow, nil},
		{RuleWritableRootFS, "read-only", none, absent, nil},
		{RuleHostPorts, "hostPort", func(p *corev1.Pod) { app(p).Ports = []corev1.ContainerPort{{ContainerPort: 80, HostPort: 80}} }, security.SeverityMedium, nil},
		{RuleHostPorts, "containerPort only", func(p *corev1.Pod) { app(p).Ports = []corev1.ContainerPort{{ContainerPort: 80}} }, absent, nil},
		{RuleSeccomp, "unconfined", func(p *corev1.Pod) {
			app(p).SecurityContext.SeccompProfile = &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeUnconfined}
		}, security.SeverityMedium, nil},
		{RuleSeccomp, "unset", func(p *corev1.Pod) { p.Spec.SecurityContext.SeccompProfile = nil }, security.SeverityLow, nil},
		{RuleSeccomp, "runtime default", none, absent, nil},
		{RuleAppArmor, "unconfined", func(p *corev1.Pod) {
			p.Spec.SecurityContext.AppArmorProfile = &corev1.AppArmorProfile{Type: corev1.AppArmorProfileTypeUnconfined}
		}, security.SeverityMedium, nil},
		{RuleAppArmor, "runtime default", func(p *corev1.Pod) {
			p.Spec.SecurityContext.AppArmorProfile = &corev1.AppArmorProfile{Type: corev1.AppArmorProfileTypeRuntimeDefault}
		}, absent, nil},
		{RuleSELinux, "spc_t", func(p *corev1.Pod) { app(p).SecurityContext.SELinuxOptions = &corev1.SELinuxOptions{Type: "spc_t"} }, security.SeverityMedium, nil},
		{RuleSELinux, "container_t", func(p *corev1.Pod) {
			app(p).SecurityContext.SELinuxOptions = &corev1.SELinuxOptions{Type: "container_t"}
		}, absent, nil},
		{RuleProcMount, "unmasked", func(p *corev1.Pod) { app(p).SecurityContext.ProcMount = ptr.To(corev1.UnmaskedProcMount) }, security.SeverityHigh, nil},
		{RuleProcMount, "default", func(p *corev1.Pod) { app(p).SecurityContext.ProcMount = ptr.To(corev1.DefaultProcMount) }, absent, nil},
		{RuleUnsafeSysctls, "unsafe", func(p *corev1.Pod) {
			p.Spec.SecurityContext.Sysctls = []corev1.Sysctl{{Name: "kernel.sem", Value: "1"}}
		}, security.SeverityMedium, nil},
		{RuleUnsafeSysctls, "safe", func(p *corev1.Pod) {
			p.Spec.SecurityContext.Sysctls = []corev1.Sysctl{{Name: "net.ipv4.tcp_syncookies", Value: "1"}}
		}, absent, nil},
		{RuleHostProcess, "hostProcess", func(p *corev1.Pod) {
			app(p).SecurityContext.WindowsOptions = &corev1.WindowsSecurityContextOptions{HostProcess: ptr.To(true)}
		}, security.SeverityCritical, nil},
		{RuleHostProcess, "clean", none, absent, nil},
		{RuleCapsNotDropped, "no drop", func(p *corev1.Pod) { app(p).SecurityContext.Capabilities = nil }, security.SeverityLow, nil},
		{RuleCapsNotDropped, "drop all lowercase", func(p *corev1.Pod) {
			app(p).SecurityContext.Capabilities.Drop = []corev1.Capability{"all"}
		}, absent, nil},
		{RuleResources, "no limits", func(p *corev1.Pod) { app(p).Resources.Limits = nil }, security.SeverityLow, nil},
		{RuleResources, "no memory request", func(p *corev1.Pod) {
			app(p).Resources.Requests = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}
		}, security.SeverityLow, nil},
		{RuleResources, "init container ignored", func(p *corev1.Pod) { p.Spec.InitContainers[0].Resources = corev1.ResourceRequirements{} }, absent, nil},
		{RuleResources, "sidecar checked", func(p *corev1.Pod) {
			p.Spec.InitContainers[0].Resources = corev1.ResourceRequirements{}
			p.Spec.InitContainers[0].RestartPolicy = ptr.To(corev1.ContainerRestartPolicyAlways)
		}, security.SeverityLow, nil},
		{RuleProbes, "no liveness", func(p *corev1.Pod) { app(p).LivenessProbe = nil }, security.SeverityLow, nil},
		{RuleProbes, "no readiness", func(p *corev1.Pod) { app(p).ReadinessProbe = nil }, security.SeverityLow, nil},
		{RuleProbes, "batch pod (restartPolicy Never)", func(p *corev1.Pod) {
			app(p).LivenessProbe, app(p).ReadinessProbe = nil, nil
			p.Spec.RestartPolicy = corev1.RestartPolicyNever
		}, absent, nil},
		{RuleProbes, "pod owned by a Job", func(p *corev1.Pod) {
			app(p).LivenessProbe, app(p).ReadinessProbe = nil, nil
			p.OwnerReferences = []metav1.OwnerReference{{Kind: "Job", Name: "j"}}
		}, absent, nil},
		{RuleAutomountToken, "unset", func(p *corev1.Pod) { p.Spec.AutomountServiceAccountToken = nil }, security.SeverityLow, nil},
		{RuleAutomountToken, "true", func(p *corev1.Pod) { p.Spec.AutomountServiceAccountToken = ptr.To(true) }, security.SeverityLow, nil},
		{RuleAutomountToken, "disabled on the ServiceAccount", func(p *corev1.Pod) { p.Spec.AutomountServiceAccountToken = nil }, absent,
			&Options{ServiceAccounts: ServiceAccountGetterFunc(func(ns, name string) (*corev1.ServiceAccount, error) {
				return &corev1.ServiceAccount{AutomountServiceAccountToken: ptr.To(false)}, nil
			})}},
		{RuleAutomountToken, "pod overrides the ServiceAccount", func(p *corev1.Pod) { p.Spec.AutomountServiceAccountToken = ptr.To(true) },
			security.SeverityLow, &Options{ServiceAccounts: ServiceAccountGetterFunc(func(ns, name string) (*corev1.ServiceAccount, error) {
				return &corev1.ServiceAccount{AutomountServiceAccountToken: ptr.To(false)}, nil
			})}},
		{RuleAutomountToken, "disabled", none, absent, nil},
		{RuleSecretEnv, "secretKeyRef", func(p *corev1.Pod) {
			app(p).Env = []corev1.EnvVar{{Name: "DB_PASSWORD", ValueFrom: &corev1.EnvVarSource{
				SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "db"}, Key: "pw"}}}}
		}, security.SeverityLow, nil},
		{RuleSecretEnv, "envFrom secret", func(p *corev1.Pod) {
			app(p).EnvFrom = []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "db"}}}}
		}, security.SeverityLow, nil},
		{RuleSecretEnv, "configMap env", func(p *corev1.Pod) {
			app(p).Env = []corev1.EnvVar{{Name: "X", ValueFrom: &corev1.EnvVarSource{
				ConfigMapKeyRef: &corev1.ConfigMapKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "c"}, Key: "k"}}}}
		}, absent, nil},
		{RuleDefaultSA, "default, token mounted", func(p *corev1.Pod) {
			p.Spec.ServiceAccountName, p.Spec.AutomountServiceAccountToken = "", nil
		}, security.SeverityLow, nil},
		{RuleDefaultSA, "default, no token", func(p *corev1.Pod) { p.Spec.ServiceAccountName = "default" }, security.SeverityInfo, nil},
		{RuleDefaultSA, "dedicated", none, absent, nil},
		{RuleMutableTag, "latest", image("nginx:latest"), security.SeverityMedium, nil},
		{RuleMutableTag, "no tag", image("registry.example.com/team/app"), security.SeverityMedium, nil},
		{RuleMutableTag, "registry with port, no tag", image("localhost:5000/app"), security.SeverityMedium, nil},
		{RuleMutableTag, "latest pinned by digest", image("nginx:latest@sha256:abc"), absent, nil},
		{RuleMutableTag, "versioned", image("nginx:1.27"), absent, nil},
		{RuleNoDigest, "tag only", image("nginx:1.27"), security.SeverityLow, nil},
		{RuleNoDigest, "latest is IMG-001 only", image("nginx:latest"), absent, nil},
		{RuleNoDigest, "digest", none, absent, nil},
		{RuleRegistry, "docker hub", image("nginx:1.27@sha256:abc"), security.SeverityHigh, nil},
		{RuleRegistry, "lookalike registry", image("registry.example.com.evil.io/app:1@sha256:abc"), security.SeverityHigh, nil},
		{RuleRegistry, "allowed", none, absent, nil},
		{RuleRegistry, "allowed docker library", image("nginx:1.27"), absent, &Options{AllowedRegistries: []string{"docker.io/library"}}},
		{RuleRegistry, "allowed org prefix", image("ghcr.io/acme/app:1"), absent, &Options{AllowedRegistries: []string{"ghcr.io/acme"}}},
		{RuleRegistry, "org prefix boundary", image("ghcr.io/acmecorp/app:1"), security.SeverityHigh, &Options{AllowedRegistries: []string{"ghcr.io/acme"}}},
		{RulePSSBaseline, "privileged", func(p *corev1.Pod) { p.Spec.HostNetwork = true }, security.SeverityHigh, nil},
		{RulePSSBaseline, "baseline", func(p *corev1.Pod) { app(p).SecurityContext.Capabilities = nil }, absent, nil},
		{RulePSSRestricted, "baseline", func(p *corev1.Pod) { app(p).SecurityContext.Capabilities = nil }, security.SeverityInfo, nil},
		{RulePSSRestricted, "privileged reports VIG-PSS-001 only", func(p *corev1.Pod) { p.Spec.HostNetwork = true }, absent, nil},
		{RulePSSRestricted, "restricted", none, absent, nil},
	}
	for _, tt := range tests {
		t.Run(tt.rule+"/"+tt.name, func(t *testing.T) {
			opts := testOptions()
			if tt.opts != nil {
				opts.ServiceAccounts = tt.opts.ServiceAccounts
				opts.AllowedRegistries = append(opts.AllowedRegistries, tt.opts.AllowedRegistries...)
			}
			r := ruleByID(t, opts, tt.rule)
			p := hardenedPod()
			tt.mutate(p)
			fs := r.Check(vres.Pods, p)
			if tt.want == absent {
				if len(fs) != 0 {
					t.Fatalf("unexpected finding: %+v", fs)
				}
				return
			}
			if len(fs) != 1 {
				t.Fatalf("findings = %d, want 1", len(fs))
			}
			f := fs[0]
			if f.Severity != tt.want {
				t.Errorf("severity = %v, want %v (%s)", f.Severity, tt.want, f.Detail)
			}
			if f.RuleID != tt.rule || f.Source != security.SourcePosture || f.Title == "" || f.Detail == "" || f.Fix == "" {
				t.Errorf("incomplete finding %+v", f)
			}
			if f.Target != (vres.Ref{Kind: "pods", Namespace: "shop", Name: "web", UID: "uid-web"}) {
				t.Errorf("target = %+v", f.Target)
			}
		})
	}
}

func TestWorkloadTemplatesAndFixPaths(t *testing.T) {
	risky := hardenedPod()
	risky.Spec.Containers[0].SecurityContext.Privileged = ptr.To(true)
	tmpl := corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "x"}}, Spec: risky.Spec}
	meta := metav1.ObjectMeta{Name: "x", Namespace: "shop", UID: "u"}
	tests := []struct {
		kind  vres.Kind
		obj   runtime.Object
		path  string
		batch bool
	}{
		{vres.Deployments, &appsv1.Deployment{ObjectMeta: meta, Spec: appsv1.DeploymentSpec{Template: tmpl}}, "spec:\n  template:\n    spec:\n      containers:", false},
		{vres.StatefulSets, &appsv1.StatefulSet{ObjectMeta: meta, Spec: appsv1.StatefulSetSpec{Template: tmpl}}, "    spec:\n      containers:", false},
		{vres.DaemonSets, &appsv1.DaemonSet{ObjectMeta: meta, Spec: appsv1.DaemonSetSpec{Template: tmpl}}, "    spec:\n      containers:", false},
		{vres.ReplicaSets, &appsv1.ReplicaSet{ObjectMeta: meta, Spec: appsv1.ReplicaSetSpec{Template: tmpl}}, "    spec:\n      containers:", false},
		{vres.Jobs, &batchv1.Job{ObjectMeta: meta, Spec: batchv1.JobSpec{Template: tmpl}}, "    spec:\n      containers:", true},
		{vres.CronJobs, &batchv1.CronJob{ObjectMeta: meta, Spec: batchv1.CronJobSpec{JobTemplate: batchv1.JobTemplateSpec{
			Spec: batchv1.JobSpec{Template: tmpl}}}}, "spec:\n  jobTemplate:\n    spec:\n      template:\n        spec:\n          containers:", true},
		{vres.Pods, &corev1.Pod{ObjectMeta: meta, Spec: risky.Spec}, "spec:\n  containers:\n    - name: app\n      securityContext:\n        privileged: false", false},
	}
	rule := ruleByID(t, Options{}, RulePrivileged)
	for _, tt := range tests {
		t.Run(tt.kind.ID(), func(t *testing.T) {
			w, ok := WorkloadOf(tt.kind, tt.obj)
			if !ok || w.Batch != tt.batch {
				t.Fatalf("WorkloadOf ok=%v batch=%v", ok, w != nil && w.Batch)
			}
			fs := rule.Check(tt.kind, tt.obj)
			if len(fs) != 1 {
				t.Fatalf("findings = %d", len(fs))
			}
			if fs[0].Target.Kind != tt.kind.ID() || fs[0].Target.Name != "x" {
				t.Errorf("target = %+v", fs[0].Target)
			}
			if !strings.Contains(fs[0].Fix, tt.path) {
				t.Errorf("fix path:\n%s\nwant substring:\n%s", fs[0].Fix, tt.path)
			}
			if l, _, ok := LevelOf(tt.kind, tt.obj); !ok || l != LevelPrivileged {
				t.Errorf("LevelOf = %v %v", l, ok)
			}
			// Probes are not required on run-to-completion workloads.
			probes := ruleByID(t, Options{}, RuleProbes)
			noProbe := tt.obj.DeepCopyObject()
			w2, _ := WorkloadOf(tt.kind, noProbe)
			w2.Spec.Containers[0].LivenessProbe = nil
			if got := len(probes.Check(tt.kind, noProbe)) > 0; got == tt.batch {
				t.Errorf("probe rule fired=%v on batch=%v", got, tt.batch)
			}
		})
	}
	if _, ok := WorkloadOf(vres.Services, &corev1.Service{}); ok {
		t.Fatal("services carry no pod spec")
	}
	if _, ok := WorkloadOf(vres.Deployments, &corev1.Pod{}); ok {
		t.Fatal("kind/object mismatch must be rejected")
	}
}

func TestUnstructuredInput(t *testing.T) {
	p := hardenedPod()
	p.Spec.HostPID = true
	u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(p)
	if err != nil {
		t.Fatal(err)
	}
	obj := &unstructured.Unstructured{Object: u}
	obj.SetAPIVersion("v1")
	obj.SetKind("Pod")
	fs := ruleByID(t, Options{}, RuleHostPID).Check(vres.Pods, obj)
	if len(fs) != 1 || fs[0].Target.Name != "web" {
		t.Fatalf("unstructured: %+v", fs)
	}
	if _, ok := Typed(vres.Pods, obj).(*corev1.Pod); !ok {
		t.Fatal("Typed did not convert")
	}
	if got := Typed(vres.Secrets, obj); got != obj {
		t.Fatal("unknown kinds are returned unchanged")
	}
}

func TestOptions(t *testing.T) {
	ids := func(rules []security.Rule) []string {
		var out []string
		for _, r := range rules {
			out = append(out, r.ID())
			if r.Title() == "" || r.Source() != "builtin" {
				t.Errorf("rule %s incomplete", r.ID())
			}
		}
		return out
	}
	base := ids(DefaultRules(Options{}))
	if slices.Contains(base, RuleRegistry) || slices.Contains(base, RuleNoNetworkPolicy) {
		t.Fatal("rules needing options must be left out")
	}
	if !slices.IsSorted(base) {
		t.Fatal("rules not sorted")
	}
	full := ids(DefaultRules(testOptions()))
	if !slices.Contains(full, RuleRegistry) || !slices.Contains(full, RuleNoNetworkPolicy) || len(full) != len(base)+2 {
		t.Fatalf("full = %v", full)
	}
	if got := ids(DefaultRules(Options{Disabled: []string{RuleProbes}})); slices.Contains(got, RuleProbes) {
		t.Fatal("Disabled")
	}
	if got := DefaultRules(Options{AllowedRegistries: []string{" ", ""}}); slices.Contains(ids(got), RuleRegistry) {
		t.Fatal("blank registries must disable the rule")
	}
	// Excluded namespaces.
	p := hardenedPod()
	p.Spec.HostPID = true
	r := ruleByID(t, Options{ExcludeNamespaces: []string{"shop"}}, RuleHostPID)
	if fs := r.Check(vres.Pods, p); len(fs) != 0 {
		t.Fatal("excluded namespace checked")
	}
	nsRule := ruleByID(t, Options{ExcludeNamespaces: []string{"kube-system"}, NetworkPolicies: testOptions().NetworkPolicies}, RuleNoNetworkPolicy)
	if fs := nsRule.Check(vres.Namespaces, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system"}}); len(fs) != 0 {
		t.Fatal("excluded namespace object checked")
	}
	if !security.IsVolatile(nsRule) || security.IsVolatile(r) {
		t.Fatal("volatility")
	}
}

func TestNetworkRules(t *testing.T) {
	svc := func(mut func(s *corev1.Service)) *corev1.Service {
		s := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "api", Namespace: "shop"},
			Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeClusterIP, Ports: []corev1.ServicePort{{Port: 80}}}}
		mut(s)
		return s
	}
	ing := func(mut func(i *networkingv1.Ingress)) *networkingv1.Ingress {
		i := &networkingv1.Ingress{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "shop"},
			Spec: networkingv1.IngressSpec{Rules: []networkingv1.IngressRule{{Host: "shop.example.com"}, {Host: "api.example.com"}}}}
		mut(i)
		return i
	}
	ns := func(name string) *corev1.Namespace {
		return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
	}
	tests := []struct {
		rule    string
		name    string
		kind    vres.Kind
		obj     runtime.Object
		want    security.Severity
		contain string
	}{
		{RuleLoadBalancer, "public", vres.Services, svc(func(s *corev1.Service) { s.Spec.Type = corev1.ServiceTypeLoadBalancer }),
			security.SeverityMedium, "externalTrafficPolicy is Cluster"},
		{RuleLoadBalancer, "source ranges + Local", vres.Services, svc(func(s *corev1.Service) {
			s.Spec.Type = corev1.ServiceTypeLoadBalancer
			s.Spec.LoadBalancerSourceRanges = []string{"10.0.0.0/8"}
			s.Spec.ExternalTrafficPolicy = corev1.ServiceExternalTrafficPolicyLocal
		}), security.SeverityLow, "client source IPs are preserved"},
		{RuleLoadBalancer, "internal", vres.Services, svc(func(s *corev1.Service) {
			s.Spec.Type = corev1.ServiceTypeLoadBalancer
			s.Annotations = map[string]string{"networking.gke.io/load-balancer-type": "Internal"}
		}), security.SeverityLow, "internal"},
		{RuleLoadBalancer, "clusterIP", vres.Services, svc(func(*corev1.Service) {}), absent, ""},
		{RuleNodePort, "nodeport", vres.Services, svc(func(s *corev1.Service) {
			s.Spec.Type = corev1.ServiceTypeNodePort
			s.Spec.Ports[0].NodePort = 30080
		}), security.SeverityMedium, "30080"},
		{RuleNodePort, "loadbalancer is NET-002", vres.Services, svc(func(s *corev1.Service) { s.Spec.Type = corev1.ServiceTypeLoadBalancer }), absent, ""},
		{RuleServiceExternalIP, "externalIPs", vres.Services, svc(func(s *corev1.Service) { s.Spec.ExternalIPs = []string{"1.2.3.4"} }),
			security.SeverityMedium, "CVE-2020-8554"},
		{RuleServiceExternalIP, "none", vres.Services, svc(func(*corev1.Service) {}), absent, ""},
		{RuleIngressTLS, "no tls", vres.Ingresses, ing(func(*networkingv1.Ingress) {}), security.SeverityMedium, "plain HTTP"},
		{RuleIngressTLS, "partial tls", vres.Ingresses, ing(func(i *networkingv1.Ingress) {
			i.Spec.TLS = []networkingv1.IngressTLS{{Hosts: []string{"shop.example.com"}}}
		}), security.SeverityMedium, "api.example.com"},
		{RuleIngressTLS, "wildcard tls", vres.Ingresses, ing(func(i *networkingv1.Ingress) {
			i.Spec.TLS = []networkingv1.IngressTLS{{Hosts: []string{"*.example.com"}}}
		}), absent, ""},
		{RuleIngressTLS, "full tls", vres.Ingresses, ing(func(i *networkingv1.Ingress) {
			i.Spec.TLS = []networkingv1.IngressTLS{{Hosts: []string{"shop.example.com", "api.example.com"}}}
		}), absent, ""},
		{RuleNoNetworkPolicy, "none", vres.Namespaces, ns("open"), security.SeverityMedium, "default-deny"},
		{RuleNoNetworkPolicy, "has policy", vres.Namespaces, ns("secured"), absent, ""},
		{RuleNoNetworkPolicy, "lister error", vres.Namespaces, ns("unknown"), absent, ""},
	}
	for _, tt := range tests {
		t.Run(tt.rule+"/"+tt.name, func(t *testing.T) {
			r := ruleByID(t, testOptions(), tt.rule)
			if !r.Applies(tt.kind) || r.Applies(vres.Pods) {
				t.Fatal("Applies")
			}
			fs := r.Check(tt.kind, tt.obj)
			if tt.want == absent {
				if len(fs) != 0 {
					t.Fatalf("unexpected %+v", fs)
				}
				return
			}
			if len(fs) != 1 || fs[0].Severity != tt.want {
				t.Fatalf("findings = %+v", fs)
			}
			if !strings.Contains(fs[0].Detail+fs[0].Fix, tt.contain) {
				t.Errorf("%q not in detail/fix: %s\n%s", tt.contain, fs[0].Detail, fs[0].Fix)
			}
		})
	}
}

func TestParseImage(t *testing.T) {
	tests := []struct{ in, name, tag, digest string }{
		{"nginx", "docker.io/library/nginx", "", ""},
		{"nginx:1.27", "docker.io/library/nginx", "1.27", ""},
		{"bitnami/redis:7", "docker.io/bitnami/redis", "7", ""},
		{"index.docker.io/library/nginx", "docker.io/library/nginx", "", ""},
		{"localhost:5000/app", "localhost:5000/app", "", ""},
		{"localhost/app:dev", "localhost/app", "dev", ""},
		{"ghcr.io/acme/app:1@sha256:abc", "ghcr.io/acme/app", "1", "sha256:abc"},
		{"registry:5000/a/b@sha256:abc", "registry:5000/a/b", "", "sha256:abc"},
	}
	for _, tt := range tests {
		r := parseImage(tt.in)
		if r.name() != tt.name || r.tag != tt.tag || r.digest != tt.digest {
			t.Errorf("parseImage(%q) = %+v (%s)", tt.in, r, r.name())
		}
	}
}
