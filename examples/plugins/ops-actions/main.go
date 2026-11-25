// Command ops-actions is an example Vigie plugin contributing two actions:
// "Open in Grafana" (ui/openURL) and "Acknowledge" (an annotation written
// through k8s/patch, previewed, confirmed and audited by Vigie). See README.md.
package main

import "os"

func main() {
	if err := newPlugin(defaultGrafana).Serve(); err != nil {
		os.Exit(1)
	}
}
