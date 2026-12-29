package host

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/metadata"
	metadatafake "k8s.io/client-go/metadata/fake"

	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

// TestListMetadataOnly: whatever serves the list, the plugin gets names and
// labels, and no Secret value even when it may read them.
func TestListMetadataOnly(t *testing.T) {
	check := func(t *testing.T, res any, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		items := res.(protocol.K8sListResult).Items
		if len(items) != 1 || items[0].Name != "db" {
			t.Fatalf("items = %+v", items)
		}
		var o map[string]any
		if err := json.Unmarshal(items[0].Raw, &o); err != nil {
			t.Fatal(err)
		}
		if o["kind"] != "Secret" || o["apiVersion"] != "v1" || o["data"] != nil || strings.Contains(string(items[0].Raw), protocol.LastAppliedAnnotation) {
			t.Errorf("content = %s", items[0].Raw)
		}
	}
	params := protocol.K8sListParams{Context: "alpha", Kind: "secrets", Namespace: "default", MetadataOnly: true}

	t.Run("from the API, stripped", func(t *testing.T) {
		e := newEnv(t)
		a, _ := e.bareAPI(t, "k8s:read:secrets", "k8s:secrets")
		res, err := call(a, protocol.MethodK8sList, params)
		check(t, res, err)
	})
	t.Run("metadata client", func(t *testing.T) {
		e := newEnv(t)
		a, _ := e.bareAPI(t, "k8s:read:secrets", "k8s:secrets")
		scheme := metadatafake.NewTestScheme()
		if err := metav1.AddMetaToScheme(scheme); err != nil {
			t.Fatal(err)
		}
		var c metadata.Interface = metadatafake.NewSimpleMetadataClient(scheme, &metav1.PartialObjectMetadata{
			TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
			ObjectMeta: metav1.ObjectMeta{Name: "db", Namespace: "default", Labels: map[string]string{"owner": "helm"},
				Annotations: map[string]string{protocol.LastAppliedAnnotation: "{}"}},
		})
		k, ok := KindByID(e.sess, "secrets")
		if !ok || k.GVR != (schema.GroupVersionResource{Version: "v1", Resource: "secrets"}) {
			t.Fatalf("kind = %+v", k)
		}
		res, err := a.listMetadata(context.Background(), c, k, protocol.K8sListParams{Namespace: "default", MetadataOnly: true}, metav1.ListOptions{})
		check(t, res, err)
	})
}
