package logs

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

// JSONTokenKind classifies a byte range within a JSON log line.
type JSONTokenKind int

// JSON token kinds for semantic syntax coloring.
const (
	JSONPunct JSONTokenKind = iota
	JSONKey
	JSONString
	JSONNumber
	JSONBool
	JSONNull
	JSONLevelError
	JSONLevelWarn
	JSONLevelInfo
	JSONLevelDebug
)

// JSONToken is a byte-indexed span within a JSON log line.
type JSONToken struct {
	Start int
	End   int
	Kind  JSONTokenKind
}

// TokenizeJSON detects a JSON object line and returns byte-range tokens for
// semantic coloring. Returns (nil, false) for non-JSON lines.
func TokenizeJSON(line string) ([]JSONToken, bool) {
	trimmed := strings.TrimSpace(line)
	if len(trimmed) < 2 || trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}' {
		return nil, false
	}
	if !json.Valid([]byte(trimmed)) {
		return nil, false
	}
	n := len(line)
	tokens := make([]JSONToken, 0, 24)
	i := 0
	isKey := false
	inObjStack := make([]bool, 0, 4) // true = object, false = array
	expectKey := false
	lastKey := ""

	skipWS := func() {
		for i < n && (line[i] == ' ' || line[i] == '\t' || line[i] == '\r' || line[i] == '\n') {
			i++
		}
	}
	emit := func(start, end int, kind JSONTokenKind) {
		if end > start {
			tokens = append(tokens, JSONToken{Start: start, End: end, Kind: kind})
		}
	}
	for i < n {
		skipWS()
		if i >= n {
			break
		}
		ch := line[i]
		switch ch {
		case '{':
			emit(i, i+1, JSONPunct)
			inObjStack = append(inObjStack, true)
			expectKey = true
			i++
		case '}':
			emit(i, i+1, JSONPunct)
			if len(inObjStack) > 0 {
				inObjStack = inObjStack[:len(inObjStack)-1]
			}
			expectKey = false
			i++
		case '[':
			emit(i, i+1, JSONPunct)
			inObjStack = append(inObjStack, false)
			expectKey = false
			i++
		case ']':
			emit(i, i+1, JSONPunct)
			if len(inObjStack) > 0 {
				inObjStack = inObjStack[:len(inObjStack)-1]
			}
			expectKey = false
			i++
		case ':':
			emit(i, i+1, JSONPunct)
			expectKey = false
			i++
		case ',':
			emit(i, i+1, JSONPunct)
			if len(inObjStack) > 0 && inObjStack[len(inObjStack)-1] {
				expectKey = true
			}
			lastKey = ""
			i++
		case '"':
			start := i
			i++
			for i < n {
				if line[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if line[i] == '"' {
					i++
					break
				}
				i++
			}
			isKey = expectKey
			if isKey {
				emit(start, i, JSONKey)
				var unq string
				if err := json.Unmarshal([]byte(line[start:i]), &unq); err == nil {
					lastKey = strings.ToLower(unq)
				}
			} else {
				kind := JSONString
				if isLevelKey(lastKey) {
					var unq string
					if err := json.Unmarshal([]byte(line[start:i]), &unq); err == nil {
						if lk, ok := levelTokenKind(unq); ok {
							kind = lk
						}
					}
				}
				emit(start, i, kind)
			}
		case 't', 'f':
			start := i
			for i < n && unicode.IsLetter(rune(line[i])) {
				i++
			}
			emit(start, i, JSONBool)
		case 'n':
			start := i
			for i < n && unicode.IsLetter(rune(line[i])) {
				i++
			}
			emit(start, i, JSONNull)
		default:
			start := i
			for i < n && (line[i] == '-' || line[i] == '+' || line[i] == '.' || line[i] == 'e' || line[i] == 'E' || (line[i] >= '0' && line[i] <= '9')) {
				i++
			}
			if i == start {
				i++
				continue
			}
			emit(start, i, JSONNumber)
		}
	}
	return tokens, true
}

func isLevelKey(k string) bool {
	return k == "level" || k == "lvl" || k == "severity"
}

func levelTokenKind(v string) (JSONTokenKind, bool) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "error", "err", "fatal", "panic", "critical", "crit", "emerg", "alert":
		return JSONLevelError, true
	case "warn", "warning":
		return JSONLevelWarn, true
	case "info", "information", "notice":
		return JSONLevelInfo, true
	case "debug", "trace":
		return JSONLevelDebug, true
	default:
		return 0, false
	}
}

// ParseFields extracts scalar fields from a JSON object line (dot-flattened
// up to depth 3) or key=value / key="quoted" pairs from a logfmt line.
func ParseFields(line string) map[string]string {
	trimmed := strings.TrimSpace(line)
	if len(trimmed) >= 2 && trimmed[0] == '{' && trimmed[len(trimmed)-1] == '}' {
		var m map[string]any
		if err := json.Unmarshal([]byte(trimmed), &m); err == nil {
			out := make(map[string]string, len(m))
			flattenJSON(out, "", m, 0)
			return out
		}
	}
	return parseLogfmt(line)
}

func flattenJSON(out map[string]string, prefix string, m map[string]any, depth int) {
	if depth > 3 {
		return
	}
	for k, v := range m {
		key := k
		if prefix != "" {
			key = prefix + "." + k
		}
		lk := strings.ToLower(key)
		switch val := v.(type) {
		case string:
			out[lk] = val
		case float64:
			out[lk] = strconv.FormatFloat(val, 'f', -1, 64)
		case bool:
			out[lk] = strconv.FormatBool(val)
		case nil:
			out[lk] = "null"
		case map[string]any:
			flattenJSON(out, key, val, depth+1)
		}
	}
}

func parseLogfmt(line string) map[string]string {
	var out map[string]string
	n := len(line)
	i := 0
	for i < n {
		for i < n && (line[i] == ' ' || line[i] == '\t') {
			i++
		}
		ks := i
		for i < n && line[i] != '=' && line[i] != ' ' && line[i] != '\t' {
			i++
		}
		if i >= n || line[i] != '=' || i == ks {
			for i < n && line[i] != ' ' && line[i] != '\t' {
				i++
			}
			continue
		}
		key := strings.ToLower(line[ks:i])
		i++ // skip '='
		var val string
		if i < n && line[i] == '"' {
			vs := i
			i++
			for i < n {
				if line[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if line[i] == '"' {
					i++
					break
				}
				i++
			}
			if unq, err := strconv.Unquote(line[vs:i]); err == nil {
				val = unq
			} else {
				val = strings.Trim(line[vs:i], `"`)
			}
		} else {
			vs := i
			for i < n && line[i] != ' ' && line[i] != '\t' {
				i++
			}
			val = line[vs:i]
		}
		if out == nil {
			out = make(map[string]string, 8)
		}
		out[key] = val
	}
	return out
}

// Filter matches a log line against a combination of structured field
// predicates (field=val, field!=val, field=~re, field>=num, etc.) and
// smart-case regex terms.
type Filter struct {
	source string
	preds  []filterPred
	hasKV  bool
}

type filterPred struct {
	field string
	op    string // "", "=", "!=", "=~", ">=", "<=", ">", "<"
	re    *regexp.Regexp
	num   float64
}

var fieldNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]*$`)

// Source returns the raw filter expression.
func (f *Filter) Source() string {
	if f == nil {
		return ""
	}
	return f.source
}

// CompileFilter parses expr into a Filter.
// Single-token expressions of the form field=pattern compile pattern as a
// smart-case regex so invalid regex syntax (e.g. level=(warn|error) reports
// the exact regexp error and valid regex values match JSON and logfmt fields.
func CompileFilter(expr string) (*Filter, error) {
	trimmed := strings.TrimSpace(expr)
	if trimmed == "" {
		return nil, nil
	}
	toks := splitFilterTokens(trimmed)
	f := &Filter{source: trimmed, preds: make([]filterPred, 0, len(toks))}
	for _, tok := range toks {
		field, op, val, ok := splitPredicate(tok)
		if !ok {
			re, err := compileSmartCase(tok)
			if err != nil {
				return nil, err
			}
			f.preds = append(f.preds, filterPred{re: re})
			continue
		}
		f.hasKV = true
		p := filterPred{field: strings.ToLower(field), op: op}
		switch op {
		case "=", "=~", "!=":
			re, err := compileSmartCase(val)
			if err != nil {
				return nil, err
			}
			p.re = re
		case ">=", "<=", ">", "<":
			num, err := strconv.ParseFloat(val, 64)
			if err != nil {
				return nil, fmt.Errorf("filter %s%s%s: %q is not a number", field, op, val, val)
			}
			p.num = num
		}
		f.preds = append(f.preds, p)
	}
	return f, nil
}

// Match reports whether text satisfies every predicate of the filter.
func (f *Filter) Match(text string) bool {
	if f == nil {
		return true
	}
	var fields map[string]string
	if f.hasKV {
		fields = ParseFields(text)
	}
	for _, p := range f.preds {
		if p.op == "" {
			if !p.re.MatchString(text) {
				return false
			}
			continue
		}
		fv, ok := fields[p.field]
		switch p.op {
		case "=", "=~":
			if !ok || !p.re.MatchString(fv) {
				return false
			}
		case "!=":
			if ok && p.re.MatchString(fv) {
				return false
			}
		case ">=", "<=", ">", "<":
			if !ok {
				return false
			}
			num, err := parseLeadingFloat(fv)
			if err != nil {
				return false
			}
			switch p.op {
			case ">=":
				if !(num >= p.num) {
					return false
				}
			case "<=":
				if !(num <= p.num) {
					return false
				}
			case ">":
				if !(num > p.num) {
					return false
				}
			case "<":
				if !(num < p.num) {
					return false
				}
			}
		}
	}
	return true
}

func compileSmartCase(pat string) (*regexp.Regexp, error) {
	if pat == strings.ToLower(pat) {
		return regexp.Compile("(?i)" + pat)
	}
	return regexp.Compile(pat)
}

func splitFilterTokens(s string) []string {
	var out []string
	var cur strings.Builder
	inQuote := false
	escaped := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if escaped {
			cur.WriteByte(ch)
			escaped = false
			continue
		}
		if ch == '\\' && inQuote {
			escaped = true
			continue
		}
		if ch == '"' {
			inQuote = !inQuote
			continue
		}
		if !inQuote && (ch == ' ' || ch == '\t') {
			if cur.Len() > 0 {
				out = append(out, cur.String())
				cur.Reset()
			}
			continue
		}
		cur.WriteByte(ch)
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

func splitPredicate(tok string) (field, op, val string, ok bool) {
	for _, cand := range []string{"!=", "=~", ">=", "<=", "=", ">", "<"} {
		idx := strings.Index(tok, cand)
		if idx <= 0 {
			continue
		}
		f := tok[:idx]
		if !fieldNameRe.MatchString(f) {
			continue
		}
		v := tok[idx+len(cand):]
		if v == "" {
			return "", "", "", false
		}
		return f, cand, v, true
	}
	return "", "", "", false
}

func parseLeadingFloat(s string) (float64, error) {
	s = strings.TrimSpace(s)
	end := 0
	for end < len(s) && (s[end] == '-' || s[end] == '+' || s[end] == '.' || (s[end] >= '0' && s[end] <= '9')) {
		end++
	}
	if end == 0 {
		return 0, fmt.Errorf("not a number: %q", s)
	}
	return strconv.ParseFloat(s[:end], 64)
}
