package theme

import (
	"image/color"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/charmbracelet/colorprofile"
)

func rgb(c color.Color) [3]uint32 {
	r, g, b, _ := c.RGBA()
	return [3]uint32{r >> 8, g >> 8, b >> 8}
}

func TestParseCustomColors(t *testing.T) {
	c, err := ParseCustom([]byte(`
name: nord
extends: dark
colors:
  accent: "#88C0D0"
  ok: 108
  bad: brightRed
  warn: { color: "#EBCB8B", ansi: yellow }
  muted: "#abc"
  surface: none
  logSources: ["#88C0D0", "#B48EAD"]
`), "/x/nord.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if c.Name != "nord" || c.Extends != Dark {
		t.Fatalf("name %q extends %q", c.Name, c.Extends)
	}
	th := NewCustom(c, colorprofile.TrueColor, IconsAuto)
	if got := rgb(th.S.Accent.GetForeground()); got != [3]uint32{0x88, 0xc0, 0xd0} {
		t.Errorf("accent = %x", got)
	}
	if got := rgb(th.S.Muted.GetForeground()); got != [3]uint32{0xaa, 0xbb, 0xcc} {
		t.Errorf("#abc = %x", got)
	}
	if !th.Custom || !th.Dark {
		t.Error("custom dark theme expected")
	}
	// 16 colors: hex values fall back to their nearest ANSI color, or the
	// explicit fallback.
	th16 := NewCustom(c, colorprofile.ANSI, IconsAuto)
	if th16.S.Accent.GetForeground() == nil || th16.HealthStyle(2).GetForeground() == nil {
		t.Error("16-color fallbacks missing")
	}
	// The built-in palette is not modified.
	if dark := MustNew(Dark, colorprofile.TrueColor, true, IconsAuto); rgb(dark.S.Accent.GetForeground()) == rgb(th.S.Accent.GetForeground()) {
		t.Error("user theme leaked into the built-in one")
	}
}

func TestParseCustomDefaultsAndNames(t *testing.T) {
	c, err := ParseCustom([]byte("colors:\n  accent: blue\n"), "/themes/my-theme.yml")
	if err != nil {
		t.Fatal(err)
	}
	if c.Name != "my-theme" || c.Extends != Dark {
		t.Fatalf("defaults: %q %q", c.Name, c.Extends)
	}
	c, err = ParseCustom([]byte("name: light\nextends: light\n"), "a.yaml")
	if err != nil || c.Name != "light (custom)" {
		t.Fatalf("a built-in name must be marked custom: %q %v", c.Name, err)
	}
}

func TestParseCustomErrors(t *testing.T) {
	cases := map[string][]string{
		"colors:\n  acent: red\n":                    {"nord.yaml:2", "colors.acent", "did you mean accent"},
		"colors:\n  accent: \"#12345\"\n":            {"colors.accent", "#12345"},
		"colors:\n  ok: 300\n":                       {"colors.ok", "300"},
		"colors:\n  bad: reddish\n":                  {"colors.bad", "reddish"},
		"extends: solarized\n":                       {"extends", "dark, light, high-contrast"},
		"colour:\n  accent: red\n":                   {"unknown key", "did you mean colors"},
		"colors: [red]\n":                            {"colors", "mapping"},
		"colors:\n  warn: {color: red, ansi: 200}\n": {"colors.warn"},
		"colors:\n  logSources: []\n":                {"logSources", "1 to 6"},
		"- a\n- b\n":                                 {"mapping"},
		"":                                           {"empty"},
		"colors:\n  accent: [\n":                     {"nord.yaml"},
	}
	for src, wants := range cases {
		_, err := ParseCustom([]byte(src), "/t/nord.yaml")
		if err == nil {
			t.Errorf("%q: no error", src)
			continue
		}
		for _, w := range wants {
			if !strings.Contains(err.Error(), w) {
				t.Errorf("%q: error %q lacks %q", src, err, w)
			}
		}
	}
	// Several errors are reported together, by line.
	_, err := ParseCustom([]byte("colors:\n  acent: red\n  ok: nope\n"), "t.yaml")
	if err == nil || strings.Index(err.Error(), "t.yaml:2") > strings.Index(err.Error(), "t.yaml:3") {
		t.Fatalf("errors not sorted by line: %v", err)
	}
}

func TestLoadFileAndIsFile(t *testing.T) {
	for name, want := range map[string]bool{
		"dark": false, "auto": false, "": false, "nord.yaml": true, "~/themes/x.yml": true, "./mine": true,
	} {
		if got := IsFile(name); got != want {
			t.Errorf("IsFile(%q) = %v", name, got)
		}
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "ok.yaml")
	if err := os.WriteFile(p, []byte("colors:\n  accent: 33\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if c, err := LoadFile(p); err != nil || c.Name != "ok" {
		t.Fatalf("LoadFile: %v %v", c, err)
	}
	if _, err := LoadFile(filepath.Join(dir, "missing.yaml")); err == nil {
		t.Fatal("missing file must fail")
	}
	big := filepath.Join(dir, "big.yaml")
	if err := os.WriteFile(big, make([]byte, MaxThemeFileSize+10), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadFile(big); err == nil {
		t.Fatal("oversized file must fail")
	}
}

func TestShippedThemes(t *testing.T) {
	files, _ := filepath.Glob("../../../docs/themes/*.yaml")
	if len(files) < 2 {
		t.Fatalf("expected the shipped example themes, got %v", files)
	}
	for _, f := range files {
		if _, err := LoadFile(f); err != nil {
			t.Errorf("%s: %v", f, err)
		}
	}
}

func TestRolesDocumented(t *testing.T) {
	data, err := os.ReadFile("../../../docs/themes/README.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range Roles() {
		if !strings.Contains(string(data), "`"+r+"`") {
			t.Errorf("role %s missing from docs/themes/README.md", r)
		}
	}
}

func TestNextIn(t *testing.T) {
	names := []string{"nord", Dark, Light, HighContrast}
	if NextIn("nord", names) != Dark || NextIn(HighContrast, names) != "nord" || NextIn("unknown", names) != "nord" {
		t.Fatal("cycle order")
	}
}
