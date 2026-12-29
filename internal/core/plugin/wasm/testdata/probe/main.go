// Command probe is a test plugin built for wasip1: it reports what the
// sandbox lets it do. The "args" of the object given to its column are the
// operation to try, so one module drives every test.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/theo-mrn/vigie/pkg/sdk"
)

func main() {
	p := sdk.New("probe", sdk.WithVersion("0.0.1"))
	p.Column("probe.col", func(ctx sdk.Context, objs []sdk.Object) (map[string]sdk.Cell, error) {
		out := map[string]sdk.Cell{}
		for _, o := range objs {
			var c struct {
				Args []string `json:"args"`
			}
			if err := json.Unmarshal(o.Raw(), &c); err != nil {
				return nil, err
			}
			out[o.UID] = sdk.Cell{Text: run(ctx, c.Args)}
		}
		return out, nil
	})
	if err := p.Serve(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx sdk.Context, args []string) string {
	arg := func(i int) string {
		if i < len(args) {
			return args[i]
		}
		return ""
	}
	fail := func(err error) string { return "error: " + err.Error() }
	switch arg(0) {
	case "env":
		return strings.Join(os.Environ(), ";")
	case "args":
		return fmt.Sprint(len(os.Args))
	case "read":
		b, err := os.ReadFile(arg(1))
		if err != nil {
			return fail(err)
		}
		return string(b)
	case "write":
		if err := os.WriteFile(arg(1), []byte(arg(2)), 0o644); err != nil {
			return fail(err)
		}
		return "ok"
	case "append":
		f, err := os.OpenFile(arg(1), os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			return fail(err)
		}
		_, err = f.WriteString(arg(2))
		if err := errors.Join(err, f.Close()); err != nil {
			return fail(err)
		}
		return "ok"
	case "ls":
		es, err := os.ReadDir(arg(1))
		if err != nil {
			return fail(err)
		}
		var names []string
		for _, e := range es {
			names = append(names, e.Name())
		}
		return "[" + strings.Join(names, " ") + "]"
	case "stat":
		st, err := os.Stat(arg(1))
		if err != nil {
			return fail(err)
		}
		return fmt.Sprint(st.Size())
	case "mkdir":
		if err := os.Mkdir(arg(1), 0o755); err != nil {
			return fail(err)
		}
		return "ok"
	case "rename":
		if err := os.Rename(arg(1), arg(2)); err != nil {
			return fail(err)
		}
		return "ok"
	case "remove":
		if err := os.Remove(arg(1)); err != nil {
			return fail(err)
		}
		return "ok"
	case "symlink":
		if err := os.Symlink(arg(1), arg(2)); err != nil {
			return fail(err)
		}
		return "ok"
	case "dial":
		c, err := net.DialTimeout("tcp", arg(1), time.Second)
		if err != nil {
			return fail(err)
		}
		_ = c.Close()
		return "connected"
	case "exec":
		out, err := exec.Command(arg(1)).CombinedOutput()
		if err != nil {
			return fail(err)
		}
		return string(out)
	case "sleep":
		d, _ := time.ParseDuration(arg(1))
		select {
		case <-time.After(d):
			return "slept"
		case <-ctx.Done():
			return fail(context.Cause(ctx))
		}
	case "log":
		fmt.Println("stray print")
		fmt.Fprintln(os.Stderr, arg(1))
		return "ok"
	case "alloc":
		var keep [][]byte
		for range 1024 {
			b := make([]byte, 1<<20)
			for i := 0; i < len(b); i += 4096 {
				b[i] = 1
			}
			keep = append(keep, b)
		}
		return fmt.Sprint(len(keep))
	case "spin":
		for { //nolint:staticcheck // a busy loop on purpose
		}
	case "exit":
		os.Exit(3)
	}
	return "error: unknown operation"
}
