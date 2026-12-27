// Command vigie is a fast, security-first Kubernetes terminal client.
package main

import (
	"errors"
	"fmt"
	"os"
)

func main() {
	if err := newRootCmd().Execute(); err != nil {
		if !errors.Is(err, errProblemsFound) && !errors.Is(err, errSecurityFailed) {
			fmt.Fprintln(os.Stderr, "vigie:", err)
		}
		os.Exit(1)
	}
}
