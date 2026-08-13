package protocol

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestCellJSON(t *testing.T) {
	ts := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	for c, want := range map[*Cell]string{
		{Text: "Synced"}: `{"text":"Synced"}`,
		{Text: "OutOfSync", Health: HealthWarn, Attrs: []Attr{AttrEmphasis}}:         `{"text":"OutOfSync","health":"warn","attrs":["emphasis"]}`,
		{Text: "3 (5m ago)", Time: ts, Template: "3 ({age} ago)", Health: HealthBad}: `{"text":"3 (5m ago)","health":"bad","time":"2026-12-06T10:00:00Z","template":"3 ({age} ago)"}`,
	} {
		got, _ := json.Marshal(c)
		if string(got) != want {
			t.Fatalf("got  %s\nwant %s", got, want)
		}
	}
}

func TestCellValidate(t *testing.T) {
	ts := time.Now()
	valid := []Cell{
		{}, {Text: "ok", Health: HealthOK, Attrs: []Attr{AttrMuted, AttrCode}},
		{Text: "5m", Time: ts}, {Text: "5m ago", Time: ts, Template: "{age} ago"}, {Text: "a\tb"},
		{Text: "日本語 ✓"},
	}
	for _, c := range valid {
		if err := c.Validate(); err != nil {
			t.Errorf("%+v: %v", c, err)
		}
	}
	invalid := []Cell{
		{Health: "green"}, {Attrs: []Attr{"bold"}}, {Text: "\x1b[31mred\x1b[0m"}, {Text: "a\nb"},
		{Text: "\u202eevil"}, {Text: "\u009b31m"}, {Text: string([]byte{0xff})}, {Template: "{age}"},
		{Time: ts, Template: "{age} {age}"}, {Time: ts, Template: "\x07"},
	}
	for _, c := range invalid {
		if err := c.Validate(); err == nil {
			t.Errorf("%+v: want an error", c)
		}
	}
}

func TestDetailsValidate(t *testing.T) {
	ok := Details{Sections: []Section{{
		Title:  "Sync",
		Fields: []Field{{Key: "Status", Value: "Synced", Health: HealthOK, Link: &Ref{Kind: "pods", Name: "x"}, URL: "https://x"}},
		Text:   "line 1\n\tline 2",
	}}}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, d := range []Details{
		{Sections: []Section{{Title: "a\nb"}}},
		{Sections: []Section{{Title: "t", Text: "\x1b]8;;evil\x07"}}},
		{Sections: []Section{{Fields: []Field{{Key: "k\x1b", Value: "v"}}}}},
		{Sections: []Section{{Fields: []Field{{Key: "k", Value: "v", URL: "javascript:x"}}}}},
		{Sections: []Section{{Fields: []Field{{Key: "k", Value: "v", Health: "nope"}}}}},
	} {
		if err := d.Validate(); err == nil {
			t.Errorf("%+v: want an error", d)
		}
	}
}

func TestSanitize(t *testing.T) {
	for in, want := range map[string]string{
		"plain":                        "plain",
		"\x1b[31mred\x1b[0m":           "[31mred[0m",
		"a\nb\tc\rd":                   "a b c d",
		"\u202eevil\u2066":             "evil",
		string([]byte{'a', 0xff, 'b'}): "a\uFFFDb",
		"\u009b\x7fok":                 "ok",
	} {
		if got := SanitizeLine(in, 0); got != want {
			t.Errorf("SanitizeLine(%q) = %q, want %q", in, got, want)
		}
	}
	if got := SanitizeLine("abcdef", 4); got != "abc…" || utf8.RuneCountInString(got) != 4 {
		t.Errorf("truncate: %q", got)
	}
	if got := SanitizeLine("abcd", 4); got != "abcd" {
		t.Errorf("no truncation at the limit: %q", got)
	}
	if got := SanitizeBlock("a\n\tb\x1bc", 0); got != "a\n\tbc" {
		t.Errorf("SanitizeBlock: %q", got)
	}
	got := SanitizeBlock(strings.Repeat("é", 100), 51)
	if len(got) > 51 || !utf8.ValidString(got) || !strings.HasSuffix(got, "…") {
		t.Errorf("SanitizeBlock truncate: %q (%d bytes)", got, len(got))
	}
}

func TestHealthAttrSeverityValid(t *testing.T) {
	for _, h := range []Health{HealthUnknown, HealthOK, HealthWarn, HealthBad, HealthDone} {
		if !h.Valid() {
			t.Fatal(h)
		}
	}
	if Health("unknown").Valid() || Attr("").Valid() || Severity("").Valid() {
		t.Fatal("invalid values accepted")
	}
	for _, s := range []Severity{SeverityInfo, SeverityLow, SeverityMedium, SeverityHigh, SeverityCritical} {
		if !s.Valid() {
			t.Fatal(s)
		}
	}
}
