package sdkhttp_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/theo-mrn/vigie/pkg/sdk"
	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
	"github.com/theo-mrn/vigie/pkg/sdk/sdkhttp"
	"github.com/theo-mrn/vigie/pkg/sdk/sdktest"
)

func TestClient(t *testing.T) {
	var client *http.Client
	p := sdk.New("web")
	h := sdktest.New(t, p, sdktest.Options{Permissions: []string{"network:https://api.example.com/v1"}})
	client = sdkhttp.Client(p.Host())

	res, err := client.Get("https://api.example.com/v1/x")
	if err == nil {
		_ = res.Body.Close()
	}
	if protocol.CodeOf(err) != protocol.CodeUnavailable {
		t.Fatalf("without a handler: %v", err)
	}
	h.SetHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/echo":
			body, _ := io.ReadAll(r.Body)
			w.Header().Set("X-Got", r.Header.Get("X-Multi"))
			w.WriteHeader(http.StatusTeapot)
			_, _ = fmt.Fprintf(w, "%s %s %s", r.Method, r.Host, body)
		case "/v1/inside":
			http.Redirect(w, r, "/v1/echo", http.StatusFound)
		case "/v1/outside":
			http.Redirect(w, r, "https://evil.example.com/", http.StatusFound)
		}
	}))
	req, _ := http.NewRequest(http.MethodPost, "https://api.example.com/v1/echo?q=1", strings.NewReader("hi"))
	req.Header.Add("X-Multi", "a")
	req.Header.Add("X-Multi", "b")
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if res, err = client.Do(req.WithContext(ctx)); err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if res.StatusCode != http.StatusTeapot || res.Header.Get("X-Got") != "a, b" || string(body) != "POST api.example.com hi" {
		t.Errorf("got %s %v %q", res.Status, res.Header, body)
	}
	if res, err = client.Get("https://api.example.com/v1/inside"); err != nil || res.StatusCode != http.StatusTeapot {
		t.Errorf("redirect inside the permission: %v %v", res, err)
	}
	if err == nil {
		_ = res.Body.Close()
	}
	for _, u := range []string{"https://api.example.com/v1/outside", "https://api.example.com/v2", "http://api.example.com/v1"} {
		if res, err = client.Get(u); err == nil {
			_ = res.Body.Close()
		}
		var perr *protocol.Error
		if !errors.As(err, &perr) || perr.Code != protocol.CodePermissionDenied {
			t.Errorf("%s: %v, want PermissionDenied", u, err)
		}
	}
	big := strings.NewReader(strings.Repeat("x", protocol.MaxFetchBodyBytes+1))
	if res, err = client.Post("https://api.example.com/v1/echo", "text/plain", big); err == nil {
		_ = res.Body.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Errorf("oversized body: %v", err)
	}
}
