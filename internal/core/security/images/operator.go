package images

import (
	"fmt"
	"hash/fnv"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"github.com/theo-mrn/vigie/internal/core/security"
)

// Trivy Operator VulnerabilityReport identification.
const (
	// OperatorKindID is the resource.Kind ID of VulnerabilityReports.
	OperatorKindID = "vulnerabilityreports.aquasecurity.github.io"

	// Labels set by the Trivy Operator on its reports.
	LabelResourceKind      = "trivy-operator.resource.kind"
	LabelResourceName      = "trivy-operator.resource.name"
	LabelResourceNamespace = "trivy-operator.resource.namespace"
	LabelContainerName     = "trivy-operator.container.name"
)

// OperatorGVR is where the Trivy Operator stores VulnerabilityReports.
var OperatorGVR = schema.GroupVersionResource{Group: "aquasecurity.github.io", Version: "v1alpha1", Resource: "vulnerabilityreports"}

// Owner is the object a VulnerabilityReport was produced for, from its
// labels: Kind is the Kubernetes kind ("ReplicaSet", "StatefulSet",
// "CronJob", "Pod"…).
type Owner struct {
	Kind      string
	Namespace string
	Name      string
	Container string
}

// Key renders "Kind/namespace/name".
func (o Owner) Key() string { return o.Kind + "/" + o.Namespace + "/" + o.Name }

// FromVulnerabilityReport converts a Trivy Operator VulnerabilityReport
// (unstructured) into a Report (Source "trivy-operator") and the owner it
// describes. The owner comes from the trivy-operator.* labels (annotations
// of the same name are accepted, for names too long for a label value).
func FromVulnerabilityReport(u *unstructured.Unstructured) (Report, Owner, error) {
	if u == nil {
		return Report{}, Owner{}, fmt.Errorf("vulnerability report: nil object")
	}
	meta := func(key string) string {
		if v := u.GetAnnotations()[key]; v != "" {
			return v
		}
		return u.GetLabels()[key]
	}
	own := Owner{
		Kind: meta(LabelResourceKind), Name: meta(LabelResourceName),
		Namespace: meta(LabelResourceNamespace), Container: meta(LabelContainerName),
	}
	if own.Namespace == "" {
		own.Namespace = u.GetNamespace()
	}
	if own.Kind == "" || own.Name == "" {
		return Report{}, Owner{}, fmt.Errorf("vulnerability report %s/%s: missing %s/%s labels",
			u.GetNamespace(), u.GetName(), LabelResourceKind, LabelResourceName)
	}
	rep, ok := u.Object["report"].(map[string]any)
	if !ok {
		return Report{}, own, fmt.Errorf("vulnerability report %s/%s: no report", u.GetNamespace(), u.GetName())
	}
	server := nestedString(rep, "registry", "server")
	repo := nestedString(rep, "artifact", "repository")
	tag := nestedString(rep, "artifact", "tag")
	digest := nestedString(rep, "artifact", "digest")
	r := Report{
		Image:     imageName(server, repo, tag, digest),
		Digest:    digest,
		Container: own.Container,
		Source:    SourceOperator,
	}
	if ts := nestedString(rep, "updateTimestamp"); ts != "" {
		if t, err := time.Parse(time.RFC3339, ts); err == nil {
			r.Scanned = t
		}
	}
	if r.Scanned.IsZero() {
		r.Scanned = u.GetCreationTimestamp().Time
	}
	raw, _ := rep["vulnerabilities"].([]any)
	for _, it := range raw {
		v, ok := it.(map[string]any)
		if !ok {
			continue
		}
		id := str(v["vulnerabilityID"])
		if id == "" {
			continue
		}
		url := str(v["primaryLink"])
		if url == "" {
			if links, ok := v["links"].([]any); ok && len(links) > 0 {
				url = str(links[0])
			}
		}
		r.Vulns = append(r.Vulns, Vulnerability{
			ID: id, Package: str(v["resource"]), Installed: str(v["installedVersion"]), Fixed: str(v["fixedVersion"]),
			Severity: parseSeverity(str(v["severity"])), Title: str(v["title"]), URL: url,
		})
	}
	SortVulns(r.Vulns)
	r.Counts = CountVulns(r.Vulns)
	if sum, ok := rep["summary"].(map[string]any); ok && len(r.Vulns) == 0 {
		// Reports trimmed by the operator (vulnerabilities omitted) still carry the counts.
		r.Counts = map[security.Severity]int{
			security.SeverityCritical: num(sum["criticalCount"]),
			security.SeverityHigh:     num(sum["highCount"]),
			security.SeverityMedium:   num(sum["mediumCount"]),
			security.SeverityLow:      num(sum["lowCount"]),
			security.SeverityInfo:     num(sum["unknownCount"]),
		}
	}
	return r, own, nil
}

// imageName renders the scanned image: "busybox:latest" for Docker Hub
// official images, "ghcr.io/acme/api:1.2" otherwise; the digest is used
// when there is no tag.
func imageName(server, repo, tag, digest string) string {
	if repo == "" {
		return ""
	}
	name := repo
	switch server {
	case "", "index.docker.io", "docker.io", "registry-1.docker.io":
		name = strings.TrimPrefix(name, "library/")
	default:
		name = server + "/" + repo
	}
	switch {
	case tag != "":
		return name + ":" + tag
	case digest != "":
		return name + "@" + digest
	}
	return name
}

func nestedString(m map[string]any, path ...string) string {
	cur := any(m)
	for _, p := range path {
		mm, ok := cur.(map[string]any)
		if !ok {
			return ""
		}
		cur = mm[p]
	}
	return str(cur)
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

func num(v any) int {
	switch n := v.(type) {
	case int64:
		return int(n)
	case int:
		return n
	case float64:
		return int(n)
	}
	return 0
}

// OperatorReport is a converted VulnerabilityReport with its owner.
type OperatorReport struct {
	Owner  Owner
	Report Report
}

// OperatorIndex groups converted VulnerabilityReports by owner. It is
// immutable once built.
type OperatorIndex struct {
	byOwner map[string][]Report
	all     []OperatorReport
}

// ByOwner returns the reports of one owner (shared slice: read only).
func (x *OperatorIndex) ByOwner(kind, namespace, name string) []Report {
	if x == nil {
		return nil
	}
	return x.byOwner[Owner{Kind: kind, Namespace: namespace, Name: name}.Key()]
}

// All returns every report (shared slice: read only).
func (x *OperatorIndex) All() []OperatorReport {
	if x == nil {
		return nil
	}
	return x.all
}

// Len returns the number of reports.
func (x *OperatorIndex) Len() int {
	if x == nil {
		return 0
	}
	return len(x.all)
}

// OperatorCache converts VulnerabilityReports incrementally: a report whose
// (UID, resourceVersion) did not change is not converted again. Safe for
// concurrent use.
type OperatorCache struct {
	mu      sync.Mutex
	entries map[types.UID]operatorEntry
	index   *OperatorIndex
	sig     uint64
}

type operatorEntry struct {
	rv  string
	rep OperatorReport
	ok  bool
}

// NewOperatorCache returns an empty cache.
func NewOperatorCache() *OperatorCache {
	return &OperatorCache{entries: map[types.UID]operatorEntry{}}
}

// Index converts objs (VulnerabilityReports, *unstructured.Unstructured;
// other objects and invalid reports are skipped) and returns the index of
// the valid ones. Entries of reports no longer listed are dropped. When the
// set of (UID, resourceVersion) did not change, the previous index is
// returned as is.
func (c *OperatorCache) Index(objs []runtime.Object) *OperatorIndex {
	c.mu.Lock()
	defer c.mu.Unlock()
	h := fnv.New64a()
	for _, o := range objs {
		if m, err := meta.Accessor(o); err == nil {
			_, _ = h.Write([]byte(m.GetUID()))
			_, _ = h.Write([]byte{0})
			_, _ = h.Write([]byte(m.GetResourceVersion()))
			_, _ = h.Write([]byte{0})
		}
	}
	sig := h.Sum64() ^ uint64(len(objs))
	if c.index != nil && sig == c.sig {
		return c.index
	}
	x := &OperatorIndex{byOwner: map[string][]Report{}}
	keep := make(map[types.UID]operatorEntry, len(objs))
	for _, o := range objs {
		u, ok := o.(*unstructured.Unstructured)
		if !ok {
			continue
		}
		uid, rv := u.GetUID(), u.GetResourceVersion()
		e, hit := c.entries[uid]
		if !hit || e.rv != rv || uid == "" {
			rep, own, err := FromVulnerabilityReport(u)
			e = operatorEntry{rv: rv, rep: OperatorReport{Owner: own, Report: rep}, ok: err == nil}
		}
		if uid != "" {
			keep[uid] = e
		}
		if !e.ok {
			continue
		}
		x.all = append(x.all, e.rep)
		k := e.rep.Owner.Key()
		x.byOwner[k] = append(x.byOwner[k], e.rep.Report)
	}
	for k := range x.byOwner {
		SortReports(x.byOwner[k])
	}
	c.entries, c.index, c.sig = keep, x, sig
	return x
}
