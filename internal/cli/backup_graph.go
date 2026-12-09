// backup_graph.go — CLI surface for the backup-chain graph (tree / markdown / dot views).
package cli

import (
	stdjson "encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"

	"github.com/cybertec-postgresql/pg_hardstorage/internal/chain"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/output"
)

// newBackupGraphCmd implements `pg_hardstorage backup graph
// <deployment>` — the chain-topology + dedup-analysis report.
//
// Operationally answers:
//
//   - "What's the topology of my backup chains?"
//     → JSON / DOT / ASCII tree output
//
//   - "Which incrementals actually contribute new bytes vs
//     piggy-back on the parent's chunks?"
//     → per-node ChainMetrics (TotalChunks, UniqueChunks,
//     SharedWithAncestors, DedupRatioVsChain)
//
//   - "Are any chains orphaned, broken, or crossing timeline
//     boundaries?"
//     → Issues list with severity + suggestion
//
// Different from:
//   - `backup compare a b`  — diff between two specific manifests
//   - `repo audit`           — fleet-level snapshot of FACTS
//   - `recovery readiness`   — recovery posture
//   - `backup graph`         — chain topology + dedup contribution
//
// Read-only by construction; safe at any cadence.
func newBackupGraphCmd() *cobra.Command {
	var (
		repoURL           string
		format            string
		layout            string
		includeTombstoned bool
		skipAnalysis      bool
	)
	c := &cobra.Command{
		Use:   "graph <deployment>",
		Short: "Backup-chain topology + per-node dedup analysis",
		Long: `Walks every visible manifest for the deployment, links them by
parent_backup_id into a chain forest, and (by default) computes
per-node chunk-overlap metrics: how many chunks this backup
contributes vs how many it shares with ancestors in the chain.

Output formats (the global -o/--output):
  -o text      the graph as an ASCII tree (the default on a terminal).
  -o json      JSON body; the v1 contract (the default off a terminal).
  -o markdown  forensics-grade GFM with per-chain section, ASCII
               tree, per-node detail table, issues.

  --layout dot      Graphviz DOT digraph instead of the tree (implies
                    -o text). Pipe through ` + "`dot -Tsvg`" + ` or
                    ` + "`dot -Tpng`" + ` to render.
  --layout tree     the ASCII tree (the -o text default; implies -o text).

Flags:
  --include-deleted     include soft-deleted manifests in the
                        graph (marked with "tombstoned").
                        Default: live view only.
  --no-analysis         skip the chunk-overlap pass. Useful on
                        very large chains where memory is tight.
                        Per-node Metrics will be nil.

Read-only; safe at any cadence.`,
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			l, err := graphLayout(cmd, layout, format)
			if err != nil {
				return err
			}
			return runBackupGraph(cmd, args[0], backupGraphFlags{
				repoURL:           repoURL,
				format:            l,
				includeTombstoned: includeTombstoned,
				skipAnalysis:      skipAnalysis,
			})
		},
	}
	c.Flags().StringVar(&repoURL, "repo", "", "repository URL (required)")
	_ = c.MarkFlagRequired("repo")
	c.Flags().StringVar(&layout, "layout", "tree",
		"text layout of the graph: tree (ASCII) | dot (Graphviz DOT, pipe to dot -Tsvg); implies -o text unless -o is given")
	setImpliedOutput(c.Flags(), "layout", "tree=text", "dot=text")
	// The old --format mixed the output encoding (json, markdown)
	// with the graph layout (dot, tree); -o and --layout split them.
	c.Flags().StringVar(&format, "format", "",
		"deprecated: use -o json|markdown, or --layout dot|tree")
	markFlagDeprecated(c.Flags(), "format", "use -o/--output (json, markdown) or --layout (dot, tree) instead")
	setImpliedOutput(c.Flags(), "format", "markdown=markdown", "dot=text", "tree=text")
	c.Flags().BoolVar(&includeTombstoned, "include-deleted", false,
		"include soft-deleted (tombstoned) manifests in the graph")
	deprecatedFlagAlias(c.Flags(), "include-deleted", "include-tombstoned")
	c.Flags().BoolVar(&skipAnalysis, "no-analysis", false,
		"skip the chunk-overlap analysis pass (faster, less memory)")
	return c
}

type backupGraphFlags struct {
	repoURL           string
	format            string
	includeTombstoned bool
	skipAnalysis      bool
}

func runBackupGraph(cmd *cobra.Command, deployment string, f backupGraphFlags) error {
	d := DispatcherFrom(cmd)
	switch f.format {
	case "", "json", "markdown", "dot", "tree":
	default:
		return output.NewError("usage.bad_flag",
			fmt.Sprintf("backup graph: --format must be json | markdown | dot | tree; got %q", f.format)).
			Wrap(output.ErrUsage)
	}

	_, sp, err := openRepo(cmd.Context(), f.repoURL)
	if err != nil {
		return err
	}
	defer sp.Close()
	verifier, err := loadVerifier()
	if err != nil {
		return err
	}

	g, err := chain.BuildGraph(cmd.Context(), sp, deployment, chain.Options{
		Verifier:          verifier,
		IncludeTombstoned: f.includeTombstoned,
		SkipAnalysis:      f.skipAnalysis,
	})
	if err != nil {
		return output.NewError("backup.graph_failed",
			fmt.Sprintf("backup graph: %v", err)).Wrap(err)
	}
	g.URL = f.repoURL

	body := backupGraphBody{Graph: g, format: f.format}
	return d.Result(output.NewResult(cmd.CommandPath()).WithBody(body))
}

// backupGraphBody wraps chain.Graph with renderer hooks for the
// dual JSON / Markdown / DOT / tree output flow. JSON always emits
// the underlying Graph verbatim via MarshalJSON so consumers see
// only the v1 contract.
type backupGraphBody struct {
	*chain.Graph
	format string
}

// MarshalJSON emits the embedded chain.Graph verbatim so JSON consumers see
// only the v1 contract.
func (b backupGraphBody) MarshalJSON() ([]byte, error) {
	return stdjson.Marshal(b.Graph)
}

// WriteMarkdown renders the full Markdown report; the markdown renderer
// uses it for `-o markdown`.
func (b backupGraphBody) WriteMarkdown(w io.Writer) error {
	return chain.RenderMarkdown(w, b.Graph)
}

// WriteText routes by format. The compact text view (no
// --format) is the same as `tree` — operators eyeballing a chain
// don't want a 30-line metadata header.
func (b backupGraphBody) WriteText(w io.Writer) error {
	switch strings.ToLower(b.format) {
	case "markdown":
		return chain.RenderMarkdown(w, b.Graph)
	case "dot":
		return chain.RenderDOT(w, b.Graph)
	default:
		return chain.RenderTree(w, b.Graph)
	}
}

// graphLayout resolves the text layout from --layout and the deprecated
// --format: an explicit --layout wins; otherwise --format's value
// (json | markdown | dot | tree) is kept so `--format markdown -o text`
// still prints the Markdown report.
func graphLayout(cmd *cobra.Command, layout, format string) (string, error) {
	if cmd.Flags().Changed("layout") {
		l := strings.ToLower(strings.TrimSpace(layout))
		if l != "tree" && l != "dot" {
			return "", output.NewError("usage.bad_flag",
				fmt.Sprintf("backup graph: --layout must be tree | dot; got %q (for Markdown or JSON use -o markdown / -o json)", layout)).
				Wrap(output.ErrUsage)
		}
		return l, nil
	}
	if format == "" {
		return layout, nil
	}
	return format, nil
}

// newBackupGraphCmd is wired into the existing backup parent in
// internal/cli/backup.go via newRealBackupCmd. Cross-file: backup.go
// already adds compare / delete / undelete / etc. — the wiring for
// graph lands there.
