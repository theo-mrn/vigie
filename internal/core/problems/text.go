package problems

import (
	"strconv"
	"strings"
	"time"
)

// maxMessage bounds a message: it is shown on one table line.
const maxMessage = 300

// oneLine collapses whitespace (multi-line kubelet and controller
// messages) and bounds the length.
func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > maxMessage {
		s = string(r[:maxMessage-1]) + "…"
	}
	return s
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// ago is "12m ago", "3h ago", "just now".
func ago(now, t time.Time) string {
	d := now.Sub(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return itoa(int64(d/time.Minute)) + "m ago"
	case d < 48*time.Hour:
		return itoa(int64(d/time.Hour)) + "h ago"
	default:
		return itoa(int64(d/(24*time.Hour))) + "d ago"
	}
}
