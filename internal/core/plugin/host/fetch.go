package host

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"syscall"
	"time"

	"golang.org/x/net/http/httpguts"

	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

const (
	maxFetchRedirects   = 5
	maxFetchHeaderBytes = 64 << 10
	maxFetchHeaders     = 64
)

// fetchMethods are the HTTP methods plugins may use.
var fetchMethods = []string{
	http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions,
}

// fetchReservedHeaders are set by Vigie or would change how the request is
// routed: a plugin cannot set them.
var fetchReservedHeaders = []string{
	"Host", "Connection", "Proxy-Connection", "Proxy-Authorization", "Keep-Alive", "Te", "Trailer",
	"Transfer-Encoding", "Upgrade", "Content-Length", "Expect",
}

// fetcher performs the HTTP requests of plugins (net/fetch). It is the only
// network access of a WebAssembly plugin.
type fetcher struct {
	direct  http.RoundTripper // refuses local addresses behind public names
	proxied http.RoundTripper
	proxy   func(*http.Request) (*url.URL, error)
}

func newFetcher() *fetcher {
	transport := func(control func(string, string, syscall.RawConn) error) *http.Transport {
		d := &net.Dialer{Timeout: 10 * time.Second, Control: control}
		return &http.Transport{
			DialContext: d.DialContext, ForceAttemptHTTP2: true,
			TLSHandshakeTimeout: 10 * time.Second, MaxResponseHeaderBytes: maxFetchHeaderBytes,
			// One connection per request: nothing is left running, and a
			// plugin cannot reuse the connection of another one.
			DisableKeepAlives: true,
		}
	}
	f := &fetcher{direct: transport(refuseLocal), proxy: http.ProxyFromEnvironment}
	p := transport(nil)
	p.Proxy = func(r *http.Request) (*url.URL, error) { return f.proxy(r) }
	f.proxied = p
	return f
}

// errLocalAddress refuses a DNS name leading back to this machine.
var errLocalAddress = errors.New("the host name resolves to a local address")

// refuseLocal is a net.Dialer.Control refusing loopback, link-local and
// unspecified addresses: the user granted a name, not whatever its owner
// points it at (this machine, a cloud metadata service). Private networks
// are allowed, internal tools live there.
func refuseLocal(_, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return err
	}
	ip := ap.Addr().Unmap()
	if ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() {
		return errLocalAddress
	}
	return nil
}

// RoundTrip implements http.RoundTripper. It is called for every redirect.
func (f *fetcher) RoundTrip(r *http.Request) (*http.Response, error) {
	// A permission naming this machine or an address is explicit.
	host := strings.ToLower(strings.TrimSuffix(r.URL.Hostname(), "."))
	_, ipErr := netip.ParseAddr(host)
	if ipErr == nil || host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return f.proxied.RoundTrip(r)
	}
	if p, err := f.proxy(r); err != nil || p != nil {
		return f.proxied.RoundTrip(r) // the proxy resolves the name
	}
	return f.direct.RoundTrip(r)
}

// netFetch serves net/fetch. Handle checked that a network permission
// covers the URL; each redirect is checked again.
func (a *api) netFetch(ctx context.Context, req *protocol.Request) (any, error) {
	var p protocol.NetFetchParams
	if err := req.DecodeParams(&p); err != nil {
		return nil, err
	}
	timeout := time.Duration(p.TimeoutSeconds) * time.Second
	if timeout <= 0 || timeout > protocol.MaxFetchTimeoutSeconds*time.Second {
		timeout = protocol.MaxFetchTimeoutSeconds * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	hr, err := fetchRequest(ctx, p)
	if err != nil {
		return nil, err
	}
	hr.Header.Set("User-Agent", "vigie-plugin/"+a.in.name)
	client := &http.Client{
		Transport: a.in.shared.fetch,
		CheckRedirect: func(next *http.Request, via []*http.Request) error {
			if len(via) > maxFetchRedirects {
				return protocol.Errorf(protocol.CodeUnavailable, "more than %d redirects", maxFetchRedirects)
			}
			return a.in.perms.Check(protocol.MethodNetFetch, next.URL.String())
		},
	}
	res, err := client.Do(hr)
	if err != nil {
		return nil, fetchError(ctx, err)
	}
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(res.Body, protocol.MaxFetchBodyBytes+1))
	if err != nil {
		return nil, fetchError(ctx, err)
	}
	// Base64 and the headers must fit in a message as well.
	limit := min(protocol.MaxFetchBodyBytes, base64.StdEncoding.DecodedLen(max(a.in.limits.MaxMessageBytes-2*maxFetchHeaderBytes, 0)))
	if len(body) > limit {
		return nil, protocol.Errorf(protocol.CodeLimitExceeded, "response body larger than %d bytes", limit).
			WithData(protocol.ErrorData{Limit: int64(limit), Reason: "body-size"})
	}
	out := protocol.NetFetchResult{Status: res.StatusCode, URL: res.Request.URL.String(), Headers: res.Header, Body: body}
	a.in.log.Debug("plugin HTTP request", "method", hr.Method, "host", hr.URL.Host, "status", res.StatusCode, "bytes", len(body))
	return out, nil
}

func fetchRequest(ctx context.Context, p protocol.NetFetchParams) (*http.Request, error) {
	invalid := func(format string, args ...any) error {
		return protocol.Errorf(protocol.CodeInvalidParams, format, args...)
	}
	if p.Method == "" {
		p.Method = http.MethodGet
	}
	if !slices.Contains(fetchMethods, p.Method) {
		return nil, invalid("unsupported HTTP method %q", protocol.SanitizeLine(p.Method, 32))
	}
	if len(p.Body) > protocol.MaxFetchBodyBytes {
		return nil, protocol.Errorf(protocol.CodeLimitExceeded, "request body larger than %d bytes", protocol.MaxFetchBodyBytes).
			WithData(protocol.ErrorData{Limit: protocol.MaxFetchBodyBytes, Reason: "body-size"})
	}
	if len(p.Headers) > maxFetchHeaders {
		return nil, invalid("more than %d headers", maxFetchHeaders)
	}
	hr, err := http.NewRequestWithContext(ctx, p.Method, p.URL, strings.NewReader(string(p.Body)))
	if err != nil {
		return nil, invalid("invalid URL")
	}
	for name, value := range p.Headers {
		if !httpguts.ValidHeaderFieldName(name) || !httpguts.ValidHeaderFieldValue(value) {
			return nil, invalid("invalid header %q", protocol.SanitizeLine(name, 64))
		}
		if slices.Contains(fetchReservedHeaders, http.CanonicalHeaderKey(name)) {
			return nil, invalid("header %s is set by Vigie", http.CanonicalHeaderKey(name))
		}
		hr.Header.Set(name, value)
	}
	return hr, nil
}

// fetchError converts a failed request. A refused redirect keeps its
// PermissionDenied, so the plugin author sees which permission is missing.
func fetchError(ctx context.Context, err error) error {
	var perr *protocol.Error
	if errors.As(err, &perr) {
		return perr
	}
	if errors.Is(err, errLocalAddress) {
		return protocol.Errorf(protocol.CodeBlocked, "%v: name the address itself in the network permission", errLocalAddress).
			WithData(protocol.ErrorData{Reason: "local-address"})
	}
	if cerr := ctx.Err(); cerr != nil {
		return fmt.Errorf("HTTP request: %w", cerr)
	}
	var uerr *url.Error
	if errors.As(err, &uerr) {
		err = uerr.Err // without the URL, which may hold a token
	}
	return protocol.Errorf(protocol.CodeUnavailable, "HTTP request: %s", protocol.SanitizeLine(err.Error(), maxErrorRunes))
}
