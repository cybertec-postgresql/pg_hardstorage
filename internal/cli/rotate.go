// rotate.go — 'rotate' CLI verb: retention-policy rotation with safe-by-default dry-run.
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/cybertec-postgresql/pg_hardstorage/internal/audit"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/backup"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/backup/retention"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/config"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/output"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/paths"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/repo"
)

// newRotateCmd implements `pg_hardstorage rotate [<deployment>]`.
//
// Default behaviour is dry-run: the command renders the policy
// decision (Keep / Delete with reasons) but doesn't soft-delete
// anything. --apply opts in to actually marking manifests for
// deletion. This is the safe-by-default posture every other
// destructive op honours.
//
// Without a positional <deployment>, rotation runs across every
// deployment in the repo — the typical "scheduled retention sweep"
// invocation.
func newRotateCmd() *cobra.Command {
	var opts rotateOpts
	c := &cobra.Command{
		Use:   "rotate [<deployment>]",
		Short: "Apply retention policy to a deployment (or all)",
		Long: `Classify each backup as kept or to-be-soft-deleted per the chosen
retention policy, then optionally apply the decision.

Where the policy comes from, per deployment:

  1. any --policy / --keep-* flag  → the flags define the whole policy
  2. otherwise                     → the deployment's retention: block in
                                     pg_hardstorage.yaml (the same policy
                                     the agent's scheduled rotate applies)
  3. otherwise                     → the built-in GFS defaults below

The plan prints which source it used for each deployment.

Three policies ship today:

  gfs (default): grandfather-father-son.
    --keep-daily 7      keep one backup per UTC calendar day, last 7
    --keep-weekly 4     keep one backup per ISO calendar week, last 4
    --keep-monthly 12   keep one backup per UTC calendar month, last 12
    --keep-yearly 5     keep one backup per UTC calendar year, last 5

  simple:
    --keep-for 30d      keep every backup younger than this duration

  count:
    --keep-fulls 14     keep the most recent N full backups

The newest backup is ALWAYS kept regardless of policy output —
operators must never end up with zero backups because of a misset
flag. This is hardcoded; --keep-* lower bounds don't override it.

Default mode is --dry-run; pass --apply to actually mark manifests.
Soft-deleted manifests get a tombstone marker beside them; the
manifest body and its chunks are NOT removed in this slice (the
chunk-GC pass that reaps unreferenced bytes lands).`,
		Args:         cobra.MaximumNArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 1 {
				opts.deployment = args[0]
			}
			return runRotate(cmd, opts)
		},
	}
	c.Flags().StringVar(&opts.repoURL, "repo", "",
		"repository URL (file://, s3://, ...) — must already exist (required)")
	_ = c.MarkFlagRequired("repo")
	c.Flags().StringVar(&opts.policy, "policy", "gfs",
		"retention policy: gfs|simple|count")
	c.Flags().IntVar(&opts.keepDaily, "keep-daily", 7, "GFS: backups kept per UTC day")
	c.Flags().IntVar(&opts.keepWeekly, "keep-weekly", 4, "GFS: backups kept per ISO week")
	c.Flags().IntVar(&opts.keepMonthly, "keep-monthly", 12, "GFS: backups kept per UTC month")
	c.Flags().IntVar(&opts.keepYearly, "keep-yearly", 5, "GFS: backups kept per UTC year")
	DurationDaysVar(c.Flags(), &opts.keepFor, "keep-for", 30*24*time.Hour, "simple: keep every backup younger than this (accepts d/w, e.g. 30d)")
	c.Flags().IntVar(&opts.keepFulls, "keep-fulls", 14, "count: keep the N most recent fulls")
	c.Flags().BoolVar(&opts.apply, "apply", false, "actually soft-delete (default: dry-run)")
	explicitDryRunFlag(c)
	return c
}

type rotateOpts struct {
	deployment string
	repoURL    string
	policy     string

	keepDaily   int
	keepWeekly  int
	keepMonthly int
	keepYearly  int
	keepFor     time.Duration
	keepFulls   int

	apply bool
}

// runRotate is the body of the rotate command. Pulled out for
// testing.
func runRotate(cmd *cobra.Command, opts rotateOpts) error {
	d := DispatcherFrom(cmd)

	// Retention comes from flags, else the deployment's config, else the
	// built-in default — resolved per deployment below (see
	// rotate_policy_source.go). Validate explicit flags up front so a bad
	// --policy fails before anything is opened.
	flagsSet := retentionFlagsChanged(cmd)
	if flagsSet {
		if _, err := buildPolicy(opts); err != nil {
			return err
		}
	}
	var configured map[string]config.DeploymentConfig
	if pp, perr := paths.Resolve(paths.DefaultOptions()); perr == nil {
		loaded, lerr := config.Load(pp)
		switch {
		case lerr != nil && !flagsSet:
			// A config that EXISTS but will not load must stop the run.
			// Load reports a missing file as ReadOK=false, not an error,
			// so reaching here means pg_hardstorage.yaml is present and
			// broken. Treating that as "no config" would plan with the
			// built-in GFS defaults — the exact #66 bug, reached through
			// a bad edit instead of a missing lookup. With explicit
			// retention flags the config is not consulted, so proceed.
			return output.NewError("config.load_failed",
				fmt.Sprintf("rotate: cannot read the deployments' retention policies: %v", lerr)).
				WithSuggestion(&output.Suggestion{
					Human: "fix pg_hardstorage.yaml (`pg_hardstorage lint` shows the error), or pass --policy / --keep-* to rotate with an explicit policy for this run",
				}).Wrap(lerr)
		case lerr == nil && loaded != nil:
			configured = loaded.Config.Deployments
		}
	}

	repoMeta, sp, err := repo.Open(cmd.Context(), opts.repoURL)
	if err != nil {
		return mapRepoOpenErr(opts.repoURL, err)
	}
	defer sp.Close()

	// Resolve verifier the same way restore does — every manifest we
	// touch must have a valid signature, otherwise the safety story
	// (the signed-manifest commitment) is broken.
	// Load-only: this verb must never mint a keypair (see
	// loadExistingKeypair).
	_, verifier, err := loadExistingKeypair("rotate")
	if err != nil {
		return err
	}
	// --apply tombstones backups; a read-only repo refuses that like
	// every other mutating verb. The dry-run plan stays available.
	if opts.apply {
		if err := assertRepoWritable(cmd.Context(), sp, "rotate --apply"); err != nil {
			return err
		}
	}
	auditStore := audit.NewStoreWithRetention(sp, repoMeta.WORM)

	store := backup.NewManifestStore(sp)

	deployments, err := selectDeployments(cmd.Context(), store, opts.deployment)
	if err != nil {
		return err
	}

	now := time.Now().UTC()
	overall := []rotationPerDeployment{}

	for _, dep := range deployments {
		manifests, err := loadDeploymentManifests(cmd.Context(), store, dep, verifier)
		if err != nil {
			return output.NewError("rotate.list_failed",
				fmt.Sprintf("rotate: list %s: %v", dep, err)).Wrap(err)
		}
		policy, source, err := resolveRotatePolicy(dep, flagsSet, opts, configured)
		if err != nil {
			return err
		}
		decision := policy.Apply(now, manifests)

		// Filter out held backups BEFORE counting "Deleted" so the
		// dry-run report tells the truth: "would delete 5; held 1;
		// effective 4." Without the filter, --apply would silently
		// skip held backups (PutHold guards SoftDelete via the
		// IsHeld check), but the dry-run number would lie.
		filteredDelete, heldIDs, anchorIDs, err := filterHeld(cmd.Context(), store, dep, decision.Delete, manifests)
		if err != nil {
			return output.NewError("rotate.hold_check_failed",
				fmt.Sprintf("rotate: %v", err)).Wrap(err)
		}

		report := rotationPerDeployment{
			Deployment:      dep,
			Policy:          decision.PolicyName,
			PolicySource:    source,
			PolicyDetail:    fmt.Sprintf("%+v", policy),
			Kept:            len(decision.Keep) + len(heldIDs) + len(anchorIDs),
			Deleted:         len(filteredDelete),
			Held:            len(heldIDs),
			HeldIDs:         heldIDs,
			HeldChainAnchor: anchorIDs,
			Decisions:       shapeDecisions(decision, append(append([]string{}, heldIDs...), anchorIDs...)),
		}

		if opts.apply {
			// Batch soft-delete: ONE scan of the deployment's manifests
			// for the whole delete set, not a full re-scan per backup
			// (which made a large rotation O(K·N) — CPU-pathology audit
			// #2). Held backups were already removed by filterHeld, and
			// the policy's finalize guarantees the set is chain-safe, so
			// the batch's chain + hold + race checks normally pass; any
			// refusal (a hold or incremental committed mid-rotation, or
			// a storage error) aborts atomically and the operator
			// re-runs.
			ids := make([]string, 0, len(filteredDelete))
			for _, m := range filteredDelete {
				ids = append(ids, m.BackupID)
			}
			deleted, derr := store.SoftDeleteBatch(cmd.Context(), dep, ids,
				decision.PolicyName, "policy="+decision.PolicyName)

			// Audit one record per backup the policy deleted (observability
			// audit #4) — a retention run can soft-delete thousands of
			// backups, and previously left no per-backup trail, unlike
			// `backup delete`. Per-backup records make "which run deleted
			// what, when, under which policy" reconstructable. A failed
			// batch can still have left tombstones in place (it reports
			// them in `deleted`), and those need the record most.
			for _, id := range deleted {
				auditStore.AppendOrLog(cmd.Context(), &audit.Event{
					Action: "backup.rotate_delete",
					Subject: audit.Subject{
						Deployment: dep,
						BackupID:   id,
						Repo:       opts.repoURL,
					},
					Body: map[string]any{"policy": decision.PolicyName},
				})
			}
			if derr != nil {
				return rotateBatchError(dep, derr, deleted, overall, opts.repoURL)
			}
			report.Applied = len(deleted)
			report.HeldSkipped = 0
		}

		overall = append(overall, report)
	}

	policyName := ""
	for i, r := range overall {
		if i == 0 {
			policyName = r.Policy
		} else if r.Policy != policyName {
			policyName = "per-deployment"
			break
		}
	}
	if policyName == "" {
		// No deployments: report what flags/defaults would have used.
		if p, perr := buildPolicy(opts); perr == nil {
			policyName = p.Name()
		}
	}
	body := rotateResultBody{
		DryRun:      !opts.apply,
		PolicyName:  policyName,
		Deployments: overall,
		EvaluatedAt: now,
	}
	return d.Result(output.NewResult(cmd.CommandPath()).WithBody(body))
}

// rotateBatchError maps a refused / failed SoftDeleteBatch the same way
// `backup delete` maps the single-backup refusals — a hold or a live
// incremental committed mid-rotation is a conflict (exit 7), not a
// generic failure — and says how far a multi-deployment run got: the
// deployments before dep were already rotated and stay rotated, which
// the operator could not tell from "rotate.soft_delete_failed" alone.
func rotateBatchError(dep string, derr error, deleted []string, applied []rotationPerDeployment, repoURL string) error {
	progress := "no deployment had been rotated yet"
	if len(applied) > 0 {
		parts := make([]string, 0, len(applied))
		for _, r := range applied {
			parts = append(parts, fmt.Sprintf("%s (%d deleted)", r.Deployment, r.Applied))
		}
		progress = "already applied: " + strings.Join(parts, ", ")
	}
	if len(deleted) > 0 {
		progress += fmt.Sprintf("; %s: %d tombstone(s) left in place (%s)", dep, len(deleted), strings.Join(deleted, ", "))
	}
	rerun := &output.Suggestion{
		Human:   "rotate is idempotent: re-run it once the conflict is resolved; deployments already rotated are re-evaluated and left alone.",
		Command: "pg_hardstorage rotate --repo " + repoURL + " --apply",
	}

	var heldErr *backup.ManifestHeldError
	if errors.As(derr, &heldErr) {
		detail := fmt.Sprintf("rotate: %s/%s was placed on legal hold during the rotation", dep, heldErr.BackupID)
		if heldErr.Holder != "" {
			detail += " (holder=" + heldErr.Holder + ")"
		}
		return output.NewError("conflict.manifest_held", detail+" — "+progress).
			WithSuggestion(rerun).Wrap(derr)
	}
	var chErr *backup.ChainHasLiveDescendantsError
	if errors.As(derr, &chErr) {
		return output.NewError("conflict.chain_has_live_descendants",
			fmt.Sprintf("rotate: %s/%s gained live incremental descendant(s) during the rotation: %s — %s",
				dep, chErr.BackupID, strings.Join(chErr.Descendants, ", "), progress)).
			WithSuggestion(rerun).Wrap(derr)
	}
	return output.NewError("rotate.soft_delete_failed",
		fmt.Sprintf("rotate: soft-delete batch for %s: %v — %s", dep, derr, progress)).
		WithSuggestion(rerun).Wrap(derr)
}

// buildPolicy constructs a retention.Policy from the flag set. Returns
// a structured usage error if --policy is unknown.
func buildPolicy(opts rotateOpts) (retention.Policy, error) {
	switch strings.ToLower(opts.policy) {
	case "gfs":
		if opts.keepDaily < 0 || opts.keepWeekly < 0 || opts.keepMonthly < 0 || opts.keepYearly < 0 {
			return nil, output.NewError("usage.bad_flag",
				"rotate: GFS --keep-daily, --keep-weekly, --keep-monthly, and --keep-yearly must all be >= 0").Wrap(output.ErrUsage)
		}
		return retention.GFSPolicy{
			KeepDaily:   opts.keepDaily,
			KeepWeekly:  opts.keepWeekly,
			KeepMonthly: opts.keepMonthly,
			KeepYearly:  opts.keepYearly,
		}, nil
	case "simple":
		if opts.keepFor <= 0 {
			return nil, output.NewError("usage.bad_flag",
				"rotate: --keep-for must be positive for the simple policy").Wrap(output.ErrUsage)
		}
		return retention.SimplePolicy{KeepFor: opts.keepFor}, nil
	case "count":
		if opts.keepFulls < 0 {
			return nil, output.NewError("usage.bad_flag",
				"rotate: --keep-fulls must be >= 0 for the count policy").Wrap(output.ErrUsage)
		}
		return retention.CountPolicy{KeepFulls: opts.keepFulls}, nil
	default:
		return nil, output.NewError("usage.unknown_policy",
			fmt.Sprintf("rotate: unknown --policy %q (supported: gfs|simple|count)", opts.policy)).
			Wrap(output.ErrUsage)
	}
}

// selectDeployments returns the deployment list to rotate over.
// Empty filter means "every deployment in the repo"; non-empty
// filter means "just this one" (validated to exist).
func selectDeployments(ctx context.Context, store *backup.ManifestStore, filter string) ([]string, error) {
	if filter != "" {
		// We don't strictly need to validate existence — an empty
		// deployment yields an empty Decision and a no-op rotation.
		// But explicit "no such deployment" feedback is friendlier.
		all, err := store.Deployments(ctx)
		if err != nil {
			return nil, err
		}
		for _, d := range all {
			if d == filter {
				return []string{filter}, nil
			}
		}
		return nil, output.NewError("notfound.deployment",
			fmt.Sprintf("rotate: no such deployment %q in repo (deployments: %s)",
				filter, strings.Join(all, ", ")))
	}
	return store.Deployments(ctx)
}

// loadDeploymentManifests reads every visible manifest for dep,
// verifying signatures. Tombstoned manifests are already filtered
// by ManifestStore.List.
func loadDeploymentManifests(ctx context.Context, store *backup.ManifestStore, dep string, verifier *backup.Verifier) ([]*backup.Manifest, error) {
	var out []*backup.Manifest
	// Headers only: retention needs no file lists (see ListHeaders).
	for m, err := range store.ListHeaders(ctx, dep, verifier) {
		if err != nil {
			// ABORT the whole rotation for this deployment. Do not skip
			// the manifest and continue.
			//
			// This set is the entire input to the retention decision, and
			// retention DELETES. A manifest missing from it is invisible
			// to promoteChainParents, so a parent it depends on can be
			// selected for deletion and the incremental that needed it
			// becomes unrestorable — a partial view is how a retention
			// pass destroys a chain it was never shown.
			//
			// (This comment used to say "skip it but don't abort ...
			// operators want the rest of retention to proceed", which is
			// the opposite of what the code does and describes the unsafe
			// behaviour as the intended one. The code was right;
			// TestRotate_RefusesWhenAManifestWillNotVerify now holds it
			// to that.)
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

// shapeDecisions flattens the Decision into a JSON-friendly slice
// suitable for the Result body. heldIDs are backups the retention
// policy chose to delete but a legal hold protects — they must render
// as "held", NOT "delete", so the per-backup listing agrees with the
// summary's `held: N (excluded from delete)` line instead of stamping
// a legally-held manifest `[del ]`.
func shapeDecisions(d retention.Decision, heldIDs []string) []rotationDecision {
	held := map[string]bool{}
	for _, id := range heldIDs {
		held[id] = true
	}
	out := []rotationDecision{}
	for _, m := range d.Keep {
		out = append(out, rotationDecision{
			BackupID:  m.BackupID,
			Action:    "keep",
			StoppedAt: m.StoppedAt.UTC().Format(time.RFC3339),
			Reasons:   d.Reasons[m.BackupID],
		})
	}
	for _, m := range d.Delete {
		action := "delete"
		if held[m.BackupID] {
			action = "held"
		}
		out = append(out, rotationDecision{
			BackupID:  m.BackupID,
			Action:    action,
			StoppedAt: m.StoppedAt.UTC().Format(time.RFC3339),
		})
	}
	// Sort decisions newest-first by StoppedAt for stable rendering.
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].StoppedAt > out[j].StoppedAt
	})
	return out
}

// rotateResultBody is the typed Result body for `rotate`. Stable
// per the v1 schema commitment.
type rotateResultBody struct {
	DryRun      bool                    `json:"dry_run"`
	PolicyName  string                  `json:"policy_name"`
	EvaluatedAt time.Time               `json:"evaluated_at"`
	Deployments []rotationPerDeployment `json:"deployments"`
}

type rotationPerDeployment struct {
	Deployment string `json:"deployment"`
	Policy     string `json:"policy"`
	// PolicySource says where Policy came from: "flags",
	// "pg_hardstorage.yaml", or "built-in default". Before it existed,
	// a plan could follow the built-in GFS default while the deployment
	// declared something else, and nothing on screen said so.
	PolicySource string `json:"policy_source"`
	// PolicyDetail is the resolved policy's parameters, e.g.
	// "{KeepFulls:2}", so the numbers the plan followed are visible.
	PolicyDetail string   `json:"policy_detail,omitempty"`
	Kept         int      `json:"kept"`
	Deleted      int      `json:"deleted"`
	Held         int      `json:"held,omitempty"`
	HeldIDs      []string `json:"held_ids,omitempty"`
	// HeldChainAnchor lists backups kept ONLY because a held
	// descendant depends on them — deleting them would either break
	// the held chain or (pre-fix) wedge the whole batch.
	HeldChainAnchor []string `json:"held_chain_anchor_ids,omitempty"`
	Applied         int      `json:"applied,omitempty"`
	// HeldSkipped is a leftover from before filterHeld ran BEFORE the
	// delete count. It is assigned only the literal 0 and never read,
	// so with omitempty it never appears in the output. Held (above)
	// is the live count of backups a legal hold excluded from delete.
	HeldSkipped int                `json:"held_skipped,omitempty"`
	Decisions   []rotationDecision `json:"decisions,omitempty"`
}

type rotationDecision struct {
	BackupID  string   `json:"backup_id"`
	Action    string   `json:"action"`
	StoppedAt string   `json:"stopped_at"`
	Reasons   []string `json:"reasons,omitempty"`
}

// WriteText is the text-renderer hook. Compact, scan-friendly.
func (b rotateResultBody) WriteText(w io.Writer) error {
	bw := &strings.Builder{}
	if b.DryRun {
		fmt.Fprintln(bw, "Rotation plan (dry-run — no manifests soft-deleted)")
	} else {
		fmt.Fprintln(bw, "✓ Rotation applied")
	}
	fmt.Fprintf(bw, "  Policy: %s\n", b.PolicyName)
	for _, dep := range b.Deployments {
		fmt.Fprintf(bw, "\n  %s\n", dep.Deployment)
		fmt.Fprintf(bw, "    policy:  %s %s (from %s)\n", dep.Policy, dep.PolicyDetail, dep.PolicySource)
		fmt.Fprintf(bw, "    keep:    %d\n", dep.Kept)
		fmt.Fprintf(bw, "    delete:  %d\n", dep.Deleted)
		if dep.Held > 0 {
			fmt.Fprintf(bw, "    held:    %d (excluded from delete: %s)\n",
				dep.Held, strings.Join(dep.HeldIDs, ", "))
		}
		if !b.DryRun {
			fmt.Fprintf(bw, "    applied: %d\n", dep.Applied)
		}
		for _, d := range dep.Decisions {
			label := "keep"
			switch d.Action {
			case "delete":
				label = "del "
			case "held":
				label = "held"
			}
			reasons := strings.Join(d.Reasons, ",")
			if reasons != "" {
				reasons = "  (" + reasons + ")"
			}
			fmt.Fprintf(bw, "      [%s] %s @ %s%s\n", label, d.BackupID, d.StoppedAt, reasons)
		}
	}
	_, err := io.WriteString(w, bw.String())
	return err
}
