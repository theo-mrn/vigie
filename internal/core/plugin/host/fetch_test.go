package host

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

func TestNetFetch(t *testing.T) {
	var seen *http.Request
	mux := http.NewServeMux()
	mux.HandleFunc("/ok/echo", func(w http.ResponseWriter, r *http.Request) {
		seen = r.Clone(t.Context())
		b, _ := io.ReadAll(r.Body)
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write(append([]byte(r.Method+":"), b...))
	})
	mux.HandleFunc("/ok/in", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/ok/echo", http.StatusFound) })
	mux.HandleFunc("/ok/out", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/private", http.StatusFound) })
	mux.HandleFunc("/ok/loop", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/ok/loop", http.StatusFound) })
	mux.HandleFunc("/ok/big", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(bytes.Repeat([]byte("x"), protocol.MaxFetchBodyBytes+1))
	})
	mux.HandleFunc("/ok/slow", func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
		}
	})
	mux.HandleFunc("/private", func(http.ResponseWriter, *http.Request) { t.Error("the redirect left the permission") })
	srv := httptest.NewServer(mux)
	defer srv.Close()

	e := newEnv(t)
	a, _ := e.bareAPI(t, "network:"+srv.URL+"/ok")
	fetch := func(p protocol.NetFetchParams) (protocol.NetFetchResult, error) {
		res, err := call(a, protocol.MethodNetFetch, p)
		if err != nil {
			return protocol.NetFetchResult{}, err
		}
		return res.(protocol.NetFetchResult), nil
	}
	res, err := fetch(protocol.NetFetchParams{Method: "POST", URL: srv.URL + "/ok/echo", Body: []byte("\x00hi"), Headers: map[string]string{"authorization": "Bearer x"}})
	if err != nil || res.Status != http.StatusAccepted || string(res.Body) != "POST:\x00hi" {
		t.Fatalf("POST: %+v, %v", res, err)
	}
	if seen.Header.Get("Authorization") != "Bearer x" || seen.UserAgent() != "vigie-plugin/bare" {
		t.Errorf("headers: %v", seen.Header)
	}
	if res, err = fetch(protocol.NetFetchParams{URL: srv.URL + "/ok/in"}); err != nil || res.URL != srv.URL+"/ok/echo" || string(res.Body) != "GET:" {
		t.Errorf("redirect: %+v, %v", res, err)
	}
	if res, err = fetch(protocol.NetFetchParams{URL: srv.URL + "/ok/missing"}); err != nil || res.Status != http.StatusNotFound {
		t.Errorf("404 is a result: %+v, %v", res, err)
	}
	for name, tc := range map[string]struct {
		p    protocol.NetFetchParams
		want protocol.Code
	}{
		"outside the prefix": {protocol.NetFetchParams{URL: srv.URL + "/private"}, protocol.CodePermissionDenied},
		"dot segments":       {protocol.NetFetchParams{URL: srv.URL + "/ok/../private"}, protocol.CodePermissionDenied},
		"redirected outside": {protocol.NetFetchParams{URL: srv.URL + "/ok/out"}, protocol.CodePermissionDenied},
		"redirect loop":      {protocol.NetFetchParams{URL: srv.URL + "/ok/loop"}, protocol.CodeUnavailable},
		"body too large":     {protocol.NetFetchParams{URL: srv.URL + "/ok/big"}, protocol.CodeLimitExceeded},
		"timeout":            {protocol.NetFetchParams{URL: srv.URL + "/ok/slow", TimeoutSeconds: 1}, protocol.CodeTimeout},
		"method":             {protocol.NetFetchParams{Method: "CONNECT", URL: srv.URL + "/ok/echo"}, protocol.CodeInvalidParams},
		"Host header":        {protocol.NetFetchParams{URL: srv.URL + "/ok/echo", Headers: map[string]string{"host": "x"}}, protocol.CodeInvalidParams},
		"header injection":   {protocol.NetFetchParams{URL: srv.URL + "/ok/echo", Headers: map[string]string{"X": "a\r\nHost: b"}}, protocol.CodeInvalidParams},
		"file scheme":        {protocol.NetFetchParams{URL: "file:///etc/passwd"}, protocol.CodePermissionDenied},
	} {
		if _, err := fetch(tc.p); codeOf(err) != tc.want {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}
}

// A granted name must not lead to this machine or to a metadata service.
func TestFetchRefusesLocalAddresses(t *testing.T) {
	for addr, refused := range map[string]bool{
		"127.0.0.1:80": true, "[::1]:80": true, "169.254.169.254:80": true, "[fe80::1]:80": true,
		"0.0.0.0:80": true, "[::ffff:127.0.0.1]:80": true, "10.0.0.8:443": false, "93.184.216.34:443": false,
	} {
		if err := refuseLocal("tcp", addr, nil); (err != nil) != refused {
			t.Errorf("%s: %v", addr, err)
		}
	}
	via := func(name string, proxy *url.URL) string {
		used := "direct"
		f := newFetcher()
		f.proxy = func(*http.Request) (*url.URL, error) { return proxy, nil }
		f.direct = roundTrip(func() { used = "direct" })
		f.proxied = roundTrip(func() { used = "proxied" })
		if res, _ := f.RoundTrip(httptest.NewRequest(http.MethodGet, "http://"+name+"/", nil)); res != nil {
			_ = res.Body.Close()
		}
		return used
	}
	for name, want := range map[string]string{"intranet.example.com": "direct", "localhost": "proxied", "127.0.0.1:9090": "proxied"} {
		if got := via(name, nil); got != want {
			t.Errorf("%s: %s, want %s", name, got, want)
		}
	}
	if got := via("intranet.example.com", &url.URL{Scheme: "http", Host: "127.0.0.1:3128"}); got != "proxied" {
		t.Errorf("behind a proxy: %s", got)
	}
	err := fetchError(t.Context(), &url.Error{Op: "Get", URL: "http://x/?token=s3cret", Err: errLocalAddress})
	if codeOf(err) != protocol.CodeBlocked || strings.Contains(err.Error(), "s3cret") {
		t.Errorf("error: %v", err)
	}
}

type roundTrip func()

func (f roundTrip) RoundTrip(*http.Request) (*http.Response, error) {
	f()
	return nil, errors.New("not sent")
}
