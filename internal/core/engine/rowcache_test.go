package engine

import (
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"

	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// TestRowCacheList checks that lists served from the cache, whatever the
// order of the objects, the changes and the filtered lists in between, are
// the ones an empty cache gives.
func TestRowCacheList(t *testing.T) {
	rnd := rand.New(rand.NewPCG(1, 2))
	rr := render.NewRegistry().For(resource.Pods)
	now := time.Now()
	fresh := func() *rowCache { return &rowCache{rows: map[types.UID]*cachedRow{}} }
	rc, objs, next := fresh(), benchPods(300), 300
	for round := range 60 {
		for range rnd.IntN(12) {
			switch i := rnd.IntN(len(objs)); rnd.IntN(3) {
			case 0:
				objs = slices.Delete(objs, i, i+1)
			case 1:
				o := benchPods(next + 1)[next].(*corev1.Pod)
				o.Name = fmt.Sprintf("app-%05d", rnd.IntN(100_000))
				objs, next = append(objs, o), next+1
			default:
				o := objs[i].(*corev1.Pod).DeepCopy()
				o.ResourceVersion += "1"
				o.Status.Phase = corev1.PodFailed
				objs[i] = o
			}
		}
		rnd.Shuffle(len(objs), func(i, j int) { objs[i], objs[j] = objs[j], objs[i] })
		some := slices.DeleteFunc(slices.Clone(objs), func(o runtime.Object) bool { return o.(*corev1.Pod).Namespace > "ns-07" })
		for _, l := range []struct {
			objs []runtime.Object
			all  bool
		}{{some, false}, {objs, true}} {
			got := rc.list(rr, l.objs, now, decorators{}, len(objs), l.all)
			want := fresh().list(rr, l.objs, now, decorators{}, len(objs), l.all)
			if !rowsSorted(got) || !reflect.DeepEqual(got, want) {
				t.Fatalf("round %d, all %t: %d rows, want %d, or not the same", round, l.all, len(got), len(want))
			}
		}
	}
	// The rows of deleted objects do not stay forever.
	rc.list(rr, objs[:1], now, decorators{}, 1, true)
	if len(rc.rows) != 1 {
		t.Errorf("%d rows kept for 1 object", len(rc.rows))
	}
}
