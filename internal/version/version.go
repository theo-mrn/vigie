// Package version exposes build information, set at link time by the
// Makefile and GoReleaser (-ldflags "-X …").
package version

import (
	"fmt"
	"runtime"
	"runtime/debug"
)

// Set with -ldflags "-X github.com/theo-mrn/vigie/internal/version.Version=…".
var (
	Version = "dev"
	Commit  = "none"
	Date    = "unknown"
)

// Info is the full build description printed by `vigie version`.
type Info struct {
	Version         string `json:"version"`
	Commit          string `json:"commit"`
	Date            string `json:"date"`
	GoVersion       string `json:"goVersion"`
	ClientGoVersion string `json:"clientGoVersion"`
	Platform        string `json:"platform"`
}

// Get returns the build information.
func Get() Info {
	return Info{
		Version:         Version,
		Commit:          Commit,
		Date:            Date,
		GoVersion:       runtime.Version(),
		ClientGoVersion: depVersion("k8s.io/client-go"),
		Platform:        runtime.GOOS + "/" + runtime.GOARCH,
	}
}

// UserAgent is sent to the API server: "vigie/<version>".
func UserAgent() string { return "vigie/" + Version }

// String renders the information on several lines.
func (i Info) String() string {
	return fmt.Sprintf("vigie %s\n  commit:    %s\n  built:     %s\n  go:        %s\n  client-go: %s\n  platform:  %s",
		i.Version, i.Commit, i.Date, i.GoVersion, i.ClientGoVersion, i.Platform)
}

func depVersion(path string) string {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return "unknown"
	}
	for _, d := range bi.Deps {
		if d.Path == path {
			if d.Replace != nil {
				return d.Replace.Version
			}
			return d.Version
		}
	}
	return "unknown"
}
