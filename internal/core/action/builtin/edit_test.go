package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	k8stesting "k8s.io/client-go/testing"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// patchLog records the patches the dynamic fake receives and answers them.
type patchLog struct {
	mu      sync.Mutex
	applies []recordedPatch
	merges  []recordedPatch
	// answer, when set, decides the outcome of an apply.
	answer func(p recordedPatch) error
}

type recordedPatch struct {
	body  map[string]any
	force bool
	fm    string
}

func (l *patchLog) install(f *fixture) {
	f.dyn.PrependReactor("patch", "*", func(a k8stesting.Action) (bool, runtime.Object, error) {
		pa := a.(k8stesting.PatchActionImpl)
		var body map[string]any
		if err := json.Unmarshal(pa.GetPatch(), &body); err != nil {
			return true, nil, err
		}
		rp := recordedPatch{body: body, fm: pa.PatchOptions.FieldManager}
		if pa.PatchOptions.Force != nil {
			rp.force = *pa.PatchOptions.Force
		}
		l.mu.Lock()
		defer l.mu.Unlock()
		out := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "apps/v1", "kind": "Deployment"}}
		out.SetName(pa.GetName())
		out.SetNamespace(pa.GetNamespace())
		switch pa.GetPatchType() {
		case types.ApplyPatchType:
			if l.answer != nil {
				if err := l.answer(rp); err != nil {
					return true, nil, err
				}
			}
			l.applies = append(l.applies, rp)
			out.SetResourceVersion("101")
		case types.MergePatchType:
			l.merges = append(l.merges, rp)
			out.SetResourceVersion("102")
		}
		return true, out, nil
	})
}

func editFixture(t *testing.T, getenv func(string) string) (*fixture, *patchLog) {
	d := deployment("payments", "api", 3)
	d.Labels["tier"] = "backend"
	d.Annotations = map[string]string{"note": "remove-me", corev1.LastAppliedConfigAnnotation: "{}"}
	d.ManagedFields = []metav1.ManagedFieldsEntry{{Manager: "kubectl", Operation: metav1.ManagedFieldsOperationApply}}
	d.Status.Replicas = 3
	sec := &corev1.Secret{ObjectMeta: meta("payments", "db", nil), Data: map[string][]byte{"password": []byte("hunter2")}}
	f := newFixture(t, []runtime.Object{d, sec}, func(dp *Deps) {
		if getenv != nil {
			dp.Getenv = getenv
		}
	})
	l := &patchLog{}
	l.install(f)
	return f, l
}

// openEditor runs resource.edit and returns the result and the temp file.
func openEditor(t *testing.T, f *fixture) (action.Result, string) {
	t.Helper()
	res, err := f.run(IDEdit, target(f.kind(resource.Deployments), nil, ref("payments", "api")))
	if err != nil {
		t.Fatal(err)
	}
	pc, ok := res.Terminal.(*procCommand)
	if !ok || res.Then == nil {
		t.Fatalf("result = %+v", res)
	}
	path := pc.cmd.Args[len(pc.cmd.Args)-1]
	return res, path
}

func TestEditFlow(t *testing.T) {
	f, l := editFixture(t, nil)
	res, path := openEditor(t, f)
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	di, _ := os.Stat(filepath.Dir(path))
	if (posixModes && fi.Mode().Perm() != 0o600) || (posixModes && di.Mode().Perm() != 0o700) {
		t.Fatalf("modes: file %v dir %v", fi.Mode().Perm(), di.Mode().Perm())
	}
	data, _ := os.ReadFile(path)
	content := string(data)
	wantContains(t, content, "# Editing deployment payments/api", "tier: backend", "note: remove-me", "replicas: 3")
	body := stripComments(data)
	for _, hidden := range []string{"managedFields", "resourceVersion", "status:", "uid:", corev1.LastAppliedConfigAnnotation} {
		if strings.Contains(string(body), hidden) {
			t.Fatalf("editor content shows %q:\n%s", hidden, content)
		}
	}

	edited := strings.Replace(content, "tier: backend", "tier: critical\n    team: pay", 1)
	edited = strings.Replace(edited, "    note: remove-me\n", "", 1)
	if err := os.WriteFile(path, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	then, err := res.Then(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Dir(path)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temp dir not removed: %v", err)
	}
	next := then.Next
	if next == nil || next.Action.ID != IDEditApply || next.Confirm != action.ConfirmYesNo {
		t.Fatalf("next = %+v", next)
	}
	if next.Target.Params["force"] != "false" || next.Target.Params["edit"] == "" {
		t.Fatalf("next params = %v", next.Target.Params)
	}
	wantContains(t, next.Preview.Diff, "-    tier: backend", "+    tier: critical", "+    team: pay", "-    note: remove-me")
	wantContains(t, next.Preview.Summary, "server-side apply", "JSON merge patch", "changed since you opened it")

	applied, err := f.exec.Execute(context.Background(), *next)
	if err != nil {
		t.Fatal(err)
	}
	wantContains(t, applied.Message, "Applied your changes to deployment payments/api")
	if len(l.applies) != 1 || len(l.merges) != 1 {
		t.Fatalf("applies=%d merges=%d", len(l.applies), len(l.merges))
	}
	ap := l.applies[0]
	md := ap.body["metadata"].(map[string]any)
	if ap.fm != FieldManager || ap.force || md["resourceVersion"] != "100" || md["name"] != "api" {
		t.Fatalf("apply = %+v", ap)
	}
	labels := md["labels"].(map[string]any)
	if labels["tier"] != "critical" || labels["team"] != "pay" || labels["app"] != nil {
		t.Fatalf("apply labels = %v (only changed fields expected)", labels)
	}
	if _, ok := ap.body["spec"]; ok {
		t.Fatalf("unchanged spec applied: %v", ap.body)
	}
	mp := l.merges[0].body
	mmd := mp["metadata"].(map[string]any)
	if mmd["resourceVersion"] != "101" || mmd["annotations"].(map[string]any)["note"] != nil {
		t.Fatalf("merge patch = %v", mp)
	}
	if _, present := mmd["annotations"].(map[string]any)["note"]; !present {
		t.Fatalf("merge patch must null the removed annotation: %v", mp)
	}

	// The edit is consumed.
	_, err = f.exec.Execute(context.Background(), *next)
	wantErrContains(t, err, "expired or was already applied")
	var audited []string
	for _, e := range f.audit.all() {
		audited = append(audited, e.ActionID+":"+string(e.Result))
	}
	if !reflect.DeepEqual(audited, []string{IDEditApply + ":ok", IDEditApply + ":error"}) {
		t.Fatalf("audit = %v", audited)
	}
}

func TestEditUnchangedInvalidAndEditorError(t *testing.T) {
	f, l := editFixture(t, nil)

	res, path := openEditor(t, f)
	then, err := res.Then(context.Background(), nil)
	if err != nil || then.Message != "No changes" || then.Next != nil {
		t.Fatalf("unchanged: %+v %v", then, err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("temp file left behind")
	}

	res, path = openEditor(t, f)
	_ = os.WriteFile(path, []byte("metadata: [unclosed\n  - x: : y"), 0o600)
	_, err = res.Then(context.Background(), nil)
	wantErrContains(t, err, "invalid YAML, your changes were discarded")
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("temp file left behind after invalid YAML")
	}

	res, path = openEditor(t, f)
	_, err = res.Then(context.Background(), errors.New("exit status 1"))
	wantErrContains(t, err, "editor failed, nothing was changed")
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("temp file left behind after editor error")
	}

	res, path = openEditor(t, f)
	_ = os.WriteFile(path, []byte("# only comments\n"), 0o600)
	then, err = res.Then(context.Background(), nil)
	if err != nil || !strings.Contains(then.Message, "cancelled") {
		t.Fatalf("empty file: %+v %v", then, err)
	}

	res, path = openEditor(t, f)
	data, _ := os.ReadFile(path)
	_ = os.WriteFile(path, []byte(strings.Replace(string(data), "name: api\n", "name: api2\n", 1)), 0o600)
	_, err = res.Then(context.Background(), nil)
	wantErrContains(t, err, "metadata.name cannot be changed")

	if len(l.applies)+len(l.merges) != 0 {
		t.Fatal("nothing must be written")
	}
}

func TestEditSecretRefused(t *testing.T) {
	f, _ := editFixture(t, nil)
	_, err := f.exec.Plan(context.Background(), IDEdit, target(f.kind(resource.Secrets), nil, ref("payments", "db")))
	wantErrContains(t, err, "editing Secrets is disabled")
	if (&editApplyAction{}).Applies(resource.Secrets) {
		t.Fatal("edit-apply must not apply to secrets")
	}
}

func applyNext(t *testing.T, f *fixture, mutate func(string) string) *action.Plan {
	t.Helper()
	res, path := openEditor(t, f)
	data, _ := os.ReadFile(path)
	_ = os.WriteFile(path, []byte(mutate(string(data))), 0o600)
	then, err := res.Then(context.Background(), nil)
	if err != nil || then.Next == nil {
		t.Fatalf("then = %+v, %v", then, err)
	}
	return then.Next
}

func TestEditApplyConflictOffersForce(t *testing.T) {
	f, l := editFixture(t, nil)
	l.answer = func(p recordedPatch) error {
		if p.force {
			return nil
		}
		st := apierrors.NewConflict(schema.GroupResource{Group: "apps", Resource: "deployments"}, "api", errors.New("Apply failed with 1 conflict"))
		st.ErrStatus.Details.Causes = []metav1.StatusCause{{
			Type: metav1.CauseTypeFieldManagerConflict, Field: ".spec.replicas", Message: `conflict with "hpa-controller"`,
		}}
		return st
	}
	next := applyNext(t, f, func(s string) string { return strings.Replace(s, "replicas: 3", "replicas: 4", 1) })
	res, err := f.exec.Execute(context.Background(), *next)
	wantErrContains(t, err, "nothing was applied", ".spec.replicas", "hpa-controller")
	if res.Next == nil || res.Next.Target.Params["force"] != "true" {
		t.Fatalf("no forced follow-up plan: %+v", res.Next)
	}
	wantContains(t, res.Next.Preview.Summary, "FORCE", "CONFLICTS: .spec.replicas")
	res, err = f.exec.Execute(context.Background(), *res.Next)
	if err != nil {
		t.Fatal(err)
	}
	wantContains(t, res.Message, "Applied")
	if len(l.applies) != 1 || !l.applies[0].force {
		t.Fatalf("applies = %+v", l.applies)
	}
}

func TestEditApplyStale(t *testing.T) {
	f, l := editFixture(t, nil)
	l.answer = func(recordedPatch) error {
		return apierrors.NewConflict(schema.GroupResource{Group: "apps", Resource: "deployments"}, "api",
			errors.New("the object has been modified; please apply your changes to the latest version and try again"))
	}
	next := applyNext(t, f, func(s string) string { return strings.Replace(s, "replicas: 3", "replicas: 4", 1) })
	_, err := f.exec.Execute(context.Background(), *next)
	wantErrContains(t, err, "was modified since you opened it")
	_, err = f.exec.Execute(context.Background(), *next)
	wantErrContains(t, err, "expired or was already applied")
}

func TestEditWithRealEditor(t *testing.T) {
	if _, err := os.Stat("/usr/bin/true"); err != nil {
		t.Skip("no /usr/bin/true")
	}
	env := map[string]string{"EDITOR": "/usr/bin/true"}
	f, _ := editFixture(t, func(k string) string { return env[k] })
	res, _ := openEditor(t, f)
	termErr := res.Terminal.Run()
	then, err := res.Then(context.Background(), termErr)
	if err != nil || then.Message != "No changes" {
		t.Fatalf("then = %+v, %v", then, err)
	}

	env["KUBE_EDITOR"] = `sed -i.bak "s/tier: backend/tier: frontend/"`
	res, _ = openEditor(t, f)
	then, err = res.Then(context.Background(), res.Terminal.Run())
	if err != nil || then.Next == nil {
		t.Fatalf("then = %+v, %v", then, err)
	}
	wantContains(t, then.Next.Preview.Diff, "+    tier: frontend")
}

func TestEditorArgv(t *testing.T) {
	env := map[string]string{}
	e := newEnv(Deps{Getenv: func(k string) string { return env[k] }})
	if argv, _ := e.editorArgv(); len(argv) != 1 || (argv[0] != "vi" && argv[0] != "notepad") {
		t.Fatalf("fallback = %v", argv)
	}
	env["VISUAL"] = "nano"
	env["EDITOR"] = `code --wait "--new window"`
	if argv, _ := e.editorArgv(); !reflect.DeepEqual(argv, []string{"code", "--wait", "--new window"}) {
		t.Fatalf("EDITOR = %v", argv)
	}
	env["KUBE_EDITOR"] = `vim '-c set ft=yaml'`
	if argv, _ := e.editorArgv(); !reflect.DeepEqual(argv, []string{"vim", "-c set ft=yaml"}) {
		t.Fatalf("KUBE_EDITOR = %v", argv)
	}
	env["KUBE_EDITOR"] = `vim "unterminated`
	if _, err := e.editorArgv(); err == nil {
		t.Fatal("unterminated quote: want an error")
	}
}

func TestChangedTreeAndRemovalPatch(t *testing.T) {
	orig := map[string]any{
		"metadata": map[string]any{"labels": map[string]any{"a": "1", "b": "2"}},
		"spec": map[string]any{
			"replicas": json.Number("3"),
			"list":     []any{"x", "y"},
			"same":     map[string]any{"k": "v"},
		},
	}
	edited := map[string]any{
		"metadata": map[string]any{"labels": map[string]any{"a": "1", "c": "3"}},
		"spec": map[string]any{
			"replicas": json.Number("4"),
			"list":     []any{"x"},
			"same":     map[string]any{"k": "v"},
		},
	}
	ct := changedTree(orig, edited)
	want := map[string]any{
		"metadata": map[string]any{"labels": map[string]any{"c": "3"}},
		"spec":     map[string]any{"replicas": json.Number("4"), "list": []any{"x"}},
	}
	if !reflect.DeepEqual(ct, want) {
		t.Fatalf("changedTree = %v", ct)
	}
	rp := removalPatch(orig, edited)
	wantRP := map[string]any{
		"metadata": map[string]any{"labels": map[string]any{"b": nil}},
		"spec":     map[string]any{"list": []any{"x"}},
	}
	if !reflect.DeepEqual(rp, wantRP) {
		t.Fatalf("removalPatch = %v", rp)
	}
}
