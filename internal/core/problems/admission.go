package problems

import (
	"fmt"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"

	"github.com/theo-mrn/vigie/internal/core/resource"
)

// webhooks reports Critical problems for validating or mutating admission
// webhooks with failurePolicy: Fail (the default) whose backend Service is
// missing or has zero ready Endpoints.
//
// It only runs when both Services and Endpoints were supplied (non-nil) and
// neither is marked Unlisted, avoiding false positives while informers sync.
func (d *detector) webhooks() {
	if len(d.in.ValidatingWebhooks) == 0 && len(d.in.MutatingWebhooks) == 0 {
		return
	}
	if d.in.Services == nil || d.in.Endpoints == nil {
		return
	}
	if d.in.Unlisted[resource.Services.ID()] || d.in.Unlisted[resource.Endpoints.ID()] {
		return
	}
	svcs := make(map[string]*corev1.Service, len(d.in.Services))
	for _, s := range d.in.Services {
		if s != nil {
			svcs[s.Namespace+"/"+s.Name] = s
		}
	}
	eps := make(map[string]*corev1.Endpoints, len(d.in.Endpoints)) //nolint:staticcheck // still written by every supported cluster
	for _, ep := range d.in.Endpoints {
		if ep != nil {
			eps[ep.Namespace+"/"+ep.Name] = ep
		}
	}
	check := func(r resource.Ref, whName string, fp *admissionv1.FailurePolicyType, svcRef *admissionv1.ServiceReference) {
		if svcRef == nil || (fp != nil && *fp != admissionv1.Fail) {
			return
		}
		key := svcRef.Namespace + "/" + svcRef.Name
		svc, ok := svcs[key]
		if !ok {
			d.report(Problem{
				Ref:      r,
				Severity: Critical,
				Status:   "Webhook backend missing",
				Message:  fmt.Sprintf("webhook %s (failurePolicy: Fail) targets missing Service %s", whName, key),
			})
			return
		}
		if svc.Spec.Type == corev1.ServiceTypeExternalName {
			return
		}
		ep := eps[key]
		ready := 0
		if ep != nil {
			for i := range ep.Subsets {
				ready += len(ep.Subsets[i].Addresses)
			}
		}
		if ready == 0 {
			d.report(Problem{
				Ref:      r,
				Severity: Critical,
				Status:   "Webhook has no endpoints",
				Message:  fmt.Sprintf("webhook %s (failurePolicy: Fail) targets Service %s with 0 ready endpoints", whName, key),
			})
		}
	}
	for _, cfg := range d.in.ValidatingWebhooks {
		if cfg == nil {
			continue
		}
		r := ref(resource.ValidatingWebhookConfigurations, "", cfg.Name, cfg.UID)
		for i := range cfg.Webhooks {
			wh := &cfg.Webhooks[i]
			check(r, wh.Name, wh.FailurePolicy, wh.ClientConfig.Service)
		}
	}
	for _, cfg := range d.in.MutatingWebhooks {
		if cfg == nil {
			continue
		}
		r := ref(resource.MutatingWebhookConfigurations, "", cfg.Name, cfg.UID)
		for i := range cfg.Webhooks {
			wh := &cfg.Webhooks[i]
			check(r, wh.Name, wh.FailurePolicy, wh.ClientConfig.Service)
		}
	}
}
