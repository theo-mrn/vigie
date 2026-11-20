package palette

import (
	"strings"

	"charm.land/lipgloss/v2"
)

func splitLines(s string) []string { return strings.Split(s, "\n") }
func textWidth(s string) int       { return lipgloss.Width(s) }
