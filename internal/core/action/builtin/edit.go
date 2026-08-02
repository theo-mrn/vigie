package builtin

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/yaml"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// FieldManager is the field manager of every write made by Vigie.
const FieldManager = "vigie"

// maxEditSize caps the edited file read back.
const maxEditSize = 8 << 20

// lastAppliedAnnotation is kubectl's client-side apply annotation, hidden
// from the editor (and so left untouched).
const lastAppliedAnnotation = "kubectl.kubernetes.io/last-applied-configuration"

// serverMetadata are metadata fields set by the API server: hidden from
// the editor and never applied.
var serverMetadata = []string{
	"managedFields", "resourceVersion", "uid", "creationTimestamp", "generation",
	"selfLink", "deletionTimestamp", "deletionGracePeriodSeconds",
}

// editAction opens a fresh copy of an object in $EDITOR. Closing the editor
// with changes yields a follow-up plan (internal.resource.edit-apply) whose
// preview is the unified diff; nothing is written before that plan is
// confirmed.
//
// The flow is: Run fetches the object from the API (not the cache: the
// cache strips fields), writes it to a 0600 file in a fresh 0700 temp
// directory and returns the editor as Result.Terminal; Then reads the file
// back, removes the directory (in every path), and returns "no changes",
// a user-facing YAML error, or Result.Next.
//
// Secrets are refused: editing them would write their decoded values to
// disk in clear text, and the cache only holds masked values.
//
// resource.edit itself does not write (Writes: false), so it asks for no
// confirmation; it is WriteIntent, so read-only mode hides and blocks it,
// and the apply step is a confirmed, audited write.
type editAction struct {
	env   *env
	store *editStore
}

func (a *editAction) Descriptor() action.Descriptor {
	return descriptor(action.Descriptor{ID: IDEdit, Title: "Edit", Key: "e", WriteIntent: true})
}

func (a *editAction) Applies(k resource.Kind) bool {
	return isAPIKind(k) && k.Can("patch") && k.Can("get")
}

func refuseSecret(k resource.Kind) error {
	if is(k, resource.Secrets) {
		return userErrorf("editing Secrets is disabled: Vigie would have to write their decoded values to a temporary file in clear text (use kubectl edit if you accept that)")
	}
	return nil
}

func (a *editAction) Preview(ctx context.Context, t action.Target) (action.Preview, error) {
	if err := refuseSecret(t.Kind); err != nil {
		return action.Preview{}, err
	}
	r := t.Refs[0]
	return action.Preview{Summary: fmt.Sprintf(
		"Open %s %s (context %s) in %s.\nYour changes are shown as a diff and applied (server-side apply, field manager %q) only after you confirm.",
		kindLabel(t.Kind), refLabel(r), t.Context, a.env.editorName(), FieldManager)}, nil
}

// editorArgv returns the editor command: $KUBE_EDITOR, $EDITOR, $VISUAL,
// then vi (notepad on Windows), split into words without a shell.
func (e *env) editorArgv() ([]string, error) {
	for _, name := range []string{"KUBE_EDITOR", "EDITOR", "VISUAL"} {
		if v := strings.TrimSpace(e.Getenv(name)); v != "" {
			argv, err := splitWords(v)
			if err != nil {
				return nil, userErrorf("$%s: %v", name, err)
			}
			if len(argv) > 0 {
				return argv, nil
			}
		}
	}
	if runtime.GOOS == "windows" {
		return []string{"notepad"}, nil
	}
	return []string{"vi"}, nil
}

func (e *env) editorName() string {
	argv, err := e.editorArgv()
	if err != nil || len(argv) == 0 {
		return "your editor"
	}
	return filepath.Base(argv[0])
}

func (a *editAction) Run(ctx context.Context, t action.Target) (action.Result, error) {
	if err := refuseSecret(t.Kind); err != nil {
		return action.Result{}, err
	}
	sess, err := a.env.session(ctx, t)
	if err != nil {
		return action.Result{}, err
	}
	dyn := sess.Dynamic()
	if dyn == nil {
		return action.Result{}, errors.New("edit is not available for this session (no dynamic client)")
	}
	r := t.Refs[0]
	rctx, cancel := withTimeout(ctx)
	live, err := resourceClient(dyn, t.Kind, r.Namespace).Get(rctx, r.Name, metav1.GetOptions{})
	cancel()
	if err != nil {
		return action.Result{}, friendly(err, op{verb: "get", resource: t.Kind.GVR.Resource, namespace: r.Namespace, name: r.Name})
	}
	doc, err := normalize(editable(live.Object))
	if err != nil {
		return action.Result{}, err
	}
	docYAML, err := yaml.Marshal(doc)
	if err != nil {
		return action.Result{}, fmt.Errorf("render %s as YAML: %w", refLabel(r), err)
	}
	argv, err := a.env.editorArgv()
	if err != nil {
		return action.Result{}, err
	}

	dir, err := os.MkdirTemp(a.env.TempDir, "vigie-edit-") // 0700
	if err != nil {
		return action.Result{}, fmt.Errorf("create temp dir: %w", err)
	}
	path := filepath.Join(dir, safeFileName(kindLabel(t.Kind)+"-"+r.Name)+".yaml")
	header := fmt.Sprintf("# Editing %s %s (context %s).\n"+
		"# Save and quit to see the diff before anything is applied; quit without saving to cancel.\n"+
		"# status, managedFields and server-set metadata are not shown and cannot be edited.\n",
		kindLabel(t.Kind), refLabel(r), t.Context)
	if err := writePrivateFile(path, append([]byte(header), docYAML...)); err != nil {
		_ = os.RemoveAll(dir)
		return action.Result{}, err
	}
	editor, err := newProcCommand(append(argv, path), a.env.Environ())
	if err != nil {
		_ = os.RemoveAll(dir)
		return action.Result{}, err
	}
	pe := &pendingEdit{
		context: t.Context, kind: t.Kind, ref: r,
		apiVersion: live.GetAPIVersion(), kindName: live.GetKind(),
		rv: live.GetResourceVersion(), orig: doc, origYAML: string(docYAML),
	}
	then := func(ctx context.Context, termErr error) (action.Result, error) {
		defer os.RemoveAll(dir) // best effort; the file is 0600 in a 0700 dir
		if termErr != nil {
			return action.Result{}, userErrorf("editor failed, nothing was changed: %v", termErr)
		}
		data, err := readLimited(path, maxEditSize)
		if err != nil {
			return action.Result{}, fmt.Errorf("read edited file: %w", err)
		}
		return a.afterEdit(pe, data)
	}
	return action.Result{Terminal: editor, Then: then}, nil
}

// afterEdit compares the edited file with the original and returns either
// "no changes" or the apply plan.
func (a *editAction) afterEdit(pe *pendingEdit, data []byte) (action.Result, error) {
	if len(bytes.TrimSpace(stripComments(data))) == 0 {
		return action.Result{Message: "Edit cancelled (empty file)"}, nil
	}
	jsonData, err := yaml.YAMLToJSON(data)
	if err != nil {
		return action.Result{}, userErrorf("invalid YAML, your changes were discarded: %v", err)
	}
	edited, err := decodeJSONObject(jsonData)
	if err != nil {
		return action.Result{}, userErrorf("invalid YAML, your changes were discarded: %v", err)
	}
	if reflect.DeepEqual(pe.orig, edited) {
		return action.Result{Message: "No changes"}, nil
	}
	if err := checkIdentity(pe, edited); err != nil {
		return action.Result{}, err
	}
	pe.edited = edited
	pe.applyCfg = changedTree(pe.orig, edited)
	pe.removals = removalPatch(pe.orig, edited)
	if len(pe.applyCfg) == 0 && len(pe.removals) == 0 {
		return action.Result{Message: "No changes"}, nil
	}
	editedYAML, err := yaml.Marshal(edited)
	if err != nil {
		return action.Result{}, fmt.Errorf("render edited object: %w", err)
	}
	name := pe.kind.ID() + "/" + refLabel(pe.ref)
	pe.diff = unifiedDiff(name+" (live)", name+" (edited)", pe.origYAML, string(editedYAML))
	token, err := a.store.put(pe)
	if err != nil {
		return action.Result{}, err
	}
	next := a.store.plan(pe, token, false, "")
	return action.Result{Message: "Review your changes", Next: &next}, nil
}

// checkIdentity refuses edits of apiVersion, kind, name or namespace.
func checkIdentity(pe *pendingEdit, edited map[string]any) error {
	md, _ := edited["metadata"].(map[string]any)
	name, _ := md["name"].(string)
	ns, _ := md["namespace"].(string)
	av, _ := edited["apiVersion"].(string)
	kind, _ := edited["kind"].(string)
	switch {
	case av != pe.apiVersion || kind != pe.kindName:
		return userErrorf("apiVersion and kind cannot be changed (%s %s), nothing was changed", pe.apiVersion, pe.kindName)
	case name != pe.ref.Name:
		return userErrorf("metadata.name cannot be changed (%s), nothing was changed", pe.ref.Name)
	case ns != pe.ref.Namespace:
		return userErrorf("metadata.namespace cannot be changed (%q), nothing was changed", pe.ref.Namespace)
	}
	return nil
}

// editApplyAction applies a pending edit: server-side apply of the added
// and changed fields (field manager "vigie", resourceVersion precondition),
// then a JSON merge patch for removed fields (server-side apply cannot
// remove fields that other managers own). It is internal: planned only
// through resource.edit's Result.Next.
type editApplyAction struct {
	env   *env
	store *editStore
}

func (a *editApplyAction) Descriptor() action.Descriptor {
	return descriptor(action.Descriptor{
		ID: IDEditApply, Title: "Apply edit", Writes: true,
		Params: []action.Param{
			{Name: "edit", Prompt: "Pending edit"},
			{Name: "force", Prompt: "Take ownership of conflicting fields? yes/no", Default: "false"},
		},
	})
}

func (a *editApplyAction) Applies(k resource.Kind) bool {
	return isAPIKind(k) && k.Can("patch") && !is(k, resource.Secrets)
}

func (a *editApplyAction) pending(t action.Target) (*pendingEdit, error) {
	pe, ok := a.store.get(t.Params["edit"])
	if !ok {
		return nil, userErrorf("this edit expired or was already applied: edit the object again")
	}
	if pe.context != t.Context || pe.kind.ID() != t.Kind.ID() || len(t.Refs) != 1 ||
		t.Refs[0].Namespace != pe.ref.Namespace || t.Refs[0].Name != pe.ref.Name {
		return nil, userErrorf("this edit belongs to another object")
	}
	return pe, nil
}

func (a *editApplyAction) Preview(ctx context.Context, t action.Target) (action.Preview, error) {
	pe, err := a.pending(t)
	if err != nil {
		return action.Preview{}, err
	}
	force, err := parseBool("force", t.Params["force"])
	if err != nil {
		return action.Preview{}, err
	}
	return a.store.preview(pe, force, ""), nil
}

func (a *editApplyAction) Run(ctx context.Context, t action.Target) (action.Result, error) {
	pe, err := a.pending(t)
	if err != nil {
		return action.Result{}, err
	}
	token := t.Params["edit"]
	force, err := parseBool("force", t.Params["force"])
	if err != nil {
		return action.Result{}, err
	}
	sess, err := a.env.session(ctx, t)
	if err != nil {
		return action.Result{}, err
	}
	dyn := sess.Dynamic()
	if dyn == nil {
		return action.Result{}, errors.New("edit is not available for this session (no dynamic client)")
	}
	r := pe.ref
	o := op{verb: "apply", resource: t.Kind.GVR.Resource, namespace: r.Namespace, name: r.Name}
	client := resourceClient(dyn, t.Kind, r.Namespace)
	rv := pe.rv

	if len(pe.applyCfg) > 0 {
		cfg := deepCopyMap(pe.applyCfg)
		cfg["apiVersion"], cfg["kind"] = pe.apiVersion, pe.kindName
		md, _ := cfg["metadata"].(map[string]any)
		if md == nil {
			md = map[string]any{}
			cfg["metadata"] = md
		}
		md["name"] = r.Name
		if r.Namespace != "" {
			md["namespace"] = r.Namespace
		}
		md["resourceVersion"] = rv // the object must not have changed since it was opened
		u := &unstructured.Unstructured{}
		if err := u.UnmarshalJSON(mustJSON(cfg)); err != nil {
			return action.Result{}, fmt.Errorf("build apply configuration: %w", err)
		}
		rctx, cancel := withTimeout(ctx)
		out, err := client.Apply(rctx, r.Name, u, metav1.ApplyOptions{FieldManager: FieldManager, Force: force})
		cancel()
		if err != nil {
			if isFieldConflict(err) {
				conflicts := conflictText(err)
				next := a.store.plan(pe, token, true, conflicts)
				return action.Result{Next: &next}, &userError{
					msg:   fmt.Sprintf("nothing was applied: fields owned by other managers would change: %s (confirm the forced apply to take them over)", conflicts),
					cause: err,
				}
			}
			if isConflictErr(err) {
				a.store.drop(token)
				return action.Result{}, &userError{
					msg:   fmt.Sprintf("%s %s was modified since you opened it: nothing was applied, edit it again", kindLabel(t.Kind), refLabel(r)),
					cause: err,
				}
			}
			return action.Result{}, friendly(err, o)
		}
		rv = out.GetResourceVersion()
	}

	if len(pe.removals) > 0 {
		patch := deepCopyMap(pe.removals)
		md, _ := patch["metadata"].(map[string]any)
		if md == nil {
			md = map[string]any{}
			patch["metadata"] = md
		}
		md["resourceVersion"] = rv
		rctx, cancel := withTimeout(ctx)
		_, err := client.Patch(rctx, r.Name, types.MergePatchType, mustJSON(patch), metav1.PatchOptions{FieldManager: FieldManager})
		cancel()
		if err != nil {
			a.store.drop(token)
			prefix := ""
			if len(pe.applyCfg) > 0 {
				prefix = "changes applied, but "
			}
			if isConflictErr(err) {
				return action.Result{}, &userError{msg: prefix + "removing fields failed: the object was modified meanwhile, edit it again", cause: err}
			}
			return action.Result{}, &userError{msg: prefix + "removing fields failed: " + friendly(err, op{verb: "patch", resource: o.resource, namespace: o.namespace, name: o.name}).Error(), cause: err}
		}
	}
	a.store.drop(token)
	return action.Result{Message: fmt.Sprintf("Applied your changes to %s %s", kindLabel(t.Kind), refLabel(r))}, nil
}

// isConflictErr reports an optimistic concurrency failure (resourceVersion
// precondition); field ownership conflicts are tested first.
func isConflictErr(err error) bool { return apierrors.IsConflict(err) }

// pendingEdit is an edit waiting for its apply plan to be confirmed.
type pendingEdit struct {
	context    string
	kind       resource.Kind
	ref        resource.Ref
	apiVersion string
	kindName   string
	rv         string         // resourceVersion when the editor opened
	orig       map[string]any // editable document (normalized JSON)
	origYAML   string
	edited     map[string]any
	applyCfg   map[string]any // added/changed fields (server-side apply)
	removals   map[string]any // JSON merge patch for removed fields
	diff       string
	expires    time.Time
}

// editStore holds pending edits by random token, for EditTTL. It is owned
// by the registered actions (no global state).
type editStore struct {
	env   *env
	mu    sync.Mutex
	edits map[string]*pendingEdit
}

func newEditStore(e *env) *editStore { return &editStore{env: e, edits: map[string]*pendingEdit{}} }

func (s *editStore) put(pe *pendingEdit) (string, error) {
	b := make([]byte, 16)
	if _, err := io.ReadFull(s.env.Rand, b); err != nil {
		return "", fmt.Errorf("edit token: %w", err)
	}
	token := hex.EncodeToString(b)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweepLocked()
	pe.expires = s.env.Now().Add(EditTTL)
	s.edits[token] = pe
	return token, nil
}

func (s *editStore) get(token string) (*pendingEdit, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweepLocked()
	pe, ok := s.edits[token]
	return pe, ok
}

func (s *editStore) drop(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.edits, token)
}

func (s *editStore) sweepLocked() {
	now := s.env.Now()
	for k, pe := range s.edits {
		if now.After(pe.expires) {
			delete(s.edits, k)
		}
	}
}

// plan builds the apply plan of a pending edit (the executor fills in the
// guard rails).
func (s *editStore) plan(pe *pendingEdit, token string, force bool, conflicts string) action.Plan {
	params := map[string]string{"edit": token}
	if force {
		params["force"] = "true"
	}
	apply := &editApplyAction{env: s.env, store: s}
	return action.Plan{
		Action:  apply.Descriptor(),
		Target:  action.Target{Context: pe.context, Kind: pe.kind, Refs: []resource.Ref{pe.ref}, Params: params},
		Preview: s.preview(pe, force, conflicts),
	}
}

func (s *editStore) preview(pe *pendingEdit, force bool, conflicts string) action.Preview {
	var b strings.Builder
	fmt.Fprintf(&b, "Apply your changes to %s %s (context %s) with server-side apply (field manager %q).",
		kindLabel(pe.kind), refLabel(pe.ref), pe.context, FieldManager)
	if len(pe.removals) > 0 {
		b.WriteString("\nRemoved fields are deleted with a JSON merge patch (server-side apply cannot remove fields other managers own).")
	}
	b.WriteString("\nRefused if the object changed since you opened it.")
	if force {
		if conflicts != "" {
			fmt.Fprintf(&b, "\nCONFLICTS: %s.", conflicts)
		}
		b.WriteString("\nFORCE: Vigie takes ownership of the conflicting fields; their current managers (controllers, GitOps tools) may change them back.")
	}
	return action.Preview{Summary: b.String(), Diff: pe.diff}
}

// editable returns the part of an object a user may edit: no status, no
// server-set metadata, no last-applied annotation.
func editable(obj map[string]any) map[string]any {
	c := deepCopyMap(obj)
	delete(c, "status")
	if md, ok := c["metadata"].(map[string]any); ok {
		for _, f := range serverMetadata {
			delete(md, f)
		}
		if ann, ok := md["annotations"].(map[string]any); ok {
			delete(ann, lastAppliedAnnotation)
			if len(ann) == 0 {
				delete(md, "annotations")
			}
		}
	}
	return c
}

// normalize round-trips an object through JSON with json.Number, so that
// it compares equal to the same object decoded from the edited YAML.
func normalize(obj map[string]any) (map[string]any, error) {
	b, err := json.Marshal(obj)
	if err != nil {
		return nil, fmt.Errorf("encode object: %w", err)
	}
	return decodeJSONObject(b)
}

func decodeJSONObject(b []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("decode: %w", err)
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, errors.New("the document is not a YAML mapping")
	}
	return m, nil
}

// changedTree returns the fields of edited that are new or different from
// orig, keeping the map structure; lists and scalars are taken whole (their
// merge semantics are unknown without the schema).
func changedTree(orig, edited map[string]any) map[string]any {
	out := map[string]any{}
	for k, ev := range edited {
		if ev == nil {
			continue // "key:" with no value: a removal (removalPatch)
		}
		ov, ok := orig[k]
		if !ok {
			out[k] = ev
			continue
		}
		em, eIsMap := ev.(map[string]any)
		om, oIsMap := ov.(map[string]any)
		if eIsMap && oIsMap {
			if sub := changedTree(om, em); len(sub) > 0 {
				out[k] = sub
			}
			continue
		}
		if !reflect.DeepEqual(ov, ev) {
			out[k] = ev
		}
	}
	return out
}

// removalPatch returns a JSON merge patch that deletes the map keys removed
// in edited (null) and replaces the lists that lost content. A removed map
// is removed key by key, so that fields hidden from the editor survive.
func removalPatch(orig, edited map[string]any) map[string]any {
	out := map[string]any{}
	for k, ov := range orig {
		ev, ok := edited[k]
		if !ok || ev == nil {
			switch om := ov.(type) {
			case nil:
			case map[string]any:
				// Null each visible key, never the whole map: it may hold
				// fields hidden from the editor (last-applied annotation).
				nulls := make(map[string]any, len(om))
				for kk := range om {
					nulls[kk] = nil
				}
				out[k] = nulls
			default:
				out[k] = nil
			}
			continue
		}
		om, oIsMap := ov.(map[string]any)
		em, eIsMap := ev.(map[string]any)
		switch {
		case oIsMap && eIsMap:
			if sub := removalPatch(om, em); len(sub) > 0 {
				out[k] = sub
			}
		case hasRemoval(ov, ev):
			out[k] = ev
		}
	}
	return out
}

// hasRemoval reports whether edited lost something present in orig.
func hasRemoval(orig, edited any) bool {
	switch o := orig.(type) {
	case map[string]any:
		e, ok := edited.(map[string]any)
		if !ok {
			return false // type change: a replacement, handled by apply
		}
		for k, ov := range o {
			ev, ok := e[k]
			if !ok || hasRemoval(ov, ev) {
				return true
			}
		}
	case []any:
		e, ok := edited.([]any)
		if !ok {
			return false
		}
		if len(e) < len(o) {
			return true
		}
		for i := range o {
			if hasRemoval(o[i], e[i]) {
				return true
			}
		}
	}
	return false
}

func deepCopyMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = deepCopyValue(v)
	}
	return out
}

func deepCopyValue(v any) any {
	switch t := v.(type) {
	case map[string]any:
		return deepCopyMap(t)
	case []any:
		out := make([]any, len(t))
		for i := range t {
			out[i] = deepCopyValue(t[i])
		}
		return out
	default:
		return v
	}
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		// Only JSON-decoded values reach here: they always encode.
		return []byte("{}")
	}
	return b
}

// resourceClient returns the dynamic client of a kind in a namespace.
func resourceClient(dyn dynamic.Interface, k resource.Kind, ns string) dynamic.ResourceInterface {
	if k.Namespaced {
		return dyn.Resource(k.GVR).Namespace(ns)
	}
	return dyn.Resource(k.GVR)
}

// writePrivateFile creates path with mode 0600; it fails if it exists.
func writePrivateFile(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("write temp file: %w", err)
	}
	return nil
}

func readLimited(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path) // our own temp file
	if err != nil {
		return nil, err
	}
	defer f.Close() // read-only
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("file larger than %d bytes", limit)
	}
	return data, nil
}

// stripComments drops full-line YAML comments (to detect an emptied file).
func stripComments(data []byte) []byte {
	var out bytes.Buffer
	for _, line := range bytes.Split(data, []byte("\n")) {
		if t := bytes.TrimSpace(line); len(t) > 0 && t[0] != '#' {
			out.Write(line)
			out.WriteByte('\n')
		}
	}
	return out.Bytes()
}

// safeFileName keeps a name usable as a file name.
func safeFileName(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '.', r == '_':
			return r
		}
		return '_'
	}, s)
}
