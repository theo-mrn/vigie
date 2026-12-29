package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/theo-mrn/vigie/internal/core/engine"
	"github.com/theo-mrn/vigie/internal/core/problems"
	"github.com/theo-mrn/vigie/internal/core/render"
	"github.com/theo-mrn/vigie/internal/logging"
)

// errProblemsFound makes `vigie problems --fail-on` exit with status 1
// without printing an error (the table already says what is wrong).
var errProblemsFound = errors.New("problems found")

type problemsFlags struct {
	asJSON  bool
	timeout time.Duration
	failOn  string
}

func newProblemsCmd(o *options) *cobra.Command {
	var pf problemsFlags
	cmd := &cobra.Command{
		Use:   "problems",
		Short: "List what is failing: pods, workloads, jobs, nodes, volumes, warning events",
		Long: `List what is failing in the namespace (-n), or the whole cluster (-A):
crashing or stuck pods, unavailable workloads, failed jobs, unhealthy nodes,
stuck volume claims, recent warning events, and unhealthy Argo CD
applications, cert-manager certificates, Flux and CloudNativePG resources.

The same report as the Problems view of the UI. Read-only. With --fail-on,
the exit status is 1 when a problem of that severity is found (scripts, CI).`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runProblems(cmd.Context(), cmd.OutOrStdout(), *o, pf)
		},
		SilenceUsage: true,
	}
	f := cmd.Flags()
	f.BoolVar(&pf.asJSON, "json", false, "print as JSON")
	f.DurationVar(&pf.timeout, "timeout", 30*time.Second, "how long to wait for the cluster lists to load")
	f.StringVar(&pf.failOn, "fail-on", "never", "exit with status 1 on: critical, warning (any problem) or never")
	return cmd
}

func runProblems(ctx context.Context, out io.Writer, o options, pf problemsFlags) error {
	var minSev problems.Severity
	switch pf.failOn {
	case "never":
	case "critical":
		minSev = problems.Critical
	case "warning":
		minSev = problems.Warning
	default:
		return fmt.Errorf("--fail-on: want critical, warning or never, got %q", pf.failOn)
	}
	if o.allNamespaces && o.namespace != "" {
		return errors.New("--namespace and --all-namespaces are mutually exclusive")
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
	eng := a.engine

	ns := o.namespace
	switch {
	case o.allNamespaces:
		ns = engine.AllNamespaces
	case ns == "":
		ns = "default"
		if s, err := eng.Session(); err == nil && s.Namespace != "" {
			ns = s.Namespace
		}
	}

	rep := waitProblems(ctx, eng, ns, pf.timeout)
	if pf.asJSON {
		err = printProblemsJSON(out, eng, rep)
	} else {
		err = printProblems(out, eng, rep)
	}
	if err != nil {
		return err
	}
	if minSev != 0 {
		for _, p := range rep.Problems {
			if p.Severity >= minSev {
				return errProblemsFound
			}
		}
	}
	return nil
}

// waitProblems polls the report until every list is loaded (the informers
// start on the first call), or the timeout.
func waitProblems(ctx context.Context, eng engine.Engine, ns string, timeout time.Duration) engine.ProblemReport {
	eng.SetNamespace(ns)
	deadline := time.Now().Add(timeout)
	for {
		rep := eng.Problems(ns)
		if rep.Synced || time.Now().After(deadline) {
			return rep
		}
		select {
		case <-ctx.Done():
			return rep
		case <-time.After(time.Second):
		}
	}
}

func printProblems(out io.Writer, eng engine.Engine, rep engine.ProblemReport) error {
	scope := "namespace " + rep.Namespace
	if rep.Namespace == engine.AllNamespaces {
		scope = "the cluster"
	}
	var b strings.Builder
	if len(rep.Problems) == 0 {
		b.WriteString("✓ Nothing failing in " + scope + "\n")
	} else {
		now := time.Now()
		tw := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "SEVERITY\tNAMESPACE\tKIND\tNAME\tSTATUS\tSINCE\tREASON")
		for _, p := range rep.Problems {
			since := "-"
			if !p.Since.IsZero() {
				since = render.FormatAge(p.Since, now)
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", strings.ToUpper(p.Severity.String()),
				dash(p.Ref.Namespace), kindName(eng, p.Ref.Kind), p.Ref.Name, p.Status, since, dash(p.Message))
		}
		_ = tw.Flush()
		fmt.Fprintf(&b, "\n%d critical, %d warning(s) in %s\n", rep.Summary.Critical, rep.Summary.Warning, scope)
	}
	if !rep.Synced {
		b.WriteString("note: some lists were still loading: the report may be incomplete\n")
	}
	if len(rep.Unreadable) > 0 {
		b.WriteString("note: not allowed to list " + strings.Join(rep.Unreadable, ", ") + ": problems there are unknown\n")
	}
	_, err := io.WriteString(out, b.String())
	return err
}

type problemJSON struct {
	Severity  string    `json:"severity"`
	Kind      string    `json:"kind"`
	Namespace string    `json:"namespace,omitempty"`
	Name      string    `json:"name"`
	Status    string    `json:"status"`
	Message   string    `json:"message,omitempty"`
	Since     time.Time `json:"since,omitzero"`
	Owner     string    `json:"owner,omitempty"`
	Restarts  int32     `json:"restarts,omitempty"`
}

func printProblemsJSON(out io.Writer, eng engine.Engine, rep engine.ProblemReport) error {
	doc := struct {
		Namespace  string        `json:"namespace"`
		Complete   bool          `json:"complete"`
		Unreadable []string      `json:"unreadable,omitempty"`
		Critical   int           `json:"critical"`
		Warning    int           `json:"warning"`
		Problems   []problemJSON `json:"problems"`
	}{
		Namespace: rep.Namespace, Complete: rep.Synced, Unreadable: rep.Unreadable,
		Critical: rep.Summary.Critical, Warning: rep.Summary.Warning, Problems: []problemJSON{},
	}
	for _, p := range rep.Problems {
		pj := problemJSON{
			Severity: p.Severity.String(), Kind: kindName(eng, p.Ref.Kind), Namespace: p.Ref.Namespace,
			Name: p.Ref.Name, Status: p.Status, Message: p.Message, Since: p.Since, Restarts: p.Restarts,
		}
		if p.Owner != nil {
			pj.Owner = kindName(eng, p.Owner.Kind) + "/" + p.Owner.Name
		}
		doc.Problems = append(doc.Problems, pj)
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(doc)
}

// kindName is the lower-case singular kind ("pod", "deployment"), as
// kubectl accepts it.
func kindName(eng engine.Engine, id string) string {
	if k, ok := eng.LookupKind(id); ok {
		if k.Singular != "" {
			return k.Singular
		}
		if k.GVK.Kind != "" {
			return strings.ToLower(k.GVK.Kind)
		}
	}
	return id
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
