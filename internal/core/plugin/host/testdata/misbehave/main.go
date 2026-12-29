// Command misbehave is a test plugin that misbehaves on purpose. It reads
// its behaviour from the file "mode" in its working directory (the plugin
// directory) so the host tests can drive one binary through every failure.
package main

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/theo-mrn/vigie/pkg/sdk"
)

func main() {
	b, _ := os.ReadFile("mode")
	mode := strings.TrimSpace(string(b))
	switch mode {
	case "hang-init":
		_, _ = io.Copy(io.Discard, os.Stdin) // never answers
		return
	case "garbage":
		_, _ = os.Stdout.WriteString("Content-Length: banana\r\n\r\n{not json")
		_, _ = io.Copy(io.Discard, os.Stdin)
		return
	case "oversized":
		_, _ = fmt.Fprintf(os.Stdout, "Content-Length: %d\r\n\r\n", 512<<20)
		chunk := make([]byte, 1<<20)
		for i := 0; i < 64; i++ {
			if _, err := os.Stdout.Write(chunk); err != nil {
				return
			}
		}
		return
	case "flood-stdout":
		buf := make([]byte, 64<<10)
		for {
			_, _ = rand.Read(buf)
			if _, err := os.Stdout.Write(buf); err != nil {
				return
			}
		}
	case "exit-at-start":
		os.Exit(3)
	case "stderr-flood":
		go func() {
			line := strings.Repeat("x", 200) + "\n"
			long := strings.Repeat("y", 100<<10) + "\n"
			deadline := time.Now().Add(1500 * time.Millisecond)
			for time.Now().Before(deadline) {
				_, _ = os.Stderr.WriteString(line)
				_, _ = os.Stderr.WriteString(long)
			}
		}()
	}

	p := sdk.New("misbehave", sdk.WithVersion("0.0.1"))
	p.Column("misbehave.col", func(ctx sdk.Context, objs []sdk.Object) (map[string]sdk.Cell, error) {
		switch mode {
		case "crash-hook":
			os.Exit(2)
		case "panic-hook":
			go func() { panic("misbehave: boom") }()
			time.Sleep(time.Second)
		case "hang":
			select {}
		case "busy":
			for i := 0; ; i++ {
				_ = ctx.Host().Notify(context.Background(), sdk.LevelInfo, fmt.Sprintf("page %d", i))
				time.Sleep(20 * time.Millisecond)
			}
		case "notify-flood":
			for i := 0; i < 50; i++ {
				_ = ctx.Host().Notify(ctx, sdk.LevelInfo, fmt.Sprintf("spam %d", i))
			}
		}
		out := map[string]sdk.Cell{}
		for _, o := range objs {
			switch mode {
			case "bad-cells":
				out[o.UID] = sdk.Cell{Text: "\x1b[31mred\x1b[0m" + strings.Repeat("z", 10000), Health: "purple", Attrs: []sdk.Attr{"blink"}}
			default:
				out[o.UID] = sdk.Cell{Text: envReport()}
			}
		}
		return out, nil
	})
	if err := p.Serve(); err != nil {
		os.Exit(1)
	}
}

// envReport describes the environment the host gave the plugin.
func envReport() string {
	wd, _ := os.Getwd()
	var b strings.Builder
	for _, k := range []string{"VIGIE_PLUGIN", "VIGIE_VERSION", "KUBECONFIG", "KUBERNETES_SERVICE_HOST", "GITHUB_TOKEN", "AWS_SECRET_ACCESS_KEY", "HOME", "PATH"} {
		if v, ok := os.LookupEnv(k); ok {
			if k == "PATH" || k == "HOME" {
				v = "set"
			}
			fmt.Fprintf(&b, "%s=%s;", k, v)
		} else if k == "HOME" {
			// Windows has no HOME: the home comes from USERPROFILE.
			if _, err := os.UserHomeDir(); err == nil {
				b.WriteString("HOME=set;")
			}
		}
	}
	fmt.Fprintf(&b, "cwd=%s", filepath.Base(wd))
	return b.String()
}
