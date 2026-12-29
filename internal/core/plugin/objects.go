package plugin

import (
	"context"
	"fmt"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"

	"github.com/theo-mrn/vigie/internal/core/cluster"
	"github.com/theo-mrn/vigie/internal/core/plugin/host"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/internal/core/security"
	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

// fetchTimeout bounds the API read of a hook target missing from the cache.
const fetchTimeout = 10 * time.Second

func kindByID(sess *cluster.Session, id string) (resource.Kind, bool) { return host.KindByID(sess, id) }

// session returns an open session ("" = the active context).
func (m *Manager) session(contextName string) (*cluster.Session, error) {
	if m.backend == nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "plugins are not attached")
	}
	if contextName == "" {
		info, ok := m.backend.Active()
		if !ok {
			return nil, protocol.NewError(protocol.CodeUnavailable, "no active context")
		}
		contextName = info.Context
	}
	sess, ok := m.backend.Session(contextName)
	if !ok || sess == nil {
		return nil, protocol.Errorf(protocol.CodeUnavailable, "context %q is not open", contextName)
	}
	return sess, nil
}

// fetch returns one object: from the cache when its informer is synced
// (Secrets for plugins allowed to see values come from the API: the cache
// strips them), otherwise from the API with the user's credentials.
func fetch(ctx context.Context, sess *cluster.Session, k resource.Kind, ref resource.Ref, perms protocol.PermissionSet) (runtime.Object, error) {
	ns := ref.Namespace
	if !k.Namespaced {
		ns = ""
	}
	if c := sess.Cache(); c != nil && (k.ID() != protocol.SecretsKind || !perms.RevealsSecrets()) {
		if (c.IsRunning(k, "") || (ns != "" && c.IsRunning(k, ns))) && c.Status(k, ns).Synced {
			if obj, err := c.Get(k, ns, ref.Name); err == nil {
				return obj, nil
			}
		}
	}
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	rc := sess.Dynamic().Resource(k.GVR)
	var obj runtime.Object
	var err error
	if k.Namespaced {
		obj, err = rc.Namespace(ns).Get(ctx, ref.Name, metav1.GetOptions{})
	} else {
		obj, err = rc.Get(ctx, ref.Name, metav1.GetOptions{})
	}
	if err != nil {
		return nil, host.MapAPIError(err)
	}
	return obj, nil
}

// wireRefs fetches objects and converts them for a plugin.
func wireRefs(ctx context.Context, sess *cluster.Session, k resource.Kind, refs []resource.Ref, perms protocol.PermissionSet) ([]protocol.Object, error) {
	out := make([]protocol.Object, 0, len(refs))
	for _, ref := range refs {
		obj, err := fetch(ctx, sess, k, ref, perms)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", ref, err)
		}
		o, err := host.WireObject(k, obj, perms, nil)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, nil
}

// toRef converts a wire reference.
func toRef(r protocol.Ref) resource.Ref {
	return resource.Ref{Kind: r.Kind, Namespace: r.Namespace, Name: r.Name, UID: types.UID(r.UID)}
}

// toCell converts a plugin cell into a render cell, sanitized: text and
// template bounded and stripped of control characters, unknown health and
// attributes ignored, a template only with a time.
func toCell(c protocol.Cell) render.Cell {
	out := render.Cell{
		Text:   protocol.SanitizeLine(c.Text, protocol.MaxCellRunes),
		Health: render.ParseHealth(string(c.Health)),
		Attr:   toAttr(c.Attrs),
		Time:   c.Time,
	}
	if !c.Time.IsZero() && c.Template != "" {
		t := protocol.SanitizeLine(c.Template, protocol.MaxCellRunes)
		if strings.Count(t, render.AgePlaceholder) <= 1 {
			out.Template = t
		}
	}
	return out
}

func toAttr(attrs []protocol.Attr) render.Attr {
	var a render.Attr
	for _, x := range attrs {
		switch x {
		case protocol.AttrEmphasis:
			a |= render.AttrEmphasis
		case protocol.AttrMuted:
			a |= render.AttrMuted
		case protocol.AttrCode:
			a |= render.AttrCode
		}
	}
	return a
}

// toFinding converts a plugin finding (sanitized). def is the severity
// used when the plugin sends an invalid one.
func toFinding(plugin, defaultRule string, def security.Severity, f protocol.Finding) security.Finding {
	sev := def
	if f.Severity.Valid() {
		sev = security.ParseSeverity(string(f.Severity))
	}
	id := f.RuleID
	if id == "" {
		id = defaultRule
	}
	return security.Finding{
		RuleID:   protocol.SanitizeLine(id, protocol.MaxCellRunes),
		Severity: sev,
		Target:   toRef(f.Target),
		Title:    protocol.SanitizeLine(f.Title, protocol.MaxCellRunes),
		Detail:   protocol.SanitizeBlock(f.Detail, 64<<10),
		Fix:      protocol.SanitizeBlock(f.Fix, 64<<10),
		Source:   source(plugin).String(),
	}
}
