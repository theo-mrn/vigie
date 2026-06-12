package config

import (
	"fmt"
	"slices"
	"strings"
	"text/template"
	"text/template/parse"
)

// TemplateVars are the only variables a T1 command argument may use
// (ARCHITECTURE.md §9.8).
var templateVars = []string{"Context", "Namespace", "Name", "Kind", "Labels", "Selection"}

// TemplateVars returns the variables allowed in T1 command arguments.
func TemplateVars() []string { return slices.Clone(templateVars) }

// TemplateRef is one selected object, as seen by a T1 argument template
// through .Selection.
type TemplateRef struct {
	Kind      string
	Namespace string
	Name      string
}

// TemplateData is what T1 argument templates are rendered with. Its fields
// are exactly the allowed variables.
type TemplateData struct {
	Context   string
	Namespace string
	Name      string
	Kind      string
	Labels    map[string]string
	Selection []TemplateRef
}

// RenderArgs renders the command's argument templates. Each argument stays
// one argv element whatever it expands to: no shell is ever involved.
func (c CommandPlugin) RenderArgs(data TemplateData) ([]string, error) {
	out := make([]string, len(c.Args))
	for i, arg := range c.Args {
		t, err := parseArgTemplate(arg)
		if err != nil {
			return nil, fmt.Errorf("plugin %s: args[%d]: %w", c.ID, i, err)
		}
		var b strings.Builder
		if err := t.Execute(&b, data); err != nil {
			return nil, fmt.Errorf("plugin %s: args[%d]: render: %w", c.ID, i, err)
		}
		out[i] = b.String()
	}
	return out, nil
}

func parseArgTemplate(s string) (*template.Template, error) {
	t, err := template.New("arg").Option("missingkey=error").Parse(s)
	if err != nil {
		return nil, fmt.Errorf("invalid template: %w", err)
	}
	for _, tt := range t.Templates() {
		if tt.Tree == nil || tt.Root == nil {
			continue
		}
		if err := checkVars(tt.Root, true); err != nil {
			return nil, err
		}
	}
	return t, nil
}

// checkVars rejects any field of the root data that is not an allowed
// variable. rooted is false inside range/with bodies, where dot is no longer
// the root data (only $.Field is checked there).
func checkVars(n parse.Node, rooted bool) error {
	switch n := n.(type) {
	case nil:
		return nil
	case *parse.ListNode:
		if n == nil {
			return nil
		}
		for _, c := range n.Nodes {
			if err := checkVars(c, rooted); err != nil {
				return err
			}
		}
	case *parse.ActionNode:
		return checkVars(n.Pipe, rooted)
	case *parse.PipeNode:
		if n == nil {
			return nil
		}
		for _, c := range n.Cmds {
			if err := checkVars(c, rooted); err != nil {
				return err
			}
		}
	case *parse.CommandNode:
		for _, a := range n.Args {
			if err := checkVars(a, rooted); err != nil {
				return err
			}
		}
	case *parse.FieldNode:
		if rooted {
			return checkIdent(n.Ident)
		}
	case *parse.VariableNode:
		if len(n.Ident) > 1 && n.Ident[0] == "$" {
			return checkIdent(n.Ident[1:])
		}
	case *parse.ChainNode:
		return checkVars(n.Node, rooted)
	case *parse.IfNode:
		return checkBranch(&n.BranchNode, rooted, rooted)
	case *parse.RangeNode:
		return checkBranch(&n.BranchNode, false, rooted)
	case *parse.WithNode:
		return checkBranch(&n.BranchNode, false, rooted)
	case *parse.TemplateNode:
		return checkVars(n.Pipe, rooted)
	}
	return nil
}

func checkBranch(b *parse.BranchNode, bodyRooted, rooted bool) error {
	if err := checkVars(b.Pipe, rooted); err != nil {
		return err
	}
	if err := checkVars(b.List, bodyRooted); err != nil {
		return err
	}
	return checkVars(b.ElseList, rooted)
}

func checkIdent(ident []string) error {
	if len(ident) == 0 || slices.Contains(templateVars, ident[0]) {
		return nil
	}
	return fmt.Errorf("unknown variable .%s (allowed: .%s)", ident[0], strings.Join(templateVars, " ."))
}
