package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/theo-mrn/vigie/internal/core/config"
	"github.com/theo-mrn/vigie/internal/core/plugin/install"
	"github.com/theo-mrn/vigie/internal/core/plugin/scaffold"
	"github.com/theo-mrn/vigie/internal/core/plugin/store"
	"github.com/theo-mrn/vigie/internal/version"
	"github.com/theo-mrn/vigie/pkg/sdk/manifest"
	"github.com/theo-mrn/vigie/pkg/sdk/protocol"
)

// newPluginStore opens the plugin store; tests replace it.
var newPluginStore = store.Open

// pluginEnv is what every `vigie plugin` subcommand needs.
type pluginEnv struct {
	cmd *cobra.Command
	cfg *config.Config
	st  store.Store
	out io.Writer
	in  *bufio.Reader
	// echo prints the answer's newline when stdin is not a terminal
	// (piped answers), so the transcript stays readable.
	echo bool
}

func openPluginEnv(cmd *cobra.Command, o *options) (*pluginEnv, error) {
	path := configPath(o.configFile)
	cfg, err := config.Load(path)
	if err != nil {
		// Fail closed: the file may set plugins.requireSigned.
		return nil, fmt.Errorf("load config %s: %w", path, err)
	}
	st, err := newPluginStore(store.Options{
		RequireSigned: cfg.Plugins.RequireSigned,
		Logger:        slog.New(slog.DiscardHandler),
	})
	if err != nil {
		return nil, err
	}
	echo := true
	if f, ok := cmd.InOrStdin().(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		echo = false
	}
	return &pluginEnv{cmd: cmd, cfg: cfg, st: st, out: cmd.OutOrStdout(), in: bufio.NewReader(cmd.InOrStdin()), echo: echo}, nil
}

func (e *pluginEnv) printf(format string, args ...any) { _, _ = fmt.Fprintf(e.out, format, args...) }

// ask reads one answer line.
func (e *pluginEnv) ask(prompt string) string {
	e.printf("%s", prompt)
	line, _ := e.in.ReadString('\n')
	if e.echo {
		e.printf("\n")
	}
	return strings.TrimSpace(line)
}

func (e *pluginEnv) confirm(prompt string) bool {
	a := strings.ToLower(e.ask(prompt + " [y/N] "))
	return a == "y" || a == "yes"
}

// confirmName asks to type the plugin name (stronger confirmation for
// unsigned plugins and changed files, ARCHITECTURE.md §9.5).
func (e *pluginEnv) confirmName(name, what string) bool {
	return e.ask(fmt.Sprintf("Type the plugin name (%s) to %s: ", name, what)) == name
}

// newPluginCmd builds `vigie plugin …` (ARCHITECTURE.md §9.9, docs/plugins.md).
func newPluginCmd(o *options) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "plugin",
		Short: "Install, inspect and manage plugins",
		Long: "Install, inspect and manage Vigie plugins (docs/plugins.md).\n\n" +
			"Plugins live in $XDG_DATA_HOME/vigie/plugins; the versions, hashes and\n" +
			"permissions you consented to are recorded in plugins.lock next to the\n" +
			"config file. Signatures are verified with Sigstore (cosign keyless).",
		Args: cobra.NoArgs,
	}
	cmd.AddCommand(
		newPluginSearchCmd(o), newPluginInstallCmd(o), newPluginSyncCmd(o), newPluginListCmd(o), newPluginInfoCmd(o),
		newPluginEnableCmd(o, true), newPluginEnableCmd(o, false),
		newPluginUpdateCmd(o), newPluginRemoveCmd(o), newPluginGrantCmd(o), newPluginNewCmd(),
	)
	return cmd
}

// ---------------------------------------------------------------------------
// Consent screen

func riskLabel(r protocol.Risk) string {
	return strings.ToUpper(r.String())
}

// writePermissions prints permissions grouped by risk; marked permissions
// get the given suffix.
func writePermissions(w io.Writer, perms, marked []string, mark string) {
	if len(perms) == 0 {
		_, _ = fmt.Fprintln(w, "  (none)")
		return
	}
	width := 0
	for _, p := range perms {
		width = max(width, len(p))
	}
	for _, g := range store.GroupByRisk(perms) {
		_, _ = fmt.Fprintf(w, "  %s\n", riskLabel(g.Risk))
		for _, p := range g.Permissions {
			suffix := ""
			if slices.Contains(marked, p) {
				suffix = "  " + mark
			}
			_, _ = fmt.Fprintf(w, "    %-*s  %s%s\n", width, p, store.Describe(p), suffix)
		}
	}
}

func plural(n int, one string) string {
	if n == 1 {
		return fmt.Sprintf("1 %s", one)
	}
	return fmt.Sprintf("%d %ss", n, one)
}

// contributionSummary is "1 column, 2 actions (1 writes to the cluster)".
func contributionSummary(m *manifest.Manifest) string {
	c := m.Contributes
	var parts []string
	add := func(n int, what string) {
		if n > 0 {
			parts = append(parts, plural(n, what))
		}
	}
	add(len(c.Columns), "column")
	if n := len(c.Actions); n > 0 {
		writes := 0
		for _, a := range c.Actions {
			if a.WritesCluster() {
				writes++
			}
		}
		s := plural(n, "action")
		if writes > 0 {
			s += fmt.Sprintf(" (%d writes to the cluster)", writes)
		}
		parts = append(parts, s)
	}
	add(len(c.DetailTabs), "detail tab")
	add(len(c.Rules), "security rule")
	add(len(c.FindingsProviders), "findings provider")
	add(len(c.ProblemDetectors), "problem detector")
	add(len(c.Commands), "command")
	add(len(c.Views), "view")
	add(len(c.StatusSegments), "status segment")
	if len(parts) == 0 {
		return "nothing"
	}
	return strings.Join(parts, ", ")
}

func writeIdentity(w io.Writer, m *manifest.Manifest, source string) {
	_, _ = fmt.Fprintf(w, "Plugin %s %s\n", m.Name, m.Version)
	if m.Description != "" {
		_, _ = fmt.Fprintf(w, "  %s\n", m.Description)
	}
	for _, kv := range [][2]string{{"Author", m.Author}, {"Homepage", m.Homepage}, {"License", m.License}, {"Source", source}} {
		if kv[1] != "" {
			_, _ = fmt.Fprintf(w, "  %-9s %s\n", kv[0]+":", kv[1])
		}
	}
	ep := m.Runtime.Entrypoint
	if ep == "" && len(m.Runtime.Platforms) > 0 {
		ep = "per platform"
	}
	_, _ = fmt.Fprintf(w, "  %-9s %s (%s)\n", "Runtime:", m.Runtime.Type, ep)
}

const unsignedWarning = `!!! WARNING: UNSIGNED PLUGIN !!!
  Nobody vouches for these files: Vigie cannot tell who built them nor
  whether they were modified. Install it only if you trust its source.
`

func writeSignature(w io.Writer, v store.Verification, dev bool) {
	switch {
	case dev:
		_, _ = fmt.Fprintln(w, "Signature: none (development mode: your local directory, linked)")
	case v.Signed:
		_, _ = fmt.Fprintln(w, "Signature: verified (Sigstore, cosign keyless)")
		_, _ = fmt.Fprintf(w, "  Signed by %s\n", v.Identity)
		_, _ = fmt.Fprintf(w, "  Issuer    %s\n", v.Issuer)
	default:
		_, _ = fmt.Fprint(w, unsignedWarning)
	}
}

const honestyNote = `Note: %s plugins run as separate processes with your user rights. They are
NOT sandboxed: a malicious plugin could read your files, ~/.kube/config
included. Vigie checks what the plugin asks Vigie to do (permissions above,
your RBAC, previews and audit for writes), not what the process does on its
own. Signature and permissions are a matter of trust.
`

const sandboxNote = `Note: wasm plugins run in a sandbox inside Vigie: the permissions above are
all they can do. No other file, no network connection of their own, no
process, no kubeconfig.
`

func writeHonesty(w io.Writer, m *manifest.Manifest) {
	if m.Runtime.Type == manifest.RuntimeWASM {
		_, _ = fmt.Fprint(w, sandboxNote)
		return
	}
	_, _ = fmt.Fprintf(w, honestyNote, m.Runtime.Type)
}

// consentScreen prints the full install screen.
func consentScreen(w io.Writer, m *manifest.Manifest, v store.Verification, source string, dev bool) {
	writeIdentity(w, m, source)
	_, _ = fmt.Fprintln(w)
	writeSignature(w, v, dev)
	_, _ = fmt.Fprintln(w)
	perms := sortedPerms(m.Permissions)
	_, _ = fmt.Fprintf(w, "Permissions (%d):\n", len(perms))
	writePermissions(w, perms, nil, "")
	_, _ = fmt.Fprintln(w)
	_, _ = fmt.Fprintf(w, "Contributes: %s\n\n", contributionSummary(m))
	writeHonesty(w, m)
	_, _ = fmt.Fprintln(w)
}

func sortedPerms(perms []string) []string {
	out := slices.Clone(perms)
	slices.Sort(out)
	return slices.Compact(out)
}

// approval is the non-interactive policy of --yes: only signed plugins,
// and only permissions explicitly allowed with --allow or already granted
// for this exact version in plugins.lock (whose hashes the store checked).
type approval struct {
	yes   bool
	allow []string
}

func (a approval) check(m *manifest.Manifest, v store.Verification, perms []string, pinned []string) error {
	if !v.Signed {
		return errors.New("--yes refuses unsigned plugins: confirm interactively")
	}
	var uncovered []string
	for _, p := range perms {
		if !slices.Contains(a.allow, p) && !slices.Contains(pinned, p) {
			uncovered = append(uncovered, p)
		}
	}
	if len(uncovered) > 0 {
		return fmt.Errorf("--yes: %s %s asks for permissions not covered by --allow: %s", m.Name, m.Version, strings.Join(uncovered, ", "))
	}
	return nil
}

func addApprovalFlags(cmd *cobra.Command, a *approval) {
	cmd.Flags().BoolVarP(&a.yes, "yes", "y", false, "consent without prompting (CI): only for signed plugins whose permissions are all in --allow or already in plugins.lock")
	cmd.Flags().StringSliceVar(&a.allow, "allow", nil, "permissions --yes may accept (repeatable or comma-separated)")
}

// ---------------------------------------------------------------------------
// Subcommands

func newPluginInstallCmd(o *options) *cobra.Command {
	var (
		dev    bool
		signer string
		a      approval
	)
	cmd := &cobra.Command{
		Use:   "install <source>",
		Short: "Install a plugin from a GitHub release, an OCI registry or a directory",
		Long: "Install a plugin. Sources:\n" +
			"  github.com/owner/repo@vX.Y.Z    GitHub release (latest without @tag)\n" +
			"  github.com/owner/repo/name@vX.Y.Z   one plugin of a repository with several\n" +
			"  oci://registry/repo:tag         OCI artifact\n" +
			"  ./dir                           local directory (copied; --dev links it)\n\n" +
			"The signature is verified first (cosign keyless: a release workflow of the\n" +
			"source repository), then the manifest and its permissions are shown for\n" +
			"your consent before anything is written. Unsigned plugins need the plugin\n" +
			"name typed as confirmation, and are refused when plugins.requireSigned is set.",
		Example: "  vigie plugin install github.com/jane/vigie-argo@v1.2.0\n" +
			"  vigie plugin install oci://ghcr.io/jane/vigie-argo:1.2.0\n" +
			"  vigie plugin install ./my-plugin --dev\n" +
			"  vigie plugin install github.com/jane/vigie-argo@v1.2.0 --yes --allow k8s:read:applications.argoproj.io",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			e, err := openPluginEnv(cmd, o)
			if err != nil {
				return err
			}
			if a.yes && dev {
				return errors.New("--yes cannot approve a --dev install (unsigned)")
			}
			src, err := install.ParseSource(args[0])
			if err != nil {
				return err
			}
			if src.Kind != install.KindDir {
				e.printf("Fetching %s…\n", src)
			}
			consent := func(m *manifest.Manifest, v store.Verification) (bool, error) {
				consentScreen(e.out, m, v, src.String(), dev)
				if a.yes {
					var pinned []string
					if l, err := e.st.Lock(); err == nil {
						if le, ok := l.Plugins[m.Name]; ok && le.Version == m.Version && le.ManifestSHA256 != "" {
							pinned = le.Granted
						}
					}
					if err := a.check(m, v, sortedPerms(m.Permissions), pinned); err != nil {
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
			ctx, cancel := context.WithTimeout(cmdContext(cmd), 15*time.Minute)
			defer cancel()
			inst, err := e.st.Install(ctx, store.InstallOptions{Source: args[0], Dev: dev, Signer: signer,
				RequireSigned: e.cfg.Plugins.RequireSigned, Consent: consent})
			if err != nil {
				return err
			}
			e.printf("Installed %s %s in %s\n", inst.Name, inst.Manifest.Version, inst.Dir)
			if inst.Status != store.StatusOK {
				e.printf("Warning: %s\n", inst.Detail)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&dev, "dev", false, "link a local directory by reference (development, hot reload, unsigned)")
	cmd.Flags().StringVar(&signer, "signer", "", "GitHub repository whose release workflow must have signed the plugin (default: derived from the source)")
	addApprovalFlags(cmd, &a)
	return cmd
}

func cmdContext(cmd *cobra.Command) context.Context {
	if ctx := cmd.Context(); ctx != nil {
		return ctx
	}
	return context.Background()
}

func stateLabel(p store.Installed, cfg *config.Config) string {
	var s string
	switch p.Status {
	case store.StatusOK:
		switch {
		case slices.Contains(cfg.Plugins.Disabled, p.Name):
			s = "disabled (config)"
		case p.Lock.Enabled:
			s = "enabled"
		default:
			s = "disabled"
		}
	case store.StatusNeedsGrant:
		s = "needs grant"
	case store.StatusHashMismatch:
		s = "hash mismatch"
	case store.StatusInvalid:
		s = "invalid"
	case store.StatusMissingBinary:
		s = "missing binary"
	}
	if p.Lock.Dev {
		s += " (dev)"
	}
	return s
}

func signedLabel(p store.Installed) string {
	switch {
	case p.Lock.Dev:
		return "dev"
	case p.Lock.Signed:
		return "yes"
	default:
		return "no"
	}
}

func newPluginListCmd(o *options) *cobra.Command {
	return &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List installed plugins with their state",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			e, err := openPluginEnv(cmd, o)
			if err != nil {
				return err
			}
			list, err := e.st.Installed()
			if err != nil {
				return err
			}
			if len(list) == 0 {
				e.printf("No plugins installed. Install one with: vigie plugin install <source>\n")
				return nil
			}
			tw := tabwriter.NewWriter(e.out, 0, 4, 2, ' ', 0)
			_, _ = fmt.Fprintln(tw, "NAME\tVERSION\tSTATE\tSIGNED\tPERMS\tSOURCE")
			var notes []string
			for _, p := range list {
				ver, perms := p.Lock.Version, "-"
				if p.Manifest != nil {
					ver, perms = p.Manifest.Version, fmt.Sprint(len(sortedPerms(p.Manifest.Permissions)))
				}
				if ver == "" {
					ver = "-"
				}
				src := p.Lock.Source
				if src == "" {
					src = "-"
				}
				_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", p.Name, ver, stateLabel(p, e.cfg), signedLabel(p), perms, src)
				if p.Status != store.StatusOK {
					notes = append(notes, fmt.Sprintf("%s: %s", p.Name, p.Detail))
				}
			}
			_ = tw.Flush()
			if len(notes) > 0 {
				e.printf("\n%s\n", strings.Join(notes, "\n"))
			}
			return nil
		},
	}
}

func statusLabel(s store.Status) string {
	switch s {
	case store.StatusOK:
		return "OK"
	case store.StatusNeedsGrant:
		return "needs grant"
	case store.StatusHashMismatch:
		return "hash mismatch (disabled)"
	case store.StatusInvalid:
		return "invalid"
	case store.StatusMissingBinary:
		return "missing binary"
	default:
		return "unknown"
	}
}

func newPluginInfoCmd(o *options) *cobra.Command {
	return &cobra.Command{
		Use:   "info <name>",
		Short: "Show a plugin's manifest, permissions, lock entry and status",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			e, err := openPluginEnv(cmd, o)
			if err != nil {
				return err
			}
			p, err := e.st.Get(args[0])
			if err != nil {
				return err
			}
			w := e.out
			row := func(k, v string) {
				if v != "" {
					_, _ = fmt.Fprintf(w, "%-17s %s\n", k+":", v)
				}
			}
			row("Name", p.Name)
			status := statusLabel(p.Status)
			if p.Status == store.StatusOK {
				status += " — " + stateLabel(p, e.cfg)
			}
			row("Status", status)
			row("Detail", p.Detail)
			if m := p.Manifest; m != nil {
				row("Version", m.Version)
				row("Description", m.Description)
				row("Author", m.Author)
				row("Homepage", m.Homepage)
				row("License", m.License)
				row("Requires Vigie", m.Vigie)
				row("Runtime", fmt.Sprintf("%s, protocol %d", m.Runtime.Type, m.Protocol))
			}
			row("Source", p.Lock.Source)
			switch {
			case p.Lock.Dev:
				row("Signature", "none (development mode)")
			case p.Lock.Signed:
				row("Signature", "signed by "+p.Lock.SignedBy)
			case p.Lock.Source != "":
				row("Signature", "UNSIGNED")
			}
			if !p.Lock.InstalledAt.IsZero() {
				row("Installed", p.Lock.InstalledAt.UTC().Format(time.RFC3339))
			}
			row("Directory", p.Dir)
			row("Entrypoint", p.Entrypoint)
			row("State directory", e.st.StateDir(p.Name))
			row("Manifest SHA-256", p.Lock.ManifestSHA256)
			row("Binary SHA-256", p.Lock.BinarySHA256)
			if m := p.Manifest; m != nil {
				perms := sortedPerms(m.Permissions)
				_, _ = fmt.Fprintf(w, "\nPermissions (%d):\n", len(perms))
				writePermissions(w, perms, p.NewPerms, "(not granted)")
				_, _ = fmt.Fprintf(w, "\nContributions: %s\n", contributionSummary(m))
				writeContributions(w, m)
			}
			return nil
		},
	}
}

// targetsOf lists what an action or a tab applies to: kinds, then rows of
// the plugin's views.
func targetsOf(kinds, views []string) string {
	out := slices.Clone(kinds)
	for _, v := range views {
		out = append(out, "rows of "+v)
	}
	return strings.Join(out, ", ")
}

func writeContributions(w io.Writer, m *manifest.Manifest) {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	c := m.Contributes
	for _, x := range c.Columns {
		_, _ = fmt.Fprintf(tw, "  column\t%s\t%s (%s)\n", x.ID, x.Title, x.Kind)
	}
	for _, x := range c.Actions {
		flags := ""
		if x.Destructive {
			flags = " [destructive]"
		} else if x.Writes {
			flags = " [writes]"
		}
		_, _ = fmt.Fprintf(tw, "  action\t%s\t%s (%s)%s\n", x.ID, x.Title, targetsOf(x.Kinds, x.Views), flags)
	}
	for _, x := range c.DetailTabs {
		_, _ = fmt.Fprintf(tw, "  detail tab\t%s\t%s (%s)\n", x.ID, x.Title, targetsOf(x.Kinds, x.Views))
	}
	for _, x := range c.Rules {
		_, _ = fmt.Fprintf(tw, "  rule\t%s\t%s [%s]\n", x.ID, x.Title, x.Severity)
	}
	for _, x := range c.FindingsProviders {
		_, _ = fmt.Fprintf(tw, "  findings\t%s\t%s\n", x.ID, x.Title)
	}
	for _, x := range c.ProblemDetectors {
		_, _ = fmt.Fprintf(tw, "  problems\t%s\t%s\n", x.ID, x.Title)
	}
	for _, x := range c.Commands {
		_, _ = fmt.Fprintf(tw, "  command\t%s\t%s\n", x.ID, x.Title)
	}
	for _, x := range c.Views {
		_, _ = fmt.Fprintf(tw, "  view\t%s\t%s\n", x.ID, x.Title)
	}
	for _, x := range c.StatusSegments {
		_, _ = fmt.Fprintf(tw, "  status\t%s\t%s\n", x.ID, x.Title)
	}
	_ = tw.Flush()
}

func newPluginEnableCmd(o *options, enable bool) *cobra.Command {
	use, short, done := "enable <name>", "Enable a plugin", "Enabled"
	if !enable {
		use, short, done = "disable <name>", "Disable a plugin (kept installed)", "Disabled"
	}
	return &cobra.Command{
		Use:   use,
		Short: short,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			e, err := openPluginEnv(cmd, o)
			if err != nil {
				return err
			}
			if err := e.st.SetEnabled(args[0], enable); err != nil {
				return err
			}
			e.printf("%s %s.\n", done, args[0])
			if enable {
				if p, err := e.st.Get(args[0]); err == nil && p.Status != store.StatusOK {
					e.printf("Note: %s is not loaded until this is fixed: %s\n", p.Name, p.Detail)
				}
				if slices.Contains(e.cfg.Plugins.Disabled, args[0]) {
					e.printf("Note: %s is listed in plugins.disabled in the config file, which wins.\n", args[0])
				}
			}
			return nil
		},
	}
}

func newPluginUpdateCmd(o *options) *cobra.Command {
	var (
		all bool
		ver string
		a   approval
	)
	cmd := &cobra.Command{
		Use:   "update [<name>]",
		Short: "Update a plugin (or --all) to its latest release",
		Long: "Update a plugin to its latest release (or --version). The update must be\n" +
			"signed by the same repository when the installed version is signed. When\n" +
			"the new version asks for more permissions, only the new ones are shown\n" +
			"and your consent is asked again.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if all == (len(args) == 1) {
				return errors.New("give a plugin name or --all")
			}
			if all && ver != "" {
				return errors.New("--version needs a plugin name")
			}
			e, err := openPluginEnv(cmd, o)
			if err != nil {
				return err
			}
			var names []string
			if all {
				l, err := e.st.Lock()
				if err != nil {
					return err
				}
				for n, le := range l.Plugins {
					if !le.Dev {
						names = append(names, n)
					}
				}
				slices.Sort(names)
				if len(names) == 0 {
					e.printf("Nothing to update.\n")
					return nil
				}
			} else {
				names = args
			}
			var failed []string
			for _, name := range names {
				if err := e.update(cmd, name, ver, a); err != nil {
					if !all {
						return err
					}
					e.printf("%s: %v\n", name, err)
					failed = append(failed, name)
				}
			}
			if len(failed) > 0 {
				return fmt.Errorf("update failed for %s", strings.Join(failed, ", "))
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&all, "all", false, "update every installed plugin (development links excepted)")
	cmd.Flags().StringVar(&ver, "version", "", "install this version instead of the latest")
	addApprovalFlags(cmd, &a)
	return cmd
}

func (e *pluginEnv) update(cmd *cobra.Command, name, ver string, a approval) error {
	before, err := e.st.Get(name)
	if err != nil {
		return err
	}
	consent := func(m *manifest.Manifest, v store.Verification) (bool, error) {
		newPerms := slices.DeleteFunc(sortedPerms(m.Permissions), func(p string) bool { return slices.Contains(before.Lock.Granted, p) })
		e.printf("%s %s (installed: %s) asks for NEW permissions:\n", m.Name, m.Version, before.Lock.Version)
		writePermissions(e.out, newPerms, nil, "")
		e.printf("\n")
		writeSignature(e.out, v, false)
		e.printf("\n")
		writeHonesty(e.out, m)
		e.printf("\n")
		if a.yes {
			if err := a.check(m, v, newPerms, nil); err != nil {
				return false, err
			}
			e.printf("Approved non-interactively (--yes).\n")
			return true, nil
		}
		if !v.Signed {
			return e.confirmName(m.Name, "accept the new permissions of an unsigned update"), nil
		}
		return e.confirm("Accept the new permissions and update?"), nil
	}
	ctx, cancel := context.WithTimeout(cmdContext(cmd), 15*time.Minute)
	defer cancel()
	after, err := e.st.Update(ctx, name, ver, consent)
	if err != nil {
		return err
	}
	if after.Lock.Version == before.Lock.Version && after.Lock.ManifestSHA256 == before.Lock.ManifestSHA256 {
		e.printf("%s is up to date (%s).\n", name, after.Lock.Version)
		return nil
	}
	e.printf("Updated %s: %s → %s\n", name, before.Lock.Version, after.Lock.Version)
	return nil
}

func newPluginRemoveCmd(o *options) *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:     "remove <name>",
		Aliases: []string{"uninstall", "rm"},
		Short:   "Uninstall a plugin: files, stored data and plugins.lock entry",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			e, err := openPluginEnv(cmd, o)
			if err != nil {
				return err
			}
			p, err := e.st.Get(args[0])
			if err != nil {
				return err
			}
			what := "its files, its stored data and its plugins.lock entry"
			if p.Lock.Dev {
				what = "its stored data and its plugins.lock entry (your directory is kept)"
			}
			if !yes && !e.confirm(fmt.Sprintf("Remove %s: %s?", p.Name, what)) {
				return errors.New("cancelled")
			}
			if err := e.st.Remove(p.Name); err != nil {
				return err
			}
			e.printf("Removed %s.\n", p.Name)
			return nil
		},
	}
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "do not ask for confirmation")
	return cmd
}

func newPluginGrantCmd(o *options) *cobra.Command {
	return &cobra.Command{
		Use:   "grant <name>",
		Short: "Consent again to a plugin's permissions and files (new permissions, changed hashes)",
		Long: "Record your consent to the plugin's current manifest permissions and\n" +
			"files. Needed when a plugin was never granted, asks for new permissions,\n" +
			"or when its files changed without an update (hash mismatch: it stays\n" +
			"disabled until granted; reinstall it if you did not change it yourself).",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			e, err := openPluginEnv(cmd, o)
			if err != nil {
				return err
			}
			p, err := e.st.Get(args[0])
			if err != nil {
				return err
			}
			if p.Status == store.StatusInvalid || p.Status == store.StatusMissingBinary {
				return fmt.Errorf("cannot grant %s: %s", p.Name, p.Detail)
			}
			m := p.Manifest
			v := store.Verification{Signed: p.Lock.Signed, Identity: p.Lock.SignedBy}
			if p.Status == store.StatusHashMismatch {
				e.printf("!!! FILES CHANGED SINCE YOU GRANTED %s !!!\n  %s\n  Granting accepts the files as they are now; the signature recorded at\n  install no longer applies to them.\n\n", p.Name, p.Detail)
				v = store.Verification{}
			}
			writeIdentity(e.out, m, p.Lock.Source)
			e.printf("\n")
			perms := sortedPerms(m.Permissions)
			e.printf("Permissions (%d):\n", len(perms))
			writePermissions(e.out, perms, p.NewPerms, "(new)")
			e.printf("\n")
			writeHonesty(e.out, m)
			e.printf("\n")
			var ok bool
			if p.Status == store.StatusHashMismatch || (!v.Signed && !p.Lock.Dev) {
				ok = e.confirmName(p.Name, "grant it")
			} else {
				ok = e.confirm(fmt.Sprintf("Grant these permissions to %s?", p.Name))
			}
			if !ok {
				return errors.New("cancelled: nothing granted")
			}
			if err := e.st.Grant(p.Name); err != nil {
				return err
			}
			e.printf("Granted %s.\n", p.Name)
			return nil
		},
	}
}

func newPluginNewCmd() *cobra.Command {
	var (
		dir, module, replace, rt string
	)
	cmd := &cobra.Command{
		Use:   "new <name>",
		Short: "Create a plugin project (manifest, Go SDK code, tests, signed release CI)",
		Example: "  vigie plugin new argo-helper --module github.com/jane/vigie-argo-helper\n" +
			"  cd argo-helper && go mod tidy && make test && make dev",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			out := cmd.OutOrStdout()
			sdk := ""
			if v, err := manifest.ParseVersion(version.Version); err == nil && len(v.Pre) == 0 {
				sdk = scaffold.SDKVersion
			}
			if dir == "" {
				dir = args[0]
			}
			files, err := scaffold.Generate(scaffold.Options{Name: args[0], Dir: dir, Module: module, SDKVersion: sdk, Replace: replace, Runtime: rt})
			if err != nil {
				return err
			}
			_, _ = fmt.Fprintf(out, "Created %s in %s:\n", args[0], dir)
			for _, f := range files {
				_, _ = fmt.Fprintf(out, "  %s\n", f)
			}
			_, _ = fmt.Fprintf(out, "\nNext:\n  cd %s\n", dir)
			if sdk == "" && replace == "" {
				_, _ = fmt.Fprintln(out, "  go get github.com/theo-mrn/vigie/pkg/sdk@latest")
			}
			_, _ = fmt.Fprintln(out, "  go mod tidy\n  make test\n  make dev     # vigie plugin install . --dev\nSee docs/plugins.md to publish a signed release.")
			return nil
		},
	}
	cmd.Flags().StringVar(&dir, "dir", "", "output directory (default: ./<name>)")
	cmd.Flags().StringVar(&module, "module", "", "Go module path (default: github.com/your-org/vigie-<name>)")
	cmd.Flags().StringVar(&rt, "runtime", manifest.RuntimeRPC, "rpc: a native process; wasm: a sandboxed module, one file for every platform")
	cmd.Flags().StringVar(&replace, "sdk-replace", "", "use a local Vigie checkout for the SDK (replace directive)")
	return cmd
}
