package posture

import (
	"path"
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"

	"github.com/theo-mrn/vigie/internal/core/security"
)

// Pod rule IDs. They are stable: config, suppressions and plugins refer to them.
const (
	RulePrivileged          = "VIG-POD-001"
	RuleHostPID             = "VIG-POD-002"
	RuleHostNetwork         = "VIG-POD-003"
	RuleHostIPC             = "VIG-POD-004"
	RuleHostPath            = "VIG-POD-005"
	RuleDangerousCaps       = "VIG-POD-006"
	RuleRunAsRoot           = "VIG-POD-007"
	RulePrivilegeEscalation = "VIG-POD-008"
	RuleWritableRootFS      = "VIG-POD-009"
	RuleHostPorts           = "VIG-POD-010"
	RuleSeccomp             = "VIG-POD-011"
	RuleAppArmor            = "VIG-POD-012"
	RuleSELinux             = "VIG-POD-013"
	RuleProcMount           = "VIG-POD-014"
	RuleUnsafeSysctls       = "VIG-POD-015"
	RuleHostProcess         = "VIG-POD-016"
	RuleCapsNotDropped      = "VIG-POD-017"
	RuleResources           = "VIG-POD-018"
	RuleProbes              = "VIG-POD-019"
	RuleAutomountToken      = "VIG-POD-020" //nolint:gosec // rule ID, not a credential
	RuleSecretEnv           = "VIG-POD-021" //nolint:gosec // rule ID, not a credential
	RuleDefaultSA           = "VIG-POD-022"
	RulePSSBaseline         = "VIG-PSS-001"
	RulePSSRestricted       = "VIG-PSS-002"
)

const (
	defaultServiceAccount = "default"
	nonRootUIDExample     = "10001"
	secretsMountPrefix    = "/var/run/secrets/" //nolint:gosec // a mount path, not a credential
)

func podRules(opts Options) []*rule {
	rules := []*rule{
		workloadRule(RulePrivileged, "Privileged container", security.SeverityCritical, checkPrivilegedRule),
		workloadRule(RuleHostPID, "Host PID namespace shared", security.SeverityHigh, func(w *Workload) *result {
			return hostNamespace(w, w.Spec.HostPID, "hostPID",
				"The pod shares the node's PID namespace: it can see and signal every process on the node "+
					"and read their environment and memory maps through /proc.")
		}),
		workloadRule(RuleHostNetwork, "Host network namespace shared", security.SeverityHigh, func(w *Workload) *result {
			return hostNamespace(w, w.Spec.HostNetwork, "hostNetwork",
				"The pod uses the node's network namespace: it can bind node ports, sniff node traffic, "+
					"reach services listening on the node's localhost (kubelet…) and is not isolated by NetworkPolicies.")
		}),
		workloadRule(RuleHostIPC, "Host IPC namespace shared", security.SeverityHigh, func(w *Workload) *result {
			return hostNamespace(w, w.Spec.HostIPC, "hostIPC",
				"The pod shares the node's IPC namespace: it can read and write the shared memory "+
					"and message queues of other processes on the node.")
		}),
		workloadRule(RuleHostPath, "hostPath volume", security.SeverityMedium, checkHostPathRule),
		workloadRule(RuleDangerousCaps, "Dangerous capabilities added", security.SeverityHigh, checkDangerousCapsRule),
		workloadRule(RuleRunAsRoot, "Container may run as root", security.SeverityMedium, checkRunAsRootRule),
		workloadRule(RulePrivilegeEscalation, "Privilege escalation allowed", security.SeverityMedium, checkPrivEscRule),
		workloadRule(RuleWritableRootFS, "Writable root filesystem", security.SeverityLow, checkRootFSRule),
		workloadRule(RuleHostPorts, "Host port exposed", security.SeverityMedium, checkHostPortsRule),
		workloadRule(RuleSeccomp, "Seccomp profile missing or disabled", security.SeverityLow, checkSeccompRule),
		workloadRule(RuleAppArmor, "AppArmor disabled", security.SeverityMedium, checkAppArmorRule),
		workloadRule(RuleSELinux, "Custom SELinux options", security.SeverityMedium, checkSELinuxRule),
		workloadRule(RuleProcMount, "Unmasked /proc mount", security.SeverityHigh, checkProcMountRule),
		workloadRule(RuleUnsafeSysctls, "Unsafe sysctls", security.SeverityMedium, checkSysctlsRule),
		workloadRule(RuleHostProcess, "Windows HostProcess container", security.SeverityCritical, checkHostProcessRule),
		workloadRule(RuleCapsNotDropped, "Capabilities not dropped", security.SeverityLow, checkCapsDropRule),
		workloadRule(RuleResources, "Missing resource requests or limits", security.SeverityLow, checkResourcesRule),
		workloadRule(RuleProbes, "Missing health probes", security.SeverityLow, checkProbesRule),
		workloadRule(RuleSecretEnv, "Secret exposed as environment variable", security.SeverityLow, checkSecretEnvRule),
	}
	sa := opts.ServiceAccounts
	automount := workloadRule(RuleAutomountToken, "Service account token automounted", security.SeverityLow,
		func(w *Workload) *result { return checkAutomountRule(w, sa) })
	defaultSA := workloadRule(RuleDefaultSA, "Default service account used", security.SeverityLow,
		func(w *Workload) *result { return checkDefaultSARule(w, sa) })
	// Their result depends on the ServiceAccount object when one is looked up.
	automount.volatile, defaultSA.volatile = sa != nil, sa != nil
	return append(rules, automount, defaultSA)
}

// --- shared helpers ------------------------------------------------------------

// violationPatches turns container-level violations into one patch per
// container with the given lines, and returns the container names.
func violationPatches(vs []Violation, lines ...string) (names []string, patches []patch) {
	seen := map[string]bool{}
	for _, v := range vs {
		if v.Container == "" || seen[v.list()+"/"+v.Container] {
			continue
		}
		seen[v.list()+"/"+v.Container] = true
		names = append(names, v.Container)
		patches = append(patches, patch{list: v.list(), name: v.Container, lines: lines})
	}
	return names, patches
}

// list extracts the container list from the violation field.
func (v Violation) list() string {
	rest, ok := strings.CutPrefix(v.Field, "spec.")
	if !ok {
		return "containers"
	}
	if i := strings.IndexByte(rest, '['); i > 0 {
		return rest[:i]
	}
	return "containers"
}

func messages(vs []Violation) string {
	ms := make([]string, len(vs))
	for i, v := range vs {
		ms[i] = v.Message
	}
	return strings.Join(ms, "; ")
}

// --- rules ---------------------------------------------------------------------

func checkPrivilegedRule(w *Workload) *result {
	vs := checkPrivileged(w.Spec, nil)
	if len(vs) == 0 {
		return nil
	}
	names, patches := violationPatches(vs, "securityContext:", "  privileged: false")
	return &result{
		sev: security.SeverityCritical,
		detail: containerTitle(len(names)) + " " + quoteList(names) + " " + agree(len(names), "runs", "run") +
			" privileged: every capability, all host devices and no isolation from the node (root on the host).",
		fix: w.fix("Remove privileged mode; add back only the capabilities the process needs.", containerBody(patches)),
	}
}

func hostNamespace(w *Workload, set bool, field, detail string) *result {
	if !set {
		return nil
	}
	return &result{
		sev:    security.SeverityHigh,
		detail: detail,
		fix:    w.fix("Do not share the host namespace (remove the field or set it to false).", []string{field + ": false"}),
	}
}

// Host paths whose exposure is critical: the node root and container
// runtime sockets (a socket gives full control of every container).
var criticalHostPaths = []string{
	"/",
	"/var/run/docker.sock", "/run/docker.sock",
	"/var/run/containerd", "/run/containerd",
	"/var/run/crio", "/run/crio",
	"/var/run/cri-dockerd.sock", "/run/cri-dockerd.sock",
	"/run/k3s/containerd",
}

// Host paths whose exposure is high: host configuration, credentials,
// kernel interfaces and the kubelet's data (secrets of every pod).
var sensitiveHostPaths = []string{
	"/etc", "/proc", "/sys", "/dev", "/boot", "/root", "/home",
	"/usr", "/bin", "/sbin", "/lib",
	"/var/lib/kubelet", "/var/lib/docker", "/var/lib/containerd", "/var/lib/etcd", "/var/lib/rancher",
}

// hostPathSeverity classifies a host path: the path itself, anything under
// it, and any parent directory of a listed path share its severity.
func hostPathSeverity(p string) (security.Severity, string) {
	clean := path.Clean("/" + p)
	covers := func(list []string) (string, bool) {
		for _, s := range list {
			if s == "/" {
				if clean == "/" {
					return s, true
				}
				continue
			}
			if clean == s || strings.HasPrefix(clean, s+"/") || strings.HasPrefix(s, clean+"/") {
				return s, true
			}
		}
		return "", false
	}
	if s, ok := covers(criticalHostPaths); ok {
		if s == "/" {
			return security.SeverityCritical, "the whole node filesystem"
		}
		return security.SeverityCritical, "a container runtime socket (" + s + "): full control of every container on the node"
	}
	if s, ok := covers(sensitiveHostPaths); ok {
		return security.SeverityHigh, "sensitive host location " + s
	}
	if clean == "/var/log" || strings.HasPrefix(clean, "/var/log/") {
		return security.SeverityMedium, "node logs; if writable, symlinks placed there can make the kubelet read arbitrary host files"
	}
	return security.SeverityMedium, ""
}

func checkHostPathRule(w *Workload) *result {
	sev := security.SeverityInfo
	var items []string
	var body []string
	for i := range w.Spec.Volumes {
		v := &w.Spec.Volumes[i]
		if v.HostPath == nil {
			continue
		}
		s, why := hostPathSeverity(v.HostPath.Path)
		sev = maxSev(sev, s)
		mode := "read-write"
		if hostPathReadOnly(w.Spec, v.Name) {
			mode = "read-only"
		}
		item := strconv.Quote(v.Name) + " → " + v.HostPath.Path + " (" + mode
		if why != "" {
			item += ", " + why
		}
		items = append(items, item+")")
		if len(body) == 0 {
			body = append(body, "volumes:")
		}
		body = append(body, "  - name: "+v.Name, "    emptyDir: {}")
	}
	if len(items) == 0 {
		return nil
	}
	return &result{
		sev: sev,
		detail: "hostPath volumes expose the node filesystem to the pod and allow container escapes: " +
			strings.Join(items, "; ") + ".",
		fix: w.fix("Replace hostPath volumes with emptyDir, a PersistentVolumeClaim, a configMap/secret or a CSI driver.",
			body),
	}
}

// hostPathReadOnly reports whether every mount of a volume is read-only.
func hostPathReadOnly(spec *corev1.PodSpec, volume string) bool {
	mounted, rw := false, false
	visitContainers(spec, func(c container) {
		for _, m := range c.mounts {
			if m.Name == volume {
				mounted = true
				if !m.ReadOnly {
					rw = true
				}
			}
		}
	})
	return mounted && !rw
}

// dangerousCaps maps a capability (without "CAP_") to its severity.
var dangerousCaps = map[string]security.Severity{
	"ALL":             security.SeverityCritical,
	"SYS_ADMIN":       security.SeverityCritical,
	"SYS_MODULE":      security.SeverityCritical,
	"SYS_PTRACE":      security.SeverityHigh,
	"DAC_READ_SEARCH": security.SeverityHigh,
	"NET_ADMIN":       security.SeverityHigh,
	"SYS_RAWIO":       security.SeverityHigh,
	"SYS_BOOT":        security.SeverityHigh,
	"BPF":             security.SeverityHigh,
	"MAC_ADMIN":       security.SeverityHigh,
	"MAC_OVERRIDE":    security.SeverityHigh,
	"NET_RAW":         security.SeverityMedium,
	"PERFMON":         security.SeverityMedium,
	"SYS_TIME":        security.SeverityMedium,
	"SYSLOG":          security.SeverityMedium,
	"LINUX_IMMUTABLE": security.SeverityMedium,
}

func normalizeCap(c corev1.Capability) string {
	return strings.TrimPrefix(strings.ToUpper(string(c)), "CAP_")
}

func checkDangerousCapsRule(w *Workload) *result {
	sev := security.SeverityInfo
	var items []string
	var patches []patch
	visitContainers(w.Spec, func(c container) {
		if c.sc == nil || c.sc.Capabilities == nil {
			return
		}
		var bad []string
		for _, cp := range c.sc.Capabilities.Add {
			n := normalizeCap(cp)
			if s, ok := dangerousCaps[n]; ok {
				bad = append(bad, n)
				sev = maxSev(sev, s)
			}
		}
		if len(bad) == 0 {
			return
		}
		items = append(items, strconv.Quote(c.name)+" adds "+strings.Join(bad, ", "))
		patches = append(patches, patch{list: c.list, name: c.name, lines: []string{
			"securityContext:", "  capabilities:", `    drop: ["ALL"]`, "    add: []  # only what the process needs, e.g. NET_BIND_SERVICE",
		}})
	})
	if len(items) == 0 {
		return nil
	}
	return &result{
		sev: sev,
		detail: "Added capabilities grant kernel privileges usable to escape the container or attack the node " +
			"(SYS_ADMIN ≈ root, NET_RAW enables spoofing, SYS_PTRACE reads other processes): " + strings.Join(items, "; ") + ".",
		fix: w.fix("Drop all capabilities and add back only the ones strictly required.", containerBody(patches)),
	}
}

func checkRunAsRootRule(w *Workload) *result {
	if isWindows(w.Spec) {
		return nil
	}
	psc := w.Spec.SecurityContext
	var podUser *int64
	var podNonRoot *bool
	if psc != nil {
		podUser, podNonRoot = psc.RunAsUser, psc.RunAsNonRoot
	}
	sev := security.SeverityInfo
	var uid0, maybe []string
	var patches []patch
	visitContainers(w.Spec, func(c container) {
		user, nonRoot := podUser, podNonRoot
		explicit := false
		if c.sc != nil {
			if c.sc.RunAsUser != nil {
				user, explicit = c.sc.RunAsUser, true
			}
			if c.sc.RunAsNonRoot != nil {
				nonRoot = c.sc.RunAsNonRoot
				explicit = explicit || !*c.sc.RunAsNonRoot
			}
		}
		switch {
		case user != nil && *user == 0:
			uid0 = append(uid0, c.name)
			sev = maxSev(sev, security.SeverityHigh)
		case user != nil, isTrue(nonRoot):
			return
		default:
			maybe = append(maybe, c.name)
			sev = maxSev(sev, security.SeverityMedium)
		}
		if explicit {
			patches = append(patches, patch{list: c.list, name: c.name, lines: []string{
				"securityContext:", "  runAsNonRoot: true", "  runAsUser: " + nonRootUIDExample,
			}})
		}
	})
	if len(uid0)+len(maybe) == 0 {
		return nil
	}
	var parts []string
	if len(uid0) > 0 {
		parts = append(parts, containerTitle(len(uid0))+" "+quoteList(uid0)+" "+agree(len(uid0), "runs", "run")+" as UID 0")
	}
	if len(maybe) > 0 {
		parts = append(parts, containerTitle(len(maybe))+" "+quoteList(maybe)+
			" may run as root (no runAsNonRoot/runAsUser: the image's user applies)")
	}
	body := []string{"securityContext:", "  runAsNonRoot: true", "  runAsUser: " + nonRootUIDExample, "  runAsGroup: " + nonRootUIDExample}
	body = append(body, containerBody(patches)...)
	return &result{
		sev:    sev,
		detail: strings.Join(parts, "; ") + ". Root in a container is root on the node after any escape.",
		fix:    w.fix("Run as a non-root user (the image must support it).", body),
	}
}

func checkPrivEscRule(w *Workload) *result {
	vs := checkAllowPrivilegeEscalation(w.Spec, nil)
	if len(vs) == 0 {
		return nil
	}
	names, patches := violationPatches(vs, "securityContext:", "  allowPrivilegeEscalation: false")
	return &result{
		sev: security.SeverityMedium,
		detail: containerTitle(len(names)) + " " + quoteList(names) + " " + agree(len(names), "does", "do") +
			" not set allowPrivilegeEscalation=false: setuid binaries and file capabilities can gain more privileges than the parent process.",
		fix: w.fix("Forbid privilege escalation (no_new_privs).", containerBody(patches)),
	}
}

func checkRootFSRule(w *Workload) *result {
	var names []string
	var patches []patch
	visitContainers(w.Spec, func(c container) {
		if c.list == "ephemeralContainers" {
			return
		}
		if c.sc == nil || !isTrue(c.sc.ReadOnlyRootFilesystem) {
			names = append(names, c.name)
			patches = append(patches, patch{list: c.list, name: c.name, lines: []string{
				"securityContext:", "  readOnlyRootFilesystem: true",
			}})
		}
	})
	if len(names) == 0 {
		return nil
	}
	return &result{
		sev: security.SeverityLow,
		detail: containerTitle(len(names)) + " " + quoteList(names) +
			" can write to " + agree(len(names), "its", "their") + " root filesystem: an attacker can drop tools or tamper with binaries.",
		fix: w.fix("Make the root filesystem read-only; mount an emptyDir where the app must write (e.g. /tmp).",
			containerBody(patches)),
	}
}

func checkHostPortsRule(w *Workload) *result {
	vs := checkHostPorts(w.Spec, nil)
	if len(vs) == 0 {
		return nil
	}
	return &result{
		sev: security.SeverityMedium,
		detail: "Host ports bind directly on the node, bypass Services and most NetworkPolicy setups, " +
			"and limit scheduling: " + messages(vs) + ".",
		fix: w.fix("Remove hostPort and expose the port through a Service (ClusterIP + Ingress/Gateway).",
			[]string{"containers:", "  - name: <container>", "    ports:", "      - containerPort: <port>  # no hostPort"}),
	}
}

func checkSeccompRule(w *Workload) *result {
	if isWindows(w.Spec) {
		return nil
	}
	unconfined := checkSeccompBaseline(w.Spec, nil)
	var unset []string
	for _, v := range checkSeccompRestricted(w.Spec, nil) {
		if v.Container != "" && strings.HasSuffix(v.Field, ".seccompProfile") {
			unset = append(unset, v.Container)
		}
	}
	if len(unconfined)+len(unset) == 0 {
		return nil
	}
	sev := security.SeverityLow
	var parts []string
	if len(unconfined) > 0 {
		sev = security.SeverityMedium
		parts = append(parts, "Seccomp is explicitly disabled: "+messages(unconfined))
	}
	if len(unset) > 0 {
		parts = append(parts, containerTitle(len(unset))+" "+quoteList(unset)+" "+agree(len(unset), "has", "have")+
			" no seccomp profile (the container runtime may run "+agree(len(unset), "it", "them")+" unconfined)")
	}
	body := []string{"securityContext:", "  seccompProfile:", "    type: RuntimeDefault"}
	_, patches := violationPatches(unconfined, "securityContext:", "  seccompProfile:", "    type: RuntimeDefault")
	body = append(body, containerBody(patches)...)
	return &result{
		sev:    sev,
		detail: strings.Join(parts, "; ") + ". Seccomp blocks syscalls commonly used in kernel exploits.",
		fix:    w.fix("Use the runtime's default seccomp profile.", body),
	}
}

func checkAppArmorRule(w *Workload) *result {
	vs := checkAppArmor(w.Spec, w.Template)
	if len(vs) == 0 {
		return nil
	}
	return &result{
		sev:    security.SeverityMedium,
		detail: "AppArmor confinement is disabled: " + messages(vs) + ".",
		fix: w.fix("Use the runtime default AppArmor profile (and remove unconfined annotations).",
			[]string{"securityContext:", "  appArmorProfile:", "    type: RuntimeDefault"}),
	}
}

func checkSELinuxRule(w *Workload) *result {
	vs := checkSELinux(w.Spec, nil)
	if len(vs) == 0 {
		return nil
	}
	return &result{
		sev:    security.SeverityMedium,
		detail: "Custom SELinux user, role or type can lift container confinement: " + messages(vs) + ".",
		fix: w.fix("Remove custom seLinuxOptions or use an allowed type (container_t, container_init_t, container_kvm_t, container_engine_t).",
			[]string{"securityContext:", "  seLinuxOptions:", "    type: container_t"}),
	}
}

func checkProcMountRule(w *Workload) *result {
	vs := checkProcMount(w.Spec, nil)
	if len(vs) == 0 {
		return nil
	}
	_, patches := violationPatches(vs, "securityContext:", "  procMount: Default")
	return &result{
		sev:    security.SeverityHigh,
		detail: "An unmasked /proc exposes kernel interfaces normally hidden from containers: " + messages(vs) + ".",
		fix:    w.fix("Use the default masked /proc.", containerBody(patches)),
	}
}

func checkSysctlsRule(w *Workload) *result {
	bad := unsafeSysctls(w.Spec)
	if len(bad) == 0 {
		return nil
	}
	return &result{
		sev: security.SeverityMedium,
		detail: "Unsafe sysctls " + quoteList(bad) + " can affect other pods on the node or the node itself, " +
			"and bypass container isolation.",
		fix: w.fix("Remove unsafe sysctls; keep only the safe set (net.ipv4.ip_local_port_range, net.ipv4.tcp_syncookies…).",
			[]string{"securityContext:", "  sysctls: []"}),
	}
}

func checkHostProcessRule(w *Workload) *result {
	vs := checkHostProcess(w.Spec, nil)
	if len(vs) == 0 {
		return nil
	}
	return &result{
		sev:    security.SeverityCritical,
		detail: "Windows HostProcess containers run directly on the host with full access: " + messages(vs) + ".",
		fix: w.fix("Do not run HostProcess containers outside dedicated, trusted system namespaces.",
			[]string{"securityContext:", "  windowsOptions:", "    hostProcess: false"}),
	}
}

func checkCapsDropRule(w *Workload) *result {
	if isWindows(w.Spec) {
		return nil
	}
	var names []string
	var patches []patch
	visitContainers(w.Spec, func(c container) {
		if c.sc != nil && c.sc.Capabilities != nil && slices.ContainsFunc(c.sc.Capabilities.Drop, func(cp corev1.Capability) bool {
			return normalizeCap(cp) == "ALL"
		}) {
			return
		}
		names = append(names, c.name)
		patches = append(patches, patch{list: c.list, name: c.name, lines: []string{
			"securityContext:", "  capabilities:", `    drop: ["ALL"]`,
		}})
	})
	if len(names) == 0 {
		return nil
	}
	return &result{
		sev: security.SeverityLow,
		detail: containerTitle(len(names)) + " " + quoteList(names) + " " + agree(len(names), "keeps", "keep") +
			" the runtime's default capabilities (NET_RAW, CHOWN, SETUID…) instead of dropping ALL.",
		fix: w.fix("Drop every capability; add back only what is needed (usually nothing, or NET_BIND_SERVICE).",
			containerBody(patches)),
	}
}

func checkResourcesRule(w *Workload) *result {
	var items []string
	var patches []patch
	visitContainers(w.Spec, func(c container) {
		if !c.main() && !c.sidecar {
			return
		}
		var missing []string
		for _, q := range []struct {
			list corev1.ResourceList
			name corev1.ResourceName
			path string
		}{
			{c.res.Requests, corev1.ResourceCPU, "requests.cpu"},
			{c.res.Requests, corev1.ResourceMemory, "requests.memory"},
			{c.res.Limits, corev1.ResourceCPU, "limits.cpu"},
			{c.res.Limits, corev1.ResourceMemory, "limits.memory"},
		} {
			if _, ok := q.list[q.name]; !ok {
				missing = append(missing, q.path)
			}
		}
		if len(missing) == 0 {
			return
		}
		items = append(items, strconv.Quote(c.name)+" has no "+strings.Join(missing, ", "))
		patches = append(patches, patch{list: c.list, name: c.name, lines: []string{
			"resources:", "  requests:", "    cpu: 100m", "    memory: 128Mi", "  limits:", "    cpu: 500m", "    memory: 128Mi",
		}})
	})
	if len(items) == 0 {
		return nil
	}
	return &result{
		sev: security.SeverityLow,
		detail: "Without requests and limits a container can starve its neighbours or the node (denial of service) " +
			"and gets the lowest eviction priority: " + strings.Join(items, "; ") + ".",
		fix: w.fix("Set requests and limits sized from observed usage (values below are examples).", containerBody(patches)),
	}
}

func checkProbesRule(w *Workload) *result {
	if w.Batch {
		return nil
	}
	var items []string
	var patches []patch
	visitContainers(w.Spec, func(c container) {
		if !c.main() {
			return
		}
		var missing, lines []string
		port := "8080"
		if len(c.ports) > 0 {
			port = strconv.Itoa(int(c.ports[0].ContainerPort))
		}
		if c.live == nil {
			missing = append(missing, "liveness")
			lines = append(lines, "livenessProbe:", "  tcpSocket:", "    port: "+port)
		}
		if c.ready == nil {
			missing = append(missing, "readiness")
			lines = append(lines, "readinessProbe:", "  httpGet:", "    path: /healthz", "    port: "+port)
		}
		if len(missing) == 0 {
			return
		}
		items = append(items, strconv.Quote(c.name)+" has no "+strings.Join(missing, " or ")+" probe")
		patches = append(patches, patch{list: c.list, name: c.name, lines: lines})
	})
	if len(items) == 0 {
		return nil
	}
	return &result{
		sev: security.SeverityLow,
		detail: "Without probes a hung container keeps receiving traffic and is never restarted: " +
			strings.Join(items, "; ") + ".",
		fix: w.fix("Add probes matching the application's health endpoints (examples below).", containerBody(patches)),
	}
}

// serviceAccountName returns the effective ServiceAccount of the pod.
func serviceAccountName(spec *corev1.PodSpec) string {
	switch {
	case spec.ServiceAccountName != "":
		return spec.ServiceAccountName
	case spec.DeprecatedServiceAccount != "":
		return spec.DeprecatedServiceAccount
	default:
		return defaultServiceAccount
	}
}

// tokenMounted reports whether the ServiceAccount token is automounted, and
// whether that was decided by the pod spec itself.
func tokenMounted(w *Workload, sa ServiceAccountGetter) (mounted, fromPod bool) {
	if w.Spec.AutomountServiceAccountToken != nil {
		return *w.Spec.AutomountServiceAccountToken, true
	}
	if sa != nil {
		acct, err := sa.ServiceAccount(w.Ref.Namespace, serviceAccountName(w.Spec))
		if err == nil && acct != nil && acct.AutomountServiceAccountToken != nil {
			return *acct.AutomountServiceAccountToken, false
		}
	}
	return true, false
}

func checkAutomountRule(w *Workload, sa ServiceAccountGetter) *result {
	mounted, fromPod := tokenMounted(w, sa)
	if !mounted {
		return nil
	}
	why := "automountServiceAccountToken is not disabled"
	if fromPod {
		why = "automountServiceAccountToken is true"
	}
	return &result{
		sev: security.SeverityLow,
		detail: why + ": the API token of ServiceAccount " + strconv.Quote(serviceAccountName(w.Spec)) +
			" is mounted in every container; anyone who compromises the pod can use its RBAC permissions.",
		fix: w.fix("Disable the token unless the application calls the Kubernetes API.",
			[]string{"automountServiceAccountToken: false"}),
	}
}

func checkDefaultSARule(w *Workload, sa ServiceAccountGetter) *result {
	if serviceAccountName(w.Spec) != defaultServiceAccount {
		return nil
	}
	sev := security.SeverityInfo
	extra := ""
	if mounted, _ := tokenMounted(w, sa); mounted {
		sev = security.SeverityLow
		extra = " Its token is mounted, so any permission granted to \"default\" is shared by every such pod."
	}
	name := w.AppName()
	return &result{
		sev:    sev,
		detail: "The pod runs as the namespace's \"default\" ServiceAccount, shared by every workload that does not pick one." + extra,
		fix: w.fix("Create a dedicated ServiceAccount per workload and reference it.",
			[]string{"serviceAccountName: " + name, "automountServiceAccountToken: false"}),
	}
}

func checkSecretEnvRule(w *Workload) *result {
	var items []string
	secretNames := map[string]bool{}
	var patches []patch
	visitContainers(w.Spec, func(c container) {
		var refs []string
		for _, e := range c.env {
			if e.ValueFrom != nil && e.ValueFrom.SecretKeyRef != nil {
				refs = append(refs, e.Name+" (secret "+e.ValueFrom.SecretKeyRef.Name+")")
				secretNames[e.ValueFrom.SecretKeyRef.Name] = true
			}
		}
		for _, ef := range c.envFrom {
			if ef.SecretRef != nil {
				refs = append(refs, "all keys of secret "+ef.SecretRef.Name)
				secretNames[ef.SecretRef.Name] = true
			}
		}
		if len(refs) == 0 {
			return
		}
		items = append(items, strconv.Quote(c.name)+": "+strings.Join(refs, ", "))
		lines := []string{"volumeMounts:"}
		for _, n := range sortedKeys(secretNames) {
			lines = append(lines, "  - name: secret-"+n, "    mountPath: "+secretsMountPrefix+n, "    readOnly: true")
		}
		patches = append(patches, patch{list: c.list, name: c.name, lines: lines})
	})
	if len(items) == 0 {
		return nil
	}
	body := []string{"volumes:"}
	for _, n := range sortedKeys(secretNames) {
		body = append(body, "  - name: secret-"+n, "    secret:", "      secretName: "+n)
	}
	body = append(body, containerBody(patches)...)
	return &result{
		sev: security.SeverityLow,
		detail: "Secrets in environment variables leak through crash dumps, child processes, /proc/<pid>/environ " +
			"and debug endpoints: " + strings.Join(items, "; ") + ".",
		fix: w.fix("Mount secrets as read-only files and remove the env entries.", body),
	}
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
