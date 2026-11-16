package views

import (
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/alecthomas/chroma/v2"
	"github.com/alecthomas/chroma/v2/lexers"

	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/tui/theme"
)

// highlightYAML colors YAML with the theme's syntax styles (chroma tokens
// mapped to semantic theme styles, so it follows dark/light/high-contrast
// and degrades with the color profile). Masked secret values are dimmed.
func highlightYAML(th *theme.Theme, src string) []string {
	src = strings.TrimRight(src, "\n")
	lexer := lexers.Get("yaml")
	if lexer == nil {
		return strings.Split(src, "\n")
	}
	it, err := chroma.Coalesce(lexer).Tokenise(nil, src)
	if err != nil {
		return strings.Split(src, "\n")
	}
	s := &th.S
	var lines []string
	var cur strings.Builder
	for tok := it(); tok != chroma.EOF; tok = it() {
		st := tokenStyle(s, tok.Type)
		parts := strings.Split(tok.Value, "\n")
		for i, p := range parts {
			if i > 0 {
				lines = append(lines, cur.String())
				cur.Reset()
			}
			if p == "" {
				continue
			}
			if strings.Contains(p, render.MaskedValue) {
				cur.WriteString(s.Faint.Render(p))
				continue
			}
			if st == nil {
				cur.WriteString(p)
			} else {
				cur.WriteString(st.Render(p))
			}
		}
	}
	lines = append(lines, cur.String())
	return lines
}

func tokenStyle(s *theme.Styles, t chroma.TokenType) *lipgloss.Style {
	switch {
	case t == chroma.NameTag || t.InCategory(chroma.Name) && t != chroma.Name:
		return &s.YAMLKey
	case t.InCategory(chroma.Comment):
		return &s.YAMLComment
	case t.InSubCategory(chroma.LiteralString):
		return &s.YAMLString
	case t.InSubCategory(chroma.LiteralNumber):
		return &s.YAMLNumber
	case t.InCategory(chroma.Keyword), t == chroma.NameConstant:
		return &s.YAMLBool
	case t.InCategory(chroma.Punctuation), t.InCategory(chroma.Operator):
		return &s.YAMLPunct
	}
	return nil
}
