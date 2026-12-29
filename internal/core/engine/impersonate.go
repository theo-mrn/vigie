package engine

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/theo-mrn/vigie/internal/core/cluster"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// NormalizeImpersonateUser expands "sa:ns/name" and "ns/name" shorthands to
// Kubernetes' canonical "system:serviceaccount:ns:name" username.
func NormalizeImpersonateUser(user string) string {
	u := strings.TrimSpace(user)
	if u == "" {
		return ""
	}
	if strings.HasPrefix(u, "system:") {
		return u
	}
	if rest, ok := strings.CutPrefix(u, "sa:"); ok {
		if ns, name, ok := strings.Cut(rest, "/"); ok && ns != "" && name != "" {
			return "system:serviceaccount:" + ns + ":" + name
		}
	}
	if ns, name, ok := strings.Cut(u, "/"); ok && ns != "" && name != "" && !strings.Contains(name, "/") {
		return "system:serviceaccount:" + ns + ":" + name
	}
	return u
}

// Impersonate opens a temporary read-only session on the active context with
// Kubernetes API impersonation headers configured.
func (e *engine) Impersonate(ctx context.Context, user string, groups []string) (SessionInfo, error) {
	normUser := NormalizeImpersonateUser(user)
	var cleanGroups []string
	for _, g := range groups {
		if g = strings.TrimSpace(g); g != "" {
			cleanGroups = append(cleanGroups, g)
		}
	}
	imp := cluster.Impersonation{User: normUser, Groups: cleanGroups}
	if !imp.Active() {
		return SessionInfo{}, fmt.Errorf("impersonate: user or group is required")
	}

	cur, _ := e.current()
	if cur == nil {
		return SessionInfo{}, ErrNoSession
	}
	baseCtx := cur.baseContext
	if baseCtx == "" {
		baseCtx = cur.name
	}
	sess, err := e.mgr.OpenTemporary(ctx, baseCtx, imp)
	if err != nil {
		return SessionInfo{}, fmt.Errorf("impersonate %s: %w", imp.Label(), err)
	}
	st := &state{
		name:          baseCtx,
		baseContext:   baseCtx,
		impersonating: true,
		sess:          sess,
		rows:          map[rowKey]*rowCache{},
		crd:           map[string]render.Renderer{},
		crdGen:        map[string]uint64{},
		crdPending:    map[string]bool{},
		crdRetry:      map[string]time.Time{},
	}

	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		sess.Close()
		return SessionInfo{}, ErrNoSession
	}
	var prevTemp *cluster.Session
	if e.active != nil && e.active.impersonating {
		prevTemp = e.active.sess
	}
	e.active = st
	e.startErr = nil
	e.id++
	id := e.id
	e.mu.Unlock()

	if prevTemp != nil {
		prevTemp.Close()
	}
	sess.Cache().Status(resource.Namespaces, "")
	e.refreshAccess(st, sess.Namespace)
	e.pluginsContextChanged()
	return e.info(st, id), nil
}

// ClearImpersonation closes any temporary impersonated session and switches
// back to the real user on the underlying context.
func (e *engine) ClearImpersonation(ctx context.Context) (SessionInfo, error) {
	cur, _ := e.current()
	if cur == nil {
		return SessionInfo{}, ErrNoSession
	}
	baseCtx := cur.baseContext
	if baseCtx == "" {
		baseCtx = cur.name
	}
	if !cur.impersonating {
		e.mu.RLock()
		id := e.id
		e.mu.RUnlock()
		return e.info(cur, id), nil
	}
	return e.SwitchContext(ctx, baseCtx)
}

// sessionFor returns the open session acting on a context: the impersonated
// one while it is active there, else the warm session of the real user.
// Actions and plugins resolve sessions by context name, so this is what keeps
// them on the identity shown in the header.
func (e *engine) sessionFor(name string) (*cluster.Session, bool) {
	if st, _ := e.current(); st != nil && st.impersonating && st.name == name {
		return st.sess, true
	}
	return e.mgr.Get(name)
}

// impersonatingOn reports whether the active session impersonates on name.
func (e *engine) impersonatingOn(name string) bool {
	st, _ := e.current()
	return st != nil && st.impersonating && st.name == name
}

// sessionOpen reports whether st's session is still in use. An impersonated
// session is not in the manager's pool: it lives as long as it is active.
func (e *engine) sessionOpen(st *state) bool {
	if st.impersonating {
		cur, _ := e.current()
		return cur == st
	}
	s, ok := e.mgr.Get(st.name)
	return ok && s == st.sess
}
