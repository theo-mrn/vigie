// Command vigie is a fast, security-first Kubernetes terminal client.
package main

import (
	"errors"
	"fmt"
	"os"
	"runtime/debug"
)

func main() {
	if os.Getenv("GOGC") == "" {
		// Most of the memory is the cached cluster, which rarely changes: a
		// smaller margin costs little CPU and saves a lot on large clusters.
		debug.SetGCPercent(50)
	}
	if err := newRootCmd().Execute(); err != nil {
		if !errors.Is(err, errProblemsFound) && !errors.Is(err, errSecurityFailed) {
			fmt.Fprintln(os.Stderr, "vigie:", err)
		}
		os.Exit(1)
	}
}
