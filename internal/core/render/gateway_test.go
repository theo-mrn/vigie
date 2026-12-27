package render

import (
	"testing"

	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"

	"github.com/theo-mrn/vigie/internal/core/resource"
)

func TestGatewayAndEndpointSliceRenderersRegistered(t *testing.T) {
	reg := NewRegistry()
	for _, id := range []string{
		resource.EndpointSlices.ID(),
		resource.GatewayKindID,
		resource.HTTPRouteKindID,
		resource.GRPCRouteKindID,
	} {
		if !reg.HasDedicated(id) {
			t.Errorf("expected dedicated renderer for %s", id)
		}
	}
}

func TestEndpointSliceRenderer(t *testing.T) {
	es := &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name: "api-abc", Namespace: "payments",
			Labels:            map[string]string{"kubernetes.io/service-name": "api"},
			CreationTimestamp: metav1.NewTime(testNow),
		},
		AddressType: discoveryv1.AddressTypeIPv4,
		Ports:       []discoveryv1.EndpointPort{{Name: ptr.To("http"), Port: ptr.To(int32(8080))}},
		Endpoints: []discoveryv1.Endpoint{
			{Addresses: []string{"10.0.0.1"}, Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(true)}},
			{Addresses: []string{"10.0.0.2"}, Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(false)}},
		},
	}
	r := endpointSliceRenderer{}
	row := r.Row(es, testNow)
	if row.Health != HealthOK || row.Cells[3].Text != "1/2 (10.0.0.1,10.0.0.2)" || row.Cells[5].Text != "api" {
		t.Fatalf("unexpected row: health=%v cells=%+v", row.Health, row.Cells)
	}
	es.Endpoints[0].Conditions.Ready = ptr.To(false)
	if warn := r.Row(es, testNow); warn.Health != HealthWarn {
		t.Fatalf("expected HealthWarn with 0 ready endpoints, got %v", warn.Health)
	}
	if d := r.Details(es); len(d.Sections) < 3 {
		t.Fatalf("expected metadata + slice + endpoints sections, got %d", len(d.Sections))
	}
}

func TestGatewayRouteRenderers(t *testing.T) {
	gw := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "gateway.networking.k8s.io/v1",
		"kind":       "Gateway",
		"metadata":   map[string]any{"name": "edge", "namespace": "infra"},
		"spec": map[string]any{
			"gatewayClassName": "cilium",
			"listeners":        []any{map[string]any{"name": "https", "protocol": "HTTPS", "port": int64(443), "hostname": "*.example.com"}},
		},
		"status": map[string]any{
			"addresses":  []any{map[string]any{"type": "IPAddress", "value": "203.0.113.10"}},
			"conditions": []any{map[string]any{"type": "Programmed", "status": "True"}},
		},
	}}
	gr := gatewayRenderer{}
	grow := gr.Row(gw, testNow)
	if grow.Health != HealthOK || grow.Cells[1].Text != "cilium" || grow.Cells[2].Text != "203.0.113.10" {
		t.Fatalf("unexpected gateway row: health=%v cells=%+v", grow.Health, grow.Cells)
	}

	hr := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "gateway.networking.k8s.io/v1",
		"kind":       "HTTPRoute",
		"metadata":   map[string]any{"name": "api-route", "namespace": "payments"},
		"spec": map[string]any{
			"hostnames":  []any{"api.example.com"},
			"parentRefs": []any{map[string]any{"name": "edge", "namespace": "infra"}},
			"rules": []any{map[string]any{
				"matches":     []any{map[string]any{"path": map[string]any{"value": "/v1"}}},
				"backendRefs": []any{map[string]any{"name": "api", "port": int64(8080)}},
			}},
		},
		"status": map[string]any{
			"parents": []any{map[string]any{
				"conditions": []any{map[string]any{"type": "Accepted", "status": "True"}},
			}},
		},
	}}
	hrr := httpRouteRenderer{}
	hrow := hrr.Row(hr, testNow)
	if hrow.Health != HealthOK || hrow.Cells[1].Text != "api.example.com" || hrow.Cells[2].Text != "infra/edge" || hrow.Cells[3].Text != "api:8080" {
		t.Fatalf("unexpected httproute row: health=%v cells=%+v", hrow.Health, hrow.Cells)
	}
	if d := hrr.Details(hr); len(d.Sections) < 3 {
		t.Fatalf("expected metadata + route + rule sections, got %d", len(d.Sections))
	}
}
