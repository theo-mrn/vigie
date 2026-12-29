package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/theo-mrn/vigie/internal/core/plugin/install"
	"github.com/theo-mrn/vigie/internal/core/plugin/store"
	"github.com/theo-mrn/vigie/pkg/sdk/manifest"
)

// syncStep is what `plugin sync` does about one entry of the shared lock.
type syncStep struct {
	name   string
	pin    store.LockEntry
	before store.Installed
	action syncAction
	what   string // shown in the table
}

type syncAction int

const (
	syncNothing syncAction = iota // as pinned, or left alone on purpose
	syncInstall                   // not installed
	syncReplace                   // another version or other files
	syncBlocked                   // sync cannot fix it
)

func newPluginSyncCmd(o *options) *cobra.Command {
	var (
		check bool
		a     approval
	)
	cmd := &cobra.Command{
		Use:   "sync [<plugins.lock>]",
		Short: "Install the exact set of plugins of a shared plugins.lock",
		Long: "Make the installed plugins match a plugins.lock: the one given (from your\n" +
			"team's repository), or your own when its plugins are missing (new machine).\n\n" +
			"Every plugin is fetched from its source, checked against the hashes of the\n" +
			"lock and, when the lock says it is signed, against the same signer. Nothing\n" +
			"that differs is installed. The permissions in a shared lock are those your\n" +
			"team consented to, not you: you are asked for each new plugin. Plugins that\n" +
			"are not in the file are kept.",
		Example: "  vigie plugin sync ./team/plugins.lock\n" +
			"  vigie plugin sync ./team/plugins.lock --check   # report only, for scripts\n" +
			"  vigie plugin sync ./team/plugins.lock --yes     # CI: signed plugins, permissions of the lock",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			e, err := openPluginEnv(cmd, o)
			if err != nil {
				return err
			}
			own, err := e.st.Lock()
			if err != nil {
				return err
			}
			shared := own
			if len(args) == 1 {
				if shared, err = store.ReadLockFile(args[0]); err != nil {
					return err
				}
			}
			steps, err := e.planSync(shared)
			if err != nil {
				return err
			}
			if len(steps) == 0 {
				e.printf("The lock lists no plugin.\n")
				return nil
			}
			e.writeSyncPlan(steps)
			if len(args) == 1 {
				var extra []string
				for n := range own.Plugins {
					if _, ok := shared.Plugins[n]; !ok {
						extra = append(extra, n)
					}
				}
				slices.Sort(extra)
				if len(extra) > 0 {
					e.printf("Not in the file, kept: %s\n", strings.Join(extra, ", "))
				}
			}
			if check {
				var off []string
				for _, s := range steps {
					if s.action != syncNothing {
						off = append(off, s.name)
					}
				}
				if len(off) > 0 {
					return fmt.Errorf("not in sync: %s", strings.Join(off, ", "))
				}
				return nil
			}
			return e.runSync(cmd, steps, a)
		},
	}
	cmd.Flags().BoolVar(&check, "check", false, "only report what differs; fail if anything does")
	addApprovalFlags(cmd, &a)
	return cmd
}

func (e *pluginEnv) planSync(l store.Lock) ([]syncStep, error) {
	list, err := e.st.Installed()
	if err != nil {
		return nil, err
	}
	have := map[string]store.Installed{}
	for _, p := range list {
		have[p.Name] = p
	}
	var steps []syncStep
	for name, pin := range l.Plugins {
		s := syncStep{name: name, pin: pin, before: have[name]}
		s.action, s.what = syncDecision(pin, s.before)
		steps = append(steps, s)
	}
	slices.SortFunc(steps, func(a, b syncStep) int { return strings.Compare(a.name, b.name) })
	return steps, nil
}

func syncDecision(pin store.LockEntry, p store.Installed) (syncAction, string) {
	present := p.Dir != ""
	local := strings.HasPrefix(pin.Source, "dir:")
	switch {
	case present && p.Lock.Dev:
		return syncNothing, "linked in development mode, left as is"
	case local && present:
		return syncNothing, "installed from a directory, left as is"
	case local:
		return syncBlocked, "comes from a directory of another machine: cannot be shared"
	case !present:
		return syncInstall, "to install"
	}
	if err := pin.Check(p.Lock); err != nil {
		if p.Lock.Version != pin.Version {
			return syncReplace, fmt.Sprintf("to replace: %s is installed", p.Lock.Version)
		}
		return syncReplace, "to replace: " + err.Error()
	}
	switch p.Status {
	case store.StatusOK:
		return syncNothing, "up to date"
	case store.StatusHashMismatch, store.StatusMissingBinary:
		return syncReplace, "to replace: the installed files changed"
	default:
		return syncBlocked, p.Detail
	}
}

func (e *pluginEnv) writeSyncPlan(steps []syncStep) {
	tw := tabwriter.NewWriter(e.out, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "NAME\tVERSION\tSIGNED\tSTATE")
	for _, s := range steps {
		signed := "no"
		if s.pin.Signed {
			signed = "yes"
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", s.name, s.pin.Version, signed, s.what)
	}
	_ = tw.Flush()
}

func (e *pluginEnv) runSync(cmd *cobra.Command, steps []syncStep, a approval) error {
	var done, failed []string
	for _, s := range steps {
		switch s.action {
		case syncNothing:
			continue
		case syncBlocked:
			failed = append(failed, s.name)
			continue
		}
		e.printf("\nFetching %s…\n", s.pin.Source)
		if err := e.syncOne(cmdContext(cmd), s, a); err != nil {
			if errors.Is(err, store.ErrConsentDenied) {
				err = errors.New("skipped: not approved")
			}
			e.printf("%s: %v\n", s.name, err)
			failed = append(failed, s.name)
			continue
		}
		e.printf("Installed %s %s.\n", s.name, s.pin.Version)
		done = append(done, s.name)
	}
	e.printf("\n%s installed, %d already in place, %d not synced.\n", plural(len(done), "plugin"), len(steps)-len(done)-len(failed), len(failed))
	if len(failed) > 0 {
		return fmt.Errorf("not in sync: %s", strings.Join(failed, ", "))
	}
	return nil
}

func (e *pluginEnv) syncOne(ctx context.Context, s syncStep, a approval) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	before := s.before.Lock
	consent := func(m *manifest.Manifest, v store.Verification) (bool, error) {
		if m.Name != s.name {
			return false, fmt.Errorf("%s contains plugin %q, not %q: refusing", s.pin.Source, m.Name, s.name)
		}
		perms := sortedPerms(m.Permissions)
		if s.action == syncReplace && sameOrigin(before.Source, s.pin.Source) {
			// As with `plugin update`, only new permissions need consent.
			perms = slices.DeleteFunc(perms, func(p string) bool { return slices.Contains(before.Granted, p) })
			if len(perms) == 0 && (v.Signed || !before.Signed) {
				return true, nil
			}
		}
		consentScreen(e.out, m, v, s.pin.Source, false)
		if a.yes {
			if err := a.check(m, v, perms, s.pin.Granted); err != nil {
				return false, err
			}
			e.printf("Approved non-interactively (--yes).\n")
			return true, nil
		}
		if !v.Signed {
			return e.confirmName(m.Name, "install it unsigned"), nil
		}
		return e.confirm(fmt.Sprintf("Install %s %s?", m.Name, m.Version)), nil
	}
	_, err := e.st.Install(ctx, store.InstallOptions{Source: s.pin.Source, Pin: &s.pin, Replace: s.action == syncReplace,
		RequireSigned: e.cfg.Plugins.RequireSigned, Consent: consent})
	return err
}

// sameOrigin reports whether two sources are versions of the same
// repository: consent given to one author does not extend to another.
func sameOrigin(a, b string) bool {
	x, err := install.ParseSource(a)
	if err != nil {
		return false
	}
	y, err := install.ParseSource(b)
	return err == nil && x.SameOrigin(y)
}
