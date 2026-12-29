package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/rest"

	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

// podLogs serves k8s/logs: the end of the logs of a container, read with
// the user's credentials.
func (a *api) podLogs(ctx context.Context, req *protocol.Request) (any, error) {
	var p protocol.K8sLogsParams
	if err := req.DecodeParams(&p); err != nil {
		return nil, err
	}
	sess, _, _, err := a.target(p.Context, resource.Pods.ID())
	if err != nil {
		return nil, err
	}
	if p.Namespace == "" || p.Pod == "" {
		return nil, protocol.NewError(protocol.CodeInvalidParams, "namespace and pod are required")
	}
	lines := int64(p.TailLines)
	if lines <= 0 {
		lines = protocol.DefaultLogsLines
	}
	opts := &corev1.PodLogOptions{
		Container: p.Container, Previous: p.Previous, Timestamps: p.Timestamps,
		TailLines: new(min(lines, protocol.MaxLogsLines)),
	}
	if !p.SinceTime.IsZero() {
		opts.SinceTime = &metav1.Time{Time: p.SinceTime}
	}
	ctx, cancel := context.WithTimeout(ctx, protocol.DefaultTimeout(protocol.MethodK8sLogs))
	defer cancel()
	stream, err := sess.Clientset().CoreV1().Pods(p.Namespace).GetLogs(p.Pod, opts).Stream(ctx)
	if err != nil {
		return nil, MapAPIError(err)
	}
	defer func() { _ = stream.Close() }()
	text, truncated, err := readTail(stream, protocol.MaxLogsBytes)
	if err != nil {
		return nil, MapAPIError(err)
	}
	return protocol.K8sLogsResult{Text: protocol.SanitizeBlock(text, protocol.MaxLogsBytes), Truncated: truncated}, nil
}

// readTail reads r to the end and keeps the last whole lines that fit in
// maxBytes.
func readTail(r io.Reader, maxBytes int) (string, bool, error) {
	var buf []byte
	chunk := make([]byte, 32<<10)
	truncated := false
	for {
		n, err := r.Read(chunk)
		buf = append(buf, chunk[:n]...)
		if len(buf) > 2*maxBytes {
			buf, truncated = append(buf[:0], buf[len(buf)-maxBytes:]...), true
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", false, err
		}
	}
	if len(buf) > maxBytes {
		buf, truncated = buf[len(buf)-maxBytes:], true
	}
	text := string(buf)
	if truncated { // starts in the middle of a line
		if _, rest, ok := strings.Cut(text, "\n"); ok {
			text = rest
		}
	}
	return text, truncated, nil
}

// podProxy serves k8s/proxy: a GET to a port of a pod or service through
// the API server. Handle checked that a permission covers the kind and port.
func (a *api) podProxy(ctx context.Context, req *protocol.Request) (any, error) {
	var p protocol.K8sProxyParams
	if err := req.DecodeParams(&p); err != nil {
		return nil, err
	}
	sess, _, _, err := a.target(p.Context, p.Kind)
	if err != nil {
		return nil, err
	}
	cfg := sess.RESTConfig()
	if cfg == nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "no connection to the API server")
	}
	u, err := proxyURL(cfg, p)
	if err != nil {
		return nil, err
	}
	client, err := rest.HTTPClientFor(cfg)
	if err != nil {
		return nil, MapAPIError(err)
	}
	ctx, cancel := context.WithTimeout(ctx, protocol.DefaultTimeout(protocol.MethodK8sProxy))
	defer cancel()
	hr, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), http.NoBody)
	if err != nil {
		return nil, protocol.NewError(protocol.CodeInvalidParams, "invalid request")
	}
	// The answer comes from the pod: a redirect must never take the user's
	// credentials to another path of the API server, or elsewhere.
	res, err := (&http.Client{
		Transport:     client.Transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}).Do(hr)
	if err != nil {
		var uerr *url.Error
		if errors.As(err, &uerr) {
			err = uerr.Err
		}
		return nil, MapAPIError(err)
	}
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(res.Body, protocol.MaxProxyBodyBytes+1))
	if err != nil {
		return nil, MapAPIError(err)
	}
	if err := statusError(res, body); err != nil {
		return nil, MapAPIError(err)
	}
	if limit := a.bodyLimit(protocol.MaxProxyBodyBytes); len(body) > limit {
		return nil, protocol.Errorf(protocol.CodeLimitExceeded, "response body larger than %d bytes", limit).
			WithData(protocol.ErrorData{Limit: int64(limit), Reason: "body-size"})
	}
	a.in.log.Debug("plugin proxy request", "kind", p.Kind, "namespace", p.Namespace, "name", p.Name,
		"port", p.Port, "status", res.StatusCode, "bytes", len(body))
	return protocol.K8sProxyResult{
		Status: res.StatusCode, ContentType: protocol.SanitizeLine(res.Header.Get("Content-Type"), protocol.MaxCellRunes), Body: body,
	}, nil
}

// proxyURL builds the proxy URL. Nothing in the params can leave the proxy
// subresource of that object.
func proxyURL(cfg *rest.Config, p protocol.K8sProxyParams) (*url.URL, error) {
	invalid := func(msg string) error { return protocol.NewError(protocol.CodeInvalidParams, msg) }
	if len(validation.IsDNS1123Label(p.Namespace)) > 0 || len(validation.IsDNS1123Subdomain(p.Name)) > 0 {
		return nil, invalid("invalid namespace or name")
	}
	if p.Port < 1 || p.Port > 65535 {
		return nil, invalid("invalid port")
	}
	path := p.Path
	if path == "" {
		path = "/"
	}
	segments := strings.Split(path, "/")
	if !strings.HasPrefix(path, "/") || strings.ContainsAny(path, "?#%\\") || slices.Contains(segments, "..") || slices.Contains(segments, ".") {
		return nil, invalid("invalid path: it starts with /, without a query, escapes or dot segments")
	}
	base, _, err := rest.DefaultServerUrlFor(cfg)
	if err != nil {
		return nil, fmt.Errorf("API server URL: %w", err)
	}
	name := p.Name + ":" + strconv.Itoa(p.Port)
	if p.HTTPS {
		name = "https:" + name
	}
	u := *base
	u.Path = strings.TrimSuffix(base.Path, "/") + "/api/v1/namespaces/" + p.Namespace + "/" + p.Kind + "/" + name + "/proxy" + path
	q := url.Values{}
	for k, v := range p.Query {
		q.Set(k, v)
	}
	u.RawQuery = q.Encode()
	return &u, nil
}

// statusError returns the API server's own error (RBAC, no such pod, pod
// unreachable…), nil when the pod or service answered.
func statusError(res *http.Response, body []byte) error {
	if res.StatusCode < http.StatusBadRequest {
		return nil
	}
	if mt, _, _ := mime.ParseMediaType(res.Header.Get("Content-Type")); mt != "application/json" {
		return nil
	}
	var st metav1.Status
	if err := json.Unmarshal(body, &st); err != nil || st.Kind != "Status" || st.APIVersion != "v1" {
		return nil
	}
	return apierrors.FromObject(&st)
}

// maxBodyMargin is kept in a message for what is not the body.
const maxBodyMargin = 64 << 10

// bodyLimit is the largest body that fits in a message once in base64.
func (a *api) bodyLimit(limit int) int {
	return min(limit, max(a.in.limits.MaxMessageBytes-maxBodyMargin, 0)/4*3)
}
