package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/theo-mrn/vigie/internal/core/engine/enginetest"
	"github.com/theo-mrn/vigie/internal/logging"
	"github.com/theo-mrn/vigie/internal/tui"
	"github.com/theo-mrn/vigie/internal/version"
)

// options holds the kubectl-compatible global flags.
type options struct {
	kubeconfig        string
	context           string
	namespace         string
	allNamespaces     bool
	readonly          bool
	impersonateUser   string
	impersonateGroups []string
	logFile           string
	logLevel          string
	pprof             string
	noIcons           bool
	demo              bool
	configFile        string
	// startOffline starts the TUI without a session when the initial
	// context cannot be reached (set by the root command, not a flag).
	startOffline bool
}

func newRootCmd() *cobra.Command {
	var o options
	cmd := &cobra.Command{
		Use:           "vigie",
		Short:         "A fast, security-first Kubernetes terminal client",
		Long:          "Vigie is a Kubernetes terminal client: k9s speed, a modern UX (command palette, panels, mouse, themes) and built-in DevSecOps checks.",
		SilenceUsage:  true,
		SilenceErrors: true,
		// "vigie ." is "vigie", for the habit of "code ." and "nvim .".
		Args: func(cmd *cobra.Command, args []string) error {
			for _, a := range args {
				if a != "." {
					return fmt.Errorf("unknown command %q for %q", a, cmd.CommandPath())
				}
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			return run(cmd, o)
		},
	}
	f := cmd.PersistentFlags()
	f.StringVar(&o.kubeconfig, "kubeconfig", "", "path to the kubeconfig file (default: $KUBECONFIG or ~/.kube/config, plus the kubeconfigs found in ~/.kube)")
	f.StringVar(&o.context, "context", "", "kubeconfig context to use")
	f.StringVarP(&o.namespace, "namespace", "n", "", "namespace to open")
	f.BoolVarP(&o.allNamespaces, "all-namespaces", "A", false, "start on all namespaces")
	f.BoolVar(&o.readonly, "readonly", false, "disable every write action")
	f.StringVar(&o.impersonateUser, "as", "", "impersonate this user or ServiceAccount (supports ns/sa or sa:ns/sa; forces --readonly)")
	f.StringSliceVar(&o.impersonateGroups, "as-group", nil, "impersonate this group (repeatable or comma-separated; forces --readonly)")
	f.StringVar(&o.logFile, "log-file", "", "internal log file (default: $XDG_STATE_HOME/vigie/vigie.log)")
	f.StringVar(&o.logLevel, "log-level", "info", "internal log level: debug, info, warn, error")
	f.StringVar(&o.pprof, "pprof", "", "serve pprof on this address (e.g. :6060)")
	f.BoolVar(&o.noIcons, "no-icons", false, "use ASCII symbols instead of Nerd Font icons")
	f.StringVar(&o.configFile, "config", "", "config file (default: ~/.config/vigie/config.yaml if present, else $XDG_CONFIG_HOME/vigie/config.yaml)")
	f.BoolVar(&o.demo, "demo", false, "run the UI on a fake in-memory cluster")
	_ = f.MarkHidden("demo")

	cmd.AddCommand(newVersionCmd())
	cmd.AddCommand(newConfigCmd(&o))
	cmd.AddCommand(newPluginCmd(&o))
	cmd.AddCommand(newProblemsCmd(&o))
	cmd.AddCommand(newSecurityCmd(&o))
	return cmd
}

func newVersionCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "version",
		Short: "Print version information",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			info := version.Get()
			if asJSON {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(info)
			}
			_, err := fmt.Fprintln(cmd.OutOrStdout(), info)
			return err
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print as JSON")
	return cmd
}

func run(cmd *cobra.Command, o options) error {
	level, err := logging.ParseLevel(o.logLevel)
	if err != nil {
		return err
	}
	closer, err := logging.Setup(logging.Options{Path: o.logFile, Level: level})
	if err != nil {
		return err
	}
	defer func() { _ = closer.Close() }()

	if o.allNamespaces && o.namespace != "" {
		return errors.New("--namespace and --all-namespaces are mutually exclusive")
	}
	if o.demo {
		return runDemo(cmd.Context(), o)
	}
	return runTUI(cmd.Context(), o, logPath(o))
}

func logPath(o options) string {
	if o.logFile != "" {
		return o.logFile
	}
	return logging.DefaultPath()
}

// runTUI connects to the cluster, then hands the terminal to the UI.
func runTUI(ctx context.Context, o options, logFile string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	if o.pprof != "" {
		startPprof(o.pprof)
	}

	// Connect before the UI takes the screen: auth plugins may prompt. An
	// unreachable cluster does not stop the UI: it opens on the context
	// picker, to switch to another cluster.
	o.startOffline = true
	a, err := buildApp(ctx, o)
	if err != nil {
		return err
	}
	defer a.Close()
	a.watchConfig(ctx, nil)

	cfg := a.cfg.Get()
	icons := cfg.UI.Icons
	if o.noIcons {
		icons = "ascii"
	}

	restore, err := redirectStderr(logFile)
	if err != nil {
		slog.Warn("stderr not redirected", "err", err)
	} else {
		defer restore()
	}
	return tui.Run(ctx, a.engine, tui.Options{
		Namespace:       o.namespace,
		AllNamespaces:   o.allNamespaces,
		Theme:           cfg.UI.Theme,
		Icons:           icons,
		Keys:            cfg.Keys,
		Aliases:         cfg.Aliases,
		PinnedContexts:  cfg.UI.PinnedContexts,
		Wide:            cfg.UI.Wide,
		Version:         version.Get().Version,
		RefreshInterval: cfg.UI.Refresh(),
		Audit:           a.audit,
	})
}

// runDemo runs the UI on the in-memory fake engine (hidden --demo flag).
func runDemo(ctx context.Context, o options) error {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	opts := []enginetest.Option{enginetest.WithNow(time.Now()), enginetest.WithDescribeDelay(300 * time.Millisecond), enginetest.WithPlugins(800 * time.Millisecond)}
	if o.readonly {
		opts = append(opts, enginetest.WithReadOnly())
	}
	eng := enginetest.New(opts...)
	eng.StartChurn(ctx, 2*time.Second, 1)
	icons := "auto"
	if o.noIcons {
		icons = "ascii"
	}
	return tui.Run(ctx, eng, tui.Options{
		Namespace: o.namespace, AllNamespaces: o.allNamespaces, Icons: icons,
		Version: version.Get().Version, StateDir: "-", // fake clusters stay out of the user's state
	})
}
