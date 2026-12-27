package problems

import (
	"testing"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"github.com/theo-mrn/vigie/internal/core/resource"
)

func TestWebhookProblems(t *testing.T) {
	mkVWC := func(name string, fp *admissionv1.FailurePolicyType, svc *admissionv1.ServiceReference) *admissionv1.ValidatingWebhookConfiguration {
		return &admissionv1.ValidatingWebhookConfiguration{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Webhooks: []admissionv1.ValidatingWebhook{{
				Name:          name + ".example.com",
				FailurePolicy: fp,
				ClientConfig:  admissionv1.WebhookClientConfig{Service: svc},
			}},
		}
	}
	svc := func(ns, name string, typ corev1.ServiceType) *corev1.Service {
		return &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}, Spec: corev1.ServiceSpec{Type: typ}}
	}
	ep := func(ns, name string, ready int) *corev1.Endpoints { //nolint:staticcheck // what the detector reads
		var addrs []corev1.EndpointAddress
		for range ready {
			addrs = append(addrs, corev1.EndpointAddress{IP: "10.0.0.1"})
		}
		return &corev1.Endpoints{ //nolint:staticcheck // idem
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
			Subsets:    []corev1.EndpointSubset{{Addresses: addrs}}, //nolint:staticcheck // idem
		}
	}

	in := Input{
		ValidatingWebhooks: []*admissionv1.ValidatingWebhookConfiguration{
			mkVWC("missing-svc", nil, &admissionv1.ServiceReference{Namespace: "sec", Name: "missing"}),
			mkVWC("no-ep", ptr.To(admissionv1.Fail), &admissionv1.ServiceReference{Namespace: "sec", Name: "empty"}),
			mkVWC("healthy", ptr.To(admissionv1.Fail), &admissionv1.ServiceReference{Namespace: "sec", Name: "ok"}),
			mkVWC("ignore-empty", ptr.To(admissionv1.Ignore), &admissionv1.ServiceReference{Namespace: "sec", Name: "empty"}),
			mkVWC("external-name", ptr.To(admissionv1.Fail), &admissionv1.ServiceReference{Namespace: "sec", Name: "ext"}),
			mkVWC("url-only", ptr.To(admissionv1.Fail), nil),
		},
		MutatingWebhooks: []*admissionv1.MutatingWebhookConfiguration{
			{
				ObjectMeta: metav1.ObjectMeta{Name: "mut-no-ep"},
				Webhooks: []admissionv1.MutatingWebhook{{
					Name:          "mut.example.com",
					FailurePolicy: ptr.To(admissionv1.Fail),
					ClientConfig:  admissionv1.WebhookClientConfig{Service: &admissionv1.ServiceReference{Namespace: "sec", Name: "empty"}},
				}},
			},
		},
		Services: []*corev1.Service{
			svc("sec", "empty", corev1.ServiceTypeClusterIP),
			svc("sec", "ok", corev1.ServiceTypeClusterIP),
			svc("sec", "ext", corev1.ServiceTypeExternalName),
		},
		Endpoints: []*corev1.Endpoints{ //nolint:staticcheck // idem
			ep("sec", "empty", 0),
			ep("sec", "ok", 2),
		},
	}

	ps := Detect(in, Options{})
	got := map[string]Problem{}
	for _, p := range ps {
		got[p.Ref.Kind+"/"+p.Ref.Name] = p
	}
	if len(got) != 3 {
		t.Fatalf("expected 3 webhook problems, got %+v", ps)
	}
	for _, tc := range []struct {
		key    string
		status string
	}{
		{resource.ValidatingWebhookConfigurations.ID() + "/missing-svc", "Webhook backend missing"},
		{resource.ValidatingWebhookConfigurations.ID() + "/no-ep", "Webhook has no endpoints"},
		{resource.MutatingWebhookConfigurations.ID() + "/mut-no-ep", "Webhook has no endpoints"},
	} {
		p, ok := got[tc.key]
		if !ok || p.Severity != Critical || p.Status != tc.status {
			t.Errorf("%s: got %+v, want Critical %q", tc.key, p, tc.status)
		}
	}

	// Nil Services/Endpoints skips webhook checks (prevents startup false positives).
	in.Services = nil
	if ps := Detect(in, Options{}); len(ps) != 0 {
		t.Fatalf("expected 0 problems when Services is nil, got %+v", ps)
	}
}
