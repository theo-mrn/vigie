package protocol_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

func ExampleParsePermission() {
	p, _ := protocol.ParsePermission("k8s:read:deployments.apps")
	fmt.Println(p.Allows(protocol.MethodK8sList, "deployments.apps"))
	fmt.Println(p.Allows(protocol.MethodK8sPatch, "deployments.apps"))

	n, _ := protocol.ParsePermission("network:https://grafana.example.com/d")
	fmt.Println(n.Allows(protocol.MethodUIOpenURL, "https://grafana.example.com/d/abc?orgId=1"))
	fmt.Println(n.Allows(protocol.MethodUIOpenURL, "https://grafana.example.com.evil.io/d"))

	_, err := protocol.ParsePermission("k8s:read:argoproj.io/applications")
	fmt.Println(err)
	// Output:
	// true
	// false
	// true
	// false
	// protocol: invalid permission "k8s:read:argoproj.io/applications"
}

func ExamplePermissionSet_Check() {
	granted, _ := protocol.ParsePermissions([]string{"k8s:read:pods", "ui:notify"})
	fmt.Println(granted.Check(protocol.MethodK8sGet, "pods"))
	fmt.Println(granted.Check(protocol.MethodK8sDelete, "pods"))
	fmt.Println(granted.Check(protocol.MethodStorageSet, ""))
	// Output:
	// <nil>
	// PermissionDenied: k8s/delete requires permission k8s:write:pods
	// <nil>
}

func ExampleReader() {
	stream := "Content-Length: 33\r\n\r\n" + `{"jsonrpc":"2.0","method":"exit"}`
	r := protocol.NewReader(strings.NewReader(stream), 0)
	m, _, err := r.ReadMessage()
	fmt.Println(m.Kind(), m.Method, err)
	_, _, err = r.ReadMessage()
	fmt.Println(errors.Is(err, io.EOF))
	// Output:
	// notification exit <nil>
	// true
}

// How a host uses Conn: one Conn per plugin process, a Handler serving the
// host API, Call for hooks with the protocol's default timeouts.
func ExampleConn() {
	// In Vigie, the stream is the plugin process's stdin/stdout.
	hostSide, pluginSide := pipePair()

	// A minimal plugin end, for the example.
	plugin := protocol.NewConn(pluginSide, protocol.ConnOptions{
		Handler: protocol.HandlerFunc(func(ctx context.Context, req *protocol.Request) (any, error) {
			if req.Method != protocol.MethodStatusRender {
				return nil, protocol.Errorf(protocol.CodeMethodNotFound, "no %s", req.Method)
			}
			return protocol.StatusRenderResult{Cell: protocol.Cell{Text: "2 incidents", Health: protocol.HealthBad}}, nil
		}),
	})
	defer plugin.Close()

	granted, _ := protocol.ParsePermissions([]string{"ui:notify"})
	host := protocol.NewConn(hostSide, protocol.ConnOptions{
		CallTimeout: protocol.DefaultTimeout,
		Handler: protocol.HandlerFunc(func(ctx context.Context, req *protocol.Request) (any, error) {
			// Permission check first, for every host API method.
			if err := granted.Check(req.Method, ""); err != nil {
				return nil, err
			}
			return nil, nil
		}),
	})
	defer host.Close()

	var res protocol.StatusRenderResult
	err := host.Call(context.Background(), protocol.MethodStatusRender,
		protocol.StatusRenderParams{Segment: "incidents", Context: "prod"}, &res)
	fmt.Println(res.Cell.Text, res.Cell.Health, err)
	// Output: 2 incidents bad <nil>
}

type duplex struct {
	io.Reader
	io.Writer
	closers []io.Closer
}

func (d duplex) Close() error {
	for _, c := range d.closers {
		_ = c.Close()
	}
	return nil
}

func pipePair() (a, b io.ReadWriteCloser) {
	ar, bw := io.Pipe()
	br, aw := io.Pipe()
	return duplex{ar, aw, []io.Closer{ar, aw}}, duplex{br, bw, []io.Closer{br, bw}}
}
