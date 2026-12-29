package plugin

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"k8s.io/apimachinery/pkg/types"

	"github.com/theo-mrn/vigie/internal/core/cluster"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

// Rows of plugin views as targets. A row is addressed by a resource.Ref of
// the pseudo-kind resource.ViewRowKind(view): its Name is the row ID and its
// UID also identifies the object behind the row. Actions and detail tabs on
// rows therefore go through the same selection, confirmation, guard rails
// and audit as objects.
//
// The plugin receives the row as its view last returned it. What the user
// confirms is a row and the object behind it: if a refresh makes the row
// point at another object in between, its UID changes and the action is
// refused rather than run on something the user has not seen.

// rowCache keeps the last rows of each view.
type rowCache struct {
	mu    sync.Mutex
	views map[string]viewRows
}

type viewRows struct {
	context string
	rows    map[string]protocol.Row // by row ID
}

func (c *rowCache) put(viewID, contextName string, rows map[string]protocol.Row) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.views == nil {
		c.views = map[string]viewRows{}
	}
	c.views[viewID] = viewRows{context: contextName, rows: rows}
}

func (c *rowCache) drop(viewID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.views, viewID)
}

// rowUID identifies a row and the object behind it.
func rowUID(id string, ref *protocol.Ref) types.UID {
	if ref == nil {
		return types.UID(id)
	}
	return types.UID(id + " → " + ref.Kind + "/" + ref.Namespace + "/" + ref.Name)
}

// get returns the rows refs point at.
func (c *rowCache) get(viewID, contextName string, refs []resource.Ref) ([]protocol.Row, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v := c.views[viewID]
	out := make([]protocol.Row, 0, len(refs))
	for _, ref := range refs {
		r, ok := v.rows[ref.Name]
		if !ok || v.context != contextName {
			return nil, fmt.Errorf("%q is no longer in the view: refresh it and try again", ref.Name)
		}
		if ref.UID != rowUID(r.ID, r.Ref) {
			return nil, fmt.Errorf("%q now points at another object: refresh the view and try again", ref.Name)
		}
		out = append(out, r)
	}
	return out, nil
}

// behindRows returns the objects behind rows, for the rows that have one.
// An object that cannot be read (gone, forbidden, unknown kind) is sent as a
// reference without content. kind is their kind ID, empty when they are of
// several kinds.
func behindRows(ctx context.Context, sess *cluster.Session, rows []protocol.Row, perms protocol.PermissionSet) (objs []protocol.Object, kind string) {
	objs = []protocol.Object{}
	mixed := false
	for _, r := range rows {
		if r.Ref == nil {
			continue
		}
		o := protocol.Object{Ref: protocol.Ref{Kind: r.Ref.Kind, Namespace: r.Ref.Namespace, Name: r.Ref.Name}}
		if k, ok := kindByID(sess, r.Ref.Kind); ok {
			if found, err := wireRefs(ctx, sess, k, []resource.Ref{toRef(o.Ref)}, perms); err == nil && len(found) == 1 {
				o = found[0]
			}
		}
		if kind == "" {
			kind = o.Kind
		} else if kind != o.Kind {
			mixed = true
		}
		objs = append(objs, o)
	}
	if mixed {
		kind = ""
	}
	return objs, kind
}

// behindSummary names the objects behind confirmed rows: the writes a
// confirmation covers are on them, so Vigie shows them itself.
func behindSummary(objs []protocol.Object) string {
	if len(objs) == 0 {
		return ""
	}
	const show = 10
	names := make([]string, 0, show+1)
	for i, o := range objs {
		if i == show {
			names = append(names, fmt.Sprintf("and %d more", len(objs)-show))
			break
		}
		names = append(names, protocol.SanitizeLine(toRef(o.Ref).String(), protocol.MaxFieldRunes))
	}
	return "Objects: " + strings.Join(names, ", ")
}
