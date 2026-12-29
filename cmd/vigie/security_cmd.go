package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/theo-mrn/vigie/internal/core/config"
	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/security"
	"github.com/theo-mrn/vigie/internal/core/security/report"
	"github.com/theo-mrn/vigie/internal/logging"
	"github.com/theo-mrn/vigie/internal/version"
)

// errSecurityFailed makes `vigie security --fail-on` exit with status 1
// without printing an error (the formatted report already explains why).
var errSecurityFailed = errors.New("security findings exceed threshold")

type securityFlags struct {
	files             []string
	format            string
	failOn            string
	ignoreRules       []string
	excludeNamespaces []string
	baseline          string
	writeBaseline     string
	timeout           time.Duration
}

func newSecurityCmd(o *options) *cobra.Command {
	var sf securityFlags
	cmd := &cobra.Command{
		Use:   "security",
		Short: "Audit security posture, RBAC risks, attack paths and policies",
		Long: `Audit Kubernetes security findings for the namespace (-n), the whole cluster
(-A), or local manifests (-f ./k8s/ or -f - for stdin, completely offline).

Aggregates built-in posture rules (including admission controls VIG-ADM-*),
custom CEL rules, RBAC dangerous permissions (VIG-RBAC-*), multi-hop RBAC
attack paths (VIG-PATH-*), Kyverno/Gatekeeper policy reports, and Trivy scans.

With --fail-on, exits with status 1 when a finding at or above that severity
remains after --ignore-rule, --exclude-namespace and --baseline filtering.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runSecurity(cmd.Context(), cmd.InOrStdin(), cmd.OutOrStdout(), *o, sf)
		},
		SilenceUsage: true,
	}
	f := cmd.Flags()
	f.StringArrayVarP(&sf.files, "file", "f", nil, "local YAML/JSON manifest file, directory, or - for stdin (repeatable)")
	f.StringVar(&sf.format, "format", "table", "output format: table, json, sarif or markdown")
	f.StringVar(&sf.failOn, "fail-on", "never", "exit with status 1 on: critical, high, medium, low, info or never")
	f.StringSliceVar(&sf.ignoreRules, "ignore-rule", nil, "rule ID to ignore (repeatable or comma-separated)")
	f.StringSliceVar(&sf.excludeNamespaces, "exclude-namespace", nil, "namespace to exclude (repeatable or comma-separated)")
	f.StringVar(&sf.baseline, "baseline", "", "baseline JSON file of accepted findings to suppress")
	f.StringVar(&sf.writeBaseline, "write-baseline", "", "write current filtered findings to a baseline JSON file")
	f.DurationVar(&sf.timeout, "timeout", 45*time.Second, "how long to wait for cluster lists to sync (live mode)")
	return cmd
}

func normalizeSecurityFormat(s string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "table":
		return "table", nil
	case "json":
		return "json", nil
	case "sarif":
		return "sarif", nil
	case "markdown", "md":
		return "markdown", nil
	default:
		return "", fmt.Errorf("--format: want table, json, sarif or markdown, got %q", s)
	}
}

func runSecurity(ctx context.Context, in io.Reader, out io.Writer, o options, sf securityFlags) error {
	format, err := normalizeSecurityFormat(sf.format)
	if err != nil {
		return err
	}
	minSev, failOn, err := report.ParseFailOn(sf.failOn)
	if err != nil {
		return err
	}
	if o.allNamespaces && o.namespace != "" {
		return errors.New("--namespace and --all-namespaces are mutually exclusive")
	}

	if len(sf.files) > 0 {
		return runSecurityLocal(in, out, o, sf, format, minSev, failOn)
	}

	level, err := logging.ParseLevel(o.logLevel)
	if err != nil {
		return err
	}
	closer, err := logging.Setup(logging.Options{Path: o.logFile, Level: level})
	if err != nil {
		return err
	}
	defer func() { _ = closer.Close() }()

	if ctx == nil {
		ctx = context.Background()
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	a, err := buildApp(ctx, o)
	if err != nil {
		return err
	}
	defer a.Close()

	ns := o.namespace
	switch {
	case o.allNamespaces:
		ns = engine.AllNamespaces
	case ns == "":
		ns = "default"
		if s, err := a.engine.Session(); err == nil && s.Namespace != "" {
			ns = s.Namespace
		}
	}
	return runSecurityWithEngine(ctx, out, a.engine, ns, sf, format, minSev, failOn)
}

func runSecurityLocal(in io.Reader, out io.Writer, o options, sf securityFlags, format string, minSev security.Severity, failOn bool) error {
	if o.configFile != "" {
		if _, err := os.Stat(o.configFile); err != nil {
			return fmt.Errorf("load config %s: %w", o.configFile, err)
		}
	}
	cfgPath := configPath(o.configFile)
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return fmt.Errorf("load config %s: %w", cfgPath, err)
	}
	objs, err := report.LoadManifests(sf.files, in)
	if err != nil {
		return err
	}
	res, err := report.EvaluateLocal(objs, report.LocalOptions{
		AllowedRegistries: cfg.Security.AllowedRegistries,
		ExcludeNamespaces: mergeUnique(cfg.Security.ExcludeNamespaces, sf.excludeNamespaces),
		DisabledRules:     mergeUnique(cfg.Security.DisabledRules, sf.ignoreRules),
		CustomRules:       convertCustomRules(cfg.Security.CustomRules),
		RuleFiles:         cfg.Security.RuleFiles,
	})
	if err != nil {
		return err
	}
	return emitSecurityReport(out, res.Findings, report.ReportMeta{
		Scope:       strings.Join(sf.files, ", "),
		ToolVersion: version.Get().Version,
		Complete:    true,
		Now:         time.Now(),
		Locations:   res.Locations,
	}, sf, format, minSev, failOn)
}

func runSecurityWithEngine(ctx context.Context, out io.Writer, eng engine.Engine, ns string, sf securityFlags, format string, minSev security.Severity, failOn bool) error {
	rep := waitSecurity(ctx, eng, ns, sf.timeout)
	findings := report.FilterFindings(rep.Findings, sf.ignoreRules, sf.excludeNamespaces)
	scope := "namespace " + ns
	if ns == engine.AllNamespaces {
		scope = "the cluster"
	}
	return emitSecurityReport(out, findings, report.ReportMeta{
		Scope:       scope,
		ToolVersion: version.Get().Version,
		Complete:    rep.Synced,
		Now:         time.Now(),
	}, sf, format, minSev, failOn)
}

func waitSecurity(ctx context.Context, eng engine.Engine, ns string, timeout time.Duration) engine.SecurityReport {
	eng.SetNamespace(ns)
	deadline := time.Now().Add(timeout)
	for {
		rep := eng.SecurityOverview(ns)
		if rep.Synced || time.Now().After(deadline) {
			return rep
		}
		select {
		case <-ctx.Done():
			return rep
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func emitSecurityReport(out io.Writer, findings []security.Finding, meta report.ReportMeta, sf securityFlags, format string, minSev security.Severity, failOn bool) error {
	if sf.writeBaseline != "" {
		if err := report.SaveBaseline(sf.writeBaseline, findings); err != nil {
			return err
		}
	}
	if sf.baseline != "" {
		b, err := report.LoadBaseline(sf.baseline)
		if err != nil {
			return err
		}
		findings, meta.Suppressed = report.FilterBaseline(findings, b)
	}

	var err error
	switch format {
	case "table":
		_, err = io.WriteString(out, report.FormatTable(findings, meta))
	case "json":
		var data []byte
		data, err = report.FormatJSON(findings, meta)
		if err == nil {
			_, err = fmt.Fprintf(out, "%s\n", data)
		}
	case "sarif":
		var data []byte
		data, err = report.FormatSARIF(findings, meta.Locations, meta.ToolVersion)
		if err == nil {
			_, err = fmt.Fprintf(out, "%s\n", data)
		}
	case "markdown":
		_, err = io.WriteString(out, report.FormatMarkdown(findings, meta))
	}
	if err != nil {
		return err
	}
	if failOn && report.MeetsThreshold(findings, minSev) {
		return errSecurityFailed
	}
	return nil
}

func mergeUnique(a, b []string) []string {
	out := make([]string, 0, len(a)+len(b))
	for _, s := range a {
		if s = strings.TrimSpace(s); s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	for _, s := range b {
		if s = strings.TrimSpace(s); s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}
