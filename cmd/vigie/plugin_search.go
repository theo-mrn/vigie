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
)

// pluginCatalog finds plugins (install.Fetcher; tests replace it).
type pluginCatalog interface {
	SearchGitHub(ctx context.Context, query string, limit int) ([]install.Listing, int, error)
	LoadIndex(ctx context.Context, location string) ([]install.Listing, error)
	Inspect(ctx context.Context, ls []install.Listing)
}

var newPluginCatalog = func() pluginCatalog { return install.NewFetcher(install.Options{}) }

func newPluginSearchCmd(o *options) *cobra.Command {
	var (
		index  string
		github bool
		limit  int
	)
	cmd := &cobra.Command{
		Use:   "search [<words>…]",
		Short: "Find plugins, with the signature state of their latest release",
		Long: "Find plugins in your team's index (plugins.index in config.yaml, or --index),\n" +
			"or else among the public GitHub repositories with the topic \"" + install.Topic + "\".\n\n" +
			"The signature of each release is really verified, as at install. \"yes\" means\n" +
			"it was built by a workflow of that repository; it does not mean that the\n" +
			"plugin is safe, and anyone can use the topic. Set GITHUB_TOKEN if you hit\n" +
			"GitHub's rate limit.",
		Example: "  vigie plugin search argo\n  vigie plugin search --index https://example.com/vigie/index.yaml",
		RunE: func(cmd *cobra.Command, args []string) error {
			if github && index != "" {
				return errors.New("--github and --index exclude each other")
			}
			if limit < 1 || limit > install.MaxSearchResults {
				return fmt.Errorf("--limit must be between 1 and %d", install.MaxSearchResults)
			}
			e, err := openPluginEnv(cmd, o)
			if err != nil {
				return err
			}
			if index == "" && !github {
				index = e.cfg.Plugins.Index
			}
			ctx, cancel := context.WithTimeout(cmdContext(cmd), 2*time.Minute)
			defer cancel()
			return e.search(ctx, newPluginCatalog(), index, args, limit)
		},
	}
	cmd.Flags().StringVar(&index, "index", "", "team index to search: an https:// URL or a file (default: plugins.index)")
	cmd.Flags().BoolVar(&github, "github", false, "search GitHub even when plugins.index is set")
	cmd.Flags().IntVar(&limit, "limit", 10, "maximum number of results")
	return cmd
}

func (e *pluginEnv) search(ctx context.Context, c pluginCatalog, index string, words []string, limit int) error {
	var (
		found []install.Listing
		total int
		err   error
	)
	where := "on GitHub (topic " + install.Topic + ")"
	if index != "" {
		where = "in " + index
		found, err = c.LoadIndex(ctx, index)
		found = slices.DeleteFunc(found, func(l install.Listing) bool { return !matchesWords(l, words) })
		total = len(found)
		found = found[:min(limit, len(found))]
	} else {
		found, total, err = c.SearchGitHub(ctx, strings.Join(words, " "), limit)
	}
	if err != nil {
		return err
	}
	if len(found) == 0 {
		e.printf("No plugin found %s.\n", where)
		return nil
	}
	c.Inspect(ctx, found)
	tw := tabwriter.NewWriter(e.out, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "SOURCE\tSIGNED\tSTARS\tDESCRIPTION")
	var notes []string
	for _, l := range found {
		stars := "-"
		if index == "" {
			stars = fmt.Sprint(l.Stars)
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", l.Source, searchSigned(l.Signature), stars, l.Description)
		if l.Detail != "" {
			notes = append(notes, fmt.Sprintf("%s: %s", l.Source, l.Detail))
		}
	}
	_ = tw.Flush()
	if len(notes) > 0 {
		e.printf("\n%s\n", strings.Join(notes, "\n"))
	}
	if total > len(found) {
		e.printf("\n%d of %d plugins found %s: add words or raise --limit.\n", len(found), total, where)
	}
	e.printf("\nInstall one with: vigie plugin install <source>\n")
	return nil
}

func matchesWords(l install.Listing, words []string) bool {
	text := strings.ToLower(l.Source.String() + " " + l.Description)
	for _, w := range words {
		if !strings.Contains(text, strings.ToLower(w)) {
			return false
		}
	}
	return true
}

func searchSigned(s install.SignatureState) string {
	switch s {
	case install.SignatureValid:
		return "yes"
	case install.SignatureNone:
		return "no"
	case install.SignatureInvalid:
		return "INVALID"
	default:
		return "?"
	}
}
