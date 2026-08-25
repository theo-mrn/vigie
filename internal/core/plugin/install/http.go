package install

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/theo-mrn/vigie/internal/version"
)

// Network timeouts. Every request also carries the caller's context.
const (
	// RequestTimeout bounds a small request (API call, manifest, bundle).
	RequestTimeout = 30 * time.Second
	// DownloadTimeout bounds the download of one archive or layer.
	DownloadTimeout = 10 * time.Minute
)

// errNotHTTPS refuses plain HTTP, initially or through a redirect.
var errNotHTTPS = errors.New("refusing a non-HTTPS URL")

// SecureClient wraps base (nil: a client with dial, TLS and header
// timeouts) so that redirects can only lead to HTTPS URLs, at most 10 of
// them. Authorization headers are not forwarded to another host (net/http
// behaviour, kept).
func SecureClient(base *http.Client) *http.Client {
	var c http.Client
	if base != nil {
		c = *base
	} else {
		t := http.DefaultTransport.(*http.Transport).Clone()
		t.DialContext = (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext
		t.TLSHandshakeTimeout = 15 * time.Second
		t.ResponseHeaderTimeout = RequestTimeout
		t.ExpectContinueTimeout = time.Second
		c.Transport = t
	}
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("too many redirects")
		}
		if req.URL.Scheme != "https" {
			return fmt.Errorf("%w: redirect to %s", errNotHTTPS, redactURL(req.URL))
		}
		return nil
	}
	return &c
}

// redactURL drops the query (pre-signed download URLs carry credentials).
func redactURL(u *url.URL) string {
	c := *u
	c.RawQuery = ""
	c.User = nil
	return c.String()
}

// HTTPError is a non-2xx response.
type HTTPError struct {
	URL    string
	Status int
	Header http.Header
	Body   string // first bytes, for diagnostics
}

// Error implements the error interface.
func (e *HTTPError) Error() string {
	return fmt.Sprintf("GET %s: HTTP %d", e.URL, e.Status)
}

// request performs a GET and returns the response when 2xx; the caller
// closes the body.
func request(ctx context.Context, c *http.Client, rawURL string, header http.Header) (*http.Response, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("invalid URL: %w", err)
	}
	if u.Scheme != "https" {
		return nil, fmt.Errorf("%w: %s", errNotHTTPS, redactURL(u))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, http.NoBody)
	if err != nil {
		return nil, err
	}
	for k, vs := range header {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	if req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", version.UserAgent())
	}
	resp, err := c.Do(req)
	if err != nil {
		// *url.Error names the last URL, possibly a pre-signed redirect
		// target: report the cause with our redacted URL instead.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, fmt.Errorf("GET %s: %w", redactURL(u), err)
	}
	if resp.StatusCode/100 != 2 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		_ = resp.Body.Close()
		return nil, &HTTPError{URL: redactURL(u), Status: resp.StatusCode, Header: resp.Header, Body: string(body)}
	}
	return resp, nil
}

// getBytes downloads at most limit bytes.
func getBytes(ctx context.Context, c *http.Client, rawURL string, header http.Header, limit int64) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, RequestTimeout)
	defer cancel()
	resp, err := request(ctx, c, rawURL, header)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", rawURL, err)
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%s is larger than %d bytes", rawURL, limit)
	}
	return data, nil
}

// download streams at most limit bytes into w and returns the SHA-256 and
// the size of what was written.
func download(ctx context.Context, c *http.Client, rawURL string, header http.Header, limit int64, w io.Writer) (sum string, n int64, err error) {
	ctx, cancel := context.WithTimeout(ctx, DownloadTimeout)
	defer cancel()
	resp, err := request(ctx, c, rawURL, header)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	if resp.ContentLength > limit {
		return "", 0, fmt.Errorf("download of %d bytes exceeds the %d bytes limit", resp.ContentLength, limit)
	}
	h := sha256.New()
	n, err = io.Copy(io.MultiWriter(w, h), io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return "", n, fmt.Errorf("download: %w", err)
	}
	if n > limit {
		return "", n, fmt.Errorf("download exceeds the %d bytes limit", limit)
	}
	return hexSum(h), n, nil
}

func hexSum(h hash.Hash) string { return hex.EncodeToString(h.Sum(nil)) }
