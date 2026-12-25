package enginetest

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/resource"
)

// seedPortForwards are the port-forwards running when the demo starts.
func seedPortForwards(now time.Time) []engine.PortForward {
	return []engine.PortForward{
		{
			ID: "pf-1", Context: ContextDev, Address: "127.0.0.1", LocalPort: 8080, RemotePort: 8080, Active: true,
			Target:  resource.Ref{Kind: resource.Pods.ID(), Namespace: "payments", Name: "api-cd4dcnnpd-2wxh7"},
			Started: now.Add(-12 * time.Minute),
		},
		{
			ID: "pf-2", Context: ContextDev, Address: "127.0.0.1", LocalPort: 3000, RemotePort: 3000, Active: true,
			Target:  resource.Ref{Kind: resource.Services.ID(), Namespace: "monitoring", Name: "grafana"},
			Started: now.Add(-70 * time.Minute),
		},
		{
			ID: "pf-3", Context: ContextStaging, Address: "127.0.0.1", LocalPort: 8443, RemotePort: 443,
			Target:  resource.Ref{Kind: resource.Services.ID(), Namespace: "checkout", Name: "web"},
			Started: now.Add(-3 * time.Hour), Err: "lost connection to pod web-ptl7mdl7g-fgjbj: EOF",
		},
	}
}

// PortForwards implements engine.Engine.
func (f *Fake) PortForwards() []engine.PortForward {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.portForwards)
}

// StopPortForward implements engine.Engine.
func (f *Fake) StopPortForward(id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, pf := range f.portForwards {
		if pf.ID == id {
			f.portForwards = slices.Delete(f.portForwards, i, i+1)
			return nil
		}
	}
	return fmt.Errorf("stop port-forward %s: not found", id)
}

// PortForwardProfiles implements engine.Engine.
func (f *Fake) PortForwardProfiles() []engine.PortForwardProfileSpec { return nil }

// StartPortForwardProfile implements engine.Engine.
func (f *Fake) StartPortForwardProfile(_ context.Context, name string) ([]engine.PortForward, error) {
	return nil, fmt.Errorf("port-forward profile %q not found", name)
}

// StopPortForwardProfile implements engine.Engine.
func (f *Fake) StopPortForwardProfile(profile string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	out := f.portForwards[:0]
	for _, pf := range f.portForwards {
		if pf.Profile == profile {
			n++
			continue
		}
		out = append(out, pf)
	}
	f.portForwards = out
	return n
}

// startPortForward records a port-forward started by the pod.port-forward
// action (params localPort and remotePort, "auto" by default).
func (f *Fake) startPortForward(target resource.Ref, local, remote string) (engine.PortForward, error) {
	local, remote = strings.TrimSpace(local), strings.TrimSpace(remote)
	if remote == "" || remote == "auto" {
		remote = "8080"
	}
	if local == "" || local == "auto" {
		local = remote
	}
	lp, err1 := strconv.Atoi(local)
	rp, err2 := strconv.Atoi(remote)
	if err1 != nil || err2 != nil || lp <= 0 || rp <= 0 || lp > 65535 || rp > 65535 {
		return engine.PortForward{}, fmt.Errorf("port-forward %s: invalid ports %q:%q", refName(target), local, remote)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, pf := range f.portForwards {
		if pf.Active && pf.LocalPort == lp {
			return engine.PortForward{}, fmt.Errorf("port-forward %s: local port %d is already forwarded to %s", refName(target), lp, refName(pf.Target))
		}
	}
	f.pfSeq++
	pf := engine.PortForward{
		ID: fmt.Sprintf("pf-new-%d", f.pfSeq), Context: f.active, Target: target, Address: "127.0.0.1",
		LocalPort: lp, RemotePort: rp, Started: f.now, Active: true,
	}
	f.portForwards = append(f.portForwards, pf)
	return pf, nil
}

// ---- secrets ------------------------------------------------------------------

// secretValues seeds the values served by SecretValue (never in YAML,
// details or lists: those stay masked).
func (s *seeder) secretValues() {
	l := s.ds.Lists[resource.Secrets.ID()]
	if l == nil || l.Forbidden {
		return
	}
	for _, o := range l.Objects {
		vals := map[string]string{
			"username": o.Row.Namespace + "_app",
			"password": "demo-" + suffix(o.Row.Name, 3, 12) + "-not-a-real-secret",
			"host":     "postgres." + o.Row.Namespace + ".svc.cluster.local",
			"tls.crt":  "-----BEGIN CERTIFICATE-----\nMIIBszCCAVmgAwIBAgIUdemo" + suffix(o.Row.Name, 1, 16) + "\n-----END CERTIFICATE-----",
			"tls.key":  "-----BEGIN PRIVATE KEY-----\nMIGHAgEAMBMGByqGSM49demo" + suffix(o.Row.Name, 2, 16) + "\n-----END PRIVATE KEY-----",
		}
		s.ds.Secrets[RefKey(resource.Secrets.ID(), o.Row.Namespace, o.Row.Name)] = vals
	}
}

// SecretValue implements engine.Engine.
func (f *Fake) SecretValue(ctx context.Context, ref resource.Ref, key string) (string, error) {
	f.mu.Lock()
	delay := f.secretDelay
	f.mu.Unlock()
	if delay > 0 {
		select {
		case <-ctx.Done():
			return "", fmt.Errorf("secret %s: %w", refName(ref), ctx.Err())
		case <-time.After(delay):
		}
	}
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("secret %s: %w", refName(ref), err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	ds := f.dataLocked()
	if ds == nil {
		return "", engine.ErrNoSession
	}
	if l := ds.Lists[resource.Secrets.ID()]; l != nil && l.Forbidden {
		return "", fmt.Errorf("secret %s: %w: get secrets is denied", refName(ref), ErrForbidden)
	}
	vals, ok := ds.Secrets[RefKey(resource.Secrets.ID(), ref.Namespace, ref.Name)]
	if !ok {
		return "", fmt.Errorf("secret %s not found", refName(ref))
	}
	v, ok := vals[key]
	if !ok {
		return "", fmt.Errorf("secret %s has no key %q", refName(ref), key)
	}
	return v, nil
}
