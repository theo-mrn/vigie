package table

import (
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/theo-mrn/vigie/internal/core/render"
)

// SortBy sorts by a column ID ("" restores the engine's order).
func (m *Model) SortBy(id string, desc bool) {
	if id != "" && m.colIndex(id) < 0 {
		return
	}
	m.sortID, m.sortDesc = id, desc
	m.refresh()
}

// SortState returns the sort column ID ("" when unsorted) and direction.
func (m *Model) SortState() (id string, desc bool) { return m.sortID, m.sortDesc }

// SortNext selects the next column as sort key (Shift+→).
func (m *Model) SortNext() { m.stepSort(1) }

// SortPrev selects the previous column as sort key (Shift+←).
func (m *Model) SortPrev() { m.stepSort(-1) }

func (m *Model) stepSort(d int) {
	if len(m.cols) == 0 {
		return
	}
	i := m.colIndex(m.sortID)
	switch {
	case i < 0 && d > 0:
		i = 0
	case i < 0:
		i = len(m.cols) - 1
	default:
		i = (i + d + len(m.cols)) % len(m.cols)
	}
	// Skip columns hidden for lack of width.
	m.ensureLayout()
	for range m.cols {
		if i < len(m.widths) && m.widths[i] > 0 {
			break
		}
		i = (i + d + len(m.cols)) % len(m.cols)
	}
	m.SortBy(m.cols[i].ID, false)
}

// ReverseSort flips the sort direction (o). Unsorted lists sort by name.
func (m *Model) ReverseSort() {
	if m.sortID == "" {
		id := "name"
		if m.colIndex(id) < 0 && len(m.cols) > 0 {
			id = m.cols[0].ID
		}
		m.SortBy(id, true)
		return
	}
	m.SortBy(m.sortID, !m.sortDesc)
}

// sortKey is a pre-parsed cell value.
type sortKey struct {
	class int // 0 numeric, 1 text, 2 empty (always last)
	num   float64
	num2  float64
	text  string
}

func (m *Model) sortIndex() {
	ci := m.colIndex(m.sortID)
	if ci < 0 || len(m.index) < 2 {
		return
	}
	c := &m.cols[ci]
	now := time.Unix(0, 0)
	keys := make([]sortKey, len(m.rows))
	durations := false
	timed := false
	if c.Type != render.ColumnAge && c.src >= 0 {
		for _, ri := range m.index {
			if r := &m.rows[ri]; c.src < len(r.Cells) && temporal(&r.Cells[c.src]) {
				timed = true
				break
			}
		}
	}
	if c.Type != render.ColumnAge && !timed {
		for _, ri := range m.index {
			txt, _ := m.cellText(&m.rows[ri], c, now)
			if looksLikeDuration(txt) {
				durations = true
				break
			}
		}
	}
	for _, ri := range m.index {
		r := &m.rows[ri]
		if c.Type == render.ColumnAge {
			if r.Created.IsZero() {
				keys[ri] = sortKey{class: 2}
			} else {
				// Ascending age = youngest first.
				keys[ri] = sortKey{num: -float64(r.Created.UnixNano())}
			}
			continue
		}
		if timed {
			// Time-relative column: most recent first in ascending order,
			// like AGE (ADR 0004); cells without a time sort last.
			if c.src < len(r.Cells) && !r.Cells[c.src].Time.IsZero() {
				keys[ri] = sortKey{num: -float64(r.Cells[c.src].Time.UnixNano())}
			} else {
				keys[ri] = sortKey{class: 2}
			}
			continue
		}
		txt, cell := m.cellText(r, c, now)
		if !cell.Time.IsZero() {
			txt = cell.Text // "14 (3m ago)": sort by the count
		}
		keys[ri] = parseSortKey(txt, durations)
	}
	desc := m.sortDesc
	sort.SliceStable(m.index, func(a, b int) bool {
		ka, kb := &keys[m.index[a]], &keys[m.index[b]]
		if ka.class != kb.class {
			// Empty values last whatever the direction; numbers before text.
			if ka.class == 2 || kb.class == 2 {
				return kb.class == 2
			}
			return (ka.class < kb.class) != desc
		}
		cmp := compareKeys(ka, kb)
		if cmp == 0 {
			ra, rb := &m.rows[m.index[a]], &m.rows[m.index[b]]
			if ra.Namespace != rb.Namespace {
				return ra.Namespace < rb.Namespace
			}
			return ra.Name < rb.Name
		}
		if desc {
			return cmp > 0
		}
		return cmp < 0
	})
}

func compareKeys(a, b *sortKey) int {
	switch a.class {
	case 0:
		switch {
		case a.num < b.num:
			return -1
		case a.num > b.num:
			return 1
		case a.num2 < b.num2:
			return -1
		case a.num2 > b.num2:
			return 1
		}
		return 0
	case 1:
		return naturalCompare(a.text, b.text)
	}
	return 0
}

// parseSortKey understands the values Kubernetes lists display: ready
// ratios ("1/2"), restart counts ("3 (5m ago)"), durations ("5h12m", "3d"),
// quantities ("250m", "128Mi", "1.5Gi"), percentages, IPv4 addresses and
// plain numbers. Anything else sorts as text, with natural number ordering.
// A lone "m" suffix means minutes in a duration column, milli otherwise.
func parseSortKey(s string, durations bool) sortKey {
	s = strings.TrimSpace(s)
	switch s {
	case "", "<none>", "<unknown>", "<pending>", "-", "n/a":
		return sortKey{class: 2}
	}
	// "3 (5m ago)" → "3"
	if i := strings.IndexByte(s, ' '); i > 0 && strings.HasPrefix(s[i:], " (") {
		s = s[:i]
	}
	if a, b, ok := strings.Cut(s, "/"); ok {
		x, err1 := strconv.ParseFloat(a, 64)
		y, err2 := strconv.ParseFloat(b, 64)
		if err1 == nil && err2 == nil {
			ratio := 0.0
			if y > 0 {
				ratio = x / y
			}
			return sortKey{num: ratio, num2: y}
		}
	}
	if v, ok := parseIPv4(s); ok {
		return sortKey{num: v}
	}
	if v, err := strconv.ParseFloat(s, 64); err == nil {
		return sortKey{num: v}
	}
	if durations {
		if d, ok := parseHumanDuration(s); ok {
			return sortKey{num: d}
		}
	}
	if v, ok := parseQuantity(s); ok {
		return sortKey{num: v}
	}
	if d, ok := parseHumanDuration(s); ok {
		return sortKey{num: d}
	}
	return sortKey{class: 1, text: strings.ToLower(s)}
}

// looksLikeDuration reports whether s is unambiguously a duration: a
// kubectl duration using a unit other than "m" ("45s", "3h", "5m12s").
func looksLikeDuration(s string) bool {
	if _, ok := parseHumanDuration(s); !ok {
		return false
	}
	return strings.ContainsAny(s, "shdy")
}

func parseIPv4(s string) (float64, bool) {
	parts := strings.Split(s, ".")
	if len(parts) != 4 {
		return 0, false
	}
	v := 0.0
	for _, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 || n > 255 {
			return 0, false
		}
		v = v*256 + float64(n)
	}
	return v, true
}

// parseHumanDuration parses kubectl-style durations: "45s", "5m12s", "3d4h", "2y".
func parseHumanDuration(s string) (float64, bool) {
	units := map[string]float64{
		"ms": 0.001, "s": 1, "m": 60, "h": 3600, "d": 86400, "y": 365 * 86400,
	}
	total, i := 0.0, 0
	seen := false
	for i < len(s) {
		j := i
		for j < len(s) && (s[j] >= '0' && s[j] <= '9' || s[j] == '.') {
			j++
		}
		if j == i {
			return 0, false
		}
		n, err := strconv.ParseFloat(s[i:j], 64)
		if err != nil {
			return 0, false
		}
		k := j
		for k < len(s) && s[k] >= 'a' && s[k] <= 'z' {
			k++
		}
		u, ok := units[s[j:k]]
		if !ok {
			return 0, false
		}
		total += n * u
		seen = true
		i = k
	}
	return total, seen
}

func parseQuantity(s string) (float64, bool) {
	suffixes := []struct {
		s string
		f float64
	}{
		{"Ki", 1 << 10}, {"Mi", 1 << 20}, {"Gi", 1 << 30}, {"Ti", 1 << 40}, {"Pi", 1 << 50},
		{"k", 1e3}, {"K", 1e3}, {"M", 1e6}, {"G", 1e9}, {"T", 1e12}, {"P", 1e15},
		{"m", 1e-3}, {"%", 1},
	}
	for _, sf := range suffixes {
		if num, ok := strings.CutSuffix(s, sf.s); ok {
			if v, err := strconv.ParseFloat(num, 64); err == nil {
				return v * sf.f, true
			}
		}
	}
	return math.NaN(), false
}

// naturalCompare compares strings with embedded numbers numerically
// ("node-9" < "node-10").
func naturalCompare(a, b string) int {
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		ca, cb := a[i], b[j]
		if isDigit(ca) && isDigit(cb) {
			si, sj := i, j
			for i < len(a) && isDigit(a[i]) {
				i++
			}
			for j < len(b) && isDigit(b[j]) {
				j++
			}
			na := strings.TrimLeft(a[si:i], "0")
			nb := strings.TrimLeft(b[sj:j], "0")
			if len(na) != len(nb) {
				if len(na) < len(nb) {
					return -1
				}
				return 1
			}
			if na != nb {
				if na < nb {
					return -1
				}
				return 1
			}
			continue
		}
		if ca != cb {
			if ca < cb {
				return -1
			}
			return 1
		}
		i++
		j++
	}
	switch {
	case len(a)-i < len(b)-j:
		return -1
	case len(a)-i > len(b)-j:
		return 1
	}
	return 0
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }
