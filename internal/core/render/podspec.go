package render

import (
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/theo-mrn/vigie/internal/core/resource"
)

// podSpecSections describes a pod spec (a pod or a workload template):
// pod-level settings, one section per container, volumes and scheduling.
// status is nil for templates.
func podSpecSections(ns string, spec *corev1.PodSpec, status *corev1.PodStatus) []Section {
	var b detailsBuilder
	b.section("Pod spec", podLevelFields(ns, spec))

	var initStatuses, statuses, ephStatuses map[string]*corev1.ContainerStatus
	if status != nil {
		initStatuses = statusIndex(status.InitContainerStatuses)
		statuses = statusIndex(status.ContainerStatuses)
		ephStatuses = statusIndex(status.EphemeralContainerStatuses)
	}
	for i := range spec.InitContainers {
		c := &spec.InitContainers[i]
		title := "Init container " + c.Name
		if isRestartableInitContainer(c) {
			title = "Sidecar container " + c.Name
		}
		b.section(title, containerFields(ns, c, initStatuses[c.Name]))
	}
	for i := range spec.Containers {
		c := &spec.Containers[i]
		b.section("Container "+c.Name, containerFields(ns, c, statuses[c.Name]))
	}
	for i := range spec.EphemeralContainers {
		c := corev1.Container(spec.EphemeralContainers[i].EphemeralContainerCommon)
		b.section("Ephemeral container "+c.Name, containerFields(ns, &c, ephStatuses[c.Name]))
	}
	b.section("Volumes", volumeFields(ns, spec.Volumes))
	b.section("Scheduling", schedulingFields(spec))
	b.section("Tolerations", tolerationFields(spec.Tolerations))
	return b.sections
}

func statusIndex(s []corev1.ContainerStatus) map[string]*corev1.ContainerStatus {
	m := make(map[string]*corev1.ContainerStatus, len(s))
	for i := range s {
		m[s[i].Name] = &s[i]
	}
	return m
}

func podLevelFields(ns string, spec *corev1.PodSpec) fields {
	var f fields
	sa := spec.ServiceAccountName
	if sa == "" {
		sa = spec.DeprecatedServiceAccount
	}
	f.addLink("Service account", sa, ref(resource.ServiceAccounts.ID(), ns, sa))
	if spec.AutomountServiceAccountToken != nil {
		f.add("Automount SA token", boolText(*spec.AutomountServiceAccountToken))
	}
	f.add("Restart policy", string(spec.RestartPolicy))
	f.add("DNS policy", string(spec.DNSPolicy))
	f.add("Priority class", spec.PriorityClassName)
	f.add("Runtime class", strPtr(spec.RuntimeClassName))
	if spec.TerminationGracePeriodSeconds != nil {
		f.add("Termination grace", strconv.FormatInt(*spec.TerminationGracePeriodSeconds, 10)+"s")
	}
	if spec.HostNetwork {
		f.addHealth("Host network", "True", HealthWarn)
	}
	if spec.HostPID {
		f.addHealth("Host PID", "True", HealthBad)
	}
	if spec.HostIPC {
		f.addHealth("Host IPC", "True", HealthBad)
	}
	if sc := spec.SecurityContext; sc != nil {
		f.add("Security context", podSecurityContext(sc))
	}
	for _, s := range spec.ImagePullSecrets {
		f.addLink("Image pull secret", s.Name, ref(resource.Secrets.ID(), ns, s.Name))
	}
	return f
}

func podSecurityContext(sc *corev1.PodSecurityContext) string {
	var parts []string
	if sc.RunAsNonRoot != nil {
		parts = append(parts, "runAsNonRoot="+strconv.FormatBool(*sc.RunAsNonRoot))
	}
	if sc.RunAsUser != nil {
		parts = append(parts, "runAsUser="+strconv.FormatInt(*sc.RunAsUser, 10))
	}
	if sc.RunAsGroup != nil {
		parts = append(parts, "runAsGroup="+strconv.FormatInt(*sc.RunAsGroup, 10))
	}
	if sc.FSGroup != nil {
		parts = append(parts, "fsGroup="+strconv.FormatInt(*sc.FSGroup, 10))
	}
	if sc.SeccompProfile != nil {
		parts = append(parts, "seccomp="+string(sc.SeccompProfile.Type))
	}
	return strings.Join(parts, " ")
}

func containerFields(ns string, c *corev1.Container, st *corev1.ContainerStatus) fields {
	var f fields
	f.addAttr("Image", c.Image, AttrCode)
	if st != nil {
		state, h := containerStateText(&st.State)
		f.addHealth("State", state, h)
		f.addHealth("Ready", boolText(st.Ready), boolHealth(st.Ready))
		restarts := strconv.FormatInt(int64(st.RestartCount), 10)
		if st.RestartCount > 0 {
			f.addHealth("Restarts", restarts, HealthWarn)
		} else {
			f.add("Restarts", restarts)
		}
		if st.LastTerminationState.Terminated != nil {
			last, _ := containerStateText(&st.LastTerminationState)
			f.addAttr("Last state", last, AttrMuted)
		}
	}
	if len(c.Command) > 0 {
		f.addAttr("Command", strings.Join(c.Command, " "), AttrCode)
	}
	if len(c.Args) > 0 {
		f.addAttr("Args", strings.Join(c.Args, " "), AttrCode)
	}
	f.add("Ports", containerPorts(c.Ports))
	for _, e := range c.EnvFrom {
		switch {
		case e.ConfigMapRef != nil:
			f.addLink("Env from", "ConfigMap "+e.ConfigMapRef.Name+prefixSuffix(e.Prefix), ref(resource.ConfigMaps.ID(), ns, e.ConfigMapRef.Name))
		case e.SecretRef != nil:
			f.addLink("Env from", "Secret "+e.SecretRef.Name+prefixSuffix(e.Prefix), ref(resource.Secrets.ID(), ns, e.SecretRef.Name))
		}
	}
	for i := range c.Env {
		f.addField(envField(ns, &c.Env[i]))
	}
	f.add("Requests", formatResourceList(c.Resources.Requests))
	f.add("Limits", formatResourceList(c.Resources.Limits))
	f.add("Liveness", probeText(c.LivenessProbe))
	f.add("Readiness", probeText(c.ReadinessProbe))
	f.add("Startup", probeText(c.StartupProbe))
	if c.SecurityContext != nil {
		text, h := containerSecurityContext(c.SecurityContext)
		f.addHealth("Security context", text, h)
	}
	for _, m := range c.VolumeMounts {
		v := m.MountPath + " ← " + m.Name
		if m.SubPath != "" {
			v += " (subPath " + m.SubPath + ")"
		}
		if m.ReadOnly {
			v += " (ro)"
		}
		f.addAttr("Mount", v, AttrCode)
	}
	return f
}

func prefixSuffix(p string) string {
	if p == "" {
		return ""
	}
	return " (prefix " + p + ")"
}

// envField shows a variable; values from Secrets and ConfigMaps are shown as
// references (with a link), never resolved.
func envField(ns string, e *corev1.EnvVar) Field {
	f := Field{Key: "Env " + e.Name, Attr: AttrCode}
	vf := e.ValueFrom
	switch {
	case vf == nil:
		f.Value = e.Value
	case vf.SecretKeyRef != nil:
		f.Value = "secret " + vf.SecretKeyRef.Name + "/" + vf.SecretKeyRef.Key
		f.Link = ref(resource.Secrets.ID(), ns, vf.SecretKeyRef.Name)
	case vf.ConfigMapKeyRef != nil:
		f.Value = "configmap " + vf.ConfigMapKeyRef.Name + "/" + vf.ConfigMapKeyRef.Key
		f.Link = ref(resource.ConfigMaps.ID(), ns, vf.ConfigMapKeyRef.Name)
	case vf.FieldRef != nil:
		f.Value = "field " + vf.FieldRef.FieldPath
	case vf.ResourceFieldRef != nil:
		f.Value = "resource " + vf.ResourceFieldRef.Resource
	default:
		f.Value = "<from source>"
	}
	if f.Value == "" {
		f.Value = `""`
	}
	return f
}

func containerStateText(s *corev1.ContainerState) (string, Health) {
	switch {
	case s.Running != nil:
		return "Running since " + formatTime(s.Running.StartedAt.Time), HealthOK
	case s.Waiting != nil:
		r := s.Waiting.Reason
		if r == "" {
			r = "Waiting"
		}
		if s.Waiting.Message != "" {
			r += ": " + s.Waiting.Message
		}
		return r, reasonHealth(s.Waiting.Reason, HealthWarn)
	case s.Terminated != nil:
		t := s.Terminated
		r := t.Reason
		if r == "" {
			r = "Terminated"
		}
		r += " (exit code " + strconv.FormatInt(int64(t.ExitCode), 10)
		if t.Signal != 0 {
			r += ", signal " + strconv.FormatInt(int64(t.Signal), 10)
		}
		r += ")"
		if !t.FinishedAt.IsZero() {
			r += " at " + formatTime(t.FinishedAt.Time)
		}
		if t.ExitCode == 0 {
			return r, HealthDone
		}
		return r, HealthBad
	}
	return "", HealthUnknown
}

func boolHealth(b bool) Health {
	if b {
		return HealthOK
	}
	return HealthBad
}

func containerPorts(ports []corev1.ContainerPort) string {
	parts := make([]string, 0, len(ports))
	for _, p := range ports {
		s := strconv.FormatInt(int64(p.ContainerPort), 10) + "/" + string(p.Protocol)
		if p.Name != "" {
			s = p.Name + " " + s
		}
		if p.HostPort != 0 {
			s += " (host " + strconv.FormatInt(int64(p.HostPort), 10) + ")"
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, ", ")
}

func formatResourceList(rl corev1.ResourceList) string {
	if len(rl) == 0 {
		return ""
	}
	keys := sortedKeys(rl)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		q := rl[corev1.ResourceName(k)]
		parts = append(parts, k+"="+q.String())
	}
	return strings.Join(parts, ", ")
}

// probeText formats a probe like kubectl describe.
func probeText(p *corev1.Probe) string {
	if p == nil {
		return ""
	}
	var s string
	switch {
	case p.HTTPGet != nil:
		scheme := strings.ToLower(string(p.HTTPGet.Scheme))
		if scheme == "" {
			scheme = "http"
		}
		s = "http-get " + scheme + "://" + p.HTTPGet.Host + ":" + intOrString(p.HTTPGet.Port) + p.HTTPGet.Path
	case p.TCPSocket != nil:
		s = "tcp-socket " + p.TCPSocket.Host + ":" + intOrString(p.TCPSocket.Port)
	case p.Exec != nil:
		s = "exec [" + strings.Join(p.Exec.Command, " ") + "]"
	case p.GRPC != nil:
		s = "grpc <pod>:" + strconv.FormatInt(int64(p.GRPC.Port), 10) + " " + strPtr(p.GRPC.Service)
	default:
		s = "unknown"
	}
	return s + " delay=" + strconv.FormatInt(int64(p.InitialDelaySeconds), 10) +
		"s timeout=" + strconv.FormatInt(int64(p.TimeoutSeconds), 10) +
		"s period=" + strconv.FormatInt(int64(p.PeriodSeconds), 10) +
		"s #success=" + strconv.FormatInt(int64(p.SuccessThreshold), 10) +
		" #failure=" + strconv.FormatInt(int64(p.FailureThreshold), 10)
}

func intOrString(v intstr.IntOrString) string { return v.String() }

// containerSecurityContext summarizes a container security context; risky
// settings make the field Bad (privileged) or Warn (privilege escalation,
// added capabilities, root).
func containerSecurityContext(sc *corev1.SecurityContext) (string, Health) {
	var parts []string
	h := HealthOK
	worse := func(n Health) {
		if n == HealthBad || (n == HealthWarn && h != HealthBad) {
			h = n
		}
	}
	if sc.Privileged != nil && *sc.Privileged {
		parts = append(parts, "privileged")
		worse(HealthBad)
	}
	if sc.AllowPrivilegeEscalation != nil {
		parts = append(parts, "allowPrivilegeEscalation="+strconv.FormatBool(*sc.AllowPrivilegeEscalation))
		if *sc.AllowPrivilegeEscalation {
			worse(HealthWarn)
		}
	}
	if sc.RunAsNonRoot != nil {
		parts = append(parts, "runAsNonRoot="+strconv.FormatBool(*sc.RunAsNonRoot))
	}
	if sc.RunAsUser != nil {
		parts = append(parts, "runAsUser="+strconv.FormatInt(*sc.RunAsUser, 10))
		if *sc.RunAsUser == 0 {
			worse(HealthWarn)
		}
	}
	if sc.ReadOnlyRootFilesystem != nil {
		parts = append(parts, "readOnlyRootFilesystem="+strconv.FormatBool(*sc.ReadOnlyRootFilesystem))
	}
	if c := sc.Capabilities; c != nil {
		if len(c.Add) > 0 {
			parts = append(parts, "add="+joinCaps(c.Add))
			worse(HealthWarn)
		}
		if len(c.Drop) > 0 {
			parts = append(parts, "drop="+joinCaps(c.Drop))
		}
	}
	if sc.SeccompProfile != nil {
		parts = append(parts, "seccomp="+string(sc.SeccompProfile.Type))
	}
	if len(parts) == 0 {
		return "", HealthUnknown
	}
	return strings.Join(parts, " "), h
}

func joinCaps(c []corev1.Capability) string {
	s := make([]string, len(c))
	for i := range c {
		s[i] = string(c[i])
	}
	return strings.Join(s, ",")
}

// volumeFields describes volumes, linking to PVCs, ConfigMaps and Secrets.
func volumeFields(ns string, vols []corev1.Volume) fields {
	f := make(fields, 0, len(vols))
	for i := range vols {
		v := &vols[i]
		fl := Field{Key: v.Name}
		vs := &v.VolumeSource
		switch {
		case vs.PersistentVolumeClaim != nil:
			fl.Value = "PersistentVolumeClaim " + vs.PersistentVolumeClaim.ClaimName + roSuffix(vs.PersistentVolumeClaim.ReadOnly)
			fl.Link = ref(resource.PersistentVolumeClaims.ID(), ns, vs.PersistentVolumeClaim.ClaimName)
		case vs.ConfigMap != nil:
			fl.Value = "ConfigMap " + vs.ConfigMap.Name
			fl.Link = ref(resource.ConfigMaps.ID(), ns, vs.ConfigMap.Name)
		case vs.Secret != nil:
			fl.Value = "Secret " + vs.Secret.SecretName
			fl.Link = ref(resource.Secrets.ID(), ns, vs.Secret.SecretName)
		case vs.EmptyDir != nil:
			fl.Value = "EmptyDir"
			if vs.EmptyDir.Medium != "" {
				fl.Value += " (" + string(vs.EmptyDir.Medium) + ")"
			}
			if vs.EmptyDir.SizeLimit != nil {
				fl.Value += " limit " + vs.EmptyDir.SizeLimit.String()
			}
		case vs.HostPath != nil:
			fl.Value = "HostPath " + vs.HostPath.Path
			fl.Health = HealthWarn
		case vs.Projected != nil:
			fl.Value = "Projected " + projectedSources(vs.Projected.Sources)
			// Link the first ConfigMap/Secret source, if any.
			for _, s := range vs.Projected.Sources {
				if s.Secret != nil {
					fl.Link = ref(resource.Secrets.ID(), ns, s.Secret.Name)
					break
				}
				if s.ConfigMap != nil {
					fl.Link = ref(resource.ConfigMaps.ID(), ns, s.ConfigMap.Name)
					break
				}
			}
		case vs.DownwardAPI != nil:
			fl.Value = "DownwardAPI"
		case vs.CSI != nil:
			fl.Value = "CSI " + vs.CSI.Driver
		case vs.Ephemeral != nil:
			fl.Value = "Ephemeral PVC"
		case vs.NFS != nil:
			fl.Value = "NFS " + vs.NFS.Server + ":" + vs.NFS.Path
		case vs.Image != nil:
			fl.Value = "Image " + vs.Image.Reference
		default:
			fl.Value = "Other"
		}
		fl.Attr = AttrCode
		f.addField(fl)
	}
	return f
}

func roSuffix(ro bool) string {
	if ro {
		return " (ro)"
	}
	return ""
}

func projectedSources(srcs []corev1.VolumeProjection) string {
	parts := make([]string, 0, len(srcs))
	for _, s := range srcs {
		switch {
		case s.Secret != nil:
			parts = append(parts, "secret:"+s.Secret.Name)
		case s.ConfigMap != nil:
			parts = append(parts, "configmap:"+s.ConfigMap.Name)
		case s.ServiceAccountToken != nil:
			parts = append(parts, "serviceAccountToken")
		case s.DownwardAPI != nil:
			parts = append(parts, "downwardAPI")
		case s.ClusterTrustBundle != nil:
			parts = append(parts, "clusterTrustBundle")
		default:
			parts = append(parts, "other")
		}
	}
	return strings.Join(parts, ", ")
}

func schedulingFields(spec *corev1.PodSpec) fields {
	var f fields
	f.addAttr("Node selector", formatMap(spec.NodeSelector), AttrCode)
	if a := spec.Affinity; a != nil {
		var kinds []string
		if a.NodeAffinity != nil {
			kinds = append(kinds, "node affinity")
		}
		if a.PodAffinity != nil {
			kinds = append(kinds, "pod affinity")
		}
		if a.PodAntiAffinity != nil {
			kinds = append(kinds, "pod anti-affinity")
		}
		f.add("Affinity", strings.Join(kinds, ", "))
	}
	if n := len(spec.TopologySpreadConstraints); n > 0 {
		f.add("Topology spread", strconv.Itoa(n)+" constraint(s)")
	}
	f.add("Scheduler", spec.SchedulerName)
	for _, g := range spec.SchedulingGates {
		f.addHealth("Scheduling gate", g.Name, HealthWarn)
	}
	return f
}

func tolerationFields(tols []corev1.Toleration) fields {
	f := make(fields, 0, len(tols))
	for _, t := range tols {
		f.addField(Field{Key: "Toleration", Value: tolerationText(&t), Attr: AttrCode})
	}
	return f
}

func tolerationText(t *corev1.Toleration) string {
	var b strings.Builder
	if t.Key == "" && t.Operator == corev1.TolerationOpExists {
		b.WriteString("<all>")
	} else {
		b.WriteString(t.Key)
		if t.Value != "" {
			b.WriteByte('=')
			b.WriteString(t.Value)
		}
	}
	if t.Effect != "" {
		b.WriteByte(':')
		b.WriteString(string(t.Effect))
	}
	if t.Operator == corev1.TolerationOpExists && t.Key != "" {
		b.WriteString(" op=Exists")
	}
	if t.TolerationSeconds != nil {
		b.WriteString(" for ")
		b.WriteString(strconv.FormatInt(*t.TolerationSeconds, 10))
		b.WriteByte('s')
	}
	return b.String()
}

// templateDetails is the shared details of a pod-controller: metadata, a
// spec/status summary, conditions, then the pod template.
func templateDetails(ns string, metaSecs []Section, spec, status fields, conds []cond, tmpl *corev1.PodTemplateSpec) Details {
	var b detailsBuilder
	b.add(metaSecs...)
	b.section("Spec", spec)
	b.section("Status", status)
	b.add(conditionsSection(conds))
	if tmpl != nil {
		b.add(podSpecSections(ns, &tmpl.Spec, nil)...)
	}
	return b.details()
}
