// wal_prune.go — CLI surface for pruning archived WAL behind the oldest live backup.
package cli

import (
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/cybertec-postgresql/pg_hardstorage/internal/output"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/repo"
)

// newWalPruneCmd implements `pg_hardstorage wal prune <deployment>`.
//
// What it does: deletes WAL segment manifests whose end_lsn is
// strictly older than the oldest non-tombstoned backup's start_lsn
// for the deployment. Those segments can never participate in any
// recovery using the kept backups, so they're dust.
//
// What it does NOT do: touch chunks. The deleted manifests' chunks
// become orphans for `repo gc` to sweep. This is the same split
// `rotate` uses for backup manifests — prune the references, let
// GC handle the bytes.
//
// Default mode is --dry-run; pass --apply to actually delete.
// Same safe-by-default posture every other destructive op honours.
//
// Flag --keep-since <duration> enforces the plan's "keep_wal_days"
// semantics on top of the LSN-based primary rule: even when a
// segment is below the LSN frontier, if its CreatedAt is newer
// than now()-keep-since it's preserved. Default 0 = no time floor.
//
// Cron-friendly: counters are top-level integers,
// duration_ms is a fixed unit, started_at / stopped_at are RFC 3339.
func newWalPruneCmd() *cobra.Command {
	var (
		repoURL        string
		apply          bool
		keepSince      time.Duration
		tombstoneGrace time.Duration
	)
	c := &cobra.Command{
		Use:   "prune <deployment>",
		Short: "Delete WAL segment manifests no kept backup can use for recovery",
		Long: `Walk wal/<deployment>/<TLI>/ and delete segment manifests
whose end_lsn is below the oldest non-tombstoned backup's
start_lsn (the "frontier"). Segments at or after the frontier are
needed for PITR and stay.

Default mode is --dry-run; pass --apply to actually delete.

--keep-since <duration> adds a time-based floor: segments whose
CreatedAt is newer than now()-keep-since are preserved even when
their end_lsn is below the LSN frontier. Use this to enforce a
"keep at least N days of WAL" policy on top of the LSN-based
primary rule (the plan's keep_wal_days).

Chunks are NOT deleted by this command. Run 'pg_hardstorage repo
gc --apply' afterwards to reclaim the now-orphan chunk bytes.

Exits non-zero (repo.wal_prune.incomplete) when any segment could not
be processed (segments_failed > 0), in dry-run and --apply alike; the
result body with the per-segment failures is still written first.
Gap records (wal/<deployment>/gaps/) and timeline histories are never
treated as segments.`,
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runWalPrune(cmd, args[0], repoURL, apply, keepSince, tombstoneGrace)
		},
	}
	c.Flags().StringVar(&repoURL, "repo", "",
		"repository URL (file://, s3://, ...) — must already exist (required)")
	_ = c.MarkFlagRequired("repo")
	c.Flags().BoolVar(&apply, "apply", false,
		"actually delete the candidate segments (default: dry-run)")
	explicitDryRunFlag(c)
	DurationDaysVar(c.Flags(), &keepSince, "keep-since", 0,
		"keep WAL segments newer than now-<duration> regardless of the LSN rule (e.g. 14d)")
	DurationDaysVar(c.Flags(), &tombstoneGrace, "tombstone-grace", repo.DefaultTombstoneGracePeriod,
		"keep a just-tombstoned backup's WAL until its tombstone ages past this, so a backup undelete within the window can still recover it (matches repo gc); pass 0 to disable")
	return c
}

func runWalPrune(cmd *cobra.Command, deployment, repoURL string, apply bool, keepSince, tombstoneGrace time.Duration) error {
	d := DispatcherFrom(cmd)
	if err := validateWALDeployment("wal prune", deployment); err != nil {
		return err
	}
	if keepSince < 0 {
		return output.NewError("usage.bad_flag",
			fmt.Sprintf("wal prune: --keep-since must be >= 0; got %v", keepSince)).Wrap(output.ErrUsage)
	}

	_, sp, err := openRepo(cmd.Context(), repoURL)
	if err != nil {
		return err
	}
	defer sp.Close()

	if apply {
		if err := assertRepoWritable(cmd.Context(), sp, "wal prune --apply"); err != nil {
			return err
		}
	}

	// Mirror repo gc: an explicit --tombstone-grace 0 means "no grace"
	// (immediate exclusion); the underlying API spells that as a negative.
	graceForCall := tombstoneGrace
	if graceForCall == 0 {
		graceForCall = -1
	}
	opts := repo.WALPruneOptions{
		Deployment:     deployment,
		DryRun:         !apply,
		TombstoneGrace: graceForCall,
	}
	if keepSince > 0 {
		opts.KeepFloorTime = time.Now().Add(-keepSince)
	}
	res, err := repo.WALPrune(cmd.Context(), sp, opts)
	if err != nil {
		return output.NewError("repo.wal_prune.failed",
			fmt.Sprintf("wal prune: %v", err)).Wrap(err)
	}

	body := walPruneBody{
		WALPruneResult: *res,
		KeepSince:      keepSince,
	}
	// Render the body first so monitoring keeps the counters and the
	// per-segment failure detail — the same dual-stream shape as
	// `repo replicate`.
	if rerr := d.Result(output.NewResult(cmd.CommandPath()).WithBody(body)); rerr != nil {
		return rerr
	}
	// Then report an INCOMPLETE run through the exit code. It used to
	// exit 0 with segments_failed > 0, and cron / `wal prune --apply &&
	// repo gc --apply` pipelines read the exit code, not the counters:
	// retention looked enforced while WAL it should have removed stayed
	// (or, in a dry run, the plan silently skipped segments it could not
	// read). Prune is idempotent, so the remedy is to fix the cause and
	// re-run until it exits clean.
	if res.SegmentsFailed > 0 {
		return output.NewError("repo.wal_prune.incomplete",
			fmt.Sprintf("wal prune: %d segment(s) could not be processed (%d deleted, %d kept); "+
				"see the failures in the result body", res.SegmentsFailed, res.SegmentsDeleted, res.SegmentsKept)).
			WithSuggestion(&output.Suggestion{
				Human: "fix the per-segment cause listed under `failures` (typically an unreadable manifest or a storage permission error) and re-run — prune is idempotent.",
			})
	}
	return nil
}

// walPruneBody is the v1-stable Result body. Cron-friendly counters;
// the embedded WALPruneResult carries the per-segment detail.
type walPruneBody struct {
	repo.WALPruneResult
	// KeepSince echoes the operator-supplied --keep-since value so
	// monitoring sees what time-floor was active during the run.
	// Zero means no floor (LSN-only retention).
	KeepSince time.Duration `json:"keep_since,omitempty"`
}

// WriteText renders the prune outcome — frontier, retained range, and
// deletion counts — as human-readable text to w.
func (b walPruneBody) WriteText(w io.Writer) error {
	bw := &strings.Builder{}
	fmt.Fprintf(bw, "wal prune — %s\n", b.Deployment)
	if b.DryRun {
		fmt.Fprintln(bw, "  (dry-run — nothing deleted)")
	}
	if b.FrontierBackupID == "" {
		fmt.Fprintln(bw, "  No non-tombstoned backup found — nothing to prune.")
		fmt.Fprintln(bw, "  (Take a backup first; WALPrune needs a frontier.)")
		_, err := io.WriteString(w, strings.TrimRight(bw.String(), "\n"))
		return err
	}
	fmt.Fprintf(bw, "  Frontier:        %s @ start_lsn %s\n",
		b.FrontierBackupID, b.FrontierLSN)
	if b.KeepSince > 0 {
		fmt.Fprintf(bw, "  Keep-since:      %s (floor at %s)\n",
			b.KeepSince, b.KeepFloor)
	}
	fmt.Fprintf(bw, "  Segments:        %d considered · %d deleted · %d kept · %d failed\n",
		b.SegmentsConsidered, b.SegmentsDeleted, b.SegmentsKept, b.SegmentsFailed)
	if b.SegmentsKeptByFloor > 0 {
		fmt.Fprintf(bw, "  Kept by floor:   %d (newer than --keep-since cutoff)\n",
			b.SegmentsKeptByFloor)
	}
	if b.SegmentsKeptByUnknownAge > 0 {
		fmt.Fprintf(bw, "  ⚠ Unknown age:   %d segment(s) had no usable created_at and were kept "+
			"rather than deleted — the keep-floor cannot be evaluated for them; inspect those "+
			"segment manifests\n", b.SegmentsKeptByUnknownAge)
	}
	// NOT "bytes deleted". This command removes segment manifests; the
	// chunks stay until `repo gc` runs. The figure is also the
	// plaintext sum of ChunkRef.Len, while chunks are stored
	// compressed and enveloped and are deduplicated — so a chunk a
	// live segment still references is never removed at all. Calling
	// it "deleted" invited an operator to size a volume off a number
	// that over-states the saving in three independent directions,
	// and to believe the space was already back when nothing had been
	// freed yet.
	fmt.Fprintf(bw, "  WAL unreferenced: %s (logical size; the chunks are still on disk, and are "+
		"compressed and deduplicated so `repo gc` will free less than this)\n",
		humanBytes(b.BytesDeleted))
	fmt.Fprintf(bw, "  Duration:        %d ms\n", b.DurationMS)
	if b.SegmentsFailed > 0 {
		fmt.Fprintf(bw, "  ✗ %d failure(s):\n", b.SegmentsFailed)
		for _, f := range b.Failures {
			fmt.Fprintf(bw, "    %s — %s\n", f.Key, f.Err)
		}
	} else if b.SegmentsDeleted == 0 {
		fmt.Fprintln(bw, "  ✓ no candidates (all WAL is at-or-after the frontier)")
	} else {
		fmt.Fprintln(bw, "  ✓ pruning clean")
		if b.DryRun {
			fmt.Fprintln(bw, "  Re-run with --apply to actually delete.")
		} else {
			fmt.Fprintln(bw, "  Run 'pg_hardstorage repo gc --apply' to reclaim the orphan chunk bytes.")
		}
	}
	_, err := io.WriteString(w, strings.TrimRight(bw.String(), "\n"))
	return err
}
