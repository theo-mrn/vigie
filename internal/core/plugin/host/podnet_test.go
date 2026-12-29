package host

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"

	"github.com/theo-mrn/vigie/internal/core/cluster"
	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

func TestPodLogs(t *testing.T) {
	e := newEnv(t)
	a, _ := e.bareAPI(t, "k8s:read:pods")
	p := protocol.K8sLogsParams{Namespace: "default", Pod: "web", Container: "c", TailLines: 1 << 30, SinceTime: time.Unix(1000, 0)}
	if _, err := call(a, protocol.MethodK8sLogs, p); codeOf(err) != protocol.CodePermissionDenied {
		t.Fatalf("without k8s:logs: %v", err)
	}
	a, _ = e.bareAPI(t, "k8s:logs")
	res, err := call(a, protocol.MethodK8sLogs, p)
	if err != nil {
		t.Fatal(err)
	}
	if got := res.(protocol.K8sLogsResult); got.Text != "fake logs" || got.Truncated {
		t.Errorf("got %+v", got)
	}
	var opts *corev1.PodLogOptions
	for _, act := range e.cl.Kube.Actions() {
		if g, ok := act.(k8stesting.GenericAction); ok && act.GetSubresource() == "log" {
			opts = g.GetValue().(*corev1.PodLogOptions)
		}
	}
	if opts == nil || opts.Container != "c" || *opts.TailLines != protocol.MaxLogsLines || opts.SinceTime.Unix() != 1000 || opts.Follow {
		t.Errorf("options %+v", opts)
	}
	if _, err := call(a, protocol.MethodK8sLogs, protocol.K8sLogsParams{Pod: "web"}); codeOf(err) != protocol.CodeInvalidParams {
		t.Errorf("without a namespace: %v", err)
	}
}

func TestReadTail(t *testing.T) {
	for _, c := range []struct {
		in        string
		maxBytes  int
		want      string
		truncated bool
	}{
		{"a\nb\n", 10, "a\nb\n", false},
		{"", 10, "", false},
		{strings.Repeat("0123456\n", 50000) + "last\n", 20, "0123456\nlast\n", true},
	} {
		got, truncated, err := readTail(strings.NewReader(c.in), c.maxBytes)
		if got != c.want || truncated != c.truncated || err != nil {
			t.Errorf("got %q %v %v, want %q %v", got, truncated, err, c.want, c.truncated)
		}
	}
}

func TestPodProxy(t *testing.T) {
	e := newEnv(t)
	const base = "/prefix/api/v1/namespaces/shop/"
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Method+" "+r.URL.String()+" "+r.Header.Get("Authorization"))
		switch r.URL.Path {
		case base + "pods/db-1:9187/proxy/metrics":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = io.WriteString(w, "lag 0\n")
		case base + "pods/redirect:9187/proxy/":
			w.Header().Set("Location", base+"secrets/db")
			w.WriteHeader(http.StatusFound)
		case base + "pods/broken:9187/proxy/":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, "oops")
		case base + "pods/large:9187/proxy/":
			_, _ = w.Write(make([]byte, protocol.MaxProxyBodyBytes+1))
		default:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(metav1.Status{
				TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"}, Status: "Failure",
				Reason: metav1.StatusReasonForbidden, Code: http.StatusForbidden, Message: "pods \"x\" is forbidden",
			})
		}
	}))
	defer srv.Close()
	sess, err := cluster.NewSession(t.Context(), cluster.Endpoint{
		Context: "http", REST: &rest.Config{Host: srv.URL + "/prefix", BearerToken: "tok"},
	}, e.cl.Clients(), cluster.SessionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sess.Close)
	e.b.sessions["http"] = sess
	a, _ := e.bareAPI(t, "k8s:proxy:pods:9187", "k8s:proxy:pods:9443")
	get := func(p protocol.K8sProxyParams) (protocol.K8sProxyResult, error) {
		p.Context, p.Namespace = "http", "shop"
		if p.Kind == "" {
			p.Kind = "pods"
		}
		res, err := call(a, protocol.MethodK8sProxy, p)
		if err != nil {
			return protocol.K8sProxyResult{}, err
		}
		return res.(protocol.K8sProxyResult), nil
	}
	got, err := get(protocol.K8sProxyParams{Name: "db-1", Port: 9187, Path: "/metrics", Query: map[string]string{"a": "b&c"}})
	if want := (protocol.K8sProxyResult{Status: 200, ContentType: "text/plain", Body: []byte("lag 0\n")}); err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, %v", got, err)
	}
	if want := "GET " + base + "pods/db-1:9187/proxy/metrics?a=b%26c Bearer tok"; len(seen) != 1 || seen[0] != want {
		t.Errorf("request %q, want %q", seen, want)
	}
	if got, err := get(protocol.K8sProxyParams{Name: "redirect", Port: 9187}); err != nil || got.Status != http.StatusFound || len(seen) != 2 {
		t.Errorf("a redirect must not be followed: %+v, %v, requests %q", got, err, seen)
	}
	if got, err := get(protocol.K8sProxyParams{Name: "broken", Port: 9187}); err != nil || got.Status != 500 || string(got.Body) != "oops" {
		t.Errorf("an answer of the pod is a result: %+v, %v", got, err)
	}
	for _, c := range []struct {
		p    protocol.K8sProxyParams
		code protocol.Code
	}{
		{protocol.K8sProxyParams{Name: "large", Port: 9187}, protocol.CodeLimitExceeded},
		{protocol.K8sProxyParams{Name: "x", Port: 9443, HTTPS: true}, protocol.CodeForbidden},
		{protocol.K8sProxyParams{Name: "x", Port: 80}, protocol.CodePermissionDenied},
		{protocol.K8sProxyParams{Kind: "services", Name: "x", Port: 9187}, protocol.CodePermissionDenied},
	} {
		if _, err := get(c.p); codeOf(err) != c.code {
			t.Errorf("%+v: got %v, want code %d", c.p, err, c.code)
		}
	}
	if last := seen[len(seen)-1]; !strings.Contains(last, "/pods/https:x:9443/proxy/ ") {
		t.Errorf("https request %q", last)
	}
	n := len(seen)
	for _, p := range []protocol.K8sProxyParams{
		{Name: "x", Port: 9187, Path: "/../../../secrets/db"}, {Name: "x", Port: 9187, Path: "/a/./b"},
		{Name: "x", Port: 9187, Path: "metrics"}, {Name: "x", Port: 9187, Path: "/%2e%2e/x"}, {Name: "x", Port: 9187, Path: "/a?b=c"},
		{Name: "x/../y", Port: 9187}, {Name: "x:80", Port: 9187}, {Name: "", Port: 9187},
	} {
		if _, err := get(p); codeOf(err) != protocol.CodeInvalidParams {
			t.Errorf("%+v: got %v", p, err)
		}
	}
	if len(seen) != n {
		t.Errorf("invalid requests were sent: %q", seen[n:])
	}
}

func TestListFields(t *testing.T) {
	e := newEnv(t)
	a, _ := e.bareAPI(t, "k8s:read:pods")
	res, err := call(a, protocol.MethodK8sList, protocol.K8sListParams{Kind: "pods", Limit: 1, Fields: []string{"metadata.labels"}})
	if err != nil {
		t.Fatal(err)
	}
	items := res.(protocol.K8sListResult).Items
	if len(items) == 0 {
		t.Fatalf("got %+v", res)
	}
	var o map[string]any
	if err := json.Unmarshal(items[0].Raw, &o); err != nil || o["spec"] != nil || o["status"] != nil || o["kind"] != "Pod" || o["metadata"] == nil {
		t.Errorf("got %s, %v", items[0].Raw, err)
	}
	if _, err := call(a, protocol.MethodK8sList, protocol.K8sListParams{Kind: "pods", Fields: []string{"a[0]"}}); codeOf(err) != protocol.CodeInvalidParams {
		t.Errorf("invalid path: %v", err)
	}
}
