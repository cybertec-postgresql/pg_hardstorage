// backup_delete.go — CLI surface for tombstoning backups (with optional cascade).
package cli

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/cybertec-postgresql/pg_hardstorage/internal/approval"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/audit"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/backup"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/output"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/plugin/storage"
)

// BackupDeleteOp is the approval-namespace string the `backup delete`
// destructive op binds to. Approvals created with this Op can be
// redeemed by `backup delete --require-approval <id>`; an approval
// for a different op (e.g. `repo.gc`) is refused at the gate.
const BackupDeleteOp = approval.Op("backup.delete")

// newBackupDeleteCmd implements `pg_hardstorage backup delete
// <deployment> <backup-id> [--require-approval <id>]`.
//
// Soft delete only. The manifest is moved to a tombstone marker so
// chunk-GC reclaims its space on the next `repo gc --apply` cycle.
// Until GC runs, an operator can still recover the backup by
// removing the tombstone — that's deliberate. "Manual deletion"
// outside of retention happens because someone classified data as
// over-retained (PII, accidentally-leaked secrets, etc.); the
// soft-delete + GC split gives a window to undo a wrong call.
//
// The `--require-approval <id>` gate is recommended for any
// operator-initiated deletion. Approval Op must be `backup.delete`
// and Target must be the backup ID being deleted; cross-op or
// cross-target redemption is refused at the gate (same trust
// posture as `repo set-mode` and `repo gc`).
func newBackupDeleteCmd() *cobra.Command {
	var (
		repoURL         string
		reason          string
		requireApproval string
		cascade         bool
		yes             bool
	)
	c := &cobra.Command{
		Use:   "delete <deployment> <backup-id> [<backup-id>...]",
		Short: "Soft-delete one or more backups (chunks reclaimed by next repo gc)",
		Long: `delete tombstones the named backup(s). The backup disappears from
` + "`" + `list` + "`" + ` at once; its manifest and chunks remain on disk until the
tombstone is older than the GC grace (--tombstone-grace, 24h by default),
after which ` + "`" + `repo gc --apply` + "`" + ` reclaims the unshared chunks; it
removes the manifest itself after --deleted-manifest-retention (7 days
by default). The split is deliberate: an operator who deletes the wrong
backup has the grace window to ` + "`" + `backup undelete` + "`" + ` it.

Several backup IDs may be given; they are deleted together, with one
chain-protection check for the whole set (a parent may be deleted with
its incremental children in the same call). If any of them cannot be
deleted — on legal hold, or a live incremental outside the set descends
from it — none is.

If the backup has live incremental descendants the delete refuses
(chain-protection: tombstoning an anchor would leave its children
un-restorable). Pass --cascade to drain the entire chain leaf-first
in one operation; every tombstoned manifest is recorded in the
audit chain, and the same approval (--require-approval) gates the
whole cascade rather than each step.

The destructive op gate (--require-approval) is strongly recommended
for operator-initiated deletes outside of retention. Approval Op
must be ` + "`" + `backup.delete` + "`" + ` and Target must be the backup ID.

For automated deletion driven by retention policy, use
` + "`" + `pg_hardstorage rotate` + "`" + ` instead — it derives a structured
soft-delete plan from the configured policy.`,
		Args:         cobra.MinimumNArgs(2),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) > 2 {
				if !yes {
					return output.NewError("aborted.confirmation_required",
						fmt.Sprintf("backup delete: refusing to tombstone %d backups of %s without --yes", len(args)-1, args[0])).
						WithSuggestion(&output.Suggestion{
							Human: "re-run with --yes to confirm; the backups stay recoverable via `backup undelete` until their tombstones age past the gc grace",
						})
				}
				if requireApproval != "" || cascade {
					return output.NewError("usage.conflicting_flags",
						"backup delete: --require-approval and --cascade take a single backup ID").
						Wrap(output.ErrUsage)
				}
				return runBackupDeleteMany(cmd, args[0], args[1:], repoURL, reason)
			}
			// Confirmation gate: the most destructive verb in the CLI
			// must not be WEAKER-guarded than the config-only
			// `deployment remove` (which refuses without --yes). An
			// approved n-of-m gate also counts as confirmation.
			if !yes && requireApproval == "" {
				return output.NewError("aborted.confirmation_required",
					fmt.Sprintf("backup delete: refusing to tombstone %s/%s without --yes (or an approval via --require-approval)", args[0], args[1])).
					WithSuggestion(&output.Suggestion{
						Human: "re-run with --yes to confirm; the backup stays recoverable via `backup undelete` until the next `repo gc --apply`",
					})
			}
			return runBackupDelete(cmd, args[0], args[1], repoURL, reason, requireApproval, cascade)
		},
	}
	c.Flags().StringVar(&repoURL, "repo", "",
		"repository URL (required)")
	_ = c.MarkFlagRequired("repo")
	c.Flags().StringVar(&reason, "reason", "",
		"free-form reason captured in the tombstone + audit chain")
	c.Flags().StringVar(&requireApproval, "require-approval", "",
		"approval request ID that must be in approved state for backup.delete + this backup ID (n-of-m gate; strongly recommended)")
	c.Flags().BoolVar(&cascade, "cascade", false,
		"also delete every incremental descendant of this backup, leaf-first")
	c.Flags().BoolVar(&yes, "yes", false,
		"confirm the tombstone (not needed when --require-approval is given)")
	return c
}

func runBackupDelete(cmd *cobra.Command, deployment, backupID, repoURL, reason, approvalID string, cascade bool) error {
	d := DispatcherFrom(cmd)
	if deployment == "" || backupID == "" {
		return output.NewError("usage.missing_arg",
			"backup delete: deployment and backup-id are required").Wrap(output.ErrUsage)
	}

	repoMeta, sp, err := openRepo(cmd.Context(), repoURL)
	if err != nil {
		return err
	}
	defer sp.Close()

	if err := assertRepoWritable(cmd.Context(), sp, "backup delete"); err != nil {
		return err
	}

	// Confirm the backup exists before consuming the approval. If we
	// gated first and then the manifest read failed, the approval
	// would be "burned" against a typo'd backup ID. Read first,
	// gate second.
	//
	// Verifier comes from the operator's keyring — same posture as
	// `backup` and `restore`. A signature-broken manifest can still
	// be deleted, but only via an explicit `repair` workflow; the
	// happy path requires verification matches the local trust root.
	// Load-only: this verb must never mint a keypair (see
	// loadExistingKeypair).
	_, verifier, err := loadExistingKeypair("backup delete")
	if err != nil {
		return err
	}
	store := backup.NewManifestStore(sp)
	// ReadAuto: only the header fields are used, and Read refuses a manifest
	// past MaxManifestBytes, which would make a very large backup undeletable.
	m, err := store.ReadAuto(cmd.Context(), deployment, backupID, verifier)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return output.NewError("notfound.backup",
				fmt.Sprintf("backup delete: %s/%s not found", deployment, backupID)).Wrap(err)
		}
		if errors.Is(err, backup.ErrTombstoned) {
			// Already deleted — surface as a no-op success rather
			// than an error. Idempotent re-deletion matches every
			// other backend op's posture.
			return d.Result(output.NewResult(cmd.CommandPath()).WithBody(backupDeleteBody{
				Deployment:     deployment,
				BackupID:       backupID,
				AlreadyDeleted: true,
			}))
		}
		return output.NewError("backup.delete.read_failed",
			fmt.Sprintf("backup delete: read manifest: %v", err)).Wrap(err)
	}

	// n-of-m gate: when --require-approval <id> is set, the approval
	// must exist, be approved, bound to op `backup.delete`, and
	// bound to this backup ID. Refusal returns a structured CLI
	// error via the shared mapApprovalGateError helper.
	var gateReq *approval.Request
	if approvalID != "" {
		req, gerr := approval.NewStore(sp).Gate(cmd.Context(), approval.GateOptions{
			RequestID: approvalID,
			Op:        BackupDeleteOp,
			Target:    backupID,
		})
		if gerr != nil {
			return mapApprovalGateError("backup delete", approvalID, gerr)
		}
		gateReq = req
	}

	// Tombstone reason format mirrors retention-driven soft deletes:
	// policy="manual", reason= operator-supplied.
	tombstoneReason := reason
	if tombstoneReason == "" {
		tombstoneReason = "operator-initiated"
	}
	var cascadeDeleted []string
	if cascade {
		// Cascade path: tombstone the entire chain leaf-first.
		// The same approval covers the whole cascade — we don't
		// re-gate at each step. Failure mid-cascade leaves
		// partial state visible (descendants tombstoned before
		// the failure stay tombstoned); the operator can re-run
		// after fixing the underlying issue and the cascade is
		// naturally idempotent (already-tombstoned descendants
		// are skipped by findLiveDescendants on the next pass).
		deleted, cerr := store.SoftDeleteCascade(cmd.Context(), deployment, backupID, "manual", tombstoneReason)
		cascadeDeleted = deleted
		if cerr != nil {
			// Hold-protection refusal: cascade aborted up-front
			// with the full list of held links so the operator
			// fixes them all at once. The Suggestion's Command
			// is a copy-pasteable `hold remove` for the FIRST
			// held link; Human prose covers the rest.
			var heldErr *backup.ChainHasHeldLinksError
			if errors.As(cerr, &heldErr) {
				ids := make([]string, 0, len(heldErr.Held))
				for _, l := range heldErr.Held {
					ids = append(ids, l.BackupID)
				}
				suggestionCommand := ""
				if len(heldErr.Held) > 0 {
					suggestionCommand = "pg_hardstorage backup hold remove " +
						deployment + " " + heldErr.Held[0].BackupID + " --repo " + repoURL
				}
				return output.NewError("conflict.chain_has_held_links",
					fmt.Sprintf("backup delete --cascade: %s/%s chain has %d held link(s): %s",
						deployment, backupID, len(heldErr.Held), strings.Join(ids, ", "))).
					WithSuggestion(&output.Suggestion{
						Human:   "every held link must be released before the cascade can run; the cascade refuses up-front so the chain isn't torn by a partial run. Use `backup hold remove <deployment> <backup-id>` for each.",
						Command: suggestionCommand,
					}).
					Wrap(cerr)
			}
			return output.NewError("backup.delete.tombstone_failed",
				fmt.Sprintf("backup delete --cascade: %v (deleted %d before failure)", cerr, len(deleted))).
				WithSuggestion(&output.Suggestion{
					Human: "the cascade tombstoned some descendants before failing. The operation is idempotent — re-run with the same arguments after fixing the underlying error to drain the rest of the chain.",
				}).
				Wrap(cerr)
		}
	} else if err := store.SoftDelete(cmd.Context(), deployment, backupID, "manual", tombstoneReason); err != nil {
		// Hold-protection refusal: a held manifest cannot be
		// deleted by ANY caller. Surface holder/reason from
		// the marker so the operator knows who to talk to.
		var heldErr *backup.ManifestHeldError
		if errors.As(err, &heldErr) {
			detail := fmt.Sprintf("backup delete: %s/%s is on legal hold", deployment, backupID)
			if heldErr.Holder != "" {
				detail += " (holder=" + heldErr.Holder + ")"
			}
			if heldErr.Reason != "" {
				detail += " — reason: " + heldErr.Reason
			}
			return output.NewError("conflict.manifest_held",
				detail).
				WithSuggestion(&output.Suggestion{
					Human:   "the hold protects this backup from any deletion, including retention cascades. Release it via `backup hold remove` if the regulatory/operational reason no longer applies.",
					Command: "pg_hardstorage backup hold remove " + deployment + " " + backupID + " --repo " + repoURL,
				}).
				Wrap(err)
		}
		// Chain-protection refusal: surface a structured error
		// with the descendants listed and a suggestion that
		// matches the supported workflow (delete leaf-first, or
		// run rotate to let chain-aware retention drain it).
		var chErr *backup.ChainHasLiveDescendantsError
		if errors.As(err, &chErr) {
			return output.NewError("conflict.chain_has_live_descendants",
				fmt.Sprintf("backup delete: %s/%s has %d live incremental descendant(s): %s",
					chErr.Deployment, chErr.BackupID, len(chErr.Descendants),
					strings.Join(chErr.Descendants, ", "))).
				WithSuggestion(&output.Suggestion{
					Human:   "soft-delete the leaf incrementals first (deepest in the chain), or pass --cascade to drain the entire chain in one operation, or run `pg_hardstorage rotate` so chain-aware retention drains the chain in the correct order.",
					Command: "pg_hardstorage backup delete " + deployment + " " + backupID + " --repo " + repoURL + " --cascade",
				}).
				Wrap(err)
		}
		return output.NewError("backup.delete.tombstone_failed",
			fmt.Sprintf("backup delete: %v", err)).Wrap(err)
	}

	// Audit emission. Always-on for backup delete (unlike repo gc,
	// which only audits gated applies) — manual deletion is rare
	// enough that the chain entry is signal, not noise. Best-effort.
	body := map[string]any{
		"deployment": deployment,
		"backup_id":  backupID,
		"reason":     tombstoneReason,
		"pg_version": m.PGVersion,
		"timeline":   m.Timeline,
		"started_at": m.StartedAt.UTC().Format(time.RFC3339),
	}
	if gateReq != nil {
		body["approval_id"] = gateReq.ID
		body["approval_op"] = string(gateReq.Op)
		body["threshold"] = gateReq.Threshold
		body["approvers"] = len(gateReq.Approvals)
	}
	if cascade {
		// Cascade-mode audit body: include the full deletion
		// order so post-incident review can reconstruct exactly
		// which manifests were tombstoned and in which order.
		body["cascade"] = true
		body["cascade_deleted"] = cascadeDeleted
	}
	audit.NewStoreWithRetention(sp, repoMeta.WORM).AppendOrLog(cmd.Context(), &audit.Event{
		Action: "backup.delete",
		Tenant: m.Tenant,
		Subject: audit.Subject{
			Deployment: deployment,
			BackupID:   backupID,
			Tenant:     m.Tenant,
			Repo:       repoURL,
		},
		Timestamp: time.Now().UTC(),
		Body:      body,
	})

	out := backupDeleteBody{
		Deployment: deployment,
		BackupID:   backupID,
		Reason:     tombstoneReason,
	}
	if gateReq != nil {
		out.ApprovalID = gateReq.ID
	}
	if cascade {
		out.Cascade = true
		out.CascadeDeleted = cascadeDeleted
	}
	return d.Result(output.NewResult(cmd.CommandPath()).WithBody(out))
}

// backupDeleteBody is the v1-stable result. ApprovalID is populated
// only when --require-approval was used; AlreadyDeleted is true when
// re-deleting an already-tombstoned backup (idempotent path).
//
// Cascade fields surface ONLY when --cascade was used. The
// CascadeDeleted slice is the full deletion order (leaf-first),
// matching the audit-chain entry's `cascade_deleted` body field.
// omitempty keeps the JSON shape compact for the common single-
// backup-delete case.
type backupDeleteBody struct {
	Deployment     string   `json:"deployment"`
	BackupID       string   `json:"backup_id"`
	Reason         string   `json:"reason,omitempty"`
	ApprovalID     string   `json:"approval_id,omitempty"`
	AlreadyDeleted bool     `json:"already_deleted,omitempty"`
	Cascade        bool     `json:"cascade,omitempty"`
	CascadeDeleted []string `json:"cascade_deleted,omitempty"`
}

// WriteText renders the delete result as human-readable text to w, listing
// cascade-deleted backup IDs when applicable.
func (b backupDeleteBody) WriteText(w io.Writer) error {
	bw := &strings.Builder{}
	if b.AlreadyDeleted {
		fmt.Fprintf(bw, "✓ backup %s/%s already tombstoned (no-op)\n", b.Deployment, b.BackupID)
		_, err := io.WriteString(w, strings.TrimRight(bw.String(), "\n"))
		return err
	}
	if b.Cascade {
		fmt.Fprintf(bw, "✓ %s tombstoned (cascade: %d backup(s) total)\n",
			b.Deployment, len(b.CascadeDeleted))
		for i, id := range b.CascadeDeleted {
			marker := "├─"
			if i == len(b.CascadeDeleted)-1 {
				marker = "└─"
			}
			fmt.Fprintf(bw, "  %s %s\n", marker, id)
		}
		if b.Reason != "" {
			fmt.Fprintf(bw, "  Reason:   %s\n", b.Reason)
		}
		if b.ApprovalID != "" {
			fmt.Fprintf(bw, "  Approval: %s\n", b.ApprovalID)
		}
		fmt.Fprintf(bw, "  Note:     `repo gc --apply` reclaims the chunks once the tombstone is older than the gc grace (24h by default) and removes the manifest after 7 days (--deleted-manifest-retention)")
		_, err := io.WriteString(w, bw.String())
		return err
	}
	fmt.Fprintf(bw, "✓ backup %s/%s tombstoned\n", b.Deployment, b.BackupID)
	if b.Reason != "" {
		fmt.Fprintf(bw, "  Reason:   %s\n", b.Reason)
	}
	if b.ApprovalID != "" {
		fmt.Fprintf(bw, "  Approval: %s\n", b.ApprovalID)
	}
	fmt.Fprintf(bw, "  Note:     `repo gc --apply` reclaims the chunks once the tombstone is older than the gc grace (24h by default) and removes the manifest after 7 days (--deleted-manifest-retention)")
	_, err := io.WriteString(w, bw.String())
	return err
}

// runBackupDeleteMany tombstones several backups of one deployment in a
// single SoftDeleteBatch: one chain-protection scan for the whole set,
// all or nothing on a hold or chain refusal (#102).
func runBackupDeleteMany(cmd *cobra.Command, deployment string, ids []string, repoURL, reason string) error {
	d := DispatcherFrom(cmd)
	repoMeta, sp, err := openRepo(cmd.Context(), repoURL)
	if err != nil {
		return err
	}
	defer sp.Close()
	if err := assertRepoWritable(cmd.Context(), sp, "backup delete"); err != nil {
		return err
	}
	_, verifier, err := loadExistingKeypair("backup delete")
	if err != nil {
		return err
	}
	store := backup.NewManifestStore(sp)

	// Every ID must exist (and verify) before anything is tombstoned, so
	// a typo fails the call instead of deleting the rest.
	seen := map[string]bool{}
	var live, already []string
	manifests := map[string]*backup.Manifest{}
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		m, err := store.ReadAuto(cmd.Context(), deployment, id, verifier)
		switch {
		case err == nil:
			live = append(live, id)
			manifests[id] = m
		case errors.Is(err, backup.ErrTombstoned):
			already = append(already, id)
		case errors.Is(err, storage.ErrNotFound):
			return output.NewError("notfound.backup",
				fmt.Sprintf("backup delete: %s/%s not found (nothing was deleted)", deployment, id)).Wrap(err)
		default:
			return output.NewError("backup.delete.read_failed",
				fmt.Sprintf("backup delete: read manifest %s: %v (nothing was deleted)", id, err)).Wrap(err)
		}
	}

	tombstoneReason := reason
	if tombstoneReason == "" {
		tombstoneReason = "operator-initiated"
	}
	deleted, err := store.SoftDeleteBatch(cmd.Context(), deployment, live, "manual", tombstoneReason)
	if err != nil {
		var heldErr *backup.ManifestHeldError
		if errors.As(err, &heldErr) {
			return output.NewError("conflict.manifest_held",
				fmt.Sprintf("backup delete: %s/%s is on legal hold (holder=%s); nothing was deleted",
					deployment, heldErr.BackupID, heldErr.Holder)).
				WithSuggestion(&output.Suggestion{
					Human:   "release the hold via `backup hold remove` if it no longer applies, or leave that backup out",
					Command: "pg_hardstorage backup hold remove " + deployment + " " + heldErr.BackupID + " --repo " + repoURL,
				}).Wrap(err)
		}
		var chErr *backup.ChainHasLiveDescendantsError
		if errors.As(err, &chErr) {
			return output.NewError("conflict.chain_has_live_descendants",
				fmt.Sprintf("backup delete: %s/%s has live incremental descendant(s) outside this set: %s; nothing was deleted",
					chErr.Deployment, chErr.BackupID, strings.Join(chErr.Descendants, ", "))).
				WithSuggestion(&output.Suggestion{
					Human: "add the descendants to the same call, or delete that chain with --cascade",
				}).Wrap(err)
		}
		return output.NewError("backup.delete.tombstone_failed",
			fmt.Sprintf("backup delete: %v (tombstoned before the failure: %s)", err, strings.Join(deleted, ", "))).Wrap(err)
	}

	for _, id := range deleted {
		m := manifests[id]
		audit.NewStoreWithRetention(sp, repoMeta.WORM).AppendOrLog(cmd.Context(), &audit.Event{
			Action: "backup.delete",
			Tenant: m.Tenant,
			Subject: audit.Subject{
				Deployment: deployment,
				BackupID:   id,
				Tenant:     m.Tenant,
				Repo:       repoURL,
			},
			Timestamp: time.Now().UTC(),
			Body: map[string]any{
				"deployment": deployment,
				"backup_id":  id,
				"reason":     tombstoneReason,
				"pg_version": m.PGVersion,
				"timeline":   m.Timeline,
				"started_at": m.StartedAt.UTC().Format(time.RFC3339),
				"batch":      len(deleted),
			},
		})
	}
	if deleted == nil {
		deleted = []string{}
	}
	return d.Result(output.NewResult(cmd.CommandPath()).WithBody(backupDeleteManyBody{
		Deployment:     deployment,
		Deleted:        deleted,
		AlreadyDeleted: already,
		Reason:         tombstoneReason,
	}))
}

// backupDeleteManyBody is the result of a multi-ID `backup delete`.
type backupDeleteManyBody struct {
	Deployment     string   `json:"deployment"`
	Deleted        []string `json:"deleted"`
	AlreadyDeleted []string `json:"already_deleted,omitempty"`
	Reason         string   `json:"reason,omitempty"`
}

// WriteText renders the multi-ID delete result.
func (b backupDeleteManyBody) WriteText(w io.Writer) error {
	bw := &strings.Builder{}
	fmt.Fprintf(bw, "✓ %d backup(s) of %s tombstoned\n", len(b.Deleted), b.Deployment)
	for _, id := range b.Deleted {
		fmt.Fprintf(bw, "  - %s\n", id)
	}
	for _, id := range b.AlreadyDeleted {
		fmt.Fprintf(bw, "  - %s (already tombstoned)\n", id)
	}
	if b.Reason != "" {
		fmt.Fprintf(bw, "  Reason:   %s\n", b.Reason)
	}
	fmt.Fprintf(bw, "  Note:     `repo gc --apply` reclaims the chunks once the tombstones are older than the gc grace (24h by default) and removes the manifests after 7 days (--deleted-manifest-retention)")
	_, err := io.WriteString(w, bw.String())
	return err
}
