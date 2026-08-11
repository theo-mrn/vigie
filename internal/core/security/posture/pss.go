package posture

import (
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/theo-mrn/vigie/internal/core/resource"
)

// PSSLevel is a Pod Security Standards profile
// (https://kubernetes.io/docs/concepts/security/pod-security-standards/).
// Levels are ordered: LevelPrivileged < LevelBaseline < LevelRestricted.
type PSSLevel int

const (
	// LevelPrivileged is the unrestricted profile: the pod fails baseline.
	LevelPrivileged PSSLevel = iota
	// LevelBaseline prevents known privilege escalations.
	LevelBaseline
	// LevelRestricted follows current pod hardening best practices.
	LevelRestricted
)

// String returns the official profile name.
func (l PSSLevel) String() string {
	switch l {
	case LevelBaseline:
		return "baseline"
	case LevelRestricted:
		return "restricted"
	default:
		return "privileged"
	}
}

// Official check IDs, as named by the pod-security-admission library.
const (
	CheckHostProcess              = "hostProcess"
	CheckHostNamespaces           = "hostNamespaces"
	CheckPrivileged               = "privileged"
	CheckCapabilitiesBaseline     = "capabilities_baseline"
	CheckHostPathVolumes          = "hostPathVolumes"
	CheckHostPorts                = "hostPorts"
	CheckAppArmorProfile          = "appArmorProfile"
	CheckSELinuxOptions           = "seLinuxOptions"
	CheckProcMount                = "procMount"
	CheckSeccompBaseline          = "seccompProfile_baseline"
	CheckSysctls                  = "sysctls"
	CheckRestrictedVolumes        = "restrictedVolumes"
	CheckAllowPrivilegeEscalation = "allowPrivilegeEscalation"
	CheckRunAsNonRoot             = "runAsNonRoot"
	CheckRunAsUser                = "runAsUser"
	CheckSeccompRestricted        = "seccompProfile_restricted"
	CheckCapabilitiesRestricted   = "capabilities_restricted"
)

// Violation is one failed Pod Security Standards check.
type Violation struct {
	// Level is the profile the check belongs to (LevelBaseline or
	// LevelRestricted): failing it caps the pod one level below.
	Level PSSLevel
	// Check is the official check ID (CheckPrivileged…).
	Check string
	// Field is the offending field, relative to the pod:
	// "spec.containers[0].securityContext.privileged".
	Field string
	// Container is the container name, "" for pod-level fields.
	Container string
	// Message explains the violation.
	Message string
}

// String renders the violation as "check: message".
func (v Violation) String() string { return v.Check + ": " + v.Message }

// Level computes the highest Pod Security Standards profile a pod spec
// satisfies, and every violation found (baseline first, then restricted).
// meta is the pod (template) metadata, used for the legacy AppArmor
// annotations; it may be nil. A nil spec is trivially restricted.
func Level(spec *corev1.PodSpec, meta *metav1.ObjectMeta) (PSSLevel, []Violation) {
	if spec == nil {
		return LevelRestricted, nil
	}
	var vs []Violation
	for _, c := range baselineChecks {
		vs = append(vs, c(spec, meta)...)
	}
	nBaseline := len(vs)
	for _, c := range restrictedChecks {
		vs = append(vs, c(spec, meta)...)
	}
	switch {
	case nBaseline > 0:
		return LevelPrivileged, vs
	case len(vs) > 0:
		return LevelBaseline, vs
	default:
		return LevelRestricted, nil
	}
}

// LevelOf is Level applied to the pod spec of a workload object (Pod,
// Deployment, CronJob…). ok is false when obj carries no pod spec.
func LevelOf(k resource.Kind, obj runtime.Object) (level PSSLevel, vs []Violation, ok bool) {
	w, ok := WorkloadOf(k, obj)
	if !ok {
		return LevelPrivileged, nil, false
	}
	level, vs = Level(w.Spec, w.Template)
	return level, vs, true
}

type pssCheck func(spec *corev1.PodSpec, meta *metav1.ObjectMeta) []Violation

var (
	baselineChecks = []pssCheck{
		checkHostProcess, checkHostNamespaces, checkPrivileged, checkCapabilitiesBaseline,
		checkHostPathVolumes, checkHostPorts, checkAppArmor, checkSELinux, checkProcMount,
		checkSeccompBaseline, checkSysctls,
	}
	restrictedChecks = []pssCheck{
		checkRestrictedVolumes, checkAllowPrivilegeEscalation, checkRunAsNonRoot, checkRunAsUser,
		checkSeccompRestricted, checkCapabilitiesRestricted,
	}
)

func baseline(check, field, ctr, msg string) Violation {
	return Violation{Level: LevelBaseline, Check: check, Field: field, Container: ctr, Message: msg}
}

func restricted(check, field, ctr, msg string) Violation {
	return Violation{Level: LevelRestricted, Check: check, Field: field, Container: ctr, Message: msg}
}

func ctrMsg(c container, msg string) string { return "container " + strconv.Quote(c.name) + " " + msg }

// --- baseline -----------------------------------------------------------------

func checkHostProcess(spec *corev1.PodSpec, _ *metav1.ObjectMeta) []Violation {
	var vs []Violation
	if psc := spec.SecurityContext; psc != nil && psc.WindowsOptions != nil && isTrue(psc.WindowsOptions.HostProcess) {
		vs = append(vs, baseline(CheckHostProcess, "spec.securityContext.windowsOptions.hostProcess", "",
			"pod sets windowsOptions.hostProcess=true"))
	}
	visitContainers(spec, func(c container) {
		if c.sc != nil && c.sc.WindowsOptions != nil && isTrue(c.sc.WindowsOptions.HostProcess) {
			vs = append(vs, baseline(CheckHostProcess, c.field("securityContext.windowsOptions.hostProcess"), c.name,
				ctrMsg(c, "sets windowsOptions.hostProcess=true")))
		}
	})
	return vs
}

func checkHostNamespaces(spec *corev1.PodSpec, _ *metav1.ObjectMeta) []Violation {
	var vs []Violation
	if spec.HostNetwork {
		vs = append(vs, baseline(CheckHostNamespaces, "spec.hostNetwork", "", "pod sets hostNetwork=true"))
	}
	if spec.HostPID {
		vs = append(vs, baseline(CheckHostNamespaces, "spec.hostPID", "", "pod sets hostPID=true"))
	}
	if spec.HostIPC {
		vs = append(vs, baseline(CheckHostNamespaces, "spec.hostIPC", "", "pod sets hostIPC=true"))
	}
	return vs
}

func checkPrivileged(spec *corev1.PodSpec, _ *metav1.ObjectMeta) []Violation {
	var vs []Violation
	visitContainers(spec, func(c container) {
		if c.sc != nil && isTrue(c.sc.Privileged) {
			vs = append(vs, baseline(CheckPrivileged, c.field("securityContext.privileged"), c.name,
				ctrMsg(c, "sets privileged=true")))
		}
	})
	return vs
}

// baselineCapabilities may be added under the baseline profile.
var baselineCapabilities = []string{
	"AUDIT_WRITE", "CHOWN", "DAC_OVERRIDE", "FOWNER", "FSETID", "KILL", "MKNOD", "NET_BIND_SERVICE",
	"SETFCAP", "SETGID", "SETPCAP", "SETUID", "SYS_CHROOT",
}

func checkCapabilitiesBaseline(spec *corev1.PodSpec, _ *metav1.ObjectMeta) []Violation {
	var vs []Violation
	visitContainers(spec, func(c container) {
		if c.sc == nil || c.sc.Capabilities == nil {
			return
		}
		var bad []string
		for _, cp := range c.sc.Capabilities.Add {
			if !slices.Contains(baselineCapabilities, string(cp)) {
				bad = append(bad, string(cp))
			}
		}
		if len(bad) > 0 {
			vs = append(vs, baseline(CheckCapabilitiesBaseline, c.field("securityContext.capabilities.add"), c.name,
				ctrMsg(c, "adds non-default capabilities "+quoteList(bad))))
		}
	})
	return vs
}

func checkHostPathVolumes(spec *corev1.PodSpec, _ *metav1.ObjectMeta) []Violation {
	var vs []Violation
	for i := range spec.Volumes {
		v := &spec.Volumes[i]
		if v.HostPath != nil {
			vs = append(vs, baseline(CheckHostPathVolumes, "spec.volumes["+strconv.Itoa(i)+"].hostPath", "",
				"volume "+strconv.Quote(v.Name)+" mounts host path "+strconv.Quote(v.HostPath.Path)))
		}
	}
	return vs
}

func checkHostPorts(spec *corev1.PodSpec, _ *metav1.ObjectMeta) []Violation {
	var vs []Violation
	visitContainers(spec, func(c container) {
		var ports []string
		for _, p := range c.ports {
			if p.HostPort != 0 {
				ports = append(ports, strconv.Itoa(int(p.HostPort)))
			}
		}
		if len(ports) > 0 {
			vs = append(vs, baseline(CheckHostPorts, c.field("ports"), c.name,
				ctrMsg(c, "uses hostPort "+strings.Join(ports, ", "))))
		}
	})
	return vs
}

const appArmorAnnotationPrefix = "container.apparmor.security.beta.kubernetes.io/"

func validAppArmorType(t corev1.AppArmorProfileType) bool {
	return t == corev1.AppArmorProfileTypeRuntimeDefault || t == corev1.AppArmorProfileTypeLocalhost
}

func checkAppArmor(spec *corev1.PodSpec, meta *metav1.ObjectMeta) []Violation {
	var vs []Violation
	if psc := spec.SecurityContext; psc != nil && psc.AppArmorProfile != nil && !validAppArmorType(psc.AppArmorProfile.Type) {
		vs = append(vs, baseline(CheckAppArmorProfile, "spec.securityContext.appArmorProfile.type", "",
			"pod sets appArmorProfile.type="+string(psc.AppArmorProfile.Type)))
	}
	visitContainers(spec, func(c container) {
		if c.sc != nil && c.sc.AppArmorProfile != nil && !validAppArmorType(c.sc.AppArmorProfile.Type) {
			vs = append(vs, baseline(CheckAppArmorProfile, c.field("securityContext.appArmorProfile.type"), c.name,
				ctrMsg(c, "sets appArmorProfile.type="+string(c.sc.AppArmorProfile.Type))))
		}
	})
	if meta != nil {
		keys := make([]string, 0, len(meta.Annotations))
		for k := range meta.Annotations {
			if strings.HasPrefix(k, appArmorAnnotationPrefix) {
				keys = append(keys, k)
			}
		}
		slices.Sort(keys)
		for _, k := range keys {
			v := meta.Annotations[k]
			if v == "" || v == "runtime/default" || strings.HasPrefix(v, "localhost/") {
				continue
			}
			name := strings.TrimPrefix(k, appArmorAnnotationPrefix)
			vs = append(vs, baseline(CheckAppArmorProfile, "metadata.annotations["+k+"]", name,
				"annotation "+k+"="+strconv.Quote(v)))
		}
	}
	return vs
}

// allowedSELinuxTypes may be set in seLinuxOptions.type under baseline.
var allowedSELinuxTypes = []string{"", "container_t", "container_init_t", "container_kvm_t", "container_engine_t"}

func badSELinux(o *corev1.SELinuxOptions) string {
	if o == nil {
		return ""
	}
	var bad []string
	if !slices.Contains(allowedSELinuxTypes, o.Type) {
		bad = append(bad, "type="+strconv.Quote(o.Type))
	}
	if o.User != "" {
		bad = append(bad, "user="+strconv.Quote(o.User))
	}
	if o.Role != "" {
		bad = append(bad, "role="+strconv.Quote(o.Role))
	}
	return strings.Join(bad, ", ")
}

func checkSELinux(spec *corev1.PodSpec, _ *metav1.ObjectMeta) []Violation {
	var vs []Violation
	if psc := spec.SecurityContext; psc != nil {
		if bad := badSELinux(psc.SELinuxOptions); bad != "" {
			vs = append(vs, baseline(CheckSELinuxOptions, "spec.securityContext.seLinuxOptions", "",
				"pod sets seLinuxOptions "+bad))
		}
	}
	visitContainers(spec, func(c container) {
		if c.sc == nil {
			return
		}
		if bad := badSELinux(c.sc.SELinuxOptions); bad != "" {
			vs = append(vs, baseline(CheckSELinuxOptions, c.field("securityContext.seLinuxOptions"), c.name,
				ctrMsg(c, "sets seLinuxOptions "+bad)))
		}
	})
	return vs
}

func checkProcMount(spec *corev1.PodSpec, _ *metav1.ObjectMeta) []Violation {
	var vs []Violation
	visitContainers(spec, func(c container) {
		if c.sc != nil && c.sc.ProcMount != nil && *c.sc.ProcMount != corev1.DefaultProcMount {
			vs = append(vs, baseline(CheckProcMount, c.field("securityContext.procMount"), c.name,
				ctrMsg(c, "sets procMount="+string(*c.sc.ProcMount))))
		}
	})
	return vs
}

func checkSeccompBaseline(spec *corev1.PodSpec, _ *metav1.ObjectMeta) []Violation {
	var vs []Violation
	if psc := spec.SecurityContext; psc != nil && psc.SeccompProfile != nil &&
		psc.SeccompProfile.Type == corev1.SeccompProfileTypeUnconfined {
		vs = append(vs, baseline(CheckSeccompBaseline, "spec.securityContext.seccompProfile.type", "",
			"pod sets seccompProfile.type=Unconfined"))
	}
	visitContainers(spec, func(c container) {
		if c.sc != nil && c.sc.SeccompProfile != nil && c.sc.SeccompProfile.Type == corev1.SeccompProfileTypeUnconfined {
			vs = append(vs, baseline(CheckSeccompBaseline, c.field("securityContext.seccompProfile.type"), c.name,
				ctrMsg(c, "sets seccompProfile.type=Unconfined")))
		}
	})
	return vs
}

// safeSysctls are the namespaced sysctls allowed by baseline (latest policy version).
var safeSysctls = []string{
	"kernel.shm_rmid_forced",
	"net.ipv4.ip_local_port_range",
	"net.ipv4.ip_unprivileged_port_start",
	"net.ipv4.tcp_syncookies",
	"net.ipv4.ping_group_range",
	"net.ipv4.ip_local_reserved_ports",
	"net.ipv4.tcp_keepalive_time",
	"net.ipv4.tcp_fin_timeout",
	"net.ipv4.tcp_keepalive_intvl",
	"net.ipv4.tcp_keepalive_probes",
	"net.ipv4.tcp_rmem",
	"net.ipv4.tcp_wmem",
}

func unsafeSysctls(spec *corev1.PodSpec) []string {
	if spec.SecurityContext == nil {
		return nil
	}
	var bad []string
	for _, s := range spec.SecurityContext.Sysctls {
		if !slices.Contains(safeSysctls, s.Name) {
			bad = append(bad, s.Name)
		}
	}
	return bad
}

func checkSysctls(spec *corev1.PodSpec, _ *metav1.ObjectMeta) []Violation {
	if bad := unsafeSysctls(spec); len(bad) > 0 {
		return []Violation{baseline(CheckSysctls, "spec.securityContext.sysctls", "",
			"pod sets unsafe sysctls "+quoteList(bad))}
	}
	return nil
}

// --- restricted ---------------------------------------------------------------

// volumeType returns the name of the volume source in use ("hostPath", "nfs"…).
func volumeType(v *corev1.Volume) string {
	s := &v.VolumeSource
	switch {
	case s.ConfigMap != nil:
		return "configMap"
	case s.CSI != nil:
		return "csi"
	case s.DownwardAPI != nil:
		return "downwardAPI"
	case s.EmptyDir != nil:
		return "emptyDir"
	case s.Ephemeral != nil:
		return "ephemeral"
	case s.PersistentVolumeClaim != nil:
		return "persistentVolumeClaim"
	case s.Projected != nil:
		return "projected"
	case s.Secret != nil:
		return "secret"
	case s.Image != nil:
		return "image"
	case s.HostPath != nil:
		return "hostPath"
	case s.GCEPersistentDisk != nil:
		return "gcePersistentDisk"
	case s.AWSElasticBlockStore != nil:
		return "awsElasticBlockStore"
	case s.GitRepo != nil:
		return "gitRepo"
	case s.NFS != nil:
		return "nfs"
	case s.ISCSI != nil:
		return "iscsi"
	case s.Glusterfs != nil:
		return "glusterfs"
	case s.RBD != nil:
		return "rbd"
	case s.FlexVolume != nil:
		return "flexVolume"
	case s.Cinder != nil:
		return "cinder"
	case s.CephFS != nil:
		return "cephfs"
	case s.Flocker != nil:
		return "flocker"
	case s.FC != nil:
		return "fc"
	case s.AzureFile != nil:
		return "azureFile"
	case s.VsphereVolume != nil:
		return "vsphereVolume"
	case s.Quobyte != nil:
		return "quobyte"
	case s.AzureDisk != nil:
		return "azureDisk"
	case s.PhotonPersistentDisk != nil:
		return "photonPersistentDisk"
	case s.PortworxVolume != nil:
		return "portworxVolume"
	case s.ScaleIO != nil:
		return "scaleIO"
	case s.StorageOS != nil:
		return "storageos"
	default:
		return "unknown"
	}
}

// restrictedVolumeTypes are the only volume types allowed by restricted.
// The read-only OCI "image" volume is allowed since policy version 1.33.
var restrictedVolumeTypes = []string{
	"configMap", "csi", "downwardAPI", "emptyDir", "ephemeral", "persistentVolumeClaim", "projected", "secret", "image",
}

func checkRestrictedVolumes(spec *corev1.PodSpec, _ *metav1.ObjectMeta) []Violation {
	var vs []Violation
	for i := range spec.Volumes {
		v := &spec.Volumes[i]
		t := volumeType(v)
		if !slices.Contains(restrictedVolumeTypes, t) {
			vs = append(vs, restricted(CheckRestrictedVolumes, "spec.volumes["+strconv.Itoa(i)+"]", "",
				"volume "+strconv.Quote(v.Name)+" uses restricted volume type "+t))
		}
	}
	return vs
}

func checkAllowPrivilegeEscalation(spec *corev1.PodSpec, _ *metav1.ObjectMeta) []Violation {
	if isWindows(spec) {
		return nil
	}
	var vs []Violation
	visitContainers(spec, func(c container) {
		if c.sc == nil || c.sc.AllowPrivilegeEscalation == nil || *c.sc.AllowPrivilegeEscalation {
			vs = append(vs, restricted(CheckAllowPrivilegeEscalation, c.field("securityContext.allowPrivilegeEscalation"),
				c.name, ctrMsg(c, "must set securityContext.allowPrivilegeEscalation=false")))
		}
	})
	return vs
}

func checkRunAsNonRoot(spec *corev1.PodSpec, _ *metav1.ObjectMeta) []Violation {
	var vs []Violation
	podSet := false
	if psc := spec.SecurityContext; psc != nil && psc.RunAsNonRoot != nil {
		if *psc.RunAsNonRoot {
			podSet = true
		} else {
			vs = append(vs, restricted(CheckRunAsNonRoot, "spec.securityContext.runAsNonRoot", "",
				"pod sets runAsNonRoot=false"))
		}
	}
	visitContainers(spec, func(c container) {
		switch {
		case c.sc != nil && c.sc.RunAsNonRoot != nil:
			if !*c.sc.RunAsNonRoot {
				vs = append(vs, restricted(CheckRunAsNonRoot, c.field("securityContext.runAsNonRoot"), c.name,
					ctrMsg(c, "sets runAsNonRoot=false")))
			}
		case !podSet:
			vs = append(vs, restricted(CheckRunAsNonRoot, c.field("securityContext.runAsNonRoot"), c.name,
				ctrMsg(c, "must set runAsNonRoot=true (or the pod must)")))
		}
	})
	return vs
}

func checkRunAsUser(spec *corev1.PodSpec, _ *metav1.ObjectMeta) []Violation {
	var vs []Violation
	if psc := spec.SecurityContext; psc != nil && psc.RunAsUser != nil && *psc.RunAsUser == 0 {
		vs = append(vs, restricted(CheckRunAsUser, "spec.securityContext.runAsUser", "", "pod sets runAsUser=0"))
	}
	visitContainers(spec, func(c container) {
		if c.sc != nil && c.sc.RunAsUser != nil && *c.sc.RunAsUser == 0 {
			vs = append(vs, restricted(CheckRunAsUser, c.field("securityContext.runAsUser"), c.name,
				ctrMsg(c, "sets runAsUser=0")))
		}
	})
	return vs
}

func validSeccompType(t corev1.SeccompProfileType) bool {
	return t == corev1.SeccompProfileTypeRuntimeDefault || t == corev1.SeccompProfileTypeLocalhost
}

func checkSeccompRestricted(spec *corev1.PodSpec, _ *metav1.ObjectMeta) []Violation {
	if isWindows(spec) {
		return nil
	}
	var vs []Violation
	podSet := false
	if psc := spec.SecurityContext; psc != nil && psc.SeccompProfile != nil {
		if validSeccompType(psc.SeccompProfile.Type) {
			podSet = true
		} else {
			vs = append(vs, restricted(CheckSeccompRestricted, "spec.securityContext.seccompProfile.type", "",
				"pod sets seccompProfile.type="+string(psc.SeccompProfile.Type)))
		}
	}
	visitContainers(spec, func(c container) {
		switch {
		case c.sc != nil && c.sc.SeccompProfile != nil:
			if !validSeccompType(c.sc.SeccompProfile.Type) {
				vs = append(vs, restricted(CheckSeccompRestricted, c.field("securityContext.seccompProfile.type"), c.name,
					ctrMsg(c, "sets seccompProfile.type="+string(c.sc.SeccompProfile.Type))))
			}
		case !podSet:
			vs = append(vs, restricted(CheckSeccompRestricted, c.field("securityContext.seccompProfile"), c.name,
				ctrMsg(c, "must set seccompProfile.type to RuntimeDefault or Localhost (or the pod must)")))
		}
	})
	return vs
}

func checkCapabilitiesRestricted(spec *corev1.PodSpec, _ *metav1.ObjectMeta) []Violation {
	if isWindows(spec) {
		return nil
	}
	var vs []Violation
	visitContainers(spec, func(c container) {
		var caps *corev1.Capabilities
		if c.sc != nil {
			caps = c.sc.Capabilities
		}
		if caps == nil || !slices.Contains(caps.Drop, "ALL") {
			vs = append(vs, restricted(CheckCapabilitiesRestricted, c.field("securityContext.capabilities.drop"), c.name,
				ctrMsg(c, `must set securityContext.capabilities.drop=["ALL"]`)))
		}
		if caps == nil {
			return
		}
		var bad []string
		for _, cp := range caps.Add {
			if cp != "NET_BIND_SERVICE" {
				bad = append(bad, string(cp))
			}
		}
		if len(bad) > 0 {
			vs = append(vs, restricted(CheckCapabilitiesRestricted, c.field("securityContext.capabilities.add"), c.name,
				ctrMsg(c, "adds capabilities "+quoteList(bad)+" (only NET_BIND_SERVICE is allowed)")))
		}
	})
	return vs
}

func isTrue(b *bool) bool { return b != nil && *b }
