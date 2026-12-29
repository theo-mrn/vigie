package resource

import (
	"strings"

	"k8s.io/apimachinery/pkg/runtime/schema"
)

// viewRowGroup is the group of the pseudo-kinds of view rows. It has no
// dot-separated domain on purpose: no API group can be named like this.
const viewRowGroup = "view.vigie"

// ViewRowKind returns the pseudo-kind of the rows of a contributed view:
// "helm" → "helm.view.vigie". It is not an API resource (never in a
// Registry): it lets actions and detail tabs apply to rows through the same
// paths as objects. The Name of a row's Ref is its ID.
func ViewRowKind(viewID string) Kind {
	return Kind{
		GVR:      schema.GroupVersionResource{Group: viewRowGroup, Resource: viewID},
		GVK:      schema.GroupVersionKind{Group: viewRowGroup, Kind: "Row"},
		Singular: "row",
	}
}

// ParseViewRowKind returns the view of a kind ID built by ViewRowKind.
func ParseViewRowKind(kindID string) (viewID string, ok bool) {
	viewID, ok = strings.CutSuffix(kindID, "."+viewRowGroup)
	return viewID, ok && viewID != ""
}

// IsViewRow reports whether k is the pseudo-kind of the rows of a view.
func (k Kind) IsViewRow() bool { return k.GVR.Group == viewRowGroup }
