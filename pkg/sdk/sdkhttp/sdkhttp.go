// Package sdkhttp lets plugins use net/http over Vigie's net/fetch host
// API. A WebAssembly plugin has no sockets: this is how it calls an HTTP
// API, within its network: permissions. Native plugins can use it too.
//
// It is a package of its own so that plugins which do not need it do not
// carry net/http (several megabytes in a WebAssembly module).
package sdkhttp

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/theo-mrn/vigie/pkg/sdk"
	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

// Client returns an HTTP client making its requests through Vigie.
func Client(host *sdk.Host) *http.Client { return &http.Client{Transport: Transport(host)} }

// Transport returns the http.RoundTripper of [Client].
//
// Vigie follows redirects itself, checking each against the plugin's
// permissions. Repeated request headers are joined with ", ". Bodies are
// read in memory and limited to [protocol.MaxFetchBodyBytes].
func Transport(host *sdk.Host) http.RoundTripper { return transport{host} }

type transport struct{ host *sdk.Host }

func (t transport) RoundTrip(r *http.Request) (*http.Response, error) {
	req := sdk.FetchRequest{Method: r.Method, URL: r.URL.String()}
	if r.Body != nil {
		body, err := io.ReadAll(io.LimitReader(r.Body, protocol.MaxFetchBodyBytes+1))
		if err := errors.Join(err, r.Body.Close()); err != nil {
			return nil, err
		}
		if len(body) > protocol.MaxFetchBodyBytes {
			return nil, fmt.Errorf("sdkhttp: request body larger than %d bytes", protocol.MaxFetchBodyBytes)
		}
		req.Body = body
	}
	if len(r.Header) > 0 {
		req.Headers = make(map[string]string, len(r.Header))
		for name, values := range r.Header {
			req.Headers[name] = strings.Join(values, ", ")
		}
	}
	if deadline, ok := r.Context().Deadline(); ok {
		req.TimeoutSeconds = max(1, int((time.Until(deadline)+time.Second-1)/time.Second))
	}
	res, err := t.host.Fetch(r.Context(), req)
	if err != nil {
		return nil, err
	}
	header := http.Header{}
	for name, values := range res.Headers {
		header[http.CanonicalHeaderKey(name)] = values
	}
	return &http.Response{
		Status: fmt.Sprintf("%d %s", res.Status, http.StatusText(res.Status)), StatusCode: res.Status,
		Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: header, Body: io.NopCloser(bytes.NewReader(res.Body)), ContentLength: int64(len(res.Body)),
		Request: r,
	}, nil
}
