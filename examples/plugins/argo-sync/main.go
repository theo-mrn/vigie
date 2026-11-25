// Command argo-sync is an example Vigie plugin adding a SYNC column to the
// list of Argo CD applications. See README.md.
package main

import "os"

func main() {
	if err := newPlugin().Serve(); err != nil {
		os.Exit(1)
	}
}
