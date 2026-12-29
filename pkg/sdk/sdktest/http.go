package sdktest

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"

	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

// fetch serves net/fetch from the handler of SetHTTP. Redirects are
// followed and checked against the permissions, as Vigie does.
func (h *Host) fetch(ctx context.Context, req *protocol.Request) (any, error) {
	var p protocol.NetFetchParams
	if err := req.DecodeParams(&p); err != nil {
		return nil, err
	}
	h.mu.Lock()
	web := h.web
	h.mu.Unlock()
	if web == nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "sdktest: no network: call Host.SetHTTP to answer HTTP requests")
	}
	if p.Method == "" {
		p.Method = http.MethodGet
	}
	r, err := http.NewRequestWithContext(ctx, p.Method, p.URL, bytes.NewReader(p.Body))
	if err != nil {
		return nil, protocol.NewError(protocol.CodeInvalidParams, "invalid URL or method")
	}
	for name, value := range p.Headers {
		r.Header.Set(name, value)
	}
	client := &http.Client{
		Transport: handlerTransport{web},
		CheckRedirect: func(next *http.Request, _ []*http.Request) error {
			return h.perms.Check(protocol.MethodNetFetch, next.URL.String())
		},
	}
	res, err := client.Do(r)
	if err != nil {
		var perr *protocol.Error
		if errors.As(err, &perr) {
			return nil, perr
		}
		return nil, protocol.NewError(protocol.CodeUnavailable, err.Error())
	}
	defer func() { _ = res.Body.Close() }()
	var body bytes.Buffer
	if _, err := body.ReadFrom(res.Body); err != nil {
		return nil, err
	}
	if body.Len() > protocol.MaxFetchBodyBytes {
		return nil, protocol.Errorf(protocol.CodeLimitExceeded, "response body larger than %d bytes", protocol.MaxFetchBodyBytes)
	}
	return protocol.NetFetchResult{Status: res.StatusCode, URL: res.Request.URL.String(), Headers: res.Header, Body: body.Bytes()}, nil
}

// handlerTransport answers requests with a handler.
type handlerTransport struct{ h http.Handler }

func (t handlerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body == nil {
		r.Body = http.NoBody // as a server does
	}
	w := httptest.NewRecorder()
	t.h.ServeHTTP(w, r)
	res := w.Result()
	res.Request = r
	return res, nil
}
