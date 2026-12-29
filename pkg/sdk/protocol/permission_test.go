package protocol

import (
	"strings"
	"testing"
)

func TestParsePermissionValid(t *testing.T) {
	cases := map[string]Permission{
		"k8s:read:pods":                        {Kind: PermK8sRead, Resource: "pods"},
		"k8s:read:deployments.apps":            {Kind: PermK8sRead, Resource: "deployments.apps"},
		"k8s:read:applications.argoproj.io":    {Kind: PermK8sRead, Resource: "applications.argoproj.io"},
		"k8s:read:*":                           {Kind: PermK8sRead, Resource: "*"},
		"k8s:write:applications.argoproj.io":   {Kind: PermK8sWrite, Resource: "applications.argoproj.io"},
		"k8s:write:*":                          {Kind: PermK8sWrite, Resource: "*"},
		"k8s:exec":                             {Kind: PermK8sExec},
		"k8s:logs":                             {Kind: PermK8sLogs},
		"k8s:proxy:pods:9187":                  {Kind: PermK8sProxy, Resource: "pods:9187"},
		"k8s:secrets":                          {Kind: PermK8sSecrets},
		"k8s:secrets:type=helm.sh/release.v1":  {Kind: PermK8sSecrets, SecretType: "helm.sh/release.v1"},
		"k8s:secrets:type=Opaque":              {Kind: PermK8sSecrets, SecretType: "Opaque"},
		"network:https://argocd.internal":      {Kind: PermNetwork, URL: "https://argocd.internal"},
		"network:http://localhost:3000/d/":     {Kind: PermNetwork, URL: "http://localhost:3000/d/"},
		"network:https://10.0.0.1:8443/api/v1": {Kind: PermNetwork, URL: "https://10.0.0.1:8443/api/v1"},
		"fs:read:~/.config/argo":               {Kind: PermFSRead, Path: "~/.config/argo"},
		"fs:read:~":                            {Kind: PermFSRead, Path: "~"},
		"fs:write:/tmp/vigie/":                 {Kind: PermFSWrite, Path: "/tmp/vigie/"},
		"fs:write:/":                           {Kind: PermFSWrite, Path: "/"},
		"fs:read:/etc/.hidden/..dots/...":      {Kind: PermFSRead, Path: "/etc/.hidden/..dots/..."},
		"kubeconfig":                           {Kind: PermKubeconfig},
		"clipboard":                            {Kind: PermClipboard},
		"ui:notify":                            {Kind: PermUINotify},
		"ui:confirm":                           {Kind: PermUIConfirm},
	}
	for in, want := range cases {
		got, err := ParsePermission(in)
		if err != nil {
			t.Fatalf("%s: %v", in, err)
		}
		if got != want {
			t.Fatalf("%s: got %+v, want %+v", in, got, want)
		}
		if got.String() != in {
			t.Fatalf("%s: String() = %s", in, got.String())
		}
	}
}

func TestParsePermissionInvalid(t *testing.T) {
	for _, in := range []string{
		"", "k8s", "k8s:read", "k8s:read:", "k8s:read:Pods", "k8s:read:argoproj.io/applications",
		"k8s:read:pods.", "k8s:read:.pods", "k8s:read:-pods", "k8s:read:*.apps", "k8s:read:pods,secrets",
		"k8s:delete:pods", "k8s:logs:pods", "k8s:proxy", "k8s:proxy:pods", "k8s:proxy:nodes:10250", "k8s:proxy:pods:0", "k8s:proxy:pods:http", "k8s:proxy:*:80",
		"k8s:exec:pods", "k8s:secrets:x", "k8s:secrets:", "k8s:secrets:type=", "k8s:secrets:type=*", "k8s:secrets:type=a b",
		"k8s:secrets:type=/a", "k8s:secrets:type=a\nb", "K8S:exec", " k8s:exec", "k8s:exec ",
		"network:", "network:argocd.internal", "network:ftp://x", "network:https://", "network:https://Argo.internal",
		"network:https://user@host", "network:https://host?x=1", "network:https://host#f", "network:https://host/a b",
		"network:https://host:", "network:https://host:123456", "network:https://*.host",
		"fs:read:", "fs:read:relative/path", "fs:read:/a/../b", "fs:read:/a/./b", "fs:read:/..", "fs:read://a",
		"fs:read:~user/x", "fs:read:/a\x00b", "fs:read:/a b", "fs:exec:/bin", "fs:write:~/../etc",
		"kubeconfig:x", "clipboard:read", "ui:toast", "ui:", "storage",
	} {
		if _, err := ParsePermission(in); err == nil {
			t.Fatalf("%q: want an error", in)
		}
	}
}

func TestPermissionAllows(t *testing.T) {
	type call struct{ method, resource string }
	cases := []struct {
		perm  string
		allow []call
		deny  []call
	}{
		{
			perm:  "k8s:read:pods",
			allow: []call{{MethodK8sList, "pods"}, {MethodK8sGet, "pods"}, {MethodK8sWatch, "pods"}},
			deny: []call{{MethodK8sList, "secrets"}, {MethodK8sPatch, "pods"}, {MethodK8sDelete, "pods"},
				{MethodK8sList, "pods.metrics.k8s.io"}, {MethodK8sList, "*"}, {MethodK8sList, ""}, {MethodK8sExec, ""}},
		},
		{
			perm:  "k8s:proxy:pods:9187",
			allow: []call{{MethodK8sProxy, "pods:9187"}},
			deny:  []call{{MethodK8sProxy, "services:9187"}, {MethodK8sProxy, "pods:91"}, {MethodK8sProxy, ""}, {MethodK8sGet, "pods"}, {MethodK8sLogs, ""}},
		},
		{
			perm:  "k8s:logs",
			allow: []call{{MethodK8sLogs, ""}},
			deny:  []call{{MethodK8sGet, "pods"}, {MethodK8sExec, ""}},
		},
		{
			perm:  "k8s:read:*",
			allow: []call{{MethodK8sList, "pods"}, {MethodK8sGet, "secrets"}, {MethodK8sWatch, "applications.argoproj.io"}},
			deny:  []call{{MethodK8sApply, "pods"}, {MethodK8sList, "*"}},
		},
		{
			perm: "k8s:write:deployments.apps",
			allow: []call{{MethodK8sPatch, "deployments.apps"}, {MethodK8sApply, "deployments.apps"},
				{MethodK8sDelete, "deployments.apps"}, {MethodK8sGet, "deployments.apps"}},
			deny: []call{{MethodK8sPatch, "deployments"}, {MethodK8sPatch, "statefulsets.apps"}},
		},
		{perm: "k8s:exec", allow: []call{{MethodK8sExec, ""}}, deny: []call{{MethodK8sGet, "pods"}}},
		{perm: "clipboard", allow: []call{{MethodClipboardWrite, ""}}, deny: []call{{MethodUINotify, ""}}},
		{perm: "ui:notify", allow: []call{{MethodUINotify, ""}}, deny: []call{{MethodUIConfirm, ""}}},
		{perm: "ui:confirm", allow: []call{{MethodUIConfirm, ""}}, deny: []call{{MethodUINotify, ""}}},
		{
			perm: "network:https://grafana.example.com/d",
			allow: []call{{MethodUIOpenURL, "https://grafana.example.com/d"}, {MethodUIOpenURL, "https://grafana.example.com/d/abc?x=1#f"},
				{MethodUIOpenURL, "https://GRAFANA.example.com/d/x"}, {MethodUIOpenURL, "https://grafana.example.com/d?orgId=1"}},
			deny: []call{{MethodUIOpenURL, "https://grafana.example.com/dash"}, {MethodUIOpenURL, "https://grafana.example.com.evil.io/d"},
				{MethodUIOpenURL, "http://grafana.example.com/d"}, {MethodUIOpenURL, "https://grafana.example.com:444/d"},
				{MethodUIOpenURL, "https://grafana.example.com/d/../admin"}, {MethodUIOpenURL, "https://grafana.example.com/d/%2e%2e/admin"},
				{MethodUIOpenURL, "https://grafana.example.com/d%2fx"}, {MethodUIOpenURL, "https://u:p@grafana.example.com/d"},
				{MethodUIOpenURL, "javascript:alert(1)"}, {MethodUIOpenURL, "https://grafana.example.com/d\\x"},
				{MethodUIOpenURL, "file:///etc/passwd"}, {MethodUIOpenURL, "%%"}},
		},
		{
			perm:  "network:https://argocd.internal",
			allow: []call{{MethodNetFetch, "https://argocd.internal/api"}, {MethodUIOpenURL, "https://argocd.internal"}, {MethodUIOpenURL, "https://argocd.internal/applications/x"}},
			deny: []call{{MethodNetFetch, "https://argocd.internal.evil.io/"}, {MethodNetFetch, "http://argocd.internal/"},
				{MethodUIOpenURL, "https://argocd.internal.evil.io/"}, {MethodUIOpenURL, "https://argocd.internalx/"}},
		},
		{perm: "fs:read:/tmp", deny: []call{{MethodStorageGet, ""}, {MethodUIOpenURL, "/tmp"}}},
		{perm: "kubeconfig", deny: []call{{MethodK8sList, "pods"}}},
	}
	for _, tc := range cases {
		p, err := ParsePermission(tc.perm)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range tc.allow {
			if !p.Allows(c.method, c.resource) {
				t.Errorf("%s should allow %s %q", tc.perm, c.method, c.resource)
			}
		}
		for _, c := range tc.deny {
			if p.Allows(c.method, c.resource) {
				t.Errorf("%s should deny %s %q", tc.perm, c.method, c.resource)
			}
		}
	}
}

func TestRevealSecret(t *testing.T) {
	cases := []struct {
		perms  []string
		reveal []string
		mask   []string
		any    bool
	}{
		{perms: []string{"k8s:read:secrets"}, mask: []string{"Opaque", ""}},
		{perms: []string{"k8s:secrets:type=helm.sh/release.v1"}, reveal: []string{"helm.sh/release.v1"},
			mask: []string{"Opaque", "", "helm.sh/release.v10", "helm.sh/release", "HELM.SH/release.v1", "kubernetes.io/tls"}, any: true},
		{perms: []string{"k8s:secrets:type=a", "k8s:secrets:type=b"}, reveal: []string{"a", "b"}, mask: []string{"c"}, any: true},
		{perms: []string{"k8s:secrets"}, reveal: []string{"Opaque", "", "helm.sh/release.v1"}, any: true},
	}
	for _, c := range cases {
		set, err := ParsePermissions(c.perms)
		if err != nil {
			t.Fatal(err)
		}
		if set.RevealsSecrets() != c.any {
			t.Errorf("%v: RevealsSecrets = %v", c.perms, !c.any)
		}
		for _, typ := range c.reveal {
			if !set.RevealSecret(typ) {
				t.Errorf("%v: %q must be revealed", c.perms, typ)
			}
		}
		for _, typ := range c.mask {
			if set.RevealSecret(typ) {
				t.Errorf("%v: %q must stay masked", c.perms, typ)
			}
		}
	}
}

func TestScopedRisks(t *testing.T) {
	for perm, want := range map[string]Risk{
		"k8s:secrets":                         RiskDangerous,
		"k8s:secrets:type=Opaque":             RiskDangerous,
		"k8s:secrets:type=kubernetes.io/tls":  RiskDangerous,
		"k8s:secrets:type=helm.sh/release.v1": RiskHigh,
		"fs:read:/":                           RiskHigh,
		"fs:read:~":                           RiskHigh,
		"fs:read:~/.kube":                     RiskDangerous,
		"fs:read:~/.kube/config":              RiskDangerous,
		"fs:read:~/.ssh":                      RiskDangerous,
		"fs:read:~/.config/argo":              RiskMedium,
		"fs:read:/etc/ssl":                    RiskMedium,
	} {
		p, err := ParsePermission(perm)
		if err != nil {
			t.Fatal(err)
		}
		if p.Risk() != want {
			t.Errorf("%s: risk %s, want %s", perm, p.Risk(), want)
		}
	}
}

func TestPermissionSet(t *testing.T) {
	set, err := ParsePermissions([]string{"k8s:read:pods", "ui:notify", "k8s:read:pods", "k8s:read:secrets"})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(set.Strings(), " "); got != "k8s:read:pods ui:notify k8s:read:secrets" {
		t.Fatalf("Strings: %s", got)
	}
	if len(set.Permissions()) != 3 {
		t.Fatal("duplicates must be dropped")
	}
	for _, m := range []string{MethodStorageGet, MethodStorageSet, MethodStorageDelete, MethodK8sUnwatch, MethodColumnsCompute} {
		if !set.Allows(m, "") {
			t.Fatalf("%s needs no permission", m)
		}
	}
	if !set.CanRead("pods") || set.CanRead("deployments.apps") || set.RevealsSecrets() {
		t.Fatal("CanRead / RevealsSecrets")
	}
	err = set.Check(MethodK8sPatch, "pods")
	var perr *Error
	if !asError(err, &perr) || perr.Code != CodePermissionDenied || perr.Data.Permission != "k8s:write:pods" {
		t.Fatalf("Check: %v", err)
	}
	if set.Check(MethodUINotify, "") != nil {
		t.Fatal("ui:notify granted")
	}
	if err := set.Check(MethodUIOpenURL, "https://x.example"); err == nil || !strings.Contains(err.Error(), "network:https://x.example") {
		t.Fatalf("openURL: %v", err)
	}

	withSecrets, _ := ParsePermissions([]string{"k8s:secrets"})
	if !withSecrets.RevealsSecrets() || withSecrets.CanRead("secrets") {
		t.Fatal("k8s:secrets reveals values but grants no read")
	}

	if _, err := ParsePermissions([]string{"k8s:read:pods", "bogus", "k8s:nope"}); err == nil ||
		!strings.Contains(err.Error(), `"bogus"`) || !strings.Contains(err.Error(), `"k8s:nope"`) {
		t.Fatalf("every invalid entry must be reported: %v", err)
	}
	var zero PermissionSet
	if zero.Allows(MethodK8sList, "pods") || !zero.Allows(MethodStorageGet, "") {
		t.Fatal("zero set")
	}
}

func asError(err error, target **Error) bool {
	e, ok := err.(*Error) //nolint:errorlint // test helper on an unwrapped value
	if ok {
		*target = e
	}
	return ok
}

func TestPermissionRisk(t *testing.T) {
	for in, want := range map[string]Risk{
		"kubeconfig": RiskDangerous, "k8s:secrets": RiskDangerous, "k8s:exec": RiskDangerous,
		"k8s:logs": RiskHigh, "k8s:proxy:pods:9187": RiskHigh,
		"k8s:write:*": RiskDangerous, "k8s:write:pods": RiskHigh, "k8s:read:*": RiskHigh,
		"k8s:read:secrets": RiskMedium, "k8s:read:pods": RiskLow, "fs:write:~": RiskDangerous,
		"fs:write:/tmp": RiskHigh, "fs:read:/tmp": RiskMedium, "network:https://x": RiskHigh,
		"clipboard": RiskMedium, "ui:notify": RiskLow, "ui:confirm": RiskLow,
	} {
		p, _ := ParsePermission(in)
		if p.Risk() != want {
			t.Errorf("%s: got %v, want %v", in, p.Risk(), want)
		}
	}
	if (Permission{}).Risk() != RiskDangerous || Risk(0).String() != "unknown" || RiskHigh.String() != "high" {
		t.Fatal("zero permission")
	}
}

func TestRequiredPermissionCoversMethodTable(t *testing.T) {
	for _, m := range Methods() {
		got := RequiredPermission(m.Name, "<x>")
		want := strings.NewReplacer("<kind>:<port>", "<x>", "<kind>", "<x>", "<url>", "<x>").Replace(m.Permission)
		if got != want {
			t.Errorf("%s: RequiredPermission %q, table %q", m.Name, got, m.Permission)
		}
		if m.Permission != "" && m.Direction != PluginToHost {
			t.Errorf("%s: only host API methods need permissions", m.Name)
		}
	}
}

func TestValidKindID(t *testing.T) {
	for in, want := range map[string]bool{"pods": true, "deployments.apps": true, "Pods": false, "": false, "*": false, "a/b": false} {
		if ValidKindID(in) != want {
			t.Errorf("%q: want %v", in, want)
		}
	}
}
