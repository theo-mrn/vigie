package table

import (
	"strings"
	"time"

	"github.com/sahilm/fuzzy"

	"github.com/theo-mrn/vigie/internal/core/render"
)

// labelReq is one requirement of a label filter (l:app=api,tier!=db).
type labelReq struct {
	key, value string
	op         byte // '=', '!', 'e' (exists), 'n' (not exists)
}

// cellMatch locates the fuzzy match to highlight in a row.
type cellMatch struct {
	col int   // displayed column index
	idx []int // matched byte offsets in the cell text
}

// SetFilter sets the filter expression: space-separated terms, each fuzzy
// matched against the cells (every term must match, in any cell), plus label
// requirements written l:key=value,key!=value,key,!key.
func (m *Model) SetFilter(expr string) {
	if expr == m.filter {
		return
	}
	m.filter = expr
	m.terms, m.labels = parseFilter(expr)
	m.refresh()
}

// Filter returns the filter expression.
func (m *Model) Filter() string { return m.filter }

// Filtering reports whether a filter is active.
func (m *Model) Filtering() bool { return len(m.terms) > 0 || len(m.labels) > 0 }

func parseFilter(expr string) (terms []string, labels []labelReq) {
	for _, tok := range strings.Fields(expr) {
		low := strings.ToLower(tok)
		if strings.HasPrefix(low, "l:") || strings.HasPrefix(low, "label:") {
			_, sel, _ := strings.Cut(tok, ":")
			labels = append(labels, parseLabels(sel)...)
			continue
		}
		terms = append(terms, tok)
	}
	return terms, labels
}

func parseLabels(sel string) []labelReq {
	var out []labelReq
	for _, part := range strings.Split(sel, ",") {
		part = strings.TrimSpace(part)
		switch {
		case part == "":
		case strings.Contains(part, "!="):
			k, v, _ := strings.Cut(part, "!=")
			out = append(out, labelReq{key: k, value: v, op: '!'})
		case strings.Contains(part, "="):
			k, v, _ := strings.Cut(strings.Replace(part, "==", "=", 1), "=")
			out = append(out, labelReq{key: k, value: v, op: '='})
		case strings.HasPrefix(part, "!"):
			out = append(out, labelReq{key: part[1:], op: 'n'})
		default:
			out = append(out, labelReq{key: part, op: 'e'})
		}
	}
	return out
}

func labelsMatch(reqs []labelReq, labels map[string]string) bool {
	for _, r := range reqs {
		v, ok := labels[r.key]
		switch r.op {
		case '=':
			if !ok || v != r.value {
				return false
			}
		case '!':
			if ok && v == r.value {
				return false
			}
		case 'e':
			if !ok {
				return false
			}
		case 'n':
			if ok {
				return false
			}
		}
	}
	return true
}

// haySource exposes the flattened cells to sahilm/fuzzy without copying.
type haySource []string

func (h haySource) String(i int) string { return h[i] }
func (h haySource) Len() int            { return len(h) }

// buildHay flattens the searchable text of every row: one string per
// displayed column, so a fuzzy match never spans two cells.
func (m *Model) buildHay() {
	if m.hayValid {
		return
	}
	nc := len(m.cols)
	m.hayCols = nc
	if cap(m.hay) >= len(m.rows)*nc {
		m.hay = m.hay[:len(m.rows)*nc]
	} else {
		m.hay = make([]string, len(m.rows)*nc)
	}
	now := time.Unix(0, 0)
	for i := range m.rows {
		r := &m.rows[i]
		for j := range m.cols {
			c := &m.cols[j]
			if c.Type == render.ColumnAge { // ages change every second: not searchable
				m.hay[i*nc+j] = ""
				continue
			}
			txt, _ := m.cellText(r, c, now)
			m.hay[i*nc+j] = txt
		}
	}
	m.hayValid = true
}

// filterIndex returns the indices of the rows matching the filter, in source
// order, and records which cell to highlight.
func (m *Model) filterIndex() []int {
	idx := make([]int, 0, len(m.rows))
	m.matches = nil
	if !m.Filtering() {
		for i := range m.rows {
			idx = append(idx, i)
		}
		return idx
	}
	var keep []bool
	if len(m.labels) > 0 {
		keep = make([]bool, len(m.rows))
		for i := range m.rows {
			keep[i] = labelsMatch(m.labels, m.rows[i].Labels)
		}
	}
	if len(m.terms) > 0 && len(m.cols) > 0 {
		m.buildHay()
		nc := m.hayCols
		m.matches = map[int]cellMatch{}
		for ti, term := range m.terms {
			hit := make([]bool, len(m.rows))
			best := map[int]int{}
			for _, mt := range fuzzy.FindFromNoSort(term, haySource(m.hay)) {
				ri := mt.Index / nc
				if len(keep) > 0 && !keep[ri] {
					continue
				}
				hit[ri] = true
				if ti == 0 {
					if s, ok := best[ri]; !ok || mt.Score > s {
						best[ri] = mt.Score
						m.matches[ri] = cellMatch{col: mt.Index % nc, idx: append([]int(nil), mt.MatchedIndexes...)}
					}
				}
			}
			if len(keep) == 0 {
				keep = hit
			} else {
				for i := range keep {
					keep[i] = keep[i] && hit[i]
				}
			}
		}
	}
	for i := range m.rows {
		if len(keep) == 0 || keep[i] {
			idx = append(idx, i)
		}
	}
	return idx
}
