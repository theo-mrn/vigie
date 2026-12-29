package protocol

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// Health is the semantic state of a cell, a field or a row. The host maps
// it to its theme; color is never the only signal, the text says it too.
type Health string

// Health values. The empty string means "no opinion".
const (
	HealthUnknown Health = ""
	HealthOK      Health = "ok"   // Running, Ready, Synced…
	HealthWarn    Health = "warn" // transient: Pending, Progressing, OutOfSync…
	HealthBad     Health = "bad"  // CrashLoopBackOff, Failed, Degraded…
	HealthDone    Health = "done" // Completed, Succeeded
)

// Valid reports whether h is one of the defined values.
func (h Health) Valid() bool {
	switch h {
	case HealthUnknown, HealthOK, HealthWarn, HealthBad, HealthDone:
		return true
	default:
		return false
	}
}

// Attr is a semantic text attribute.
type Attr string

// Text attributes.
const (
	AttrEmphasis Attr = "emphasis" // stands out (bold)
	AttrMuted    Attr = "muted"    // secondary information (dim)
	AttrCode     Attr = "code"     // literal value: image, IP, selector
)

// Valid reports whether a is one of the defined attributes.
func (a Attr) Valid() bool { return a == AttrEmphasis || a == AttrMuted || a == AttrCode }

// AgePlaceholder is replaced by the formatted age of a time-relative cell.
const AgePlaceholder = "{age}"

// Size limits applied by the host to rendered text. Longer text is
// truncated (with "…"), never rejected.
const (
	// MaxCellRunes bounds Cell.Text and Cell.Template.
	MaxCellRunes = 256
	// MaxFieldRunes bounds Field.Key and Field.Value.
	MaxFieldRunes = 4096
	// MaxBlockBytes bounds multi-line text (Section.Text, Preview.Diff,
	// RunResult.Output).
	MaxBlockBytes = 1 << 20
)

// Cell is one value in a table: a column cell, a view cell or a status
// segment. It never contains ANSI sequences or other control characters.
type Cell struct {
	// Text is the value. For a time-relative cell it is the value rendered
	// when computed, used for filtering and as a fallback.
	Text string `json:"text"`
	// Health colors the cell.
	Health Health `json:"health,omitempty"`
	// Attrs are text attributes.
	Attrs []Attr `json:"attrs,omitempty"`
	// Time, when set, makes the cell time-relative: the host re-renders it
	// at display time by replacing "{age}" in Template with the age of
	// Time ("3m", "2d"), and sorts the column by Time.
	Time time.Time `json:"time,omitzero"`
	// Template is the display pattern of a time-relative cell, such as
	// "{age} ago" or "14 ({age})"; empty means "{age}".
	Template string `json:"template,omitempty"`
}

// Validate checks the cell against the rendering rules: valid health and
// attributes, no control characters, a template only with a time, and the
// template containing "{age}" at most once.
func (c Cell) Validate() error {
	if !c.Health.Valid() {
		return fmt.Errorf("invalid health %q", c.Health)
	}
	for _, a := range c.Attrs {
		if !a.Valid() {
			return fmt.Errorf("invalid attr %q", a)
		}
	}
	if err := checkLine("text", c.Text); err != nil {
		return err
	}
	if c.Template != "" {
		if c.Time.IsZero() {
			return fmt.Errorf("template without time")
		}
		if err := checkLine("template", c.Template); err != nil {
			return err
		}
		if strings.Count(c.Template, AgePlaceholder) > 1 {
			return fmt.Errorf("template contains %s more than once", AgePlaceholder)
		}
	}
	return nil
}

// Details is the content of a detail tab.
type Details struct {
	Sections []Section `json:"sections"`
	// RefreshSeconds, when > 0, asks the host to render the tab again after
	// this delay while it is open: for work that goes on in the background,
	// or content that depends on more than the object. At least 1.
	RefreshSeconds int `json:"refreshSeconds,omitempty"`
}

// Validate checks every section and field.
func (d Details) Validate() error {
	if d.RefreshSeconds < 0 {
		return fmt.Errorf("negative refreshSeconds")
	}
	for i, s := range d.Sections {
		if err := checkLine("title", s.Title); err != nil {
			return fmt.Errorf("section %d: %w", i, err)
		}
		if err := checkBlock("text", s.Text); err != nil {
			return fmt.Errorf("section %d: %w", i, err)
		}
		for j, f := range s.Fields {
			if err := f.Validate(); err != nil {
				return fmt.Errorf("section %d, field %d: %w", i, j, err)
			}
		}
	}
	return nil
}

// Section is a titled group of a detail tab: key/value fields, a block of
// preformatted text, or both (fields first).
type Section struct {
	Title  string  `json:"title"`
	Fields []Field `json:"fields,omitempty"`
	// Text is preformatted, multi-line, monospace text (logs, YAML…).
	// Tabs and newlines are allowed; other control characters are not.
	Text string `json:"text,omitempty"`
}

// Field is one key/value line of a section.
type Field struct {
	Key    string `json:"key"`
	Value  string `json:"value"`
	Health Health `json:"health,omitempty"`
	Attrs  []Attr `json:"attrs,omitempty"`
	// Link points at a related object the user can navigate to.
	Link *Ref `json:"link,omitempty"`
	// URL is an external link. The host opens it only on explicit user
	// request and only if a network permission of the plugin covers it.
	URL string `json:"url,omitempty"`
	// Time and Template make the value time-relative, as for [Cell].
	Time     time.Time `json:"time,omitzero"`
	Template string    `json:"template,omitempty"`
}

// Validate checks the field against the rendering rules.
func (f Field) Validate() error {
	if err := (Cell{Text: f.Value, Health: f.Health, Attrs: f.Attrs, Time: f.Time, Template: f.Template}).Validate(); err != nil {
		return err
	}
	if err := checkLine("key", f.Key); err != nil {
		return err
	}
	if f.URL != "" && !strings.HasPrefix(f.URL, "https://") && !strings.HasPrefix(f.URL, "http://") {
		return fmt.Errorf("url must be http or https")
	}
	return nil
}

// checkLine rejects control characters (newlines included) and invalid UTF-8.
func checkLine(name, s string) error {
	if !utf8.ValidString(s) {
		return fmt.Errorf("%s is not valid UTF-8", name)
	}
	for _, r := range s {
		if isForbidden(r, false) {
			return fmt.Errorf("%s contains control character %U", name, r)
		}
	}
	return nil
}

// checkBlock is checkLine allowing newlines and tabs.
func checkBlock(name, s string) error {
	if !utf8.ValidString(s) {
		return fmt.Errorf("%s is not valid UTF-8", name)
	}
	for _, r := range s {
		if isForbidden(r, true) {
			return fmt.Errorf("%s contains control character %U", name, r)
		}
	}
	return nil
}

// isForbidden reports characters that must never reach the terminal: C0
// and C1 controls (ESC starts ANSI sequences), DEL, and the bidirectional
// overrides used in "Trojan Source" attacks.
func isForbidden(r rune, multiline bool) bool {
	switch {
	case multiline && (r == '\n' || r == '\t'):
		return false
	case !multiline && r == '\t':
		return false
	case r < 0x20, r == 0x7f, r >= 0x80 && r <= 0x9f:
		return true
	case r >= 0x202a && r <= 0x202e, r >= 0x2066 && r <= 0x2069, r == 0x200e, r == 0x200f, r == 0x061c:
		return true
	default:
		return false
	}
}

// SanitizeLine makes plugin text safe to display on one line: invalid
// UTF-8 becomes U+FFFD, newlines and tabs become spaces, other control and
// bidi-override characters are removed, and the result is truncated to
// maxRunes runes ("…" included) when maxRunes > 0. Hosts apply it to every
// string a plugin sends for display.
func SanitizeLine(s string, maxRunes int) string {
	return sanitize(s, maxRunes, false)
}

// SanitizeBlock is SanitizeLine for multi-line text: newlines and tabs are
// kept. maxBytes > 0 truncates the result.
func SanitizeBlock(s string, maxBytes int) string {
	out := sanitize(s, 0, true)
	if maxBytes > 0 && len(out) > maxBytes {
		cut := maxBytes - len("…")
		for cut > 0 && !utf8.RuneStart(out[cut]) {
			cut--
		}
		out = out[:max(cut, 0)] + "…"
	}
	return out
}

func sanitize(s string, maxRunes int, multiline bool) string {
	runes := make([]rune, 0, len(s))
	for _, r := range s { // invalid UTF-8 bytes yield U+FFFD
		if !multiline && (r == '\n' || r == '\r' || r == '\t') {
			r = ' '
		}
		if isForbidden(r, multiline) {
			continue
		}
		runes = append(runes, r)
	}
	if maxRunes > 0 && len(runes) > maxRunes {
		runes = append(runes[:maxRunes-1], '…')
	}
	return string(runes)
}

// ValidateText checks plugin text against the rendering rules: valid
// UTF-8, no control characters (newlines and tabs allowed when multiline),
// no bidirectional overrides.
func ValidateText(s string, multiline bool) error {
	if multiline {
		return checkBlock("text", s)
	}
	return checkLine("text", s)
}

// Validate checks a preview: multi-line summary and diff.
func (p Preview) Validate() error {
	if err := checkBlock("summary", p.Summary); err != nil {
		return err
	}
	return checkBlock("diff", p.Diff)
}

// Validate checks a run result: one-line message, multi-line output.
func (r RunResult) Validate() error {
	if err := checkLine("message", r.Message); err != nil {
		return err
	}
	return checkBlock("output", r.Output)
}

// Validate checks a finding: valid severity, a target with kind and name,
// a one-line title, multi-line detail and fix.
func (f Finding) Validate() error {
	switch {
	case !f.Severity.Valid():
		return fmt.Errorf("invalid severity %q", f.Severity)
	case f.Target.Kind == "" || f.Target.Name == "":
		return fmt.Errorf("finding without a target kind and name")
	case f.Title == "":
		return fmt.Errorf("finding without a title")
	}
	if err := checkLine("title", f.Title); err != nil {
		return err
	}
	if err := checkLine("ruleId", f.RuleID); err != nil {
		return err
	}
	if err := checkBlock("detail", f.Detail); err != nil {
		return err
	}
	return checkBlock("fix", f.Fix)
}

// Validate checks a problem: a target with kind and name, a valid
// severity, a one-line status and message.
func (p Problem) Validate() error {
	switch {
	case !p.Severity.Valid():
		return fmt.Errorf("invalid severity %q (want warning or critical)", p.Severity)
	case p.Target.Kind == "" || p.Target.Name == "":
		return fmt.Errorf("problem without a target kind and name")
	case p.Status == "":
		return fmt.Errorf("problem without a status")
	}
	if err := checkLine("status", p.Status); err != nil {
		return err
	}
	return checkLine("message", p.Message)
}

// Validate checks a view row: an ID, valid health and valid cells.
func (r Row) Validate() error {
	if r.ID == "" {
		return fmt.Errorf("row without an id")
	}
	if !r.Health.Valid() {
		return fmt.Errorf("invalid health %q", r.Health)
	}
	for col, c := range r.Cells {
		if err := c.Validate(); err != nil {
			return fmt.Errorf("column %q: %w", col, err)
		}
	}
	return nil
}
