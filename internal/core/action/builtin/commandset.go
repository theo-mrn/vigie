package builtin

import (
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/theo-mrn/vigie/internal/core/action"
	"github.com/theo-mrn/vigie/internal/core/config"
)

// CommandSet owns the T1 command plugins ("cmd.<id>") registered in an
// action registry, so that a config hot reload can swap them: Replace
// unregisters the previous set and registers the new one. It is safe for
// concurrent use.
type CommandSet struct {
	reg action.Registry
	env *env

	mu   sync.Mutex
	cur  []config.CommandPlugin
	ids  []string // action IDs registered by this set
	init bool
}

// NewCommandSet returns an empty set registering into reg. Only the
// Sessions, Now, Getenv and Environ dependencies are used.
func NewCommandSet(reg action.Registry, d Deps) (*CommandSet, error) {
	if reg == nil {
		return nil, errors.New("command set: nil registry")
	}
	if d.Sessions == nil {
		return nil, errors.New("command set: no session provider")
	}
	return &CommandSet{reg: reg, env: newEnv(d)}, nil
}

// Replace makes cmds the registered T1 commands. Commands that cannot be
// registered (an ID already taken by another action) are reported in the
// returned error; the others are registered anyway. Replacing with an equal
// list is a no-op.
func (s *CommandSet) Replace(cmds []config.CommandPlugin) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.init && slices.EqualFunc(s.cur, cmds, commandEqual) {
		return nil
	}
	for _, id := range s.ids {
		s.reg.Unregister(id)
	}
	s.ids = s.ids[:0]
	var errs []error
	for _, c := range cmds {
		a := newCommandAction(s.env, c)
		if err := s.reg.Register(a); err != nil {
			errs = append(errs, fmt.Errorf("plugin command %q: %w", c.ID, err))
			continue
		}
		s.ids = append(s.ids, a.Descriptor().ID)
	}
	s.cur = slices.Clone(cmds)
	s.init = true
	return errors.Join(errs...)
}

// IDs returns the action IDs currently registered by the set.
func (s *CommandSet) IDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.ids)
}

func commandEqual(a, b config.CommandPlugin) bool {
	return a.ID == b.ID && a.Title == b.Title && a.Key == b.Key && a.Command == b.Command &&
		a.Mode == b.Mode && a.Confirm == b.Confirm && a.Destructive == b.Destructive &&
		slices.Equal(a.AppliesTo, b.AppliesTo) && slices.Equal(a.Args, b.Args)
}
