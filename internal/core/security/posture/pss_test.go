package posture

import (
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

// restrictedPod returns a pod meeting the restricted profile, with one init
// container and one container, mirroring the pod-security-admission
// "minimal valid pod" fixture.
func restrictedPod() (*corev1.PodSpec, *metav1.ObjectMeta) {
	sc := func() *corev1.SecurityContext {
		return &corev1.SecurityContext{
			AllowPrivilegeEscalation: ptr.To(false),
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
		}
	}
	spec := &corev1.PodSpec{
		SecurityContext: &corev1.PodSecurityContext{
			RunAsNonRoot:   ptr.To(true),
			SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		},
		InitContainers: []corev1.Container{{Name: "init", Image: "img", SecurityContext: sc()}},
		Containers:     []corev1.Container{{Name: "app", Image: "img", SecurityContext: sc()}},
		Volumes: []corev1.Volume{
			{Name: "cm", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{}}},
		},
	}
	return spec, &metav1.ObjectMeta{Name: "p", Namespace: "ns"}
}

func TestLevelRestrictedBaseline(t *testing.T) {
	spec, meta := restrictedPod()
	if l, vs := Level(spec, meta); l != LevelRestricted || len(vs) != 0 {
		t.Fatalf("minimal pod: %v %v", l, vs)
	}
	if l, _ := Level(nil, nil); l != LevelRestricted {
		t.Fatalf("nil spec: %v", l)
	}
	if LevelPrivileged.String() != "privileged" || LevelBaseline.String() != "baseline" || LevelRestricted.String() != "restricted" {
		t.Fatal("String")
	}
}

// TestLevel mirrors the pod-security-admission test vectors: for each check,
// pods that must pass and pods that must fail, at the expected level.
func TestLevel(t *testing.T) {
	type tc struct {
		name   string
		mutate func(s *corev1.PodSpec, m *metav1.ObjectMeta)
		level  PSSLevel // expected resulting level
		check  string   // expected failing check ("" when passing)
	}
	app := func(s *corev1.PodSpec) *corev1.SecurityContext { return s.Containers[0].SecurityContext }
	init := func(s *corev1.PodSpec) *corev1.SecurityContext { return s.InitContainers[0].SecurityContext }
	cases := []tc{
		// hostProcess
		{"hostProcess pod", func(s *corev1.PodSpec, _ *metav1.ObjectMeta) {
			s.SecurityContext.WindowsOptions = &corev1.WindowsSecurityContextOptions{HostProcess: ptr.To(true)}
		}, LevelPrivileged, CheckHostProcess},
		{"hostProcess container", func(s *corev1.PodSpec, _ *metav1.ObjectMeta) {
			app(s).WindowsOptions = &corev1.WindowsSecurityContextOptions{HostProcess: ptr.To(true)}
		}, LevelPrivileged, CheckHostProcess},
		{"hostProcess false", func(s *corev1.PodSpec, _ *metav1.ObjectMeta) {
			app(s).WindowsOptions = &corev1.WindowsSecurityContextOptions{HostProcess: ptr.To(false)}
		}, LevelRestricted, ""},
		// host namespaces
		{"hostNetwork", func(s *corev1.PodSpec, _ *metav1.ObjectMeta) { s.HostNetwork = true }, LevelPrivileged, CheckHostNamespaces},
		{"hostPID", func(s *corev1.PodSpec, _ *metav1.ObjectMeta) { s.HostPID = true }, LevelPrivileged, CheckHostNamespaces},
		{"hostIPC", func(s *corev1.PodSpec, _ *metav1.ObjectMeta) { s.HostIPC = true }, LevelPrivileged, CheckHostNamespaces},
		// privileged
		{"privileged container", func(s *corev1.PodSpec, _ *metav1.ObjectMeta) { app(s).Privileged = ptr.To(true) },
			LevelPrivileged, CheckPrivileged},
		{"privileged init container", func(s *corev1.PodSpec, _ *metav1.ObjectMeta) { init(s).Privileged = ptr.To(true) },
			LevelPrivileged, CheckPrivileged},
		{"privileged ephemeral container", func(s *corev1.PodSpec, _ *metav1.ObjectMeta) {
			s.EphemeralContainers = []corev1.EphemeralContainer{{EphemeralContainerCommon: corev1.EphemeralContainerCommon{
				Name: "debug", SecurityContext: &corev1.SecurityContext{Privileged: ptr.To(true)},
			}}}
		}, LevelPrivileged, CheckPrivileged},
		{"privileged false", func(s *corev1.PodSpec, _ *metav1.ObjectMeta) { app(s).Privileged = ptr.To(false) },
			LevelRestricted, ""},
		// capabilities
		{"add NET_RAW", func(s *corev1.PodSpec, _ *metav1.ObjectMeta) {
			app(s).Capabilities.Add = []corev1.Capability{"NET_RAW"}
		}, LevelPrivileged, CheckCapabilitiesBaseline},
		{"add SYS_ADMIN", func(s *corev1.PodSpec, _ *metav1.ObjectMeta) {
			init(s).Capabilities.Add = []corev1.Capability{"SYS_ADMIN"}
		}, LevelPrivileged, CheckCapabilitiesBaseline},
		{"add CHOWN is baseline only", func(s *corev1.PodSpec, _ *metav1.ObjectMeta) {
			app(s).Capabilities.Add = []corev1.Capability{"CHOWN"}
		}, LevelBaseline, CheckCapabilitiesRestricted},
		{"add NET_BIND_SERVICE", func(s *corev1.PodSpec, _ *metav1.ObjectMeta) {
			app(s).Capabilities.Add = []corev1.Capability{"NET_BIND_SERVICE"}
		}, LevelRestricted, ""},
		{"drop missing", func(s *corev1.PodSpec, _ *metav1.ObjectMeta) { app(s).Capabilities = nil },
			LevelBaseline, CheckCapabilitiesRestricted},
		{"drop other", func(s *corev1.PodSpec, _ *metav1.ObjectMeta) {
			app(s).Capabilities.Drop = []corev1.Capability{"NET_RAW"}
		}, LevelBaseline, CheckCapabilitiesRestricted},
		// hostPath
		{"hostPath", func(s *corev1.PodSpec, _ *metav1.ObjectMeta) {
			s.Volumes = append(s.Volumes, corev1.Volume{Name: "h", VolumeSource: corev1.VolumeSource{
				HostPath: &corev1.HostPathVolumeSource{Path: "/tmp"}}})
		}, LevelPrivileged, CheckHostPathVolumes},
		// host ports
		{"hostPort", func(s *corev1.PodSpec, _ *metav1.ObjectMeta) {
			s.Containers[0].Ports = []corev1.ContainerPort{{ContainerPort: 80, HostPort: 8080}}
		}, LevelPrivileged, CheckHostPorts},
		{"hostPort 0", func(s *corev1.PodSpec, _ *metav1.ObjectMeta) {
			s.Containers[0].Ports = []corev1.ContainerPort{{ContainerPort: 80}}
		}, LevelRestricted, ""},
		// AppArmor
		{"apparmor pod unconfined", func(s *corev1.PodSpec, _ *metav1.ObjectMeta) {
			s.SecurityContext.AppArmorProfile = &corev1.AppArmorProfile{Type: corev1.AppArmorProfileTypeUnconfined}
		}, LevelPrivileged, CheckAppArmorProfile},
		{"apparmor container unconfined", func(s *corev1.PodSpec, _ *metav1.ObjectMeta) {
			app(s).AppArmorProfile = &corev1.AppArmorProfile{Type: corev1.AppArmorProfileTypeUnconfined}
		}, LevelPrivileged, CheckAppArmorProfile},
		{"apparmor annotation unconfined", func(_ *corev1.PodSpec, m *metav1.ObjectMeta) {
			m.Annotations = map[string]string{appArmorAnnotationPrefix + "app": "unconfined"}
		}, LevelPrivileged, CheckAppArmorProfile},
		{"apparmor annotation runtime/default", func(_ *corev1.PodSpec, m *metav1.ObjectMeta) {
			m.Annotations = map[string]string{appArmorAnnotationPrefix + "app": "runtime/default"}
		}, LevelRestricted, ""},
		{"apparmor annotation localhost", func(_ *corev1.PodSpec, m *metav1.ObjectMeta) {
			m.Annotations = map[string]string{appArmorAnnotationPrefix + "app": "localhost/custom"}
		}, LevelRestricted, ""},
		{"apparmor localhost type", func(s *corev1.PodSpec, _ *metav1.ObjectMeta) {
			app(s).AppArmorProfile = &corev1.AppArmorProfile{Type: corev1.AppArmorProfileTypeLocalhost, LocalhostProfile: ptr.To("p")}
		}, LevelRestricted, ""},
		// SELinux
		{"selinux spc_t", func(s *corev1.PodSpec, _ *metav1.ObjectMeta) {
			app(s).SELinuxOptions = &corev1.SELinuxOptions{Type: "spc_t"}
		}, LevelPrivileged, CheckSELinuxOptions},
		{"selinux user", func(s *corev1.PodSpec, _ *metav1.ObjectMeta) {
			s.SecurityContext.SELinuxOptions = &corev1.SELinuxOptions{User: "system_u"}
		}, LevelPrivileged, CheckSELinuxOptions},
		{"selinux role", func(s *corev1.PodSpec, _ *metav1.ObjectMeta) {
			init(s).SELinuxOptions = &corev1.SELinuxOptions{Role: "system_r"}
		}, LevelPrivileged, CheckSELinuxOptions},
		{"selinux container_t + level", func(s *corev1.PodSpec, _ *metav1.ObjectMeta) {
			app(s).SELinuxOptions = &corev1.SELinuxOptions{Type: "container_t", Level: "s0:c1,c2"}
		}, LevelRestricted, ""},
		{"selinux container_init_t", func(s *corev1.PodSpec, _ *metav1.ObjectMeta) {
			s.SecurityContext.SELinuxOptions = &corev1.SELinuxOptions{Type: "container_init_t"}
		}, LevelRestricted, ""},
		{"selinux container_kvm_t", func(s *corev1.PodSpec, _ *metav1.ObjectMeta) {
			app(s).SELinuxOptions = &corev1.SELinuxOptions{Type: "container_kvm_t"}
		}, LevelRestricted, ""},
		// procMount
		{"procMount unmasked", func(s *corev1.PodSpec, _ *metav1.ObjectMeta) {
			app(s).ProcMount = ptr.To(corev1.UnmaskedProcMount)
		}, LevelPrivileged, CheckProcMount},
		{"procMount default", func(s *corev1.PodSpec, _ *metav1.ObjectMeta) {
			app(s).ProcMount = ptr.To(corev1.DefaultProcMount)
		}, LevelRestricted, ""},
		// seccomp
		{"seccomp pod unconfined", func(s *corev1.PodSpec, _ *metav1.ObjectMeta) {
			s.SecurityContext.SeccompProfile.Type = corev1.SeccompProfileTypeUnconfined
		}, LevelPrivileged, CheckSeccompBaseline},
		{"seccomp container unconfined", func(s *corev1.PodSpec, _ *metav1.ObjectMeta) {
			app(s).SeccompProfile = &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeUnconfined}
		}, LevelPrivileged, CheckSeccompBaseline},
		{"seccomp unset is baseline", func(s *corev1.PodSpec, _ *metav1.ObjectMeta) {
			s.SecurityContext.SeccompProfile = nil
		}, LevelBaseline, CheckSeccompRestricted},
		{"seccomp container-level only", func(s *corev1.PodSpec, _ *metav1.ObjectMeta) {
			s.SecurityContext.SeccompProfile = nil
			app(s).SeccompProfile = &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}
			init(s).SeccompProfile = &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeLocalhost, LocalhostProfile: ptr.To("p")}
		}, LevelRestricted, ""},
		{"seccomp one container unset", func(s *corev1.PodSpec, _ *metav1.ObjectMeta) {
			s.SecurityContext.SeccompProfile = nil
			app(s).SeccompProfile = &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}
		}, LevelBaseline, CheckSeccompRestricted},
		// sysctls
		{"unsafe sysctl", func(s *corev1.PodSpec, _ *metav1.ObjectMeta) {
			s.SecurityContext.Sysctls = []corev1.Sysctl{{Name: "kernel.msgmax", Value: "1"}}
		}, LevelPrivileged, CheckSysctls},
		{"safe sysctls", func(s *corev1.PodSpec, _ *metav1.ObjectMeta) {
			s.SecurityContext.Sysctls = []corev1.Sysctl{
				{Name: "net.ipv4.tcp_syncookies", Value: "1"}, {Name: "net.ipv4.ip_local_port_range", Value: "1024 65535"},
				{Name: "net.ipv4.tcp_keepalive_time", Value: "60"},
			}
		}, LevelRestricted, ""},
		// restricted volumes
		{"nfs volume", func(s *corev1.PodSpec, _ *metav1.ObjectMeta) {
			s.Volumes = append(s.Volumes, corev1.Volume{Name: "n", VolumeSource: corev1.VolumeSource{NFS: &corev1.NFSVolumeSource{}}})
		}, LevelBaseline, CheckRestrictedVolumes},
		{"gitRepo volume", func(s *corev1.PodSpec, _ *metav1.ObjectMeta) {
			s.Volumes = append(s.Volumes, corev1.Volume{Name: "g", VolumeSource: corev1.VolumeSource{GitRepo: &corev1.GitRepoVolumeSource{}}})
		}, LevelBaseline, CheckRestrictedVolumes},
		{"allowed volume types", func(s *corev1.PodSpec, _ *metav1.ObjectMeta) {
			s.Volumes = []corev1.Volume{
				{Name: "a", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{}}},
				{Name: "b", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
				{Name: "c", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{}}},
				{Name: "d", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{}}},
				{Name: "e", VolumeSource: corev1.VolumeSource{DownwardAPI: &corev1.DownwardAPIVolumeSource{}}},
				{Name: "f", VolumeSource: corev1.VolumeSource{CSI: &corev1.CSIVolumeSource{}}},
				{Name: "g", VolumeSource: corev1.VolumeSource{Ephemeral: &corev1.EphemeralVolumeSource{}}},
				{Name: "h", VolumeSource: corev1.VolumeSource{Image: &corev1.ImageVolumeSource{}}},
			}
		}, LevelRestricted, ""},
		// privilege escalation
		{"ape unset", func(s *corev1.PodSpec, _ *metav1.ObjectMeta) { app(s).AllowPrivilegeEscalation = nil },
			LevelBaseline, CheckAllowPrivilegeEscalation},
		{"ape true", func(s *corev1.PodSpec, _ *metav1.ObjectMeta) { init(s).AllowPrivilegeEscalation = ptr.To(true) },
			LevelBaseline, CheckAllowPrivilegeEscalation},
		{"windows exempt from linux-only checks", func(s *corev1.PodSpec, _ *metav1.ObjectMeta) {
			s.OS = &corev1.PodOS{Name: corev1.Windows}
			s.SecurityContext.SeccompProfile = nil
			app(s).AllowPrivilegeEscalation, app(s).Capabilities = nil, nil
		}, LevelRestricted, ""},
		// runAsNonRoot
		{"runAsNonRoot unset everywhere", func(s *corev1.PodSpec, _ *metav1.ObjectMeta) { s.SecurityContext.RunAsNonRoot = nil },
			LevelBaseline, CheckRunAsNonRoot},
		{"runAsNonRoot per container", func(s *corev1.PodSpec, _ *metav1.ObjectMeta) {
			s.SecurityContext.RunAsNonRoot = nil
			app(s).RunAsNonRoot, init(s).RunAsNonRoot = ptr.To(true), ptr.To(true)
		}, LevelRestricted, ""},
		{"runAsNonRoot container false overrides pod", func(s *corev1.PodSpec, _ *metav1.ObjectMeta) {
			app(s).RunAsNonRoot = ptr.To(false)
		}, LevelBaseline, CheckRunAsNonRoot},
		{"runAsNonRoot pod false", func(s *corev1.PodSpec, _ *metav1.ObjectMeta) {
			s.SecurityContext.RunAsNonRoot = ptr.To(false)
			app(s).RunAsNonRoot, init(s).RunAsNonRoot = ptr.To(true), ptr.To(true)
		}, LevelBaseline, CheckRunAsNonRoot},
		// runAsUser
		{"runAsUser pod 0", func(s *corev1.PodSpec, _ *metav1.ObjectMeta) { s.SecurityContext.RunAsUser = ptr.To[int64](0) },
			LevelBaseline, CheckRunAsUser},
		{"runAsUser container 0", func(s *corev1.PodSpec, _ *metav1.ObjectMeta) { app(s).RunAsUser = ptr.To[int64](0) },
			LevelBaseline, CheckRunAsUser},
		{"runAsUser 1000", func(s *corev1.PodSpec, _ *metav1.ObjectMeta) { s.SecurityContext.RunAsUser = ptr.To[int64](1000) },
			LevelRestricted, ""},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			spec, meta := restrictedPod()
			tt.mutate(spec, meta)
			level, vs := Level(spec, meta)
			if level != tt.level {
				t.Fatalf("level = %v, want %v (violations: %v)", level, tt.level, vs)
			}
			if tt.check == "" {
				return
			}
			if !slices.ContainsFunc(vs, func(v Violation) bool { return v.Check == tt.check }) {
				t.Fatalf("no %s violation in %v", tt.check, vs)
			}
			for _, v := range vs {
				if v.Field == "" || v.Message == "" || v.String() == "" {
					t.Errorf("incomplete violation %+v", v)
				}
			}
		})
	}
}
