package enginetest

import (
	"context"
	"fmt"
	"hash/fnv"
	"slices"
	"strings"
	"time"

	"github.com/theo-mrn/vigie/internal/core/contrib"
	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/core/security"
	"github.com/theo-mrn/vigie/internal/core/security/images"
)

// SEC column, as the real engine appends it to lists (security_column.go).
const (
	SecurityColumnID = "security"
	securityCellOK   = "ok"
)

func securityColumn() render.Column {
	return render.Column{ID: SecurityColumnID, Title: "SEC", MinWidth: 9, Source: contrib.Builtin}
}

// badgeCell mirrors the engine's SEC cell: "ok" (muted) when clean, the
// compact badge otherwise, health from the highest severity.
func badgeCell(fs []security.Finding) render.Cell {
	b := security.Summarize(fs).Badge()
	if b.Empty() {
		return render.Cell{Text: securityCellOK, Attr: render.AttrMuted}
	}
	c := render.Cell{Text: b.String()}
	switch b.Highest {
	case security.SeverityCritical:
		c.Health, c.Attr = render.HealthBad, render.AttrEmphasis
	case security.SeverityHigh:
		c.Health = render.HealthBad
	case security.SeverityMedium:
		c.Health = render.HealthWarn
	default:
		c.Health, c.Attr = render.HealthUnknown, render.AttrMuted
	}
	return c
}

// unknownCell is the SEC cell when RBAC objects are unreadable.
func unknownCell() render.Cell { return render.Cell{Text: "?", Attr: render.AttrMuted} }

// insertSecurityColumn inserts the SEC column before the first Wide column
// (like the engine) and returns its index.
func insertSecurityColumn(l *List) int {
	at := len(l.Columns)
	for i, c := range l.Columns {
		if c.Wide {
			at = i
			break
		}
	}
	l.Columns = slices.Insert(l.Columns, at, securityColumn())
	return at
}

// ---- seed -------------------------------------------------------------------

// finding builds a posture finding on an object.
func finding(kindID, ns, name, rule string, sev security.Severity, title, detail, fix string) security.Finding {
	return security.Finding{
		RuleID: rule, Severity: sev, Title: title, Detail: detail, Fix: fix, Source: security.SourcePosture,
		Target: resource.Ref{Kind: kindID, Namespace: ns, Name: name},
	}
}

// Posture findings of the seed, by app (pods and their deployment share them).
func appFindings(kindID, ns, name, app string) []security.Finding {
	f := func(rule string, sev security.Severity, title, detail, fix string) security.Finding {
		return finding(kindID, ns, name, rule, sev, title, detail, fix)
	}
	switch app {
	case "api":
		return []security.Finding{
			f("VIG-POD-001", security.SeverityCritical, "Privileged container",
				"Container envoy runs privileged: it has every Linux capability and access to the host's devices. A compromise of the container is a compromise of the node.",
				"containers:\n  - name: envoy\n    securityContext:\n      privileged: false\n      allowPrivilegeEscalation: false"),
			f("VIG-POD-003", security.SeverityHigh, "Host network",
				"The pod shares the node's network namespace (hostNetwork: true): it can bind node ports and observe node traffic.",
				"spec:\n  hostNetwork: false"),
			f("VIG-POD-012", security.SeverityMedium, "Writable root filesystem",
				"Containers api and envoy can write to their root filesystem; attackers can drop binaries there.",
				"securityContext:\n  readOnlyRootFilesystem: true"),
			f("VIG-POD-021", security.SeverityLow, "No CPU limit",
				"Container envoy has no CPU limit and may starve its neighbours.",
				"resources:\n  limits:\n    cpu: 500m"),
		}
	case "worker":
		return []security.Finding{
			f("VIG-POD-008", security.SeverityMedium, "May run as root",
				"runAsNonRoot is not set and the image does not declare a user: the process runs as UID 0.",
				"securityContext:\n  runAsNonRoot: true\n  runAsUser: 10001"),
			f("VIG-IMG-002", security.SeverityLow, "Image not pinned by digest",
				"ghcr.io/acme/worker:2.3.0 is referenced by tag: the image can change under the same name.",
				"image: ghcr.io/acme/worker@sha256:<digest>"),
		}
	case "grafana":
		return []security.Finding{
			f("VIG-POD-005", security.SeverityHigh, "Dangerous capability added: NET_RAW",
				"Container grafana adds NET_RAW, which allows crafting raw packets (ARP/DNS spoofing inside the cluster network).",
				"securityContext:\n  capabilities:\n    drop: [\"ALL\"]"),
			f("VIG-POD-030", security.SeverityMedium, "ServiceAccount token mounted",
				"The pod mounts its ServiceAccount token but does not call the API server.",
				"spec:\n  automountServiceAccountToken: false"),
		}
	case "nginx":
		return []security.Finding{
			f("VIG-IMG-002", security.SeverityLow, "Image not pinned by digest",
				"nginx:1.27-alpine is referenced by tag: the image can change under the same name.",
				"image: nginx@sha256:<digest>"),
		}
	case "etl":
		return []security.Finding{
			f("VIG-POD-008", security.SeverityMedium, "May run as root",
				"runAsNonRoot is not set: the process runs as UID 0.",
				"securityContext:\n  runAsNonRoot: true"),
		}
	case "search", "loader":
		return []security.Finding{
			f("VIG-POD-021", security.SeverityLow, "No CPU limit",
				"Container "+app+" has no CPU limit.",
				"resources:\n  limits:\n    cpu: 250m"),
		}
	case "postgres":
		return []security.Finding{
			f("VIG-POD-006", security.SeverityHigh, "hostPath volume",
				"Volume data mounts /var/lib/postgres from the node: the container can read or alter node files.",
				"volumes:\n  - name: data\n    persistentVolumeClaim:\n      claimName: postgres-data"),
		}
	case "debug":
		return []security.Finding{
			f("VIG-POD-002", security.SeverityCritical, "Host PID namespace",
				"hostPID: true lets the container see and signal every process of the node.",
				"spec:\n  hostPID: false"),
			f("VIG-POD-001", security.SeverityHigh, "Privilege escalation allowed",
				"allowPrivilegeEscalation is not false: setuid binaries can gain more privileges than their parent.",
				"securityContext:\n  allowPrivilegeEscalation: false"),
		}
	}
	return nil // web, cart, coredns…: clean
}

// SourceKyverno tags the PolicyReport results of the seed.
const SourceKyverno = "kyverno"

// policyFindings are Kyverno PolicyReport results by app, as the engine
// imports them (Source "kyverno", RuleID "policy/rule").
func policyFindings(kindID, ns, name, app string) []security.Finding {
	f := func(policy, rule string, sev security.Severity, title, detail, fix string) security.Finding {
		fd := finding(kindID, ns, name, policy+"/"+rule, sev, title, detail, fix)
		fd.Source = SourceKyverno
		return fd
	}
	switch app {
	case "nginx":
		return []security.Finding{f("require-run-as-nonroot", "run-as-non-root", security.SeverityMedium,
			"Policy require-run-as-nonroot failed",
			"PolicyReport (Kyverno): running as root is not allowed. The fields spec.securityContext.runAsNonRoot or spec.containers[*].securityContext.runAsNonRoot must be set to true.",
			"securityContext:\n  runAsNonRoot: true")}
	case "etl":
		return []security.Finding{f("require-requests-limits", "validate-resources", security.SeverityMedium,
			"Policy require-requests-limits failed",
			"PolicyReport (Kyverno): CPU and memory resource requests and limits are required.",
			"resources:\n  requests: { cpu: 250m, memory: 512Mi }\n  limits: { memory: 1Gi }")}
	case "postgres":
		return []security.Finding{f("disallow-host-path", "host-path", security.SeverityHigh,
			"Policy disallow-host-path failed",
			"PolicyReport (Kyverno): HostPath volumes are forbidden. The field spec.volumes[*].hostPath must be unset.",
			"volumes:\n  - name: data\n    persistentVolumeClaim:\n      claimName: postgres-data")}
	}
	return nil
}

// pendingApps are evaluated "late": their SEC cells start Pending.
var pendingApps = map[string]bool{"search": true, "loader": true, "debug": true}

func podApp(o *Object) string {
	if a := o.Row.Labels["app"]; a != "" {
		if strings.HasPrefix(o.Row.Name, "debug-") {
			return "debug"
		}
		return a
	}
	return strings.Split(o.Row.Name, "-")[0]
}

// security seeds findings, SEC cells, image reports, secret values and RBAC.
func (s *seeder) security(scanner string) {
	ds := s.ds
	ds.Scanner = scanner
	add := func(kindID string, o *Object, fs []security.Finding) {
		if len(fs) > 0 {
			ds.Findings[RefKey(kindID, o.Row.Namespace, o.Row.Name)] = fs
		}
	}
	if l := ds.Lists[resource.Pods.ID()]; l != nil {
		for _, o := range l.Objects {
			app := podApp(o)
			fs := appFindings(resource.Pods.ID(), o.Row.Namespace, o.Row.Name, app)
			fs = append(fs, policyFindings(resource.Pods.ID(), o.Row.Namespace, o.Row.Name, app)...)
			add(resource.Pods.ID(), o, fs)
		}
	}
	if l := ds.Lists[resource.Deployments.ID()]; l != nil {
		for _, o := range l.Objects {
			fs := appFindings(resource.Deployments.ID(), o.Row.Namespace, o.Row.Name, o.Row.Name)
			// Workload findings exclude per-container resource hygiene.
			fs = slices.DeleteFunc(fs, func(f security.Finding) bool { return f.Severity == security.SeverityLow })
			fs = append(fs, policyFindings(resource.Deployments.ID(), o.Row.Namespace, o.Row.Name, o.Row.Name)...)
			add(resource.Deployments.ID(), o, fs)
		}
	}
	if l := ds.Lists[resource.Services.ID()]; l != nil {
		for _, o := range l.Objects {
			switch o.Row.Cells[1].Text {
			case "LoadBalancer":
				add(resource.Services.ID(), o, []security.Finding{finding(resource.Services.ID(), o.Row.Namespace, o.Row.Name,
					"VIG-SVC-001", security.SeverityMedium, "Exposed through a LoadBalancer",
					"The service is reachable from outside the cluster ("+o.Row.Cells[3].Text+"). Make sure it is meant to be public.",
					"metadata:\n  annotations:\n    service.beta.kubernetes.io/load-balancer-source-ranges: \"203.0.113.0/24\"")})
			case "NodePort":
				add(resource.Services.ID(), o, []security.Finding{finding(resource.Services.ID(), o.Row.Namespace, o.Row.Name,
					"VIG-SVC-002", security.SeverityLow, "Exposed on every node (NodePort)",
					"Port "+o.Row.Cells[4].Text+" is open on every node of the cluster.",
					"spec:\n  type: ClusterIP")})
			}
		}
	}
	for _, ns := range []string{"payments", "checkout", "data"} {
		if !slices.Contains(ds.Namespaces, ns) {
			continue
		}
		ds.Findings[RefKey(resource.Namespaces.ID(), "", ns)] = []security.Finding{finding(resource.Namespaces.ID(), "", ns,
			"VIG-NS-001", security.SeverityMedium, "No NetworkPolicy",
			"Namespace "+ns+" has no NetworkPolicy: every pod accepts traffic from anywhere in the cluster.",
			"apiVersion: networking.k8s.io/v1\nkind: NetworkPolicy\nmetadata:\n  name: default-deny\n  namespace: "+ns+"\nspec:\n  podSelector: {}\n  policyTypes: [Ingress]")}
	}
	s.rbacFindings()

	// SEC column on the kinds the rules apply to.
	for _, kindID := range []string{resource.Pods.ID(), resource.Deployments.ID(), resource.StatefulSets.ID(),
		resource.Services.ID(), resource.ServiceAccounts.ID()} {
		l := ds.Lists[kindID]
		if l == nil {
			continue
		}
		at := insertSecurityColumn(l)
		for _, o := range l.Objects {
			key := RefKey(kindID, o.Row.Namespace, o.Row.Name)
			cell := badgeCell(ds.Findings[key])
			if kindID == resource.Pods.ID() && pendingApps[podApp(o)] {
				if ds.PendingSecurity[kindID] == nil {
					ds.PendingSecurity[kindID] = map[string]render.Cell{}
				}
				ds.PendingSecurity[kindID][key] = cell
				cell = render.Cell{Pending: true}
			}
			if kindID == resource.ServiceAccounts.ID() && ds.RBACErr != nil {
				cell = unknownCell()
			}
			if at <= len(o.Row.Cells) {
				o.Row.Cells = slices.Insert(o.Row.Cells, at, cell)
			}
		}
	}
	s.imageReports()
	s.secretValues()
}

// ResolveSecurity fills the pending SEC cells of the active context with
// their final value and notifies (called after WithSecurityDelay).
func (f *Fake) ResolveSecurity() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, e := range f.contexts {
		ds := e.data
		for kindID, cells := range ds.PendingSecurity {
			l := ds.Lists[kindID]
			if l == nil {
				continue
			}
			for _, o := range l.Objects {
				if c, ok := cells[RefKey(kindID, o.Row.Namespace, o.Row.Name)]; ok {
					for i, col := range l.Columns {
						if col.ID == SecurityColumnID && i < len(o.Row.Cells) {
							o.Row.Cells = slices.Clone(o.Row.Cells)
							o.Row.Cells[i] = c
							o.Row.ResourceVersion = bumpRV(o.Row.ResourceVersion)
						}
					}
				}
			}
			delete(ds.PendingSecurity, kindID)
			if e.info.Name == f.active {
				f.notifyLocked(kindID)
			}
		}
	}
}

// ---- engine.Engine: findings ---------------------------------------------------

// Findings implements engine.Engine.
func (f *Fake) Findings(ref resource.Ref) []security.Finding {
	f.mu.Lock()
	defer f.mu.Unlock()
	ds := f.dataLocked()
	if ds == nil {
		return nil
	}
	fs := slices.Clone(ds.Findings[RefKey(ref.Kind, ref.Namespace, ref.Name)])
	fs = append(fs, f.pluginFindingsLocked(ref)...)
	if ref.Kind == resource.Pods.ID() || ref.Kind == resource.Deployments.ID() {
		// Image vulnerabilities above High become findings, like the engine
		// does with provider results.
		for _, r := range f.imageReportsLocked(ds, ref) {
			if n := r.Counts[security.SeverityCritical]; n > 0 {
				fs = append(fs, security.Finding{
					RuleID: "VIG-CVE-001", Severity: security.SeverityHigh, Target: ref, Source: r.Source,
					Title:  fmt.Sprintf("Image with critical CVEs (%d)", n),
					Detail: fmt.Sprintf("%s has %d critical and %d high vulnerabilities.", r.Image, n, r.Counts[security.SeverityHigh]),
					Fix:    "Rebuild or upgrade the image to a version with the fixes, see the image vulnerabilities below.",
				})
			}
		}
	}
	security.SortFindings(fs)
	return fs
}

// SecurityOverview implements engine.Engine.
func (f *Fake) SecurityOverview(namespace string) engine.SecurityReport {
	f.mu.Lock()
	defer f.mu.Unlock()
	rep := engine.SecurityReport{SessionID: f.sessionID, Namespace: namespace, Synced: true}
	ds := f.dataLocked()
	if ds == nil {
		return rep
	}
	for _, fs := range ds.Findings {
		for _, fd := range fs {
			ns := fd.Target.Namespace
			if fd.Target.Kind == resource.Namespaces.ID() {
				ns = fd.Target.Name
			}
			if namespace == engine.AllNamespaces || ns == namespace {
				rep.Findings = append(rep.Findings, fd)
			}
		}
	}
	security.SortFindings(rep.Findings)
	rep.Summary = security.Summarize(rep.Findings)
	return rep
}

// ---- images ---------------------------------------------------------------------

// cve is one entry of the fake vulnerability catalogue.
type cve struct {
	id, pkg, installed, fixed, title string
	sev                              security.Severity
}

var cveCatalogue = []cve{
	{"CVE-2024-45337", "golang.org/x/crypto", "v0.27.0", "v0.31.0", "Misuse of ServerConfig.PublicKeyCallback may cause authorization bypass", security.SeverityCritical},
	{"CVE-2024-24790", "stdlib", "v1.22.3", "v1.22.4", "net/netip: unexpected behavior of Is methods for IPv4-mapped IPv6 addresses", security.SeverityCritical},
	{"CVE-2023-45853", "zlib", "1.2.13-r1", "", "Integer overflow and heap-based buffer overflow in MiniZip", security.SeverityCritical},
	{"CVE-2024-6119", "openssl", "3.3.1-r0", "3.3.2-r0", "Possible denial of service in X.509 name checks", security.SeverityHigh},
	{"CVE-2024-34156", "stdlib", "v1.22.3", "v1.22.7", "encoding/gob: stack exhaustion when decoding deeply nested structures", security.SeverityHigh},
	{"CVE-2024-45338", "golang.org/x/net", "v0.30.0", "v0.33.0", "Non-linear parsing of case-insensitive content in html package", security.SeverityHigh},
	{"CVE-2024-2961", "glibc", "2.36-9+deb12u4", "2.36-9+deb12u7", "iconv() out-of-bounds write in ISO-2022-CN-EXT", security.SeverityHigh},
	{"CVE-2024-24791", "stdlib", "v1.22.3", "v1.22.5", "net/http: denial of service due to improper 100-continue handling", security.SeverityHigh},
	{"CVE-2024-9143", "openssl", "3.3.1-r0", "3.3.3-r0", "Low-level invalid GF(2^m) parameters may lead to out-of-bounds access", security.SeverityMedium},
	{"CVE-2024-28182", "nghttp2", "1.52.0-1", "1.52.0-1+deb12u2", "Reading an unbounded number of HTTP/2 CONTINUATION frames", security.SeverityMedium},
	{"CVE-2024-0727", "openssl", "3.0.11-1", "3.0.13-1", "PKCS12 decoding crashes on NULL pointers", security.SeverityMedium},
	{"CVE-2023-50495", "ncurses", "6.4-4", "", "Segmentation fault via _nc_wrap_entry()", security.SeverityLow},
	{"CVE-2024-26461", "krb5", "1.20.1-2", "", "Memory leak in k5sealv3.c", security.SeverityLow},
}

// imageCounts are the vulnerability counts of the seed's images, matching
// the VULNS plugin column.
var imageCounts = map[string][5]int{ // indexed by severity
	"ghcr.io/acme/api:1.14.2":                 {0, 1, 3, 5, 2},
	"envoyproxy/envoy:v1.31.2":                {0, 0, 2, 1, 0},
	"ghcr.io/acme/worker:2.3.0":               {0, 0, 1, 1, 0},
	"grafana/grafana:11.4.0":                  {0, 2, 2, 3, 1},
	"quay.io/prometheus/prometheus:v3.1.0":    {0, 0, 1, 2, 0},
	"postgres:16.4":                           {0, 1, 0, 0, 1},
	"nginx:1.27-alpine":                       {0, 2, 3, 1, 0},
	"ghcr.io/acme/etl:3.1.0":                  {0, 0, 0, 4, 0},
	"ghcr.io/acme/web:4.0.1":                  {0, 0, 0, 0, 0},
	"registry.k8s.io/coredns/coredns:v1.11.3": {0, 0, 0, 0, 0},
}

// fakeReport builds a deterministic report for an image with given counts.
func fakeReport(img, container, source string, counts [5]int, scanned time.Time) images.Report {
	h := fnv.New32a()
	_, _ = h.Write([]byte(img))
	off := int(h.Sum32())
	r := images.Report{
		Image: img, Container: container, Source: source, Scanned: scanned,
		Digest: fmt.Sprintf("sha256:%08x%08x", h.Sum32(), (off*31)&0xffffffff),
		Counts: map[security.Severity]int{},
	}
	for _, sev := range security.Severities() {
		n := counts[sev]
		if n == 0 {
			continue
		}
		r.Counts[sev] = n
		var pool []cve
		for _, c := range cveCatalogue {
			if c.sev == sev {
				pool = append(pool, c)
			}
		}
		for k := 0; k < n; k++ {
			c := pool[(off+k)%len(pool)]
			id := c.id
			if k >= len(pool) {
				id = fmt.Sprintf("%s-%d", c.id, k/len(pool)+1)
			}
			r.Vulns = append(r.Vulns, images.Vulnerability{
				ID: id, Package: c.pkg, Installed: c.installed, Fixed: c.fixed, Severity: c.sev, Title: c.title,
				URL: "https://avd.aquasec.com/nvd/" + strings.ToLower(c.id),
			})
		}
	}
	slices.SortStableFunc(r.Vulns, func(a, b images.Vulnerability) int {
		if a.Severity != b.Severity {
			return int(b.Severity) - int(a.Severity)
		}
		return strings.Compare(a.ID, b.ID)
	})
	return r
}

func (s *seeder) imageReports() {
	source := "trivy"
	if s.ds.Scanner == ScannerOperator {
		source = "trivy-operator"
	}
	for img, counts := range imageCounts {
		s.ds.Images[img] = fakeReport(img, containerName(img), source, counts, s.now.Add(-5*time.Hour))
	}
}

// Scanners reported by the seed.
const (
	ScannerTrivy    = "trivy 0.58.1"
	ScannerOperator = "trivy-operator"
)

// objectImages lists the (container, image) pairs of a pod or workload.
func (f *Fake) objectImagesLocked(ref resource.Ref) [][2]string {
	o := f.findLocked(ref)
	if o == nil {
		return nil
	}
	var out [][2]string
	switch ref.Kind {
	case resource.Pods.ID():
		for _, c := range o.Containers {
			if len(c.Cells) > 2 {
				out = append(out, [2]string{c.Name, c.Cells[2].Text})
			}
		}
	default:
		for _, sec := range o.Details.Sections {
			if sec.Title == "Containers" {
				for _, fl := range sec.Fields {
					out = append(out, [2]string{fl.Key, fl.Value})
				}
			}
		}
	}
	return out
}

func (f *Fake) imageReportsLocked(ds *Dataset, ref resource.Ref) []images.Report {
	var out []images.Report
	for _, ci := range f.objectImagesLocked(ref) {
		if r, ok := ds.Images[ci[1]]; ok {
			r.Container = ci[0]
			out = append(out, r)
		}
	}
	return out
}

// ImageReports implements engine.Engine.
func (f *Fake) ImageReports(ref resource.Ref) []images.Report {
	f.mu.Lock()
	defer f.mu.Unlock()
	ds := f.dataLocked()
	if ds == nil {
		return nil
	}
	return f.imageReportsLocked(ds, ref)
}

// ScanImages implements engine.Engine: every image of the object gets a
// report (images unknown to the seed come out with a few low findings).
func (f *Fake) ScanImages(ctx context.Context, ref resource.Ref) ([]images.Report, error) {
	f.mu.Lock()
	delay := f.scanDelay
	ds := f.dataLocked()
	var scanner string
	if ds != nil {
		scanner = ds.Scanner
	}
	f.mu.Unlock()
	if scanner == "" {
		return nil, fmt.Errorf("scan %s: %w: install trivy or the Trivy Operator", refName(ref), engine.ErrNoScanner)
	}
	if delay > 0 {
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("scan %s: %w", refName(ref), ctx.Err())
		case <-time.After(delay):
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	ds = f.dataLocked()
	if ds == nil {
		return nil, engine.ErrNoSession
	}
	var out []images.Report
	for _, ci := range f.objectImagesLocked(ref) {
		r, ok := ds.Images[ci[1]]
		if !ok {
			h := fnv.New32a()
			_, _ = h.Write([]byte(ci[1]))
			v := int(h.Sum32())
			r = fakeReport(ci[1], ci[0], "trivy", [5]int{0, v % 3, v % 2, 0, 0}, f.now)
		}
		r.Scanned, r.Container = f.now, ci[0]
		ds.Images[ci[1]] = r
		out = append(out, r)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("scan %s: no container image found", refName(ref))
	}
	return out, nil
}

// Scanner implements engine.Engine.
func (f *Fake) Scanner() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if ds := f.dataLocked(); ds != nil {
		return ds.Scanner
	}
	return ""
}
