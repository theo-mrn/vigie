package store

import (
	"os"
	"path/filepath"

	"github.com/adrg/xdg"
)

// DefaultDataDir is $XDG_DATA_HOME/vigie/plugins (as resolved by
// github.com/adrg/xdg when the variable is unset: ~/.local/share on Linux,
// ~/Library/Application Support on macOS).
func DefaultDataDir() string {
	base := os.Getenv("XDG_DATA_HOME")
	if base == "" {
		base = xdg.DataHome
	}
	return filepath.Join(base, "vigie", "plugins")
}

// DefaultLockPath is plugins.lock next to the config file Vigie reads by
// default, resolved like cmd/vigie configPath: $XDG_CONFIG_HOME/vigie when
// the variable is set; else ~/.config/vigie when config.yaml or
// plugins.lock already lives there (CLI users on macOS expect it there
// rather than in ~/Library/Application Support); else the XDG default.
func DefaultLockPath() string {
	if base := os.Getenv("XDG_CONFIG_HOME"); base != "" {
		return filepath.Join(base, "vigie", "plugins.lock")
	}
	if home, err := os.UserHomeDir(); err == nil {
		dir := filepath.Join(home, ".config", "vigie")
		for _, f := range []string{"config.yaml", "plugins.lock"} {
			if _, err := os.Stat(filepath.Join(dir, f)); err == nil {
				return filepath.Join(dir, "plugins.lock")
			}
		}
	}
	return filepath.Join(xdg.ConfigHome, "vigie", "plugins.lock")
}
