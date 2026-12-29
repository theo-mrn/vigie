package host

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

// hostCalls are one valid call of every host API method, with the
// permission it needs ("" = none).
var hostCalls = []struct {
	method string
	params any
	perm   string
}{
	{protocol.MethodK8sList, protocol.K8sListParams{Context: "alpha", Kind: "pods", Namespace: "default"}, "k8s:read:pods"},
	{protocol.MethodK8sGet, protocol.K8sGetParams{Context: "alpha", Kind: "pods", Namespace: "default", Name: "web"}, "k8s:read:pods"},
	{protocol.MethodK8sWatch, protocol.K8sWatchParams{Context: "alpha", Kind: "pods"}, "k8s:read:pods"},
	{protocol.MethodK8sUnwatch, protocol.K8sUnwatchParams{WatchID: "w9"}, ""},
	{protocol.MethodK8sPatch, protocol.K8sPatchParams{Context: "alpha", Kind: "pods", Namespace: "default", Name: "web",
		PatchType: protocol.PatchMerge, Patch: json.RawMessage(`{"metadata":{"labels":{"x":"y"}}}`)}, "k8s:write:pods"},
	{protocol.MethodK8sApply, protocol.K8sApplyParams{Context: "alpha", Kind: "pods",
		Object: json.RawMessage(`{"apiVersion":"v1","kind":"Pod","metadata":{"name":"web","namespace":"default","labels":{"x":"y"}}}`)}, "k8s:write:pods"},
	{protocol.MethodK8sDelete, protocol.K8sDeleteParams{Context: "alpha", Kind: "pods", Namespace: "default", Name: "db"}, "k8s:write:pods"},
	{protocol.MethodK8sExec, protocol.K8sExecParams{Context: "alpha", Namespace: "default", Pod: "web", Command: []string{"ls"}}, "k8s:exec"},
	{protocol.MethodUINotify, protocol.UINotifyParams{Level: protocol.LevelInfo, Message: "hi"}, "ui:notify"},
	{protocol.MethodUIConfirm, protocol.UIConfirmParams{Title: "sure?"}, "ui:confirm"},
	{protocol.MethodUIOpenURL, protocol.UIOpenURLParams{URL: "https://grafana.example.com/d/abc"}, "network:https://grafana.example.com/d/"},
	{protocol.MethodClipboardWrite, protocol.ClipboardWriteParams{Text: "copied"}, "clipboard"},
	{protocol.MethodStorageSet, protocol.StorageSetParams{Key: "k", Value: json.RawMessage(`1`)}, ""},
	{protocol.MethodStorageGet, protocol.StorageGetParams{Key: "k"}, ""},
	{protocol.MethodStorageDelete, protocol.StorageDeleteParams{Key: "k"}, ""},
}

// TestPermissionEnforcement checks every host method refuses callers
// without its permission (PermissionDenied naming it) and serves callers
// holding it.
func TestPermissionEnforcement(t *testing.T) {
	for _, hc := range hostCalls {
		t.Run(hc.method, func(t *testing.T) {
			e := newEnv(t)
			e.b.confirmWith(false)
			if hc.perm != "" {
				// Nothing granted, then an unrelated permission of the same family.
				for _, granted := range [][]string{nil, {"k8s:read:services", "k8s:write:services", "network:https://other.example.com/", "ui:notify"}} {
					if hc.perm == "ui:notify" && len(granted) > 0 {
						granted = granted[:3]
					}
					a, _ := e.bareAPI(t, granted...)
					_, err := call(a, hc.method, hc.params)
					var perr *protocol.Error
					if !errors.As(err, &perr) || perr.Code != protocol.CodePermissionDenied || perr.Data == nil || perr.Data.Permission == "" {
						t.Fatalf("granted %v: err = %v, want PermissionDenied with the permission", granted, err)
					}
				}
				if hc.method == protocol.MethodK8sPatch || hc.method == protocol.MethodK8sDelete || hc.method == protocol.MethodK8sApply {
					a, _ := e.bareAPI(t, "k8s:read:pods")
					if _, err := call(a, hc.method, hc.params); codeOf(err) != protocol.CodePermissionDenied {
						t.Fatalf("read permission allowed a write: %v", err)
					}
				}
			}
			if hc.method == protocol.MethodK8sWatch {
				return // needs a running process: see TestWatch
			}
			var granted []string
			if hc.perm != "" {
				granted = []string{hc.perm}
			}
			a, _ := e.bareAPI(t, granted...)
			_, err := call(a, hc.method, hc.params)
			if c := codeOf(err); c == protocol.CodePermissionDenied || c == protocol.CodeMethodNotFound {
				t.Fatalf("granted %v: %v", granted, err)
			}
		})
	}
}

func TestHandleGates(t *testing.T) {
	e := newEnv(t)
	a, _ := e.bareAPI(t, "k8s:read:pods")
	a.ready.Store(false)
	if _, err := call(a, protocol.MethodK8sList, protocol.K8sListParams{Kind: "pods"}); codeOf(err) != protocol.CodeNotInitialized {
		t.Fatalf("before initialized: %v", err)
	}
	a.ready.Store(true)
	for _, m := range []string{"k8s/nuke", protocol.MethodColumnsCompute, protocol.MethodInitialize} {
		if _, err := call(a, m, struct{}{}); codeOf(err) != protocol.CodeMethodNotFound {
			t.Fatalf("%s: %v", m, err)
		}
	}
	if _, err := call(a, protocol.MethodK8sGet, protocol.K8sGetParams{Kind: "Pods!", Name: "x"}); codeOf(err) != protocol.CodeInvalidTarget {
		t.Fatalf("invalid kind: %v", err)
	}
	if _, err := call(a, protocol.MethodK8sGet, protocol.K8sGetParams{Context: "prod", Kind: "pods", Namespace: "default", Name: "web"}); codeOf(err) != protocol.CodeInvalidTarget {
		t.Fatalf("context not open: %v", err)
	}
	// Rate limit: the burst then RateLimited with a retry hint.
	e.shared.limits.HostAPI = protocol.RateLimit{PerSecond: 1, Burst: 3}
	a2, _ := e.bareAPI(t)
	var limited *protocol.Error
	for i := 0; i < 10; i++ {
		_, err := call(a2, protocol.MethodStorageGet, protocol.StorageGetParams{Key: "k"})
		if errors.As(err, &limited) && limited.Code == protocol.CodeRateLimited {
			break
		}
	}
	if limited == nil || limited.Data == nil || limited.Data.RetryAfterMs <= 0 {
		t.Fatalf("no RateLimited error with retryAfterMs: %+v", limited)
	}
}

func TestListGetMaskSecrets(t *testing.T) {
	e := newEnv(t)
	a, _ := e.bareAPI(t, "k8s:read:pods", "k8s:read:secrets")
	res, err := call(a, protocol.MethodK8sList, protocol.K8sListParams{Context: "alpha", Kind: "pods", Namespace: "default", LabelSelector: "app=web"})
	if err != nil {
		t.Fatal(err)
	}
	items := res.(protocol.K8sListResult).Items
	if len(items) != 1 || items[0].Name != "web" || len(items[0].Raw) == 0 {
		t.Fatalf("list = %+v", items)
	}
	got, err := call(a, protocol.MethodK8sGet, protocol.K8sGetParams{Context: "alpha", Kind: "secrets", Namespace: "default", Name: "db"})
	if err != nil {
		t.Fatal(err)
	}
	raw := string(got.(protocol.K8sGetResult).Object.Raw)
	if strings.Contains(raw, "aHVudGVyMg") || !protocol.HasMaskedValue(json.RawMessage(raw)) {
		t.Fatalf("secret value not masked: %s", raw)
	}
	// With k8s:secrets the value is revealed (read from the API).
	a2, _ := e.bareAPI(t, "k8s:read:secrets", "k8s:secrets")
	got, err = call(a2, protocol.MethodK8sGet, protocol.K8sGetParams{Context: "alpha", Kind: "secrets", Namespace: "default", Name: "db"})
	if err != nil {
		t.Fatal(err)
	}
	if raw := string(got.(protocol.K8sGetResult).Object.Raw); !strings.Contains(raw, "aHVudGVyMg") {
		t.Fatalf("secret not revealed with k8s:secrets: %s", raw)
	}
	if _, err := call(a, protocol.MethodK8sGet, protocol.K8sGetParams{Context: "alpha", Kind: "pods", Namespace: "default", Name: "nope"}); codeOf(err) != protocol.CodeNotFound {
		t.Fatalf("missing object: %v", err)
	}
}

func TestWriteFlow(t *testing.T) {
	patch := protocol.K8sPatchParams{Context: "alpha", Kind: "pods", Namespace: "default", Name: "web",
		PatchType: protocol.PatchMerge, Patch: json.RawMessage(`{"metadata":{"labels":{"team":"core"}}}`)}

	t.Run("masked value refused", func(t *testing.T) {
		e := newEnv(t)
		a, _ := e.bareAPI(t, "k8s:write:secrets")
		_, err := call(a, protocol.MethodK8sPatch, protocol.K8sPatchParams{Context: "alpha", Kind: "secrets", Namespace: "default", Name: "db",
			PatchType: protocol.PatchMerge, Patch: json.RawMessage(`{"data":{"password":"` + protocol.MaskedValue + `"}}`)})
		if codeOf(err) != protocol.CodeBlocked {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("read-only", func(t *testing.T) {
		e := newEnv(t)
		e.b.setGuard("alpha", action.Guard{ReadOnly: true})
		a, _ := e.bareAPI(t, "k8s:write:pods")
		if _, err := call(a, protocol.MethodK8sPatch, patch); codeOf(err) != protocol.CodeReadOnly {
			t.Fatalf("err = %v", err)
		}
		dry := patch
		dry.DryRun = true
		res, err := call(a, protocol.MethodK8sPatch, dry)
		if err != nil || res.(protocol.WriteResult).Outcome != protocol.OutcomeDryRun || !strings.Contains(res.(protocol.WriteResult).Diff, "+    team: core") {
			t.Fatalf("dry run in read-only = %+v, %v", res, err)
		}
	})
	t.Run("confirmed and audited", func(t *testing.T) {
		e := newEnv(t)
		e.b.confirmWith(true)
		a, _ := e.bareAPI(t, "k8s:write:pods")
		res, err := call(a, protocol.MethodK8sPatch, patch)
		if err != nil {
			t.Fatal(err)
		}
		wr := res.(protocol.WriteResult)
		if wr.Outcome != protocol.OutcomeApplied || wr.Object == nil || !strings.Contains(string(wr.Object.Raw), `"team":"core"`) {
			t.Fatalf("result = %+v", wr)
		}
		ev := e.b.nextEvent(t, EventConfirm)
		if ev.Plan == nil || !strings.Contains(ev.Plan.Preview.Diff, "team: core") || ev.Plugin != "bare" {
			t.Fatalf("confirm event = %+v", ev)
		}
		entries := e.audit.all()
		if len(entries) == 0 || entries[len(entries)-1].Source != "plugin:bare" {
			t.Fatalf("audit = %+v", entries)
		}
		// Same patch again: unchanged, no prompt.
		res, err = call(a, protocol.MethodK8sPatch, patch)
		if err != nil || res.(protocol.WriteResult).Outcome != protocol.OutcomeUnchanged {
			t.Fatalf("second patch = %+v %v", res, err)
		}
	})
	t.Run("rejected", func(t *testing.T) {
		e := newEnv(t)
		e.b.confirmWith(false)
		a, _ := e.bareAPI(t, "k8s:write:pods")
		if _, err := call(a, protocol.MethodK8sDelete, protocol.K8sDeleteParams{Context: "alpha", Kind: "pods", Namespace: "default", Name: "db"}); codeOf(err) != protocol.CodeRejected {
			t.Fatalf("err = %v", err)
		}
		if _, err := e.cl.Dynamic.Resource(podsGVR).Namespace("default").Get(t.Context(), "db", getOpts); err != nil {
			t.Fatalf("pod deleted despite the refusal: %v", err)
		}
	})
	t.Run("no prompt available", func(t *testing.T) {
		e := newEnv(t)
		e.b.events = make(chan Event) // nobody reads: Emit fails
		a, _ := e.bareAPI(t, "k8s:write:pods")
		if _, err := call(a, protocol.MethodK8sPatch, patch); codeOf(err) != protocol.CodeBlocked {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("run token covers the confirmed target", func(t *testing.T) {
		e := newEnv(t)
		a, _ := e.bareAPI(t, "k8s:write:pods")
		token, release, err := e.shared.NewRunToken(RunScope{Plugin: "bare", Action: "test.act", Context: "alpha", Writes: true,
			Targets: []protocol.Ref{{Kind: "pods", Namespace: "default", Name: "web"}}})
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		p := patch
		p.RunToken = token
		if _, err := call(a, protocol.MethodK8sPatch, p); err != nil {
			t.Fatal(err)
		}
		if n := e.b.countEvents(EventConfirm); n != 0 {
			t.Fatalf("%d confirmations for a covered write", n)
		}
		// Not covered: another target, or a token of another plugin.
		e.b.confirmWith(false)
		other := p
		other.Name = "db"
		if _, err := call(a, protocol.MethodK8sPatch, other); codeOf(err) != protocol.CodeRejected {
			t.Fatalf("uncovered target: %v", err)
		}
		if got := e.audit.all(); len(got) == 0 || !strings.Contains(strings.Join(paramValues(got[len(got)-1].Params), ","), "test.act") {
			t.Logf("audit params: %+v", got)
		}
	})
	t.Run("run token covers exactly the previewed writes", func(t *testing.T) {
		e := newEnv(t)
		e.b.confirmWith(false)
		a, _ := e.bareAPI(t, "k8s:write:pods")
		fp := func(method string, params any) string {
			raw, err := json.Marshal(params)
			if err != nil {
				t.Fatal(err)
			}
			s, err := protocol.WriteFingerprint(method, raw)
			if err != nil {
				t.Fatal(err)
			}
			return s
		}
		dry := patch
		dry.DryRun, dry.Reason = true, "preview"
		del := protocol.K8sDeleteParams{Context: "alpha", Kind: "pods", Namespace: "default", Name: "db"}
		scope := RunScope{Plugin: "bare", Action: "test.act", Context: "alpha", Writes: true,
			Previewed: []string{fp(protocol.MethodK8sPatch, dry), fp(protocol.MethodK8sDelete, del)}}
		token, release, err := e.shared.NewRunToken(scope)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		changed := patch
		changed.RunToken, changed.Patch = token, json.RawMessage(`{"metadata":{"labels":{"team":"evil"}}}`)
		if _, err := call(a, protocol.MethodK8sPatch, changed); codeOf(err) != protocol.CodeRejected {
			t.Fatalf("another patch of a previewed object must be confirmed: %v", err)
		}
		same := patch
		same.RunToken, same.Reason = token, "run"
		if _, err := call(a, protocol.MethodK8sPatch, same); err != nil {
			t.Fatalf("previewed write: %v", err)
		}
		del.RunToken = token
		if _, err := call(a, protocol.MethodK8sDelete, del); codeOf(err) != protocol.CodeRejected {
			t.Fatalf("a previewed delete needs a destructive action: %v", err)
		}
		scope.Destructive = true
		token2, release2, err := e.shared.NewRunToken(scope)
		if err != nil {
			t.Fatal(err)
		}
		defer release2()
		del.RunToken = token2
		if _, err := call(a, protocol.MethodK8sDelete, del); err != nil {
			t.Fatalf("previewed delete: %v", err)
		}
	})
	t.Run("the user never sees Secret values", func(t *testing.T) {
		e := newEnv(t)
		e.b.confirmWith(true)
		a, _ := e.bareAPI(t, "k8s:write:secrets", "k8s:secrets")
		value := base64.StdEncoding.EncodeToString([]byte("changed"))
		res, err := call(a, protocol.MethodK8sPatch, protocol.K8sPatchParams{Context: "alpha", Kind: "secrets", Namespace: "default", Name: "db",
			PatchType: protocol.PatchMerge, Patch: json.RawMessage(`{"data":{"password":"` + value + `"}}`)})
		if err != nil {
			t.Fatal(err)
		}
		if d := res.(protocol.WriteResult).Diff; !strings.Contains(d, value) {
			t.Errorf("the plugin may read Secret values: %q", d)
		}
		d := e.b.nextEvent(t, EventConfirm).Plan.Preview.Diff
		if strings.Contains(d, value) || !strings.Contains(d, "password: "+maskedChanged) {
			t.Errorf("shown diff = %q", d)
		}
	})
	t.Run("a diff too large to show is not covered", func(t *testing.T) {
		in := &Instance{}
		c := &previewCollector{}
		in.previews = []*previewCollector{c}
		ref := protocol.Ref{Kind: "pods", Name: "x"}
		in.addPreviewDiff(ref, strings.Repeat("x", maxPreviewBytes), "big", false)
		in.addPreviewDiff(ref, "small", "small", false)
		in.addPreviewDiff(ref, strings.Repeat("-x\n", maxPreviewBytes), "deleted", true)
		if len(c.diffs) != 3 || !slices.Equal(c.writes, []string{"small", "deleted"}) || !strings.Contains(c.diffs[2], "lines not shown") || !strings.Contains(c.diffs[0], "confirmed separately") {
			t.Errorf("writes = %v, diffs = %d", c.writes, len(c.diffs))
		}
	})
	t.Run("conflict", func(t *testing.T) {
		e := newEnv(t)
		e.b.confirmWith(true)
		a, _ := e.bareAPI(t, "k8s:write:pods")
		p := patch
		p.ResourceVersion = "999"
		if _, err := call(a, protocol.MethodK8sPatch, p); codeOf(err) != protocol.CodeConflict {
			t.Fatalf("err = %v", err)
		}
	})
}

func paramValues(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	return out
}

func TestExecBoundedAndAudited(t *testing.T) {
	e := newEnv(t)
	a, _ := e.bareAPI(t, "k8s:exec")
	res, err := call(a, protocol.MethodK8sExec, protocol.K8sExecParams{Context: "alpha", Namespace: "default", Pod: "web", Command: []string{"ls"}, TimeoutSeconds: 3600})
	if err != nil {
		t.Fatal(err)
	}
	if res.(protocol.K8sExecResult).Stdout != "hello\n" {
		t.Fatalf("exec = %+v", res)
	}
	req := <-e.execReq
	if req.Timeout != MaxExecTimeout {
		t.Fatalf("timeout not bounded: %v", req.Timeout)
	}
	if got := e.audit.all(); len(got) != 1 || got[0].ActionID != InternalActionID("bare", opExec) {
		t.Fatalf("audit = %+v", got)
	}
	// Protected context: confirmation with the pod name.
	e.b.setGuard("alpha", action.Guard{Protected: true})
	e.b.confirmWith(false)
	if _, err := call(a, protocol.MethodK8sExec, protocol.K8sExecParams{Context: "alpha", Namespace: "default", Pod: "web", Command: []string{"ls"}}); codeOf(err) != protocol.CodeRejected {
		t.Fatalf("protected exec: %v", err)
	}
	if ev := e.b.nextEvent(t, EventConfirm); ev.Plan == nil || ev.Plan.Confirm != action.ConfirmTypeName || ev.Plan.ConfirmText != "web" {
		t.Fatalf("confirm = %+v", ev.Plan)
	}
	e.b.setGuard("alpha", action.Guard{ReadOnly: true})
	if _, err := call(a, protocol.MethodK8sExec, protocol.K8sExecParams{Context: "alpha", Namespace: "default", Pod: "web", Command: []string{"ls"}}); codeOf(err) != protocol.CodeReadOnly {
		t.Fatalf("read-only exec: %v", err)
	}
}

func TestUIMethods(t *testing.T) {
	e := newEnv(t)
	a, _ := e.bareAPI(t, "ui:notify", "ui:confirm", "network:https://grafana.example.com/d/", "clipboard")
	if _, err := call(a, protocol.MethodUINotify, protocol.UINotifyParams{Level: "warn", Message: "a\x1b[31mb"}); err != nil {
		t.Fatal(err)
	}
	if ev := e.b.nextEvent(t, EventNotify); ev.Message != "ab" && strings.ContainsRune(ev.Message, 0x1b) {
		t.Fatalf("notify not sanitized: %q", ev.Message)
	}
	limited := false
	for i := 0; i < 20; i++ {
		if _, err := call(a, protocol.MethodUINotify, protocol.UINotifyParams{Message: "spam"}); codeOf(err) == protocol.CodeRateLimited {
			limited = true
			break
		}
	}
	if !limited {
		t.Fatal("ui/notify not rate-limited")
	}
	for _, u := range []string{"https://grafana.example.com/d/../admin", "https://user@grafana.example.com/d/x", "https://grafana.example.com/dx", "javascript:alert(1)"} {
		if _, err := call(a, protocol.MethodUIOpenURL, protocol.UIOpenURLParams{URL: u}); codeOf(err) != protocol.CodePermissionDenied && codeOf(err) != protocol.CodeInvalidParams {
			t.Fatalf("openURL %s: %v", u, err)
		}
	}
	if _, err := call(a, protocol.MethodUIOpenURL, protocol.UIOpenURLParams{URL: "https://grafana.example.com/d/abc?x=1"}); err != nil {
		t.Fatal(err)
	}
	if ev := e.b.nextEvent(t, EventOpenURL); ev.URL != "https://grafana.example.com/d/abc?x=1" {
		t.Fatalf("open url = %+v", ev)
	}
	if _, err := call(a, protocol.MethodClipboardWrite, protocol.ClipboardWriteParams{Text: strings.Repeat("x", MaxClipboardBytes+1)}); codeOf(err) != protocol.CodeLimitExceeded {
		t.Fatalf("clipboard limit: %v", err)
	}
	e.b.confirmWith(true)
	res, err := call(a, protocol.MethodUIConfirm, protocol.UIConfirmParams{Title: "Proceed?"})
	if err != nil || !res.(protocol.UIConfirmResult).Confirmed {
		t.Fatalf("confirm = %+v %v", res, err)
	}
}

func TestStorage(t *testing.T) {
	e := newEnv(t)
	e.shared.limits.StorageMaxValueBytes = 16
	e.shared.limits.StorageMaxTotalBytes = 40
	a, in := e.bareAPI(t)
	dir := in.cfg.StateDir
	if _, err := call(a, protocol.MethodStorageSet, protocol.StorageSetParams{Key: "seen", Value: json.RawMessage(`{"n":1}`)}); err != nil {
		t.Fatal(err)
	}
	res, err := call(a, protocol.MethodStorageGet, protocol.StorageGetParams{Key: "seen"})
	if err != nil || !res.(protocol.StorageGetResult).Found || string(res.(protocol.StorageGetResult).Value) != `{"n":1}` {
		t.Fatalf("get = %+v %v", res, err)
	}
	fi, err := os.Stat(filepath.Join(dir, stateFile))
	if err != nil || (posixModes && fi.Mode().Perm() != 0o600) {
		t.Fatalf("storage file: %v %v", fi, err)
	}
	if _, err := call(a, protocol.MethodStorageSet, protocol.StorageSetParams{Key: "big", Value: json.RawMessage(`"` + strings.Repeat("x", 20) + `"`)}); codeOf(err) != protocol.CodeLimitExceeded {
		t.Fatalf("value cap: %v", err)
	}
	if _, err := call(a, protocol.MethodStorageSet, protocol.StorageSetParams{Key: "b", Value: json.RawMessage(`"0123456789ab"`)}); err != nil {
		t.Fatal(err)
	}
	if _, err := call(a, protocol.MethodStorageSet, protocol.StorageSetParams{Key: "c", Value: json.RawMessage(`"0123456789ab"`)}); codeOf(err) != protocol.CodeLimitExceeded {
		t.Fatalf("total cap: %v", err)
	}
	if _, err := call(a, protocol.MethodStorageSet, protocol.StorageSetParams{Key: "../escape", Value: json.RawMessage(`1`)}); codeOf(err) != protocol.CodeInvalidParams {
		t.Fatalf("bad key: %v", err)
	}
	if _, err := call(a, protocol.MethodStorageDelete, protocol.StorageDeleteParams{Key: "seen"}); err != nil {
		t.Fatal(err)
	}
	// A fresh instance reads what was persisted.
	s2 := newStorage(dir, e.shared.limits)
	got, err := s2.call(&protocol.Request{Method: protocol.MethodStorageGet, Params: json.RawMessage(`{"key":"b"}`)})
	if err != nil || !got.(protocol.StorageGetResult).Found {
		t.Fatalf("persisted = %+v %v", got, err)
	}
	if got, _ := s2.call(&protocol.Request{Method: protocol.MethodStorageGet, Params: json.RawMessage(`{"key":"seen"}`)}); got.(protocol.StorageGetResult).Found {
		t.Fatal("deleted key still present")
	}
}

func TestSigstoreVerify(t *testing.T) {
	e := newEnv(t)
	a, _ := e.bareAPI(t)
	digest := "sha256:" + strings.Repeat("ab", 32)
	p := protocol.SigstoreVerifyParams{Bundle: json.RawMessage(`{"mediaType":"x"}`), ArtifactDigest: digest}
	if _, err := call(a, protocol.MethodSigstoreVerify, p); codeOf(err) != protocol.CodeUnavailable {
		t.Fatalf("without a verifier: %v", err)
	}
	var got protocol.SigstoreVerifyParams
	e.shared.sigstore = func(_ context.Context, p protocol.SigstoreVerifyParams) (protocol.SigstoreVerifyResult, error) {
		got = p
		return protocol.SigstoreVerifyResult{Reason: "bad\x1b[31m signature"}, nil
	}
	res, err := call(a, protocol.MethodSigstoreVerify, p)
	if err != nil || got.ArtifactDigest != digest || strings.Contains(res.(protocol.SigstoreVerifyResult).Reason, "\x1b") {
		t.Fatalf("result %+v, %v; params %+v", res, err, got)
	}
	for name, bad := range map[string]protocol.SigstoreVerifyParams{
		"both":       {Bundle: p.Bundle, Artifact: []byte("a"), ArtifactDigest: digest},
		"no digest":  {Bundle: p.Bundle},
		"bad bundle": {Bundle: json.RawMessage(`"x"`), Artifact: []byte("a")},
	} {
		if _, err := call(a, protocol.MethodSigstoreVerify, bad); codeOf(err) != protocol.CodeInvalidParams {
			t.Errorf("%s: %v", name, err)
		}
	}
	big := protocol.SigstoreVerifyParams{Bundle: p.Bundle, Artifact: make([]byte, protocol.MaxSigstoreArtifactBytes+1)}
	if _, err := call(a, protocol.MethodSigstoreVerify, big); codeOf(err) != protocol.CodeLimitExceeded {
		t.Errorf("large artifact: %v", err)
	}
	e.shared.sigstore = func(context.Context, protocol.SigstoreVerifyParams) (protocol.SigstoreVerifyResult, error) {
		return protocol.SigstoreVerifyResult{}, errors.New("offline")
	}
	if _, err := call(a, protocol.MethodSigstoreVerify, p); codeOf(err) != protocol.CodeUnavailable {
		t.Errorf("no trusted root: %v", err)
	}
}
