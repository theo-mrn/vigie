package host

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/remotecommand"
	utilexec "k8s.io/client-go/util/exec"

	"github.com/theo-mrn/vigie/internal/core/cluster"
	"github.com/theo-mrn/vigie/internal/core/resource"
	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

// Exec limits (protocol §12.5).
const (
	// MaxExecTimeout is the default and maximum timeoutSeconds of k8s/exec.
	MaxExecTimeout = 60 * time.Second
	// MaxExecOutput caps each output stream of k8s/exec.
	MaxExecOutput = 1 << 20
)

// ExecRequest is a non-interactive command in a container.
type ExecRequest struct {
	Namespace string
	Pod       string
	Container string
	Command   []string
	Stdin     string
	Timeout   time.Duration
}

// ExecFunc runs an ExecRequest with the user's credentials. Each output
// stream is capped at MaxExecOutput (Truncated set).
type ExecFunc func(ctx context.Context, sess *cluster.Session, req ExecRequest) (protocol.K8sExecResult, error)

func (a *api) execCall(ctx context.Context, req *protocol.Request) (any, error) {
	var p protocol.K8sExecParams
	if err := req.DecodeParams(&p); err != nil {
		return nil, err
	}
	sess, k, ctxName, err := a.target(p.Context, resource.Pods.ID())
	if err != nil {
		return nil, err
	}
	if a.in.shared.backend.Guard(ctxName).ReadOnly {
		return nil, protocol.NewError(protocol.CodeReadOnly, "the session is read-only")
	}
	if p.Namespace == "" || p.Pod == "" || len(p.Command) == 0 {
		return nil, protocol.NewError(protocol.CodeInvalidParams, "namespace, pod and command are required")
	}
	if _, err := sess.Clientset().CoreV1().Pods(p.Namespace).Get(ctx, p.Pod, getOpts); err != nil {
		return nil, MapAPIError(err)
	}
	timeout := time.Duration(p.TimeoutSeconds) * time.Second
	if timeout <= 0 || timeout > MaxExecTimeout {
		timeout = MaxExecTimeout
	}
	reason := protocol.SanitizeLine(p.Reason, protocol.MaxCellRunes)
	target := protocol.Ref{Kind: k.ID(), Namespace: p.Namespace, Name: p.Pod}
	scope := a.in.shared.scope(p.RunToken, a.in.name)
	by := noValue
	if scope != nil {
		by = scope.by()
	}
	cmdLine := protocol.SanitizeLine(strings.Join(p.Command, " "), protocol.MaxFieldRunes)
	pw := &pendingWrite{
		plugin: a.in.name, op: opExec, method: protocol.MethodK8sExec, context: ctxName, kind: k, ref: target,
		reason: reason, by: by, perms: a.in.perms,
		summary: fmt.Sprintf("Plugin %s wants to run a command in pod %s/%s (context %s):\n  %s",
			a.in.name, p.Namespace, p.Pod, ctxName, cmdLine),
		exec: &ExecRequest{Namespace: p.Namespace, Pod: p.Pod, Container: p.Container, Command: p.Command, Stdin: p.Stdin, Timeout: timeout},
	}
	if reason != "" {
		pw.summary += "\nReason (from the plugin): " + reason
	}
	// Confirmed on protected contexts only (protocol §12.5); always audited.
	confirm := a.in.shared.backend.Guard(ctxName).Protected
	res, err := a.execute(ctx, pw, confirm, false)
	if err != nil {
		return nil, err
	}
	return *res.execResult, nil
}

// capped is a writer keeping at most max bytes.
type capped struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	max       int
	truncated bool
}

func (c *capped) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	room := c.max - c.buf.Len()
	if room <= 0 {
		c.truncated = c.truncated || len(p) > 0
		return len(p), nil
	}
	if len(p) > room {
		c.buf.Write(p[:room])
		c.truncated = true
		return len(p), nil
	}
	c.buf.Write(p)
	return len(p), nil
}

func (c *capped) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return protocol.SanitizeBlock(c.buf.String(), MaxExecOutput)
}

// defaultExec runs the command over SPDY with the session's credentials.
func defaultExec(ctx context.Context, sess *cluster.Session, req ExecRequest) (protocol.K8sExecResult, error) {
	cfg := sess.RESTConfig()
	if cfg == nil {
		return protocol.K8sExecResult{}, errors.New("exec is not available for this session")
	}
	opts := &corev1.PodExecOptions{
		Container: req.Container, Command: req.Command,
		Stdin: req.Stdin != "", Stdout: true, Stderr: true,
	}
	u := sess.Clientset().CoreV1().RESTClient().Post().Resource("pods").Namespace(req.Namespace).Name(req.Pod).
		SubResource("exec").VersionedParams(opts, scheme.ParameterCodec).URL()
	ex, err := remotecommand.NewSPDYExecutor(cfg, "POST", u)
	if err != nil {
		return protocol.K8sExecResult{}, fmt.Errorf("exec: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, req.Timeout)
	defer cancel()
	stdout, stderr := &capped{max: MaxExecOutput}, &capped{max: MaxExecOutput}
	so := remotecommand.StreamOptions{Stdout: stdout, Stderr: stderr}
	if req.Stdin != "" {
		so.Stdin = strings.NewReader(req.Stdin)
	}
	res := protocol.K8sExecResult{}
	if err := ex.StreamWithContext(ctx, so); err != nil {
		var ee utilexec.ExitError
		if !errors.As(err, &ee) {
			return res, fmt.Errorf("exec: %w", err)
		}
		res.ExitCode = ee.ExitStatus()
	}
	res.Stdout, res.Stderr = stdout.String(), stderr.String()
	res.Truncated = stdout.truncated || stderr.truncated
	return res, nil
}
