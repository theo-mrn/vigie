package plugin

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/types"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/plugin/host"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

// ErrUnknownContribution is returned for a tab, command or view ID no
// active plugin provides.
var ErrUnknownContribution = fmt.Errorf("unknown plugin contribution")

// Tab is a rendered plugin detail tab: key/value sections and text lines
// (Section.Text, one line per element, marked as code).
type Tab struct {
	Details render.Details
	Lines   [][]render.Cell
}

// RenderTab renders a plugin detail tab for one object of the active
// context (details/render).
func (m *Manager) RenderTab(ctx context.Context, tabID string, ref resource.Ref) (Tab, error) {
	t, ok := m.tab(tabID)
	if !ok {
		return Tab{}, fmt.Errorf("%w: tab %q", ErrUnknownContribution, tabID)
	}
	in, err := m.instance(t.Plugin)
	if err != nil {
		return Tab{}, err
	}
	sess, err := m.session("")
	if err != nil {
		return Tab{}, err
	}
	p := protocol.DetailsRenderParams{Tab: tabID, Context: sess.Context}
	if viewID, ok := resource.ParseViewRowKind(ref.Kind); ok {
		rows, err := m.rows.get(viewID, sess.Context, []resource.Ref{ref})
		if err != nil {
			return Tab{}, err
		}
		p.View, p.Row = viewID, &rows[0]
		if objs, _ := behindRows(ctx, sess, rows, in.Permissions()); len(objs) > 0 {
			p.Object = objs[0]
		}
	} else {
		k, ok := kindByID(sess, ref.Kind)
		if !ok {
			return Tab{}, fmt.Errorf("unknown kind %q", ref.Kind)
		}
		objs, err := wireRefs(ctx, sess, k, []resource.Ref{ref}, in.Permissions())
		if err != nil {
			return Tab{}, err
		}
		p.Object = objs[0]
	}
	var d protocol.Details
	if err := in.Call(ctx, protocol.MethodDetailsRender, tabID, p, &d); err != nil {
		return Tab{}, err
	}
	for _, s := range d.Sections {
		for _, f := range s.Fields {
			// A plugin reading a manifest does not know which kinds have no
			// namespace.
			if f.Link == nil || f.Link.Namespace == "" {
				continue
			}
			if k, ok := kindByID(sess, f.Link.Kind); ok && !k.Namespaced {
				f.Link.Namespace = ""
			}
		}
	}
	return toTab(d, time.Now()), nil
}

// hookError is the error of an action or a command, as the user reads it.
// An error the plugin returned itself ("auto-sync is on: suspend it first")
// is its message, without the protocol's code; so is one that already says
// it ("web: Forbidden: …").
type hookError struct {
	plugin string
	err    error
}

func (e hookError) Error() string {
	var pe *protocol.Error
	if errors.As(e.err, &pe) && pe.Message != "" &&
		(pe.Code == protocol.CodeInternalError || strings.Contains(pe.Message, pe.Code.String())) {
		return "plugin " + e.plugin + ": " + pe.Message
	}
	return "plugin " + e.plugin + ": " + e.err.Error()
}

func (e hookError) Unwrap() error { return e.err }

const maxTabRefresh = 3600 // seconds

func toTab(d protocol.Details, now time.Time) Tab {
	var out Tab
	if d.RefreshSeconds > 0 {
		out.Details.RefreshAfter = time.Duration(min(d.RefreshSeconds, maxTabRefresh)) * time.Second
	}
	for _, s := range d.Sections {
		title := protocol.SanitizeLine(s.Title, protocol.MaxCellRunes)
		if len(s.Fields) > 0 || s.Text == "" {
			sec := render.Section{Title: title}
			for _, f := range s.Fields {
				rf := render.Field{
					Key:    protocol.SanitizeLine(f.Key, protocol.MaxFieldRunes),
					Value:  protocol.SanitizeLine(f.Value, protocol.MaxFieldRunes),
					Health: render.ParseHealth(string(f.Health)),
					Attr:   toAttr(f.Attrs),
				}
				if !f.Time.IsZero() {
					tpl := protocol.SanitizeLine(f.Template, protocol.MaxCellRunes)
					if tpl == "" {
						tpl = render.AgePlaceholder
					}
					rf.Value = strings.Replace(tpl, render.AgePlaceholder, render.FormatAge(f.Time, now), 1)
				}
				if f.Link != nil && protocol.ValidKindID(f.Link.Kind) {
					l := toRef(*f.Link)
					rf.Link = &l
				}
				if f.URL != "" && rf.Value == "" {
					rf.Value, rf.Attr = protocol.SanitizeLine(f.URL, protocol.MaxFieldRunes), rf.Attr|render.AttrCode
				}
				sec.Fields = append(sec.Fields, rf)
			}
			out.Details.Sections = append(out.Details.Sections, sec)
		}
		if s.Text != "" {
			if len(s.Fields) > 0 || title != "" {
				out.Lines = append(out.Lines, []render.Cell{{Text: title, Attr: render.AttrEmphasis}})
			}
			for _, l := range strings.Split(protocol.SanitizeBlock(s.Text, protocol.MaxBlockBytes), "\n") {
				out.Lines = append(out.Lines, []render.Cell{{Text: strings.ReplaceAll(l, "\t", "    "), Attr: render.AttrCode}})
			}
		}
	}
	return out
}

// RunCommand runs a palette command (command/run). Its writes are always
// confirmed: a command has no confirmed targets.
func (m *Manager) RunCommand(ctx context.Context, id string, sel action.Target) (action.Result, error) {
	c, ok := m.command(id)
	if !ok {
		return action.Result{}, fmt.Errorf("%w: command %q", ErrUnknownContribution, id)
	}
	in, err := m.instance(c.Plugin)
	if err != nil {
		return action.Result{}, err
	}
	sess, err := m.session(sel.Context)
	if err != nil {
		return action.Result{}, err
	}
	p := protocol.CommandRunParams{Command: id, Context: sess.Context, Namespace: m.backend.Namespace()}
	if viewID, ok := resource.ParseViewRowKind(sel.Kind.ID()); ok {
		// A command gets the objects behind the rows, not the rows: they
		// may be those of another plugin's view.
		if rows, err := m.rows.get(viewID, sess.Context, sel.Refs); err == nil {
			p.Selection, p.Kind = behindRows(ctx, sess, rows, in.Permissions())
		}
	} else if sel.Kind.GVR.Resource != "" {
		p.Kind = sel.Kind.ID()
		if len(sel.Refs) > 0 {
			if p.Selection, err = wireRefs(ctx, sess, sel.Kind, sel.Refs, in.Permissions()); err != nil {
				return action.Result{}, err
			}
		}
	}
	token, release, err := m.Shared().NewRunToken(host.RunScope{Plugin: c.Plugin, Command: id, Context: sess.Context})
	if err != nil {
		return action.Result{}, err
	}
	defer release()
	p.RunToken = token
	var res protocol.RunResult
	if err := in.Call(ctx, protocol.MethodCommandRun, id, p, &res); err != nil {
		return action.Result{}, hookError{c.Plugin, err}
	}
	return action.Result{
		Message: protocol.SanitizeLine(res.Message, protocol.MaxCellRunes),
		Output:  protocol.SanitizeBlock(res.Output, protocol.MaxBlockBytes),
	}, nil
}

// View is the content of a plugin view.
type View struct {
	Columns []render.Column
	Rows    []render.Row
	Refs    map[types.UID]resource.Ref // rows pointing at an object
	// RowKind is the pseudo-kind of the rows when the plugin has actions or
	// detail tabs for them (zero otherwise).
	RowKind resource.Kind
}

// ViewRows returns the content of a plugin view (view/rows).
func (m *Manager) ViewRows(ctx context.Context, viewID string) (View, error) {
	v, ok := m.view(viewID)
	if !ok {
		return View{}, fmt.Errorf("%w: view %q", ErrUnknownContribution, viewID)
	}
	sess, err := m.session("")
	if err != nil {
		return View{}, err
	}
	var res protocol.ViewRowsResult
	if err := m.Call(ctx, v.Plugin, protocol.MethodViewRows, viewID, protocol.ViewRowsParams{
		View: viewID, Context: sess.Context, Namespace: m.backend.Namespace(),
	}, &res); err != nil {
		return View{}, err
	}
	out := View{Refs: map[types.UID]resource.Ref{}}
	if m.current().rowTargets(v) {
		out.RowKind = resource.ViewRowKind(viewID)
	}
	for _, c := range v.Columns {
		ci := ColumnInfo{ID: c.ID, Plugin: v.Plugin, Title: c.Title, MinWidth: c.MinWidth, Flex: c.Flex}
		if c.Align == "right" {
			ci.Align = render.AlignRight
		}
		out.Columns = append(out.Columns, ci.Column())
	}
	last := make(map[string]protocol.Row, len(res.Rows))
	for _, r := range res.Rows {
		if r.ID != protocol.SanitizeLine(r.ID, protocol.MaxCellRunes) || r.ID == "" {
			continue // the ID is shown in confirmations: no rewriting it
		}
		if _, dup := last[r.ID]; dup {
			continue
		}
		if r.Ref != nil && (!protocol.ValidKindID(r.Ref.Kind) || r.Ref.Name == "") {
			r.Ref = nil
		}
		last[r.ID] = r
		row := render.Row{UID: rowUID(r.ID, r.Ref), Name: r.ID, Health: render.ParseHealth(string(r.Health))}
		if r.Ref != nil {
			ref := toRef(*r.Ref)
			out.Refs[row.UID] = ref
			if out.RowKind.GVR.Resource == "" {
				row.Name, row.Namespace = ref.Name, ref.Namespace
			}
		}
		for _, c := range v.Columns {
			row.Cells = append(row.Cells, toCell(r.Cells[c.ID]))
		}
		out.Rows = append(out.Rows, row)
	}
	m.rows.put(viewID, sess.Context, last)
	return out, nil
}

// SegmentValue is the current value of a status segment.
type SegmentValue struct {
	ID, Plugin, Text string
	Health           render.Health
}

type segmentKey struct{ context, plugin, segment string }

type segmentEntry struct {
	value    SegmentValue
	ok       bool
	fetched  time.Time
	inflight bool
}

// segmentCache holds status segment values, refreshed in the background.
type segmentCache struct {
	m       *Manager
	mu      sync.Mutex
	entries map[segmentKey]*segmentEntry
}

func newSegmentCache(m *Manager) *segmentCache {
	return &segmentCache{m: m, entries: map[segmentKey]*segmentEntry{}}
}

// StatusSegments returns the current segments of the active context (from
// cache; stale ones are refreshed in the background). Segments with an
// empty text are hidden.
func (m *Manager) StatusSegments() []SegmentValue {
	b := m.currentBackend()
	if b == nil {
		return nil
	}
	info, ok := b.Active()
	if !ok {
		return nil
	}
	set, segs := m.current(), m.Segments()
	for i := range segs {
		segs[i].Refresh = set.ttl(segs[i].Plugin, segs[i].Refresh)
	}
	return m.segments.values(info, segs)
}

func (c *segmentCache) values(info protocol.SessionInfo, segs []SegmentInfo) []SegmentValue {
	now := time.Now()
	var out []SegmentValue
	var refresh []segmentKey
	c.mu.Lock()
	for _, s := range segs {
		key := segmentKey{context: info.Context, plugin: s.Plugin, segment: s.ID}
		e := c.entries[key]
		if e == nil {
			e = &segmentEntry{}
			c.entries[key] = e
		}
		if e.ok && e.value.Text != "" {
			out = append(out, e.value)
		}
		if !e.inflight && now.Sub(e.fetched) >= s.Refresh {
			e.inflight = true
			refresh = append(refresh, key)
		}
	}
	c.mu.Unlock()
	for _, key := range refresh {
		if !c.m.goBackground(func(ctx context.Context) { c.refresh(ctx, key, info.Namespace) }) {
			c.mu.Lock()
			if e := c.entries[key]; e != nil {
				e.inflight = false
			}
			c.mu.Unlock()
		}
	}
	return out
}

func (c *segmentCache) refresh(ctx context.Context, key segmentKey, ns string) {
	var res protocol.StatusRenderResult
	err := c.m.callInTurn(ctx, key.plugin, protocol.MethodStatusRender, key.segment, protocol.StatusRenderParams{
		Segment: key.segment, Context: key.context, Namespace: ns,
	}, &res)
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.entries[key]
	if e == nil {
		return
	}
	e.inflight, e.fetched = false, time.Now()
	if err != nil {
		e.ok = false
		return
	}
	cell := toCell(res.Cell)
	e.ok = true
	e.value = SegmentValue{ID: key.segment, Plugin: key.plugin, Text: cell.Text, Health: cell.Health}
}

// invalidate forgets every value (context or namespace changed).
func (c *segmentCache) invalidate() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, e := range c.entries {
		e.fetched = time.Time{}
	}
}

func (c *segmentCache) dropPlugin(plugin string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k := range c.entries {
		if k.plugin == plugin {
			delete(c.entries, k)
		}
	}
}
