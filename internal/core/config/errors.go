package config

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// Error is one problem found in a config file, located by line, column and
// key path ("plugins.commands[0].args[2]", `contexts["kind-*"].labels`).
type Error struct {
	File   string
	Line   int // 1-based; 0 when unknown
	Column int // 1-based; 0 when unknown
	Key    string
	Msg    string
}

// Error renders "file:line:col: key: message", omitting unknown parts.
func (e *Error) Error() string {
	var b strings.Builder
	if e.File != "" {
		b.WriteString(e.File)
	}
	if e.Line > 0 {
		if b.Len() > 0 {
			b.WriteByte(':')
		}
		b.WriteString("line " + strconv.Itoa(e.Line))
		if e.Column > 0 {
			b.WriteString(":" + strconv.Itoa(e.Column))
		}
	}
	if b.Len() > 0 {
		b.WriteString(": ")
	}
	if e.Key != "" {
		b.WriteString(e.Key + ": ")
	}
	b.WriteString(e.Msg)
	return b.String()
}

// ErrorList aggregates every problem found while loading a config file.
// Load and Parse return it (use errors.As to inspect individual problems).
type ErrorList []*Error

// Error renders all problems, one per line.
func (l ErrorList) Error() string {
	switch len(l) {
	case 0:
		return "no config errors"
	case 1:
		return "invalid config: " + l[0].Error()
	}
	var b strings.Builder
	fmt.Fprintf(&b, "invalid config (%d problems):", len(l))
	for _, e := range l {
		b.WriteString("\n  ")
		b.WriteString(e.Error())
	}
	return b.String()
}

// Unwrap exposes the individual problems to errors.Is / errors.As.
func (l ErrorList) Unwrap() []error {
	out := make([]error, len(l))
	for i, e := range l {
		out[i] = e
	}
	return out
}

func (l ErrorList) sorted() ErrorList {
	out := slices.Clone(l)
	slices.SortStableFunc(out, func(a, b *Error) int {
		if c := cmp.Compare(a.Line, b.Line); c != 0 {
			return c
		}
		return cmp.Compare(a.Column, b.Column)
	})
	return out
}

// position is where a key appears in the file.
type position struct{ line, col int }

// joinField appends a struct field name to a key path.
func joinField(parent, name string) string {
	if parent == "" {
		return name
	}
	return parent + "." + name
}

// joinMapKey appends a user-chosen map key, quoting it when it is not a
// plain identifier ("kind-*" → contexts["kind-*"]).
func joinMapKey(parent, key string) string {
	if isPlainKey(key) {
		return joinField(parent, key)
	}
	return parent + "[" + strconv.Quote(key) + "]"
}

func joinIndex(parent string, i int) string { return parent + "[" + strconv.Itoa(i) + "]" }

func isPlainKey(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
		default:
			return false
		}
	}
	return true
}
