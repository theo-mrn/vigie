package host

import (
	"encoding/json"
	"fmt"

	jsonpatch "gopkg.in/evanphx/json-patch.v4"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	k8stesting "k8s.io/client-go/testing"

	"github.com/theo-mrn/vigie/internal/core/cluster/clustertest"
)

// installDryRun makes the fake dynamic client honour DryRun on patches
// and support server-side apply (as a merge), like an API server.
func installDryRun(cl *clustertest.Cluster) {
	tr := cl.Dynamic.Tracker()
	cl.Dynamic.PrependReactor("patch", "*", func(a k8stesting.Action) (bool, runtime.Object, error) {
		pa, ok := a.(k8stesting.PatchActionImpl)
		if !ok {
			return false, nil, nil
		}
		dry := len(pa.PatchOptions.DryRun) > 0
		if !dry && pa.PatchType != types.ApplyPatchType {
			return false, nil, nil // default behaviour persists the patch
		}
		gvr, ns := pa.GetResource(), pa.GetNamespace()
		cur, err := tr.Get(gvr, ns, pa.Name)
		exists := err == nil
		if err != nil && !apierrors.IsNotFound(err) {
			return true, nil, err
		}
		var orig []byte
		if exists {
			if orig, err = json.Marshal(cur); err != nil {
				return true, nil, err
			}
		} else if pa.PatchType != types.ApplyPatchType {
			return true, nil, err
		} else {
			orig = []byte("{}")
		}
		var out []byte
		switch pa.PatchType {
		case types.JSONPatchType:
			p, err := jsonpatch.DecodePatch(pa.Patch)
			if err != nil {
				return true, nil, apierrors.NewBadRequest(err.Error())
			}
			out, err = p.Apply(orig)
			if err != nil {
				return true, nil, apierrors.NewBadRequest(err.Error())
			}
		default:
			out, err = jsonpatch.MergePatch(orig, pa.Patch)
			if err != nil {
				return true, nil, apierrors.NewBadRequest(err.Error())
			}
		}
		u := &unstructured.Unstructured{}
		if err := json.Unmarshal(out, &u.Object); err != nil {
			return true, nil, err
		}
		if rv := u.GetResourceVersion(); exists && rv != "" && rv != cur.(metav1.Object).GetResourceVersion() {
			return true, nil, apierrors.NewConflict(gvr.GroupResource(), pa.Name, fmt.Errorf("resourceVersion mismatch"))
		}
		if dry {
			return true, u, nil
		}
		if exists {
			err = tr.Update(gvr, u, ns)
		} else {
			err = tr.Create(gvr, u, ns)
		}
		return true, u, err
	})
}
