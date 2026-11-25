// Command company-policy is an example Vigie plugin adding two security
// rules to the security panel: workloads must carry a "team" label, and
// their images must come from registry.internal. See README.md.
package main

import "os"

func main() {
	if err := newPlugin().Serve(); err != nil {
		os.Exit(1)
	}
}
