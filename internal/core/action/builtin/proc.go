package builtin

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// procCommand runs a local process with the terminal handed over. It
// implements action.TerminalCommand.
type procCommand struct {
	cmd *exec.Cmd
}

func newProcCommand(argv []string, environ []string) (*procCommand, error) {
	if len(argv) == 0 || argv[0] == "" {
		return nil, errors.New("empty command")
	}
	path, err := exec.LookPath(expandHome(argv[0]))
	if err != nil {
		return nil, userErrorf("command %q not found: %v", argv[0], err)
	}
	cmd := exec.Command(path, argv[1:]...) //nolint:gosec // argv is an array, never a shell line
	cmd.Env = environ
	return &procCommand{cmd: cmd}, nil
}

func (p *procCommand) Run() error {
	if err := p.cmd.Run(); err != nil {
		return fmt.Errorf("%s: %w", filepath.Base(p.cmd.Path), err)
	}
	return nil
}

func (p *procCommand) SetStdin(r io.Reader)  { p.cmd.Stdin = r }
func (p *procCommand) SetStdout(w io.Writer) { p.cmd.Stdout = w }
func (p *procCommand) SetStderr(w io.Writer) { p.cmd.Stderr = w }

// expandHome expands a leading "~/".
func expandHome(p string) string {
	if !strings.HasPrefix(p, "~/") {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return p
	}
	return filepath.Join(home, p[2:])
}

// splitWords splits a command line the way a POSIX shell splits words,
// without any expansion: whitespace separates words, single quotes are
// literal, double quotes allow \" \\ \$ \` escapes, a backslash outside
// quotes escapes the next character. Used for $EDITOR ("code --wait").
func splitWords(s string) ([]string, error) {
	var words []string
	var cur strings.Builder
	inWord := false
	const (
		none = iota
		single
		double
	)
	quote := none
	runes := []rune(s)
	for i := 0; i < len(runes); i++ {
		c := runes[i]
		switch quote {
		case single:
			if c == '\'' {
				quote = none
			} else {
				cur.WriteRune(c)
			}
			continue
		case double:
			switch {
			case c == '"':
				quote = none
			case c == '\\' && i+1 < len(runes) && strings.ContainsRune("\"\\$`", runes[i+1]):
				i++
				cur.WriteRune(runes[i])
			default:
				cur.WriteRune(c)
			}
			continue
		}
		switch c {
		case ' ', '\t', '\n':
			if inWord {
				words = append(words, cur.String())
				cur.Reset()
				inWord = false
			}
		case '\'':
			quote, inWord = single, true
		case '"':
			quote, inWord = double, true
		case '\\':
			inWord = true
			if i+1 < len(runes) {
				i++
				cur.WriteRune(runes[i])
			}
		default:
			inWord = true
			cur.WriteRune(c)
		}
	}
	if quote != none {
		return nil, fmt.Errorf("unterminated quote in %q", s)
	}
	if inWord {
		words = append(words, cur.String())
	}
	return words, nil
}
