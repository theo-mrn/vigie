package render

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/pmezard/go-difflib/difflib"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/yaml"

	"github.com/theo-mrn/vigie/internal/core/resource"
)

// Annotation keys used by Kubernetes rollout controllers.
const (
	// DeploymentRevisionAnnotation stores the numeric revision on Deployments
	// and their owned ReplicaSets.
	DeploymentRevisionAnnotation = "deployment.kubernetes.io/revision"
	// ChangeCauseAnnotation stores the human-readable rollout reason.
	ChangeCauseAnnotation = "kubernetes.io/change-cause"
	// PodTemplateHashLabel identifies ReplicaSet templates and must be stripped
	// before comparing or restoring a Deployment's pod template.
	PodTemplateHashLabel = appsv1.DefaultDeploymentUniqueLabelKey
)

// Revision represents one historical revision of a Deployment, StatefulSet,
// or DaemonSet.
type Revision struct {
	Number       int64
	Name         string
	Ref          resource.Ref
	Current      bool
	Created      time.Time
	Images       []string
	ChangeCause  string
	Replicas     string // e.g. "3/3" for RS, "" for CR
	TemplateYAML string
}

// DeploymentRevisions builds the revision history of a Deployment from the
// ReplicaSets in the same namespace. Only ReplicaSets controlled by d (or
// carrying an ownerReference matching d.UID) are kept. Results are sorted
// newest-first (descending Number, then Name).
func DeploymentRevisions(d *appsv1.Deployment, rss []*appsv1.ReplicaSet) []Revision {
	if d == nil {
		return nil
	}
	var currentRev int64
	var hasCurrent bool
	if n, ok := parseRevision(d.Annotations[DeploymentRevisionAnnotation]); ok {
		currentRev, hasCurrent = n, true
	}

	out := make([]Revision, 0, len(rss))
	for _, rs := range rss {
		if rs == nil || !isOwnedBy(rs, d.UID, d) {
			continue
		}
		num, _ := parseRevision(rs.Annotations[DeploymentRevisionAnnotation])
		tmpl := rs.Spec.Template.DeepCopy()
		if len(tmpl.Labels) > 0 {
			delete(tmpl.Labels, PodTemplateHashLabel)
			if len(tmpl.Labels) == 0 {
				tmpl.Labels = nil
			}
		}
		desired := int32PtrValue(rs.Spec.Replicas, 1)
		out = append(out, Revision{
			Number:       num,
			Name:         rs.Name,
			Ref:          resource.Ref{Kind: resource.ReplicaSets.ID(), Namespace: rs.Namespace, Name: rs.Name, UID: rs.UID},
			Current:      hasCurrent && num == currentRev,
			Created:      rs.CreationTimestamp.Time,
			Images:       templateImages(&tmpl.Spec),
			ChangeCause:  rs.Annotations[ChangeCauseAnnotation],
			Replicas:     ratio32(rs.Status.ReadyReplicas, desired),
			TemplateYAML: marshalYAML(tmpl),
		})
	}
	sortRevisions(out)
	if !hasCurrent && len(out) > 0 {
		out[0].Current = true
	} else if hasCurrent && !anyCurrent(out) && len(out) > 0 {
		// Deployment revision annotation doesn't match any retained RS.
		out[0].Current = true
	}
	return out
}

// ControllerRevisions builds the revision history of a StatefulSet or
// DaemonSet from ControllerRevisions in the same namespace. Only revisions
// owned by ownerUID are kept. Results are sorted newest-first (descending
// Number, then Name).
func ControllerRevisions(ownerUID types.UID, currentRevName string, crs []*appsv1.ControllerRevision) []Revision {
	if ownerUID == "" {
		return nil
	}
	out := make([]Revision, 0, len(crs))
	for _, cr := range crs {
		if cr == nil || !hasOwnerUID(cr, ownerUID) {
			continue
		}
		cleaned, images := parseControllerRevisionData(cr.Data.Raw)
		out = append(out, Revision{
			Number:       cr.Revision,
			Name:         cr.Name,
			Ref:          resource.Ref{Kind: resource.ControllerRevisions.ID(), Namespace: cr.Namespace, Name: cr.Name, UID: cr.UID},
			Current:      currentRevName != "" && cr.Name == currentRevName,
			Created:      cr.CreationTimestamp.Time,
			Images:       images,
			ChangeCause:  cr.Annotations[ChangeCauseAnnotation],
			TemplateYAML: cleaned,
		})
	}
	sortRevisions(out)
	if !anyCurrent(out) && len(out) > 0 {
		out[0].Current = true
	}
	return out
}

// RevisionDiff returns a unified diff comparing fromYAML and toYAML with
// three lines of context, or "" when both inputs are identical.
func RevisionDiff(fromLabel, toLabel, fromYAML, toYAML string) string {
	if fromYAML == toYAML {
		return ""
	}
	out, err := difflib.GetUnifiedDiffString(difflib.UnifiedDiff{
		A:        difflib.SplitLines(ensureTrailingNewline(fromYAML)),
		B:        difflib.SplitLines(ensureTrailingNewline(toYAML)),
		FromFile: fromLabel,
		ToFile:   toLabel,
		Context:  3,
	})
	if err != nil {
		return "--- " + fromLabel + "\n+++ " + toLabel + "\n"
	}
	return out
}

func parseRevision(s string) (int64, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

func isOwnedBy(obj metav1.Object, ownerUID types.UID, controller metav1.Object) bool {
	if controller != nil && controller.GetUID() != "" && metav1.IsControlledBy(obj, controller) {
		return true
	}
	if ownerUID == "" {
		return false
	}
	return hasOwnerUID(obj, ownerUID)
}

func hasOwnerUID(obj metav1.Object, ownerUID types.UID) bool {
	for _, ref := range obj.GetOwnerReferences() {
		if ref.UID == ownerUID {
			return true
		}
	}
	return false
}

func sortRevisions(revs []Revision) {
	slices.SortFunc(revs, func(a, b Revision) int {
		if a.Number != b.Number {
			if a.Number > b.Number {
				return -1
			}
			return 1
		}
		return strings.Compare(b.Name, a.Name)
	})
}

func anyCurrent(revs []Revision) bool {
	for i := range revs {
		if revs[i].Current {
			return true
		}
	}
	return false
}

func templateImages(spec *corev1.PodSpec) []string {
	if spec == nil {
		return nil
	}
	imgs := make([]string, 0, len(spec.Containers))
	for i := range spec.Containers {
		if spec.Containers[i].Image != "" {
			imgs = append(imgs, spec.Containers[i].Image)
		}
	}
	return imgs
}

func parseControllerRevisionData(raw []byte) (yamlText string, images []string) {
	if len(raw) == 0 {
		return "", nil
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		return string(raw), nil
	}
	stripPatchDirectives(obj)
	images = extractImagesFromPatch(obj)
	return marshalYAML(obj), images
}

// stripPatchDirectives removes strategic-merge-patch "$patch" keys so revision
// display and diff show the template contents cleanly.
func stripPatchDirectives(v any) {
	switch cur := v.(type) {
	case map[string]any:
		delete(cur, "$patch")
		for k, child := range cur {
			stripPatchDirectives(child)
			if m, ok := child.(map[string]any); ok && len(m) == 0 {
				delete(cur, k)
			}
		}
	case []any:
		for _, child := range cur {
			stripPatchDirectives(child)
		}
	}
}

func extractImagesFromPatch(obj map[string]any) []string {
	spec, _ := obj["spec"].(map[string]any)
	tmpl, _ := spec["template"].(map[string]any)
	podSpec, _ := tmpl["spec"].(map[string]any)
	containers, _ := podSpec["containers"].([]any)
	if len(containers) == 0 {
		return nil
	}
	out := make([]string, 0, len(containers))
	for _, c := range containers {
		cm, ok := c.(map[string]any)
		if !ok {
			continue
		}
		if img, ok := cm["image"].(string); ok && img != "" {
			out = append(out, img)
		}
	}
	return out
}

func marshalYAML(v any) string {
	b, err := yaml.Marshal(v)
	if err != nil {
		return fmt.Sprintf("# yaml marshal error: %v\n", err)
	}
	return string(b)
}

func ensureTrailingNewline(s string) string {
	if s == "" || strings.HasSuffix(s, "\n") {
		return s
	}
	return s + "\n"
}
