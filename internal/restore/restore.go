// Package restore materialises a committed backup back onto a
// filesystem target. It is the mirror image of internal/backup/runner:
// where the runner streams PGDATA bytes through the chunker into the
// CAS, restore walks the manifest's FileEntries and reconstitutes
// each file from chunk references.
//
// Slice 7a scope: full-restore-only — given a backup ID, deployment,
// and target directory, recreate every file. PITR (replaying WAL up
// to a target) and "preview without mutation" land in 7c, after the
// CLI shim in 7b.
//
// Failure model:
//
//   - Pre-flight refuses non-empty target dirs unless AllowOverwrite.
//   - Manifest is signature-verified before any file write.
//   - Each chunk's bytes are SHA-256-verified at fetch time (the CAS
//     contract via GetChunkBytes).
//   - On error, partial files on disk are NOT cleaned up — the user
//     can inspect, fix, and retry. We don't pretend a half-finished
//     restore looks clean.
package restore

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	stdjson "encoding/json"
	"errors"
	"fmt"
	stdfs "io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/sync/errgroup"

	"github.com/cybertec-postgresql/pg_hardstorage/internal/audit"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/backup"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/backup/verifybackup"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/fsutil"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/obs/metrics"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/obs/tracing"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/output"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/plugin/encryption"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/plugin/storage"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/repo"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/repo/casdefault"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/restore/combine"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/restore/dbselect"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/restore/postverify"
)

// Options configures one restore run.
type Options struct {
	// RepoURL is the source repository (file://, s3://, ...).
	// Must already exist (validated by repo.Open).
	RepoURL string

	// Deployment + BackupID identify the manifest to restore.
	// "latest" semantics live in the CLI; this function takes an
	// explicit ID.
	Deployment string
	BackupID   string

	// TargetDir is where the data directory will be materialised.
	// We refuse to write into a non-empty directory unless
	// AllowOverwrite is true.
	TargetDir string

	// Verifier verifies the manifest signature before any file is
	// written. Required: we won't restore from an unverified manifest.
	Verifier *backup.Verifier

	// AllowOverwrite permits writing into a non-empty TargetDir. The
	// CLI gates this behind --force; programmatic callers set it
	// explicitly.
	AllowOverwrite bool

	// AllowForeignCluster permits an AllowOverwrite restore to proceed
	// even when the target is a valid PGDATA whose pg_control system
	// identifier differs from the backup's — i.e. a DIFFERENT cluster.
	// Without it (the default), such a target is refused even under
	// --force, on the assumption the operator pointed --target at the
	// wrong, still-wanted cluster. The CLI gates this behind
	// --force-foreign. See issue #100.
	AllowForeignCluster bool

	// Recovery configures PITR. When non-nil and Recovery.Enable is
	// true, after file materialization we drop recovery.signal and
	// append the recovery_* GUCs to postgresql.auto.conf in
	// TargetDir. The cluster will then enter recovery on first start
	// and replay WAL via the configured restore_command.
	Recovery *Recovery

	// VerifyMode controls the post-restore "does the cluster
	// actually start?" smoke test.  Defence layer L3.
	//
	//   off       — skip the smoke test entirely
	//   auto      — try; soft-skip with WARN if no host PG
	//   required  — hard-fail if no host PG
	//   dump      — auto + run pg_dumpall (L4)
	//
	// Empty defaults to "auto".  Operators that want zero
	// silent data-loss risk flip to "required" in CI.
	VerifyMode string

	// PGVerifyBackup, when non-empty, runs the external
	// pg_verifybackup gate (Verify) against TargetDir. It runs
	// inside Restore, BEFORE the VerifyMode boot test, because the
	// boot test runs recovery in TargetDir itself: pg_control is
	// rewritten and backup_label consumed, after which
	// pg_verifybackup can only report mismatches. The outcome lands
	// in Result.Verify. When the gate refuses (VerifyRequire),
	// Restore returns that error together with a Result carrying
	// Verify, and the boot test does not run.
	PGVerifyBackup VerifyMode

	// SkipGapCheck is the operator's --skip-gap-check for the WAL
	// pre-flights that apply to EVERY restore (today: the
	// backup-WAL-missing refusal). Recovery.SkipGapCheck cannot carry
	// it on a plain restore, which has no Recovery at all; either
	// flag bypasses.
	SkipGapCheck bool

	// KEKForRef resolves a manifest's EncryptionInfo.KEKRef to the
	// matching 32-byte KEK. Required when restoring an encrypted
	// backup; ignored for unencrypted backups.
	//
	// Why a callback rather than a single KEK? Operators may have
	// multiple KEKs (per-tenant, rotated, KMS-backed); the manifest
	// records WHICH one wrapped the DEK and the resolver lets the
	// caller plug in their key-management strategy. v0.1's CLI
	// supplies a simple file-system-based resolver; KMS resolvers
	// drop in via the same callback shape.
	KEKForRef func(ref string) ([encryption.KeyLen]byte, error)

	// UnwrapDEK resolves the DEK for a cloud-KMS-encrypted backup by
	// unwrapping manifest.Encryption.WrappedDEK server-side (the cloud KEK
	// never leaves the HSM, so KEKForRef — which returns raw KEK bytes —
	// cannot resolve it). Required to restore a backup whose KEKRef is a
	// cloud scheme (aws-kms / gcp-kms / azure-kv / vault-transit / pkcs11);
	// ignored for local-custody and unencrypted backups. The CLI wires this
	// to keystore.UnwrapDEK.
	UnwrapDEK func(ctx context.Context, kekRef string, wrapped []byte) ([]byte, error)

	// OnEvent receives progress events. Optional. Events fire on
	// Restore's goroutine and must return promptly.
	OnEvent func(*output.Event)

	// Actor identifies who initiated the restore, for the hash-
	// chained audit log. Free-form (operator email, agent ID, etc.).
	// Empty when the caller doesn't track an explicit principal.
	Actor string

	// TablespaceRemap, when non-nil, redirects tablespace paths
	// recorded in the manifest (or the chain's leaf manifest)
	// to operator-supplied target paths. Plain restores rewrite
	// the manifest's `tablespace_map` body before writing it
	// into the target dir. Chain restores pass the mapping
	// through to pg_combinebackup as `--tablespace-mapping=OLD=NEW`
	// flags.
	//
	// Empty / nil = no remap; the manifest's recorded paths are
	// used verbatim (the previous behaviour).
	TablespaceRemap TablespaceRemap

	// TablespaceMapAll, when non-empty, redirects every non-default
	// tablespace of the backup that TablespaceRemap does not name to
	// <TablespaceMapAll>/<tablespace-oid> (pgBackRest's
	// --tablespace-map-all). Tablespaces added after the option was
	// configured are covered, because the expansion happens against the
	// backup's own tablespace list.
	TablespaceMapAll string

	// ChainStagingRoot sets the parent of the private directory chain
	// restores use to materialise each link before merging via
	// pg_combinebackup.  Default: a path derived from os.TempDir
	// keyed on (deployment, leaf_backup_id) — stable across
	// retries so a re-run after a pg_combinebackup failure or a
	// mid-link crash skips already-materialised links via per-
	// link completion markers.
	//
	// Empty = use the default derived path.  Set to a custom
	// value when staging needs to live on a specific volume
	// (e.g. an SSD with capacity for a 100 TB chain). The chain
	// work directory is cleaned on successful restore;
	// failures preserve staging so the next attempt resumes.
	ChainStagingRoot string

	// StartCheckUser overrides the database role used by the start probe.
	StartCheckUser string

	// CheckTablespaceDestination enforces the caller's write policy after
	// resolving the verified manifest and all explicit mappings.
	CheckTablespaceDestination func(string) error

	// ResetChainStaging forces a fresh chain-restore staging
	// directory, removing any persisted staging from a previous
	// attempt.  Use when the prior attempt crashed in a way that
	// left staging in an unknown state, or when the operator
	// wants to start over from scratch. .
	ResetChainStaging bool

	// ScratchTarget marks TargetDir as disposable: the caller deletes
	// it once it has looked at it (verify --full, the agent's verify
	// executor). Restore then skips the per-file fsync. Crash
	// durability buys nothing for a directory nobody will start a
	// cluster from, and that fsync was most of the wall time of
	// verify --full on many-file backups — one serial flush per file,
	// ~300 s for 40k files (issue #90). Never set it for a restore an
	// operator will use.
	ScratchTarget bool

	// FetchConcurrency bounds how many chunks are read from the
	// repository at once, across all files being written (0 =
	// repo.DefaultFetchConcurrency; at most repo.MaxFetchConcurrency).
	// See repo.CAS.FetchOrdered.
	FetchConcurrency int

	// Databases is --db-include / --db-exclude: restore only some of
	// the cluster's databases. global/, pg_xact etc. and the system
	// databases (template0, template1, postgres) are always restored;
	// the data files (all but PG_VERSION) of every other database the
	// selection leaves out are written as zero-filled sparse files of
	// their original size, without being fetched, so the cluster
	// starts and replays WAL and the leftover databases can be dropped. Names are resolved from the backup's
	// own pg_database catalog (numeric OIDs are accepted too). Empty =
	// restore everything.
	Databases dbselect.Selection
}

// chainLinkCompleteFilename is the marker file written into a
// chain-link staging directory once materialisation has finished
// successfully.  Its presence (plus a matching backup_id +
// chunk_count) lets a subsequent re-run skip the link.  Audit
// v23 #8.
const chainLinkCompleteFilename = ".pg_hardstorage_link_complete.json"

// chainLinkMarker is the JSON body of chainLinkCompleteFilename.
// Schema-versioned so a future format change can be rejected
// gracefully (force a re-materialise).
type chainLinkMarker struct {
	Schema       string `json:"schema"`
	BackupID     string `json:"backup_id"`
	ChunkCount   int    `json:"chunk_count"`
	BytesWritten int64  `json:"bytes_written"`
}

const chainLinkMarkerSchema = "pg_hardstorage.restore.chain_link_marker.v1"

// Result is the structured outcome of a successful restore.
//
// Duration serializes as WHOLE MILLISECONDS under the frozen key
// duration_ms (MarshalJSON below): a raw time.Duration under a _ms key
// would emit nanoseconds, inflating every consumer's reading 1e6x.
type Result struct {
	BackupID          string        `json:"backup_id"`
	Deployment        string        `json:"deployment"`
	TargetDir         string        `json:"target_dir"`
	FileCount         int           `json:"file_count"`
	BytesWritten      int64         `json:"bytes_written"`
	ChunksFetched     int           `json:"chunks_fetched"`
	BackupLabelSize   int           `json:"backup_label_size"`
	TablespaceMapSize int           `json:"tablespace_map_size"`
	StartedAt         time.Time     `json:"started_at"`
	StoppedAt         time.Time     `json:"stopped_at"`
	Duration          time.Duration `json:"-"`

	// Verify is the pg_verifybackup outcome when
	// Options.PGVerifyBackup was set; nil otherwise. Not part of
	// the frozen Result JSON: callers render it in their own body.
	Verify *VerifyResult `json:"-"`

	// DatabaseSelection is set when Options.Databases was: which
	// databases kept their data, which were zeroed, and how many files
	// that zeroed.
	DatabaseSelection *DatabaseSelection `json:"database_selection,omitempty"`
}

// DatabaseSelection reports a restore --db-include / --db-exclude.
type DatabaseSelection struct {
	Mode        string              `json:"mode"` // include | exclude
	Restored    []dbselect.Database `json:"databases_restored"`
	Excluded    []dbselect.Database `json:"databases_excluded"`
	ZeroedFiles int                 `json:"zeroed_files"`
}

func newDatabaseSelection(p *dbselect.Plan, zeroed int) *DatabaseSelection {
	if p == nil {
		return nil
	}
	return &DatabaseSelection{Mode: p.Mode, Restored: p.Restored(), Excluded: p.Excluded, ZeroedFiles: zeroed}
}

// runPGVerifyGate runs the Options.PGVerifyBackup gate (see there
// for why it must precede the boot test). On refusal it returns a
// Result holding just the identity + Verify outcome, so the caller
// can still report what was checked.
func runPGVerifyGate(ctx context.Context, mode VerifyMode, m *backup.Manifest, targetDir string, ignore ...string) (*VerifyResult, *Result, error) {
	if mode == "" {
		return nil, nil, nil
	}
	v, err := Verify(ctx, targetDir, mode, ignore...)
	if err != nil {
		return v, &Result{BackupID: m.BackupID, Deployment: m.Deployment, TargetDir: targetDir, Verify: v}, err
	}
	return v, nil, nil
}

// MarshalJSON emits duration_ms as whole milliseconds (see Result doc).
func (r Result) MarshalJSON() ([]byte, error) {
	type alias Result // no methods: avoids recursing into MarshalJSON
	return stdjson.Marshal(struct {
		alias
		DurationMS int64 `json:"duration_ms"`
	}{alias(r), r.Duration.Milliseconds()})
}

// UnmarshalJSON is the inverse of MarshalJSON (ms → time.Duration).
func (r *Result) UnmarshalJSON(b []byte) error {
	type alias Result
	aux := struct {
		*alias
		DurationMS int64 `json:"duration_ms"`
	}{alias: (*alias)(r)}
	if err := stdjson.Unmarshal(b, &aux); err != nil {
		return err
	}
	r.Duration = time.Duration(aux.DurationMS) * time.Millisecond
	return nil
}

// Restore materialises the named backup at TargetDir. See package
// docs for the failure model and pre-flight semantics.
func Restore(ctx context.Context, opts Options) (res *Result, err error) {
	if verr := validateOptions(&opts); verr != nil {
		return nil, verr
	}
	emit := opts.OnEvent
	if emit == nil {
		emit = func(*output.Event) {}
	}

	// Restore metrics (observability audit #2): emit started + a deferred
	// completed{result}/duration so the /metrics endpoint tracks restore
	// success-rate and latency, the way backup already does. Registered
	// after validation so a usage error isn't counted as a restore
	// attempt; the defer wraps both the plain and chain (delegated) paths.
	metrics.RestoreStarted(opts.Deployment)
	metricStart := time.Now()
	defer func() {
		result := "success"
		if err != nil {
			result = "failure"
		}
		metrics.RestoreCompleted(opts.Deployment, result)
		metrics.ObserveRestoreDuration(opts.Deployment, time.Since(metricStart).Seconds())
	}()

	// Top-level span. Child spans for materialise + recovery files
	// attach to it. The span's status flips to Error on any failed
	// return path so a tracing UI shows the run as red without the
	// caller having to recover the error.
	ctx, span := tracing.Tracer().Start(ctx, "pg_hardstorage.restore",
		trace.WithAttributes(
			attribute.String("deployment", opts.Deployment),
			attribute.String("backup_id", opts.BackupID),
			attribute.String("target_dir", opts.TargetDir),
		))
	defer span.End()

	startedAt := time.Now().UTC()

	// 1. Open the repo.
	repoMeta, sp, err := repo.Open(ctx, opts.RepoURL)
	if err != nil {
		return nil, mapRepoErr(opts.RepoURL, err)
	}
	defer sp.Close()
	store := backup.NewManifestStore(sp)

	// 2. Read + verify the manifest.
	// ReadStreaming, not Read: a 200 TB database's manifest is hundreds of
	// GB and must not be held in memory. Verification (signature and
	// every invariant) happens in this call; the entries are walked on
	// demand by m.EachFile.
	m, err := store.ReadAuto(ctx, opts.Deployment, opts.BackupID, opts.Verifier)
	if err != nil {
		return nil, mapManifestReadErr("restore", opts.Deployment, opts.BackupID, err)
	}
	if opts.TablespaceMapAll != "" {
		parent, perr := CleanTablespaceMapAll(opts.TablespaceMapAll)
		if perr != nil {
			return nil, output.NewError("usage.bad_flag", perr.Error()).Wrap(output.ErrUsage)
		}
		opts.TablespaceRemap = opts.TablespaceRemap.WithMapAll(parent, m.Tablespaces)
	}

	if opts.CheckTablespaceDestination != nil {
		for _, path := range tablespaceDestinations(m, opts.TablespaceRemap) {
			if err := opts.CheckTablespaceDestination(path); err != nil {
				return nil, err
			}
		}
	}

	// 2pre. WAL-gap pre-flight. Refuse if the operator's PITR
	// target lands inside a known gap. Runs BEFORE chain
	// dispatch so chain restores get the same protection.
	// Storage-layer warnings degrade rather than refuse (a
	// transient List error shouldn't tank a legitimate
	// restore); a target_lsn that's actually in a gap range
	// surfaces a structured restore.target_in_wal_gap error.
	if err := preflightWALGap(ctx, sp, opts.Deployment, m.StopLSN, opts.Recovery, m.WALGaps, emit); err != nil {
		return nil, err
	}
	// Physical, warning-only backstop for an LSN target: surface a WAL
	// segment that is MISSING from the archive between the backup and the
	// target but that no gap record describes (pruning/corruption/manual
	// deletion). Never refuses — it only warns so a false positive can't
	// block a legitimate restore.
	preflightWALContiguity(ctx, sp, opts.Deployment, m, opts.Recovery, emit)
	// The backup's OWN WAL must exist somewhere, or it can never become
	// consistent. Refuse before writing anything.
	if err := preflightBackupWALAvailable(ctx, sp, opts.Deployment, m, opts.Recovery, opts.SkipGapCheck); err != nil {
		return nil, err
	}
	if err := preflightTargetBeyondArchive(ctx, sp, opts.Deployment, m, opts.Recovery, opts.SkipGapCheck); err != nil {
		return nil, err
	}
	// Timeline-history reachability: PG probes <N>.history ascending
	// and stops at the FIRST miss, so a lost history file makes a
	// --to-latest recovery silently end on an older timeline and
	// promote. Refuse while the operator can still re-archive it.
	if err := preflightTimelineHistory(ctx, sp, opts.Deployment, m.Timeline, opts.Recovery, emit); err != nil {
		return nil, err
	}

	// 2pre-b. Reachability gate (issue #99).  A --to-lsn target
	// BEFORE the backup's stop_lsn cannot be reached by forward
	// WAL replay; without this gate PG would silently recover
	// to end-of-WAL and the operator would get a database at the
	// wrong point in time with no error in sight.  The same
	// check runs in Preview so the operator catches it before
	// any disk write.
	if err := CheckTargetReachable(m.StopLSN, opts.Recovery); err != nil {
		return nil, err
	}

	// 2a. Incremental leaf? Divert to the chain-restore pipeline.
	// Chain restore materialises every link in the chain into its
	// own staging dir, runs pg_combinebackup, and finalises the
	// merged output at TargetDir. The full-restore code below is
	// untouched — chains are a layered upgrade, not a rewrite.
	if m.Type == backup.BackupTypeIncremental {
		return restoreIncrementalChain(ctx, opts, sp, repoMeta, m, emit, startedAt)
	}

	// 3. Build the CAS. If the manifest is encrypted, look up the
	//    KEK via the caller's resolver and unwrap the DEK before
	//    constructing an encryption-aware CAS.
	cas := casdefault.New(sp)
	if m.Encryption != nil {
		dec, err := buildEncryptedCAS(ctx, sp, m.Encryption, opts.KEKForRef, opts.UnwrapDEK)
		if err != nil {
			return nil, err
		}
		cas = dec
	}
	cas.SetFetchConcurrency(opts.FetchConcurrency)
	emit(output.NewEvent(output.SeverityInfo, "restore", "manifest_loaded").
		WithSubject(output.Subject{
			Deployment: opts.Deployment,
			BackupID:   opts.BackupID,
			Tenant:     m.Tenant,
			Timeline:   m.Timeline,
			LSN:        m.StopLSN,
		}).
		WithBody(map[string]any{
			"file_count":  m.NumFiles(),
			"tablespaces": len(m.Tablespaces),
			"pg_version":  m.PGVersion,
		}))

	// L1 — manifest self-consistency.  Hard-fail before
	// touching the target directory: a malformed manifest
	// cannot produce a correct restore, and we'd rather
	// surface that as "manifest invalid" than as a partial
	// datadir.  See manifest.Validate's docstring for the
	// invariant list.
	if err := m.Validate(); err != nil {
		return nil, output.NewError("manifest.invalid",
			"restore: "+err.Error()).Wrap(err)
	}

	// --db-include / --db-exclude: resolve names against the backup's
	// own pg_database before anything is written, so a typo is a usage
	// error, not a half-restored target.
	dbPlan, err := resolveDBSelectionFromManifest(ctx, cas, m, opts.Databases)
	if err != nil {
		return nil, err
	}
	if dbPlan != nil {
		emit(output.NewEvent(output.SeverityNotice, "restore", "db_selection").
			WithSubject(output.Subject{Deployment: opts.Deployment, BackupID: opts.BackupID}).
			WithBody(dbSelectionEventBody(dbPlan)))
	}
	zeroFile := func(f *backup.FileEntry) bool { return dbPlan.ZeroFile(f.Path, f.TablespaceOID) }
	var zeroedFiles int

	// 3. Pre-flight target directory checks.
	if err := preflightTarget(opts.TargetDir, opts.AllowOverwrite, m.SystemIdentifier, opts.AllowForeignCluster); err != nil {
		return nil, err
	}
	// A target holding a checkpoint for THIS backup is a resume: its
	// tablespace dirs legitimately hold what the interrupted attempt
	// already wrote (and checkpointed). Refusing them made such a
	// restore impossible to resume; clearing them under --force would
	// delete files the checkpoint says are done. A checkpoint for a
	// different backup is refused loudly further down (3a).
	if !resumesBackup(opts.TargetDir, m.BackupID) {
		if err := preflightTablespaceTargets(
			tablespaceDestinations(m, opts.TablespaceRemap), opts.AllowOverwrite); err != nil {
			return nil, err
		}
	}
	if err := os.MkdirAll(opts.TargetDir, 0o700); err != nil {
		return nil, output.NewError("internal",
			fmt.Sprintf("restore: mkdir target: %v", err)).Wrap(err)
	}

	// 3a. Checkpoint resume — if a previous restore into this same
	// target dir crashed mid-way, a `.pg_hardstorage_restore_state.json`
	// file lists the files it had already fully materialised. Skip
	// those during this run; the chunks are already on disk.
	//
	// The checkpoint must match the current backup ID — resuming into
	// a target that holds bytes from a different backup would corrupt
	// the data dir. We refuse loudly when that mismatch shows up;
	// "wrong target dir" is what the operator wants to see, not a
	// silent half-from-X half-from-Y mix.
	cp, done, err := LoadCompleted(opts.TargetDir, 0)
	if err != nil {
		return nil, output.NewError("restore.checkpoint_load_failed",
			fmt.Sprintf("restore: load checkpoint: %v", err)).Wrap(err)
	}
	// done is the bounded (spilling) set of already-materialised files;
	// nil when this is a fresh restore. See CompletedKeys.
	defer done.Close()
	resumed := cp != nil
	if resumed && cp.BackupID != "" && cp.BackupID != m.BackupID {
		return nil, output.NewError("conflict.checkpoint_mismatch",
			fmt.Sprintf("restore: checkpoint at %s belongs to backup %q, not %q",
				opts.TargetDir, cp.BackupID, m.BackupID)).
			WithSuggestion(&output.Suggestion{
				// The safe default is RESUMING the interrupted restore
				// (its backup ID is the positional argument) — never
				// steer an operator or automation toward `rm -rf` of a
				// directory that may hold their partially-restored data.
				Human: fmt.Sprintf("to resume the interrupted restore, re-run with its backup ID: `pg_hardstorage restore %s %s --target %s`; only if you deliberately want a FRESH restore of a different backup, remove the target directory first",
					m.Deployment, cp.BackupID, opts.TargetDir),
				Command: fmt.Sprintf("pg_hardstorage restore %s %s --target %s",
					m.Deployment, cp.BackupID, opts.TargetDir),
			})
	}
	var resumedBytes int64
	var resumedChunks int
	if resumed {
		resumedBytes = cp.BytesWritten
		resumedChunks = cp.ChunksFetched
		emit(output.NewEvent(output.SeverityNotice, "restore", "resumed").
			WithSubject(output.Subject{Deployment: opts.Deployment, BackupID: opts.BackupID}).
			WithBody(map[string]any{
				"target":          opts.TargetDir,
				"completed_files": done.Len(),
				"resumed_bytes":   resumedBytes,
				"resumed_chunks":  resumedChunks,
				"started_at":      cp.StartedAt.Format(time.RFC3339),
			}))
	}
	// --force into a non-empty target means "replace": the flag's help
	// promises "the existing contents will be deleted irrecoverably."
	// Honor that literally by clearing the target before materializing,
	// so a previous occupant's stale files can't be left mixed with the
	// restored backup (a datadir PG could start as silently corrupt).
	// Only when NOT resuming — a resume's partial files + checkpoint are
	// ours to keep, and the checkpoint-mismatch gate above already
	// refused a different backup's leftovers. preflightTarget's
	// running-PG / foreign-cluster gates already ran. See round-3 #1.
	if opts.AllowOverwrite && !resumed {
		if err := clearDirContents(opts.TargetDir); err != nil {
			return nil, output.NewError("restore.target_clear_failed",
				fmt.Sprintf("restore: clear --force target %q: %v", opts.TargetDir, err)).Wrap(err)
		}
	}

	cpInit := Checkpoint{
		Schema:        SchemaCheckpoint,
		BackupID:      m.BackupID,
		Deployment:    m.Deployment,
		TargetDir:     opts.TargetDir,
		StartedAt:     orResumeTime(resumed, cp, startedAt),
		BytesWritten:  resumedBytes,
		ChunksFetched: resumedChunks,
	}
	var cw *CheckpointWriter
	if resumed {
		// Extend the existing completed-files log (migrating a legacy
		// inline list) rather than re-seeding it from memory.
		cpInit.CompletedLogBytes, cpInit.CompletedCount = cp.CompletedLogBytes, cp.CompletedCount
		cpInit.legacyInline = cp.legacyInline
		if cw, err = ResumeCheckpointWriter(opts.TargetDir, cpInit, 0); err != nil {
			return nil, output.NewError("restore.checkpoint_load_failed",
				fmt.Sprintf("restore: resume checkpoint: %v", err)).Wrap(err)
		}
	} else {
		cw = NewCheckpointWriter(opts.TargetDir, cpInit, 0)
	}

	emit(output.NewEvent(output.SeverityInfo, "restore", "started").
		WithSubject(output.Subject{Deployment: opts.Deployment, BackupID: opts.BackupID}).
		WithBody(map[string]any{"target": opts.TargetDir, "resumed": resumed}))

	// 4. Materialise every file. Skip files already in the checkpoint.
	matCtx, matSpan := tracing.Tracer().Start(ctx, "restore.materialise",
		trace.WithAttributes(
			attribute.Int("file_count_total", m.NumFiles()),
			attribute.Int("file_count_already_done", done.Len()),
		))
	var bytesWritten int64 = resumedBytes
	var chunksFetched int = resumedChunks
	// Resolve each non-default tablespace's on-disk destination once so
	// tablespace files land at their real location (consistent with the
	// tablespace_map we write below), not flattened under PGDATA root.
	tsDests := tablespaceDestRoots(m, opts.TablespaceRemap)
	walkErr := materializeAllZeroing(matCtx, cas, m, !opts.ScratchTarget, zeroFile,
		func(f *backup.FileEntry) (string, bool, error) {
			// Checkpoint identity is (tablespace, path): two tablespaces
			// can carry the same relative path, so keying resume on the
			// bare path would wrongly skip a not-yet-written file.
			fkey := checkpointKey(f)
			destRoot, err := fileDestRoot(opts.TargetDir, tsDests, f.TablespaceOID)
			if err != nil {
				return "", false, err
			}
			// A file to be zeroed is always (re)written: zeroing is
			// cheap, and the checkpoint never records zeroed files (see
			// the done callback), so a resume under a different
			// selection can never mistake a zeroed file for data.
			if done.Has(fkey) && !zeroFile(f) {
				if err := done.Err(); err != nil {
					return "", false, fmt.Errorf("resume set: %w", err)
				}
				// Cheap on-disk revalidation before trusting the
				// checkpoint. After an OS crash / power loss the journal
				// can persist the checkpoint's rename while dropping the
				// dentries of files fsynced into OTHER directories (their
				// parents were never dir-fsynced) — the checkpoint then
				// claims files the filesystem lost. Blindly skipping them
				// yielded a datadir with missing relation files: silently
				// corrupt for TDE / pre-manifest sources (their verify leg
				// is skipped), and a wedged retry loop otherwise (the L2
				// verify failed but the "completed" file was never
				// re-materialised). A stat + size compare is O(#files)
				// and negligible next to chunk fetches.
				if st, serr := os.Stat(filepath.Join(destRoot, filepath.FromSlash(f.Path))); serr == nil && st.Size() == f.Size {
					return "", true, nil
				}
				// Missing or wrong size: re-materialise (each file is visited
				// once, so the stale claim needs no removal from the set).
			}
			return destRoot, false, nil
		},
		func(f *backup.FileEntry, n int64, k int) error {
			if zeroFile(f) {
				zeroedFiles++
				return nil
			}
			bytesWritten += n
			chunksFetched += k
			if err := cw.MarkFileDone(checkpointKey(f), n, k); err != nil {
				return output.NewError("restore.checkpoint_write_failed",
					fmt.Sprintf("restore: write checkpoint: %v", err)).Wrap(err)
			}
			return nil
		})
	if walkErr == nil {
		walkErr = ctx.Err()
	}
	if walkErr != nil {
		// Best-effort flush of what we did manage so the next resume
		// picks up here. A flush failure is non-fatal — the original
		// error is what the caller needs to see.
		_ = cw.Flush()
		var oe *output.Error
		if !errors.As(walkErr, &oe) && !errors.Is(walkErr, context.Canceled) && !errors.Is(walkErr, context.DeadlineExceeded) {
			walkErr = fmt.Errorf("restore: %w", walkErr)
		}
	}
	_ = done.Close() // release the resume set's heap and spill files
	if walkErr != nil {
		matSpan.SetStatus(codes.Error, walkErr.Error())
		matSpan.End()
		span.SetStatus(codes.Error, walkErr.Error())
		return nil, walkErr
	}
	matSpan.SetAttributes(
		attribute.Int64("bytes_written", bytesWritten),
		attribute.Int("chunks_fetched", chunksFetched),
	)
	matSpan.End()
	// Final flush so any post-1GiB-but-pre-end progress lands.
	if err := cw.Flush(); err != nil {
		return nil, output.NewError("restore.checkpoint_write_failed",
			fmt.Sprintf("restore: final checkpoint write: %v", err)).Wrap(err)
	}

	// 4b. Re-create every directory PG emitted as a tar
	// TypeDir entry.  Required so EMPTY dirs (pg_wal/,
	// pg_dynshmem/, pg_notify/, pg_replslot/, pg_serial/,
	// pg_snapshots/, pg_stat/, pg_stat_tmp/, pg_subtrans/,
	// pg_tblspc/, pg_twophase/) come back from a backup;
	// MkdirAll-from-file-parent in step 4 only creates dirs
	// that contain at least one regular file, so without this
	// the restored datadir is missing pg_wal/ and PG refuses
	// to start.  Idempotent: MkdirAll is a no-op on existing
	// dirs.  Pre-fix manifests have m.Dirs == nil and the
	// loop is a no-op for them — newer agents can read older
	// manifests cleanly, just without the empty-dir fix's
	// benefit (matches the regression the user hit).
	for _, d := range m.Dirs {
		if d.Path == "" {
			continue
		}
		// Same tablespace-aware resolution as files: a non-default
		// tablespace's (possibly empty) dirs live under the
		// tablespace's real location, not under PGDATA root.
		dirRoot, err := fileDestRoot(opts.TargetDir, tsDests, d.TablespaceOID)
		if err != nil {
			return nil, fmt.Errorf("restore: dir %s: %w", d.Path, err)
		}
		full, err := safeJoinTarget(dirRoot, d.Path)
		if err != nil {
			return nil, fmt.Errorf("restore: dir %s: %w", d.Path, err)
		}
		mode := stdfs.FileMode(d.Mode).Perm()
		if mode == 0 {
			mode = 0o700
		}
		if err := os.MkdirAll(full, mode); err != nil {
			return nil, fmt.Errorf("restore: mkdir %s: %w", d.Path, err)
		}
		// MkdirAll honours umask + only creates with the
		// supplied mode for fresh dirs; an existing dir keeps
		// its current permissions.  Apply explicit chmod so a
		// resumed restore over a directory with the wrong
		// mode (e.g. group-readable PGDATA root) is corrected.
		if err := os.Chmod(full, mode); err != nil {
			// Non-fatal: filesystems that don't support modes
			// (rare in PG datadir hosting) shouldn't fail the
			// restore.  Log later; for now just continue.
			_ = err
		}
	}

	// 5. Materialise the special files (backup_label always; tablespace_map
	//    only when populated).
	if m.BackupLabel != "" {
		if err := writeSpecial(opts.TargetDir, "backup_label", []byte(m.BackupLabel)); err != nil {
			return nil, err
		}
	}
	if m.TablespaceMap != "" {
		// Apply operator-supplied tablespace remap to the
		// manifest's recorded paths, if any. Empty remap
		// returns the body unchanged.
		body := opts.TablespaceRemap.Apply(m.TablespaceMap)
		if err := writeSpecial(opts.TargetDir, "tablespace_map", []byte(body)); err != nil {
			return nil, err
		}
	}

	// Materialise PG's own backup_manifest so external tools
	// (operator-run pg_verifybackup, recovery drill's docker
	// sandbox, pg_combinebackup) can validate the restored data
	// dir without needing the pg_hardstorage manifest blob.
	// Surfaced by L8_recovery_drill_latest in the 2026-05-15
	// CLI scenario sweep — the drill restored cleanly but its
	// sandboxed pg_verifybackup then failed with
	//   pg_verifybackup: error: could not open file
	//   "/var/lib/postgresql/data/backup_manifest":
	//   No such file or directory.
	// We've been carrying the PGBackupManifest field in the
	// manifest since v0.5 specifically for incremental-chain
	// pg_combinebackup, but the standalone-restore path never
	// wrote it back to disk.  Backups taken pre-PGBackupManifest
	// have an empty field; skipping the write is safe — external
	// tools will then report the same not-found error the
	// operator would see in production, which is the honest
	// signal.
	if len(m.PGBackupManifest) > 0 {
		if err := writeSpecial(opts.TargetDir, "backup_manifest", m.PGBackupManifest); err != nil {
			return nil, err
		}
	}

	// 5b. Create the pg_tblspc/<oid> symlinks pointing at each
	// non-default tablespace's restored location. pg_basebackup creates
	// these; our restore must too, and BEFORE the L2 verify below —
	// pg_verifybackup (and later PG startup) resolves a tablespace file's
	// pg_tblspc/<oid>/... path through this link, so without it the files
	// sit at their mapped location but pg_tblspc/ is empty and verify
	// fails "file missing from restored datadir" (issue #50). The link
	// targets the SAME path tablespace_map records, so it stays
	// consistent with what PG reads at recovery.
	if err := writeTablespaceSymlinks(opts.TargetDir, tsDests); err != nil {
		return nil, err
	}

	// L2 — in-process pg_verifybackup.  Hash every file PG
	// recorded in its backup_manifest and compare to the
	// recorded checksum.  Catches missing / truncated /
	// silently-corrupted files that L1's manifest invariants
	// don't (those are about OUR manifest's shape; this is
	// about source-vs-restored byte equality).  Soft-skips
	// only when the backup didn't carry PG's manifest at all
	// (pre-backups), in which case we record a notice
	// so operators see the gap in the audit log.
	//
	// TDE skip: PG's backup_manifest records SHA-256 checksums
	// over PLAINTEXT bytes (the in-buffer-cache view at
	// pg_basebackup time).  Under TDE the bytes ON DISK are
	// ciphertext until a TDE-capable target PG reads them.  An
	// in-process hash over the restored ciphertext bytes can
	// NEVER match the manifest's plaintext hash; running the
	// gate would only produce a misleading "verify failed"
	// against a perfectly-correct restore.  We skip and log a
	// notice that names the reason so the audit trail still
	// shows the operator made an informed choice.  The honest
	// validation under TDE happens later: boot the restored
	// data dir against a TDE-capable PG instance with key
	// access; that PG runs ITS pg_verifybackup over decrypted
	// pages.  See docs/explanation/tde-awareness.md.
	if m.SourceTDE != nil {
		emit(output.NewEvent(output.SeverityNotice, "restore", "verifybackup_skipped_tde").
			WithSubject(output.Subject{Deployment: m.Deployment, BackupID: m.BackupID}).
			WithBody(map[string]any{
				"reason": "source PG had TDE enabled at backup time; restored bytes are ciphertext and PG's plaintext checksums cannot match in-process. Boot the restored datadir under a TDE-capable PG with key access to run a meaningful pg_verifybackup.",
				"engine": m.SourceTDE.Engine,
			}))
	} else if vbRes, err := verifybackup.VerifyWithOptions(ctx, m.PGBackupManifest, opts.TargetDir, verifybackup.Options{
		// Zeroed files of excluded databases: present + right size,
		// but their checksum cannot match by design.
		SizeOnly: func(rel string) bool { return dbPlan.ZeroFile(rel, 0) },
	}); err != nil {
		if errors.Is(err, verifybackup.ErrNoManifest) {
			emit(output.NewEvent(output.SeverityNotice, "restore", "verifybackup_skipped_no_manifest").
				WithSubject(output.Subject{Deployment: m.Deployment, BackupID: m.BackupID}).
				WithBody(map[string]any{
					"reason": "backup pre-dates Manifest.PGBackupManifest field; in-process verifybackup unavailable",
				}))
		} else if errors.Is(err, verifybackup.ErrEmptyManifest) {
			// Deliberately a failure, not a skip. An absent manifest is
			// a legacy backup; a manifest that PARSES and lists nothing
			// is a broken one, and letting it through would emit
			// "verifybackup_ok" over a gate that hashed zero files.
			return nil, output.NewError("restore.verifybackup_empty_manifest",
				fmt.Sprintf("restore: %v", err)).Wrap(err).
				WithSuggestion(&output.Suggestion{
					Human: "the backup's captured PG backup_manifest lists no files, so the restore's integrity gate cannot check anything. Verify the source backup (`pg_hardstorage verify <deployment> <backup-id>`) before trusting this datadir.",
				})
		} else {
			return nil, output.NewError("restore.verifybackup_failed",
				fmt.Sprintf("restore: %v", err)).Wrap(err)
		}
	} else if vbRes != nil {
		emit(output.NewEvent(output.SeverityInfo, "restore", "verifybackup_ok").
			WithSubject(output.Subject{Deployment: m.Deployment, BackupID: m.BackupID}).
			WithBody(map[string]any{
				"files_checked":   vbRes.FilesChecked,
				"files_size_only": vbRes.FilesSizeOnly,
				"bytes_hashed":    vbRes.BytesHashed,
				"algorithm":       vbRes.Algorithm,
			}))
	}

	// 5a. Checkpoint clear — the data dir is now fully materialised,
	// so the bookkeeping file is no longer useful. Clear it so the
	// next restore into this dir doesn't think it's resuming.
	// Recovery files write AFTER this; a crash between the clear and
	// the recovery write leaves the operator with a fully-
	// materialised but not-yet-armed-for-PITR data dir — easy to
	// recover from manually.
	if err := cw.Clear(); err != nil {
		emit(output.NewEvent(output.SeverityWarning, "restore", "checkpoint_clear_failed").
			WithBody(map[string]any{"error": err.Error()}))
	}

	// 6. PITR plumbing. recovery.signal + recovery_* GUCs in
	//    postgresql.auto.conf go in last so the data dir is fully
	//    materialised before PG sees it.
	if opts.Recovery != nil && opts.Recovery.Enable {
		if err := WriteRecoveryFiles(opts.TargetDir, *opts.Recovery); err != nil {
			return nil, output.NewError("restore.recovery_write",
				fmt.Sprintf("restore: write recovery files: %v", err)).Wrap(err)
		}
		emit(output.NewEvent(output.SeverityInfo, "restore", "recovery_armed").
			WithSubject(output.Subject{Deployment: m.Deployment, BackupID: m.BackupID}).
			WithBody(map[string]any{
				"target_lsn":  opts.Recovery.TargetLSN,
				"target_time": formatRecoveryTime(opts.Recovery.TargetTime),
				"target_name": opts.Recovery.TargetName,
				"action":      defaultIfEmpty(opts.Recovery.Action, "pause"),
				"timeline":    defaultIfEmpty(opts.Recovery.Timeline, "latest"),
				"inclusive":   opts.Recovery.Inclusive,
			}))
	} else {
		// 6b. NON-PITR ("restore latest known good") still needs
		// a signal file + restore_command so the cluster can reach
		// consistency on startup.  A pg_hardstorage backup snapshots
		// PGDATA live, so the restored pg_control records a
		// checkpoint LSN whose trailing WAL segment isn't bundled
		// into the restored pg_wal/.  Without restore_command, PG
		// sits in standby waiting forever; this was the dominant
		// failure cluster in soak testing (10 of 16 soak cells + the
		// test-wal-stream-suite assert).  Writing standby.signal +
		// recovery_target='immediate' + a `<agent> wal fetch` restore_command
		// here means downstream cluster-start gates — postverify,
		// the testkit's sandbox, the operator's own `pg_ctl start`
		// after `pg_hardstorage restore` — all just work.
		if err := WriteAutoRecovery(opts.TargetDir, m.Deployment, opts.RepoURL, m.SystemIdentifier); err != nil {
			return nil, output.NewError("restore.auto_recovery_write",
				fmt.Sprintf("restore: stage auto-recovery: %v", err)).Wrap(err)
		}
		emit(output.NewEvent(output.SeverityInfo, "restore", "auto_recovery_armed").
			WithSubject(output.Subject{Deployment: m.Deployment, BackupID: m.BackupID}).
			WithBody(map[string]any{
				"signal":          "standby.signal",
				"recovery_target": "immediate",
				"restore_command": "wired",
			}))
	}

	// L2b — external pg_verifybackup, strictly BEFORE the L3 boot
	// test below (see Options.PGVerifyBackup).
	pgVerify, refused, pgvErr := runPGVerifyGate(ctx, opts.PGVerifyBackup, m, opts.TargetDir,
		excludedDBDirs(opts.TargetDir, dbPlan)...)
	if pgvErr != nil {
		return refused, pgvErr
	}

	// L3 — post-restore cluster-start smoke test.  Catches
	// the issue-#7-class bug class (empty PGDATA dirs missing,
	// permissions broken, tablespace symlinks dangling) that
	// L1 + L2 cannot see.  See postverify package docstring.
	//
	// Library default is OFF — callers building synthetic
	// manifests (most unit tests) shouldn't trigger a real
	// pg_ctl probe.  The CLI flips the default to "auto" so
	// operators get the gate without opting in.
	if opts.VerifyMode == "" {
		opts.VerifyMode = string(postverify.ModeOff)
	}
	if mode, perr := postverify.ParseMode(opts.VerifyMode); perr != nil {
		return nil, output.NewError("restore.verify_mode_invalid",
			"restore: "+perr.Error()).Wrap(perr)
	} else if mode != postverify.ModeOff {
		recoveryArmed := opts.Recovery != nil && opts.Recovery.Enable
		pvRes, err := postverify.Verify(ctx, postverify.Options{
			Mode:           mode,
			PGUser:         opts.StartCheckUser,
			DataDir:        opts.TargetDir,
			PGMajorVersion: m.PGVersion,
			RecoveryArmed:  recoveryArmed,
			RepoURL:        opts.RepoURL,
			Deployment:     m.Deployment,
			SeedSysID:      m.SystemIdentifier,
			// Excluded databases cannot be dumped (zeroed relations).
			ExcludeDatabases: dbPlan.ExcludedNames(),
		})
		if err != nil {
			return nil, output.NewError("restore.postverify_failed",
				fmt.Sprintf("restore: %v", err)).Wrap(err)
		}
		if pvRes.Skipped {
			emit(output.NewEvent(output.SeverityWarning, "restore", "postverify_skipped").
				WithSubject(output.Subject{Deployment: m.Deployment, BackupID: m.BackupID}).
				WithBody(map[string]any{
					"reason": pvRes.SkipReason,
					"mode":   string(mode),
					"hint":   postverifySkipHint(pvRes.SkipReason),
				}))
		} else {
			body := map[string]any{
				"mode":           string(mode),
				"start_ms":       pvRes.StartDuration.Milliseconds(),
				"queries_ran":    pvRes.QueriesRan,
				"recovery_armed": recoveryArmed,
			}
			if pvRes.DumpRan {
				body["dump_ran"] = true
				body["dump_ms"] = pvRes.DumpDuration.Milliseconds()
			}
			emit(output.NewEvent(output.SeverityInfo, "restore", "postverify_ok").
				WithSubject(output.Subject{Deployment: m.Deployment, BackupID: m.BackupID}).
				WithBody(body))
		}
	}

	stoppedAt := time.Now().UTC()
	res = &Result{
		BackupID:          m.BackupID,
		Deployment:        m.Deployment,
		TargetDir:         opts.TargetDir,
		FileCount:         m.NumFiles(),
		BytesWritten:      bytesWritten,
		ChunksFetched:     chunksFetched,
		BackupLabelSize:   len(m.BackupLabel),
		TablespaceMapSize: len(m.TablespaceMap),
		StartedAt:         startedAt,
		StoppedAt:         stoppedAt,
		Duration:          stoppedAt.Sub(startedAt),
		Verify:            pgVerify,
		DatabaseSelection: newDatabaseSelection(dbPlan, zeroedFiles),
	}
	emit(output.NewEvent(output.SeverityInfo, "restore", "completed").
		WithSubject(output.Subject{Deployment: m.Deployment, BackupID: m.BackupID}).
		WithBody(map[string]any{
			"file_count":     res.FileCount,
			"bytes_written":  res.BytesWritten,
			"chunks_fetched": res.ChunksFetched,
			"duration_ms":    res.Duration.Milliseconds(),
		}))

	// Append a restore.complete record to the hash-chained audit
	// log. Best-effort: a write failure here doesn't fail the
	// restore — the bytes are on disk, the operator's job is done.
	// We surface the warning through OnEvent so monitoring sees the
	// gap, and `audit verify-chain` will surface a sequence skip.
	auditStore := audit.NewStoreWithRetention(sp, repoMeta.WORM)
	auditEv := &audit.Event{
		Action: "restore.complete",
		Actor:  opts.Actor,
		Tenant: m.Tenant,
		Subject: audit.Subject{
			Deployment: m.Deployment,
			BackupID:   m.BackupID,
			Tenant:     m.Tenant,
			Repo:       opts.RepoURL,
		},
		Body: map[string]any{
			"target_dir":     opts.TargetDir,
			"file_count":     res.FileCount,
			"bytes_written":  res.BytesWritten,
			"chunks_fetched": res.ChunksFetched,
			"duration_ms":    res.Duration.Milliseconds(),
			"resumed":        resumed,
			"recovery_armed": opts.Recovery != nil && opts.Recovery.Enable,
		},
	}
	if dbPlan != nil {
		auditEv.Body["db_selection"] = dbSelectionEventBody(dbPlan)
	}
	if err := auditStore.Append(ctx, auditEv); err != nil {
		emit(output.NewEvent(output.SeverityWarning, "restore", "audit_append_failed").
			WithSubject(output.Subject{Deployment: m.Deployment, BackupID: m.BackupID}).
			WithBody(map[string]any{"error": err.Error()}))
	}
	return res, nil
}

// validateOptions enforces required fields and surfaces structured
// usage errors.
func validateOptions(o *Options) error {
	if o.FetchConcurrency < 0 || o.FetchConcurrency > repo.MaxFetchConcurrency {
		return output.NewError("usage.bad_flag",
			fmt.Sprintf("restore: FetchConcurrency %d is outside 1..%d", o.FetchConcurrency, repo.MaxFetchConcurrency)).Wrap(output.ErrUsage)
	}
	if o.RepoURL == "" {
		return output.NewError("usage.missing_repo_url",
			"restore: RepoURL is required").Wrap(output.ErrUsage)
	}
	if o.Deployment == "" {
		return output.NewError("usage.missing_deployment",
			"restore: Deployment is required").Wrap(output.ErrUsage)
	}
	if o.BackupID == "" {
		return output.NewError("usage.missing_backup_id",
			"restore: BackupID is required").Wrap(output.ErrUsage)
	}
	if o.TargetDir == "" {
		return output.NewError("usage.missing_target_dir",
			"restore: TargetDir is required").Wrap(output.ErrUsage)
	}
	// Canonical form for every path derived from it: with a trailing
	// slash, the chain path's sibling "<target>.pgcombine-staging"
	// became "<target>/.pgcombine-staging" — inside the target — and
	// the final rename into place failed with EINVAL.
	o.TargetDir = filepath.Clean(o.TargetDir)
	if err := o.Databases.Validate(); err != nil {
		return output.NewError("usage.bad_db_selection", "restore: "+err.Error()).Wrap(output.ErrUsage)
	}
	if o.Verifier == nil {
		return output.NewError("usage.missing_verifier",
			"restore: Verifier is required (we don't restore from unverified manifests)").
			Wrap(output.ErrUsage)
	}
	return nil
}

// preflightTarget refuses to write into an existing non-empty
// directory unless AllowOverwrite, with one inviolable
// exception: a target whose `postmaster.pid` names a LIVE
// PostgreSQL process is refused unconditionally — `--force`
// over a running cluster's datadir corrupts the cluster
// instantly.  The operator must stop PG first.
//
// The triage produces five distinct outcomes (operator-
// visible structured error codes in parens):
//
//	empty / non-existent       → proceed (no error).
//	resume-eligible (only our
//	  checkpoint marker)       → proceed (resume of prior
//	                              attempt; the restore loop
//	                              re-validates the checkpoint
//	                              vs the requested backup).
//	postmaster.pid + live PID  → REFUSE always
//	                              (`preflight.target_running_postgres`).
//	PG_VERSION present         → REFUSE without --force, with
//	                              an upgraded message naming
//	                              the existing datadir
//	                              (`preflight.target_pg_datadir`).
//	other non-empty            → REFUSE without --force
//	                              (`preflight.target_not_empty`).
func preflightTarget(target string, allowOverwrite bool, expectedSystemID string, allowForeignCluster bool) error {
	info, err := os.Stat(target)
	if err != nil {
		if errors.Is(err, stdfs.ErrNotExist) {
			return nil
		}
		return output.NewError("preflight.target_stat",
			fmt.Sprintf("restore: stat target %q: %v", target, err)).Wrap(err)
	}
	if !info.IsDir() {
		return output.NewError("preflight.target_not_dir",
			fmt.Sprintf("restore: target %q exists but is not a directory", target))
	}
	entries, err := os.ReadDir(target)
	if err != nil {
		return output.NewError("preflight.target_read",
			fmt.Sprintf("restore: read target %q: %v", target, err)).Wrap(err)
	}
	if len(entries) == 0 {
		return nil
	}

	// Resume-eligible: dir contains our checkpoint marker.
	// The restore loop's checkpoint-match logic will refuse
	// loudly if the checkpoint disagrees with the requested
	// backup; silently allowing this case here is safe.
	hasOnlyCheckpoint, err := targetIsResumeEligible(target, entries)
	if err != nil {
		return output.NewError("preflight.checkpoint_check_failed",
			fmt.Sprintf("restore: cannot determine if %q is resume-eligible: %v", target, err)).
			Wrap(err).
			WithSuggestion(&output.Suggestion{
				Human: "fix the underlying error (often permissions on the target dir or its checkpoint file), then retry",
			})
	}
	if hasOnlyCheckpoint {
		return nil
	}

	// CRITICAL: refuse to overwrite a running cluster's
	// datadir even when --force is set.  postmaster.pid's
	// first line is the postmaster's PID; if that PID is
	// alive we'd be guaranteeing data loss.  No flag
	// overrides this — the operator stops PG first.
	pid, pmPresent := readPostmasterPID(target)
	if pid > 0 && processAlive(pid) {
		return output.NewError("preflight.target_running_postgres",
			fmt.Sprintf("restore: target %q has a running PostgreSQL (postmaster.pid PID=%d); refusing to overwrite", target, pid)).
			WithSuggestion(&output.Suggestion{
				Human:   fmt.Sprintf("stop PG first (e.g. `pg_ctl -D %s stop -m fast`), then retry. --force does NOT override this check.", target),
				Command: fmt.Sprintf("pg_ctl -D %s stop -m fast", target),
			})
	}
	// postmaster.pid is present but we couldn't extract a live/dead
	// verdict (unreadable / partially-written / corrupted first line).
	// We CANNOT prove PG is stopped, so we must not let --force
	// overwrite — that's the exact data-loss this gate exists to
	// prevent, and a malformed lockfile must not be a way around it.
	// A genuinely-stale file (PG really is down) is cleared by stopping
	// PG or removing the file, after which the restore proceeds.
	if pid == 0 && pmPresent {
		return output.NewError("preflight.target_postmaster_unverifiable",
			fmt.Sprintf("restore: target %q has a postmaster.pid we can't read or parse; cannot verify PostgreSQL is stopped, refusing to overwrite", target)).
			WithSuggestion(&output.Suggestion{
				Human:   fmt.Sprintf("confirm no PostgreSQL is running against %s and stop it if so (`pg_ctl -D %s stop -m fast`); if the cluster is definitely down, remove the stale postmaster.pid and retry. --force does NOT override this check.", target, target),
				Command: fmt.Sprintf("pg_ctl -D %s stop -m fast", target),
			})
	}

	if !allowOverwrite {
		// PG_VERSION + (stale) postmaster.pid + a directory
		// shaped like a real datadir → louder refusal so the
		// operator sees the consequence of --force before
		// they reach for it.
		if hasFile(entries, "PG_VERSION") {
			return output.NewError("preflight.target_pg_datadir",
				fmt.Sprintf("restore: target %q is an existing PostgreSQL datadir (PG_VERSION present); refusing to overwrite", target)).
				WithSuggestion(&output.Suggestion{
					Human: "verify this is the right path and that no service depends on the existing cluster, then either move the existing contents aside (`mv " + target + " " + target + ".pre-restore`) or pass --force to overwrite. The contents will be deleted irrecoverably.",
				})
		}
		return output.NewError("preflight.target_not_empty",
			fmt.Sprintf("restore: target %q is not empty (%d entries)", target, len(entries))).
			WithSuggestion(&output.Suggestion{
				Human: "either point --target at a fresh directory, move the existing contents aside, or pass --force to overwrite (the existing contents will be deleted irrecoverably).",
			})
	}

	// --force is set (we are about to overwrite). One last guard,
	// overridable only by the narrower --force-foreign: if the target is
	// itself a real datadir (PG_VERSION present) whose pg_control system
	// identifier differs from the backup's, the operator almost
	// certainly pointed --target at the WRONG, still-wanted cluster.
	// Destroying a different cluster is exactly the mistake --force
	// can't see, so refuse it here. See issue #100.
	if !allowForeignCluster && expectedSystemID != "" && hasFile(entries, "PG_VERSION") {
		if targetID, ok := readControlSystemIdentifier(target); ok && targetID != expectedSystemID {
			return output.NewError("preflight.target_foreign_cluster",
				fmt.Sprintf("restore: target %q is a DIFFERENT PostgreSQL cluster (pg_control system identifier %s != backup %s); refusing to overwrite even with --force", target, targetID, expectedSystemID)).
				WithSuggestion(&output.Suggestion{
					Human: "you likely pointed --target at the wrong, still-wanted cluster — double-check the path. If you really mean to overwrite a different cluster (e.g. repurposing hardware), pass --force-foreign.",
				})
		}
	}
	return nil
}

// readControlSystemIdentifier reads the database system identifier from
// <target>/global/pg_control. The identifier is ControlFileData's first
// field — a uint64 at offset 0 — which PostgreSQL deliberately keeps at
// the very front (pg_control_version sits 8 bytes in), so this is stable
// across PG majors and needs no version-specific layout knowledge. The
// control file is written in native byte order by the local server;
// pg_hardstorage targets little-endian platforms. Returns (decimal
// string, true) on success, ("", false) when the file is absent,
// unreadable, too short, or yields a zero identifier (not usable).
func readControlSystemIdentifier(target string) (string, bool) {
	body, err := os.ReadFile(filepath.Join(target, "global", "pg_control"))
	if err != nil || len(body) < 8 {
		return "", false
	}
	id := binary.LittleEndian.Uint64(body[:8])
	if id == 0 {
		return "", false
	}
	return strconv.FormatUint(id, 10), true
}

// clearDirContents removes every entry inside dir, leaving dir itself
// in place (so a mount point survives). Used to honor the documented
// --force contract — "the existing contents will be deleted
// irrecoverably" — by actually replacing the target rather than writing
// the backup over whatever was there (which would leave stale files
// from a previous occupant mixed with the restore: a silently-corrupt
// datadir). See data-loss audit round 3, path #1.
func clearDirContents(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
			return err
		}
	}
	return nil
}

// preflightTablespaceTargets guards the EXTERNAL directories a restore
// writes tablespace data into. preflightTarget only protects the main
// PGDATA; without this, a restore could overwrite another live/wanted
// cluster's tablespace, and a chain restore's pg_combinebackup requires
// those dirs to be empty/absent anyway. A non-empty target is refused
// unless allowOverwrite; with --force the dir is cleared (same contract
// as the main target). Absent or empty dirs pass untouched.
//
// It takes every resolved destination, not just the New side of each
// --tablespace-mapping. A tablespace the operator did NOT remap is
// restored to the absolute path recorded in the manifest — the source
// host's path — and that path can very well exist on this host: a
// re-restore into the same layout, a staging refresh, or simply two
// clusters using a conventional location. Guarding only remap targets
// left those completely unchecked:
//
//   - without --force the restore silently wrote over whatever was
//     there, so the SAFE invocation could still clobber tablespace data
//     while PGDATA itself was correctly refused;
//   - with --force the directory was not cleared, so files from the
//     previous occupant survived alongside the restored ones — the
//     mixed, silently-corrupt result that clearing the main target
//     exists to prevent;
//   - and none of it noticed a LIVE cluster, because the running-
//     postmaster check reads postmaster.pid from PGDATA and a
//     tablespace directory does not have one.
//
// See data-loss audit round 3, path #2.
func preflightTablespaceTargets(dirs []string, allowOverwrite bool) error {
	var occupied []string
	for _, dir := range dirs {
		info, err := os.Stat(dir)
		if err != nil {
			if errors.Is(err, stdfs.ErrNotExist) {
				continue // absent → pg_combinebackup / PG will create it
			}
			return output.NewError("preflight.tablespace_stat",
				fmt.Sprintf("restore: stat tablespace target %q: %v", dir, err)).Wrap(err)
		}
		if !info.IsDir() {
			return output.NewError("preflight.tablespace_not_dir",
				fmt.Sprintf("restore: tablespace target %q exists but is not a directory", dir))
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return output.NewError("preflight.tablespace_read",
				fmt.Sprintf("restore: read tablespace target %q: %v", dir, err)).Wrap(err)
		}
		if len(entries) == 0 {
			continue
		}
		if !allowOverwrite {
			return output.NewError("preflight.tablespace_not_empty",
				fmt.Sprintf("restore: tablespace target %q is not empty (%d entries); refusing to overwrite", dir, len(entries))).
				WithSuggestion(&output.Suggestion{
					Human: "point --tablespace-mapping at a fresh directory, move the existing contents aside, or pass --force to overwrite (the existing contents will be deleted irrecoverably).",
				})
		}
		occupied = append(occupied, dir)
	}
	for _, dir := range occupied {
		if err := clearDirContents(dir); err != nil {
			return output.NewError("restore.tablespace_clear_failed",
				fmt.Sprintf("restore: clear --force tablespace target %q: %v", dir, err)).Wrap(err)
		}
	}
	return nil
}

// readPostmasterPID returns the PID PG wrote to the first line of
// postmaster.pid plus whether the file was present at all.
//
//	pid > 0, present       — a usable PID (caller probes liveness)
//	pid == 0, present=true  — postmaster.pid EXISTS but couldn't be
//	                          read or parsed (permission, partial
//	                          write, corruption). The caller treats
//	                          this as "can't rule out a running
//	                          cluster" and refuses — distinguishing it
//	                          from absent is what makes the
//	                          running-PG gate fail CLOSED instead of
//	                          letting --force overwrite a live datadir
//	                          whose lockfile we merely failed to parse.
//	pid == 0, present=false — no postmaster.pid; not a locked datadir.
func readPostmasterPID(target string) (pid int, present bool) {
	body, err := os.ReadFile(filepath.Join(target, "postmaster.pid"))
	if err != nil {
		if errors.Is(err, stdfs.ErrNotExist) {
			return 0, false
		}
		// Present but unreadable (permission, transient I/O error).
		return 0, true
	}
	// First line is the PID; subsequent lines are
	// data-dir / port / socket-dir / start-time / shmem-key.
	lines := strings.SplitN(string(body), "\n", 2)
	if len(lines) == 0 {
		return 0, true
	}
	pid, err = strconv.Atoi(strings.TrimSpace(lines[0]))
	if err != nil || pid <= 0 {
		return 0, true // present but unparseable
	}
	return pid, true
}

// processAlive reports whether pid names a process that
// currently exists.  Uses Unix kill(2) with signal 0, which
// reports liveness without delivering a real signal.  On any
// platform without signal-0 semantics the call returns false;
// a true positive (live PG) is the case we care about — a
// false negative (live PG misclassified as dead) only allows
// `--force` to corrupt a running cluster, which is at most
// the pre-fix behaviour the operator already lived with.
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	// Signal 0 is the documented "is the process there?"
	// query on POSIX.  No signal is delivered; the only
	// effect is the kernel's reachability check.
	if err := proc.Signal(syscall.Signal(0)); err == nil {
		return true
	}
	// On EPERM the process exists but we don't have
	// permission to signal it — still alive, still must
	// refuse.  ESRCH means it's gone.
	return errors.Is(err, syscall.EPERM)
}

// hasFile reports whether the entries list contains a file
// (not a dir) named `name` at the top level of the target
// directory.  Used by the PG_VERSION sniff above.
func hasFile(entries []os.DirEntry, name string) bool {
	for _, e := range entries {
		if e.Name() == name && !e.IsDir() {
			return true
		}
	}
	return false
}

// targetIsResumeEligible reports whether the target dir's contents
// look like a previous restore that crashed mid-way: at minimum a
// checkpoint file is present, and every other entry is something
// the checkpoint says we already wrote.
//
// We're permissive: any presence of the checkpoint file is treated
// as resume-eligible, because the restore loop's own checkpoint-
// match logic will refuse loudly if the contents disagree with the
// requested backup. False positives here just defer the loud
// refusal to the restore loop, which is fine.
// resumesBackup reports whether target carries a restore checkpoint
// for backupID, i.e. this run resumes an interrupted restore of the
// same backup. An unreadable checkpoint is not a resume.
func resumesBackup(target, backupID string) bool {
	// Header only: the completed-files list is not needed (and at millions
	// of files not wanted) just to learn which backup the checkpoint is for.
	cp, err := scanState(filepath.Join(target, CheckpointFilename), func(string, bool) error { return nil })
	return err == nil && cp != nil && cp.BackupID == backupID
}

func targetIsResumeEligible(target string, entries []os.DirEntry) (bool, error) {
	for _, e := range entries {
		if e.Name() == CheckpointFilename {
			return true, nil
		}
	}
	return false, nil
}

// materializeFile creates the FileEntry's path under its resolved
// destination root and writes the chunks in order. The destination is
// opened with O_TRUNC so a retry over a non-empty target overwrites
// cleanly.
//
// destRoot is the directory the FileEntry's (root-relative) Path is
// joined onto: TargetDir for a default-tablespace file (OID 0), or the
// non-default tablespace's real on-disk location (from tablespace_map,
// after any operator remap) for a tablespace file. The join is
// escape-guarded relative to destRoot, so a tablespace file's Path
// still cannot climb out of its tablespace root.
//
// Returns (bytesWritten, chunksFetched, error). Named returns are
// load-bearing — the deferred Close-error capture writes back into
// `err` when Close itself fails.
func materializeFile(ctx context.Context, cas *repo.CAS, destRoot string, f *backup.FileEntry, durable bool) (bytesWritten int64, chunksFetched int, err error) {
	full, err := safeJoinTarget(destRoot, f.Path)
	if err != nil {
		return 0, 0, err
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return 0, 0, fmt.Errorf("mkdir parent: %w", err)
	}

	mode := stdfs.FileMode(f.Mode).Perm()
	if mode == 0 {
		mode = 0o600 // PG default for data files
	}
	dst, err := os.OpenFile(full, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return 0, 0, fmt.Errorf("open destination: %w", err)
	}
	// Close-error capture: a deferred plain `dst.Close()` swallows
	// any error Close itself raises (rare on Linux for plain files,
	// but possible on NFS / FUSE / quota-exhausted volumes — and
	// guaranteed if the kernel flushes a delayed write at Close
	// time). Wrap so a Close failure becomes the function's return
	// when nothing else has gone wrong.
	defer func() {
		if cerr := dst.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("close destination: %w", cerr)
		}
	}()

	// bytesWritten is the named return; the walk accumulates into it
	// directly so the deferred Close-error capture doesn't observe a
	// stale value through a shadowed local.
	//
	// Chunks are read ahead of the write position (issue #97: one read
	// at a time left a restore from an object store at 25-36 chunks/s)
	// and handed over in list order, so the file is still written front
	// to back.
	hashes := func(yield func(repo.Hash) bool) {
		for i := range f.Chunks {
			if !yield(f.Chunks[i].Hash) {
				return
			}
		}
	}
	err = cas.FetchOrdered(ctx, hashes, func(_ repo.Hash, body []byte, ferr error) error {
		ref := f.Chunks[chunksFetched]
		if ferr != nil {
			if cerr := ctx.Err(); cerr != nil {
				return cerr
			}
			return fmt.Errorf("fetch chunk %s: %w", ref.Hash, ferr)
		}
		if int64(len(body)) != ref.Len {
			return fmt.Errorf("chunk %s len mismatch: got %d, manifest says %d",
				ref.Hash, len(body), ref.Len)
		}
		// Defense in depth on the most catastrophic failure surface:
		// materializeFile writes chunks in slice order, so it must
		// confirm each chunk's declared Offset is exactly where we're
		// about to write it. Without this, a chunk list that is
		// reordered or gapped but still sums to the right total would
		// pass the size check below and produce a BYTE-SCRAMBLED file
		// with no error — silent restore corruption. Manifest.Validate
		// already enforces contiguity and restore re-runs it, so this
		// is belt-and-braces (same posture as the restore-side sysid
		// check) — but the byte-order of restored data is not
		// something to leave resting on a single upstream guard.
		if !chunkOffsetContiguous(ref.Offset, bytesWritten) {
			return fmt.Errorf("chunk %s offset=%d but the running write "+
				"position is %d — the chunk list is not contiguous in offset order; refusing "+
				"to write a byte-scrambled file", ref.Hash, ref.Offset, bytesWritten)
		}
		if _, err := dst.Write(body); err != nil {
			return fmt.Errorf("write chunk %s: %w", ref.Hash, err)
		}
		bytesWritten += int64(len(body))
		chunksFetched++
		return nil
	})
	if err != nil {
		return bytesWritten, chunksFetched, err
	}

	// Concatenated chunks must equal the declared file size. A
	// mismatch means the manifest is internally inconsistent — surface
	// loudly rather than silently produce a wrong-size file.
	if bytesWritten != f.Size {
		return bytesWritten, len(f.Chunks),
			fmt.Errorf("size mismatch: chunks total %d, manifest says %d", bytesWritten, f.Size)
	}

	if durable {
		if err := dst.Sync(); err != nil {
			return bytesWritten, len(f.Chunks), fmt.Errorf("fsync: %w", err)
		}
	}
	return bytesWritten, len(f.Chunks), nil
}

// materializeConcurrency is how many files materializeAll writes at
// once. Not derived from GOMAXPROCS: a file's cost is chunk fetches
// (storage round trips) and its fsync as much as SHA-256 and
// decompression, and those overlap across files whatever the core
// count.
const materializeConcurrency = 16

// materializeAll writes every file m lists, materializeConcurrency at
// a time (issue #90). Restore used to write one file at a time — fetch
// its chunks, verify, write, fsync, next — so a restore of a many-file
// PGDATA ran at one core and one fsync latency per file.
//
// The manifest walk stays on the calling goroutine. For each entry,
// plan returns the destination root, or skip for a file that needs no
// work (already restored, per the checkpoint). The entry is deep-copied
// before it crosses into a worker: a streamed manifest's entries are
// only valid during the EachFile callback.
//
// done runs once per written file, after the write (and, when durable,
// the fsync) has finished, serialised under a mutex — so a caller's
// counters and checkpoint marks need no locking of their own, and a
// file is never marked done before it is on disk. Files complete out
// of manifest order; the checkpoint records an exact set of completed
// files, so order does not matter to resume. Files still in flight
// when another fails are not marked and are rewritten on resume.
//
// The first error (plan, a write, done, or the walk itself) stops the
// walk, cancels the in-flight writes and is returned.
func materializeAll(ctx context.Context, cas *repo.CAS, m *backup.Manifest, durable bool,
	plan func(f *backup.FileEntry) (destRoot string, skip bool, err error),
	done func(f *backup.FileEntry, bytesWritten int64, chunksFetched int) error,
) error {
	return materializeAllZeroing(ctx, cas, m, durable, nil, plan, done)
}

// materializeAllZeroing is materializeAll where a file for which zero
// returns true is written as a zero-filled sparse file of its recorded
// size instead of being fetched (restore --db-include/--db-exclude);
// done then sees it with 0 bytes and 0 chunks. zero may be nil.
func materializeAllZeroing(ctx context.Context, cas *repo.CAS, m *backup.Manifest, durable bool,
	zero func(f *backup.FileEntry) bool,
	plan func(f *backup.FileEntry) (destRoot string, skip bool, err error),
	done func(f *backup.FileEntry, bytesWritten int64, chunksFetched int) error,
) error {
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()
	g, gctx := errgroup.WithContext(wctx)
	g.SetLimit(materializeConcurrency)
	var mu sync.Mutex
	walkErr := m.EachFile(gctx, func(f *backup.FileEntry) error {
		destRoot, skip, err := plan(f)
		if err != nil || skip {
			return err
		}
		if zero != nil && zero(f) {
			fz := *f
			fz.Chunks = nil
			g.Go(func() error {
				if err := writeZeroFile(destRoot, &fz, durable); err != nil {
					return fmt.Errorf("file %s: %w", fz.Path, err)
				}
				mu.Lock()
				defer mu.Unlock()
				return done(&fz, 0, 0)
			})
			return nil
		}
		fc := *f
		fc.Chunks = append([]backup.ChunkRef(nil), f.Chunks...)
		g.Go(func() error {
			n, k, err := materializeFile(gctx, cas, destRoot, &fc, durable)
			if err != nil {
				return fmt.Errorf("file %s: %w", fc.Path, err)
			}
			mu.Lock()
			defer mu.Unlock()
			return done(&fc, n, k)
		})
		return nil
	})
	if walkErr != nil {
		cancel()
	}
	werr := g.Wait()
	switch {
	case werr == nil:
		return walkErr
	case walkErr != nil && ctx.Err() == nil && errors.Is(werr, context.Canceled):
		// The walk failed first (plan, done's checkpoint write, the
		// manifest pass) and the workers only saw the cancel above.
		return walkErr
	default:
		// A worker failed first; the walk's error is then just the
		// cancellation that failure triggered.
		return werr
	}
}

// tablespaceDestRoots maps each non-default tablespace OID to the
// ABSOLUTE directory its files must be materialised under.  The
// mapping starts from the manifest's recorded Tablespace.Location
// (where the tablespace lived on the source cluster) and applies the
// operator's --tablespace-mapping remap so restore writes to the
// target-cluster path the operator chose — the SAME path the rewritten
// tablespace_map records, so PG's recovery-time pg_tblspc/ symlinks
// point at the bytes we actually wrote.
//
// A tablespace is "non-default" — and thus gets an entry here — only
// when its Location is an ABSOLUTE path.  PG reports the main data
// directory's archive with OID 0 and an EMPTY Location; some tooling
// records the implicit pg_default tablespace with its catalog OID
// (1663) and a non-absolute location like "pg_default".  Neither is a
// real external tablespace: their files belong under PGDATA root.
// Keying on "absolute Location" is the reliable discriminator (a real
// CREATE TABLESPACE always has an absolute directory) and keeps those
// PGDATA-root files routed to TargetDir via fileDestRoot's fallback.
// writeTablespaceSymlinks creates one pg_tblspc/<oid> symlink per
// non-default tablespace, each pointing at the location its files were
// materialised into (the value tablespaceDestRoots resolved, and the
// same path the on-disk tablespace_map records). pg_basebackup produces
// these links; a pg_hardstorage restore must too, or a tablespace file's
// pg_tblspc/<oid>/... path resolves nowhere — pg_verifybackup reports it
// "missing from restored datadir" and PG cannot open the tablespace
// (issue #50).
//
// Idempotent for a resumed restore: a link that already points at the
// right place is left alone; any other pre-existing entry at that path is
// replaced. The tablespace directory itself is ensured to exist so an
// EMPTY tablespace (no files, no dirs) still gets a usable link.
func writeTablespaceSymlinks(target string, tsDests map[uint32]string) error {
	if len(tsDests) == 0 {
		return nil
	}
	linkDir := filepath.Join(target, "pg_tblspc")
	if err := os.MkdirAll(linkDir, 0o700); err != nil {
		return output.NewError("restore.tablespace_symlink_failed",
			fmt.Sprintf("restore: create pg_tblspc dir: %v", err)).Wrap(err)
	}
	for oid, dest := range tsDests {
		// The tablespace's real directory must exist for the link to be
		// usable even when the tablespace held nothing at backup time.
		if err := os.MkdirAll(dest, 0o700); err != nil {
			return output.NewError("restore.tablespace_symlink_failed",
				fmt.Sprintf("restore: create tablespace %d directory %q: %v", oid, dest, err)).Wrap(err)
		}
		link := filepath.Join(linkDir, strconv.FormatUint(uint64(oid), 10))
		if fi, err := os.Lstat(link); err == nil {
			if fi.Mode()&os.ModeSymlink != 0 {
				if cur, rerr := os.Readlink(link); rerr == nil && cur == dest {
					continue // already correct — resumed restore
				}
			}
			if err := os.RemoveAll(link); err != nil {
				return output.NewError("restore.tablespace_symlink_failed",
					fmt.Sprintf("restore: replace pg_tblspc/%d: %v", oid, err)).Wrap(err)
			}
		}
		if err := os.Symlink(dest, link); err != nil {
			return output.NewError("restore.tablespace_symlink_failed",
				fmt.Sprintf("restore: symlink pg_tblspc/%d -> %q: %v", oid, dest, err)).Wrap(err)
		}
	}
	return nil
}

// TablespaceDestinations returns the directories this manifest will populate.
func TablespaceDestinations(m *backup.Manifest, remap TablespaceRemap) []string {
	return tablespaceDestinations(m, remap)
}

func tablespaceDestinations(m *backup.Manifest, remap TablespaceRemap) []string {
	seen := map[string]struct{}{}
	for _, dir := range tablespaceDestRoots(m, remap) {
		if dir != "" {
			seen[dir] = struct{}{}
		}
	}
	out := make([]string, 0, len(seen))
	for dir := range seen {
		out = append(out, dir)
	}
	sort.Strings(out)
	return out
}

func tablespaceDestRoots(m *backup.Manifest, remap TablespaceRemap) map[uint32]string {
	out := make(map[uint32]string, len(m.Tablespaces))
	for _, ts := range m.Tablespaces {
		if ts.OID == 0 || !filepath.IsAbs(ts.Location) {
			continue
		}
		dest := ts.Location
		if !remap.Empty() {
			// Reuse the tablespace_map rewrite logic so the path we
			// write to and the path PG reads from tablespace_map stay
			// identical.  Apply operates on "<oid> <path>" lines; feed
			// it a single synthetic line and read the path back.
			rewritten := remap.Apply(fmt.Sprintf("%d %s\n", ts.OID, ts.Location))
			if p := parseTablespaceMapLinePath(rewritten); p != "" {
				dest = p
			}
		}
		out[ts.OID] = dest
	}
	return out
}

// NonDefaultTablespaces returns the absolute locations a restore of m
// would write to OUTSIDE the target directory, one per tablespace.
//
// A restore places the main data directory under TargetDir, but a
// non-default tablespace lives at the absolute path recorded in the
// manifest and is restored THERE unless a remap redirects it. On the
// host the backup came from, that path is the live tablespace — so a
// restore without a mapping overwrites production data.
//
// Exported so callers that must refuse rather than clobber (the
// recovery drill) apply the same rule tablespaceDestRoots uses to
// choose destinations, instead of re-deriving "non-default" and
// drifting from it.
func NonDefaultTablespaces(m *backup.Manifest) []string {
	if m == nil {
		return nil
	}
	var out []string
	for _, ts := range m.Tablespaces {
		if ts.OID == 0 || !filepath.IsAbs(ts.Location) {
			continue
		}
		out = append(out, ts.Location)
	}
	return out
}

// parseTablespaceMapLinePath extracts the PATH from a single
// "<oid> <path>\n" tablespace_map line.  Returns "" when the line is
// malformed.  Used by tablespaceDestRoots to read back a remapped
// location without duplicating TablespaceRemap.Apply's line grammar.
func parseTablespaceMapLinePath(line string) string {
	line = strings.TrimRight(line, "\n")
	i := strings.Index(line, " ")
	if i <= 0 || i == len(line)-1 {
		return ""
	}
	return line[i+1:]
}

// fileDestRoot returns the directory a FileEntry's (root-relative)
// Path is joined onto.
//
//   - A file whose OID resolves to a real external tablespace (one
//     with an ABSOLUTE Location, present in dests) is materialised
//     under that tablespace's on-disk location — NOT flattened under
//     PGDATA root.  This is the core of the bug-3 fix.
//   - Every other file — OID 0 (the main data directory's archive) or
//     an OID that maps only to a PGDATA-root pseudo-tablespace like
//     pg_default (non-absolute location, absent from dests) — is
//     materialised under TargetDir, because its Path is already
//     PGDATA-relative.
func fileDestRoot(target string, dests map[uint32]string, oid uint32) (string, error) {
	if oid == 0 {
		return target, nil
	}
	if dest, ok := dests[oid]; ok {
		return dest, nil
	}
	// Non-zero OID with no absolute-location tablespace: PGDATA-root.
	return target, nil
}

// checkpointKey is the resume-checkpoint identity for a FileEntry.
// It composes the tablespace OID and the path so two tablespaces that
// carry the same relative path (their tars are both rooted at
// PG_<ver>_<cat>/...) get distinct checkpoint entries.  OID 0 (the
// default tablespace) yields "0\x00<path>" — stable and back-compat
// safe because pre-tablespace-fix restores only ever had OID-0 files.
func checkpointKey(f *backup.FileEntry) string {
	return fmt.Sprintf("%d\x00%s", f.TablespaceOID, f.Path)
}

// writeSpecial materialises one of the manifest's special files
// (backup_label, tablespace_map). Mode 0600 — PG runs as a single
// user and these files don't need group / world readability.
//
// Durability: these files determine PG's recovery behaviour on the
// next start.  fsutil.WriteFileSync flushes the file inode AND
// fsyncs the parent dir — without the parent-dir flush a power
// loss between WriteFile() returning and the dentry being flushed
// could erase the file's existence even though we believe we
// committed it.
func writeSpecial(target, name string, body []byte) error {
	full := filepath.Join(target, name)
	if err := fsutil.WriteFileSync(full, body, 0o600); err != nil {
		return fmt.Errorf("restore: write %s: %w", name, err)
	}
	return nil
}

// safeJoinTarget joins target + rel and refuses any result that escapes
// target via ".." or an absolute path.  Defence-in-depth against a
// malicious manifest whose FileEntry.Path contains traversal tokens —
// manifests are signed, so the threat is a malicious operator (or a key
// compromise) rather than an outside attacker, but the cost of the check
// is trivial and a refusal is much better than a silent write to /etc.
//
// SCOPE — this is a purely LEXICAL check (filepath.Clean + filepath.Rel);
// it does NOT resolve symlinks (no Lstat / EvalSymlinks).  It is sufficient
// today ONLY because restore creates no symlinks from manifest data
// (FileEntry/DirEntry carry no link target) and clears the target before
// materialising, so there is never an in-target symlink to write through.
// If a future change starts materialising symlinks from the manifest, this
// guard becomes INSUFFICIENT on its own — a symlink pointing outside the
// target plus a later write through it escapes the lexical check.  Such a
// change must additionally O_NOFOLLOW / lstat every path component, or
// validate symlink targets, before trusting this function.
//
// Implementation notes:
//
//   - filepath.Clean reduces ".." sequences against the literal join
//     before we compare; so "base/../foo" canonicalises to "foo"
//     under target — that's safe.  "../etc/passwd" canonicalises to
//     "../etc/passwd" relative to target, which is detected by the
//     prefix check.
//   - We reject absolute rel paths up front (Windows uses "C:\…",
//     POSIX uses "/…"); both would otherwise overwrite filepath.Join
//     and write outside target.
//   - filepath.Rel is the canonical "is X under Y?" tool: when rel
//     starts with ".." the path escapes; when err is non-nil the
//     paths are on different volumes (Windows) and we refuse.
func safeJoinTarget(target, rel string) (string, error) {
	if rel == "" {
		return "", fmt.Errorf("restore: empty file path in manifest")
	}
	if filepath.IsAbs(rel) {
		return "", fmt.Errorf("restore: refusing absolute path %q in manifest", rel)
	}
	full := filepath.Join(target, rel)
	cleanTarget := filepath.Clean(target)
	cleanFull := filepath.Clean(full)
	relCheck, err := filepath.Rel(cleanTarget, cleanFull)
	if err != nil {
		return "", fmt.Errorf("restore: path %q is on a different volume than target %q", rel, target)
	}
	if relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("restore: refusing path %q that escapes target %q", rel, target)
	}
	return cleanFull, nil
}

// formatRecoveryTime renders r as an empty string if zero, RFC3339
// otherwise. Used for event-body display only; the on-disk GUC value
// uses PG's preferred space-separated format.
func formatRecoveryTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// defaultIfEmpty returns def when s is "".
func defaultIfEmpty(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// mapRepoErr classifies repo.Open errors with the same taxonomy the
// backup runner uses. Keeping them consistent matters: scripts compare
// exit codes across both subcommands.
func mapRepoErr(url string, err error) error {
	if errors.Is(err, repo.ErrNotARepo) {
		return output.NewError("notfound.repo",
			fmt.Sprintf("restore: no pg_hardstorage repository at %s", storage.RedactURL(url))).Wrap(err)
	}
	return fmt.Errorf("restore: open repo: %w", err)
}

// mapManifestReadErr types a failed manifest read.
//
// A backup id that is not in the repository is a well-known,
// operator-caused condition — a typo, a rotated-away backup, a wrong
// deployment name — and every caller that lists backups can act on
// it. It used to surface as code "internal", the bucket for
// unclassified failures, so `restore db1 does-not-exist` was reported
// with the same code as a genuine tool bug, and shells that branch on
// the exit code got ExitError instead of ExitNotFound.
//
// Only a definitive storage-layer "no such object" is typed: a read
// that failed for any other reason (permission, I/O, a signature
// mismatch) genuinely is something else, and must keep its own error.
func mapManifestReadErr(verb, deployment, backupID string, err error) error {
	if errors.Is(err, storage.ErrNotFound) {
		return output.NewError("notfound.backup",
			fmt.Sprintf("%s: no backup %q for deployment %q in this repository",
				verb, backupID, deployment)).
			WithSuggestion(&output.Suggestion{
				Human:   "list what the repository actually holds, then re-run with an id from that list",
				Command: fmt.Sprintf("pg_hardstorage list %s", deployment),
			}).Wrap(err)
	}
	return fmt.Errorf("%s: read manifest %s/%s: %w", verb, deployment, backupID, err)
}

// restoreIncrementalChain implements PG 17+ incremental-chain
// restore. The leaf manifest's parent_backup_id walks back to the
// full anchor via combine.Build; each link is materialised into its
// own staging dir; pg_combinebackup merges them into TargetDir.
//
// The flow is intentionally distinct from the regular full-restore
// path:
//
//   - Pre-flight pg_combinebackup BEFORE any I/O so a missing binary
//     fails fast instead of after a long materialisation.
//
//   - Each chain link materialises in full (file content + backup_label
//
//   - tablespace_map + PG's own backup_manifest); pg_combinebackup
//     refuses any input dir without the latter.
//
//   - TargetDir must NOT pre-exist when pg_combinebackup runs (the
//     binary creates it). When the operator passed an empty existing
//     dir we remove it post-preflight; non-empty + AllowOverwrite=false
//     was already refused by preflightTarget.
//
//   - Per-link checkpoint resume IS supported (audit).
//     Each chain link materialises into a stable staging
//     directory under ChainStagingRoot (default: os.TempDir
//     keyed on deployment + leaf_backup_id).  After each
//     successful materialise we drop a chainLinkCompleteFilename
//     marker that records the link's BackupID + chunk count.
//     On re-entry, links whose marker matches the current
//     manifest are skipped — only links whose marker is missing
//     or mismatched re-run.
//
//     Cleanup happens only on full success (pg_combinebackup
//     completes).  Failures preserve staging for the next
//     attempt.  Operators force a fresh start with
//     ResetChainStaging=true / --reset-chain-staging.
//
//     pg_combinebackup itself remains end-to-end (the merge
//     step is atomic from PG's perspective); resume only
//     applies to the materialisation phase, which is the
//     dominant cost on a long chain.
func restoreIncrementalChain(ctx context.Context, opts Options, sp storage.StoragePlugin, repoMeta *repo.Metadata, leaf *backup.Manifest, emit func(*output.Event), startedAt time.Time) (*Result, error) {
	chainCtx, chainSpan := tracing.Tracer().Start(ctx, "restore.chain",
		trace.WithAttributes(
			attribute.String("deployment", opts.Deployment),
			attribute.String("leaf_backup_id", opts.BackupID),
		))
	defer chainSpan.End()

	// 1. Pre-flight pg_combinebackup. Cheap; fails fast.
	//
	// pg_combinebackup is version-locked: PG 18's binary running on
	// PG 17 backup data produces "CRC is incorrect" on every chain
	// link's pg_control because the control-file layout differs
	// between majors. Pick the binary whose major matches the leaf
	// manifest's pg_version so a host that happens to have multiple
	// PG installations (or wants to restore an older major's chain
	// after the cluster has been upgraded) gets the right tool.
	combineBin, err := combine.DiscoverPGCombineBackupForMajor(leaf.PGVersion)
	if err != nil {
		return nil, output.NewError("preflight.pg_combinebackup_missing",
			fmt.Sprintf("restore: %v", err)).
			WithSuggestion(&output.Suggestion{
				Human: fmt.Sprintf("install the PostgreSQL %d server/client package for your distro (PGDG: postgresql%d on RHEL/Fedora, postgresql-%d on Debian/Ubuntu) so /usr/pgsql-%d/bin/pg_combinebackup (or /usr/lib/postgresql/%d/bin/pg_combinebackup) is present; OR set PG_COMBINEBACKUP_%d=<path> to point at a specific binary. The pg_combinebackup utility is shipped with the matching PostgreSQL major and is NOT compatible across majors.",
					leaf.PGVersion, leaf.PGVersion, leaf.PGVersion, leaf.PGVersion, leaf.PGVersion, leaf.PGVersion),
			}).
			Wrap(err)
	}

	// 2. Pre-flight target dir (non-empty + !AllowOverwrite refused).
	if err := preflightTarget(opts.TargetDir, opts.AllowOverwrite, leaf.SystemIdentifier, opts.AllowForeignCluster); err != nil {
		return nil, err
	}
	// 3. Build the chain: [full, inc1, ..., leaf].
	chain, err := combine.Build(chainCtx, sp, opts.Deployment, opts.BackupID, opts.Verifier)
	if err != nil {
		return nil, err
	}
	chainSpan.SetAttributes(
		attribute.Int("chain_length", len(chain)),
		attribute.String("anchor_backup_id", chain[0].BackupID),
	)
	emit(output.NewEvent(output.SeverityInfo, "restore", "chain_resolved").
		WithSubject(output.Subject{
			Deployment: opts.Deployment,
			BackupID:   opts.BackupID,
			Tenant:     leaf.Tenant,
		}).
		WithBody(map[string]any{
			"chain_length":     len(chain),
			"anchor_backup_id": chain[0].BackupID,
			"leaf_backup_id":   leaf.BackupID,
		}))

	// 4. Defensive: a chain of length 1 means the leaf had its
	//    Type=incremental but no parent (Build refuses this; we
	//    arrive here only when the chain is honest). Single-link
	//    "chains" should fall through to the full-restore path
	//    instead of running pg_combinebackup (which requires ≥ 2
	//    inputs).
	if !chain.IsIncremental() {
		return nil, output.NewError("chain.degenerate",
			fmt.Sprintf("restore: leaf %q is marked incremental but the resolved chain has only one entry", leaf.BackupID))
	}

	// L1 — manifest self-consistency for EVERY link in the chain.
	// The full-restore path validates its single manifest before
	// touching disk (see Restore ~L334); the chain path validated
	// none, so a malformed anchor or intermediate manifest surfaced
	// only as a downstream materialise/pg_combinebackup failure (or
	// worse, a subtly-wrong merged datadir).  Fail fast, before any
	// I/O, naming the offending link.  See issue #16.
	for i := range chain {
		if verr := chain[i].Validate(); verr != nil {
			return nil, output.NewError("manifest.invalid",
				fmt.Sprintf("restore chain: link %d (%s): %v", i, chain[i].BackupID, verr)).Wrap(verr)
		}
	}

	// 5. Allocate a staging area.  Stable across retries (keyed on
	//    deployment + leaf_backup_id) so a re-run after a crash or
	//    pg_combinebackup failure can skip already-materialised
	//    links via per-link completion markers.
	//
	//    Cleanup is now CONDITIONAL on full success — failures
	//    preserve staging for the next attempt.  Operators force a
	//    fresh start with ResetChainStaging=true.
	stagingRoot, err := chainStagingPath(opts)
	if err != nil {
		return nil, output.NewError("internal",
			fmt.Sprintf("restore: resolve chain staging: %v", err)).Wrap(err)
	}
	if err := secureStagingDir(stagingRoot); err != nil {
		return nil, err
	}
	if opts.ChainStagingRoot != "" {
		if err := claimChainStaging(stagingRoot); err != nil {
			return nil, err
		}
	}
	if opts.ResetChainStaging {
		if err := clearChainStaging(stagingRoot); err != nil {
			return nil, fmt.Errorf("restore: reset chain staging %q: %w", stagingRoot, err)
		}
		emit(output.NewEvent(output.SeverityNotice, "restore", "chain_staging_reset").
			WithBody(map[string]any{"staging_root": stagingRoot}))
	}
	// Track success so the deferred cleanup only fires when the
	// whole chain restore (including pg_combinebackup) succeeded.
	// A returned-with-error path leaves staging intact so the next
	// attempt resumes.
	var chainSucceeded bool
	defer func() {
		if !chainSucceeded {
			emit(output.NewEvent(output.SeverityNotice, "restore", "chain_staging_preserved").
				WithBody(map[string]any{
					"staging_root": stagingRoot,
					"hint":         "re-run the same restore command to resume from the last completed link; pass --reset-chain-staging to start over",
				}))
			return
		}
		// Best-effort cleanup; staging is throwaway after success.
		if rerr := os.RemoveAll(stagingRoot); rerr != nil {
			emit(output.NewEvent(output.SeverityWarning, "restore", "chain_staging_leak").
				WithBody(map[string]any{"staging_root": stagingRoot, "error": rerr.Error()}))
		}
	}()

	// 6. Materialise every chain link, skipping any whose
	//    completion marker matches the current manifest.  Audit
	//    v23 #8 — resume after a mid-chain crash or pg_combinebackup
	//    failure without re-fetching every chunk.
	inputDirs := make([]string, 0, len(chain))
	var totalBytes int64
	var totalChunks int
	var resumedLinks int
	for i, m := range chain {
		if err := chainCtx.Err(); err != nil {
			return nil, err
		}
		linkDir := filepath.Join(stagingRoot, fmt.Sprintf("%02d-%s", i, m.BackupID))

		// Resume check: if the link's directory already carries a
		// matching completion marker, skip the materialise.  The
		// marker records BackupID + chunk count; a mismatch (e.g.
		// staging from an unrelated previous restore) invalidates
		// the marker and we re-materialise after wiping.
		expectedChunks := totalChunkCountForManifest(m)
		if marker, ok := readChainLinkMarker(linkDir); ok && marker.BackupID == m.BackupID && marker.ChunkCount == expectedChunks {
			totalBytes += marker.BytesWritten
			totalChunks += marker.ChunkCount
			resumedLinks++
			inputDirs = append(inputDirs, linkDir)
			emit(output.NewEvent(output.SeverityInfo, "restore", "chain_link_resumed").
				WithSubject(output.Subject{
					Deployment: opts.Deployment,
					BackupID:   m.BackupID,
					Tenant:     m.Tenant,
				}).
				WithBody(map[string]any{
					"index":          i,
					"chain_length":   len(chain),
					"chunks_fetched": marker.ChunkCount,
					"bytes_written":  marker.BytesWritten,
					"is_anchor":      i == 0,
				}))
			continue
		}

		// No marker (or stale) → wipe + re-materialise.  Wiping
		// is necessary because a previous crash may have left a
		// partially-written link; pg_combinebackup would then
		// see corrupt input.
		if err := os.RemoveAll(linkDir); err != nil && !errors.Is(err, stdfs.ErrNotExist) {
			return nil, output.NewError("internal",
				fmt.Sprintf("restore chain: clean stale link dir %q: %v", linkDir, err)).Wrap(err)
		}
		if err := os.RemoveAll(chainTablespaceStagingRoot(linkDir)); err != nil && !errors.Is(err, stdfs.ErrNotExist) {
			return nil, output.NewError("internal",
				fmt.Sprintf("restore chain: clean stale tablespace staging for %q: %v", linkDir, err)).Wrap(err)
		}
		if err := os.MkdirAll(linkDir, 0o700); err != nil {
			return nil, output.NewError("internal",
				fmt.Sprintf("restore chain: mkdir link dir: %v", err)).Wrap(err)
		}

		// Per-link CAS: encryption parameters live on each
		// manifest, so we resolve KEK / DEK link-by-link.
		linkCAS := casdefault.New(sp)
		if m.Encryption != nil {
			dec, err := buildEncryptedCAS(ctx, sp, m.Encryption, opts.KEKForRef, opts.UnwrapDEK)
			if err != nil {
				return nil, err
			}
			linkCAS = dec
		}
		linkCAS.SetFetchConcurrency(opts.FetchConcurrency)

		bw, ck, merr := materializeManifestInto(chainCtx, linkCAS, m, linkDir, !opts.ScratchTarget)
		if merr != nil {
			return nil, fmt.Errorf("restore chain: materialize %s: %w", m.BackupID, merr)
		}
		// Drop the completion marker AFTER materialise succeeds,
		// so a crash mid-link leaves no marker and the next run
		// re-materialises this link from scratch.
		if err := writeChainLinkMarker(linkDir, chainLinkMarker{
			Schema:       chainLinkMarkerSchema,
			BackupID:     m.BackupID,
			ChunkCount:   ck,
			BytesWritten: bw,
		}); err != nil {
			return nil, output.NewError("internal",
				fmt.Sprintf("restore chain: write completion marker for %s: %v", m.BackupID, err)).Wrap(err)
		}
		totalBytes += bw
		totalChunks += ck
		inputDirs = append(inputDirs, linkDir)
		emit(output.NewEvent(output.SeverityInfo, "restore", "chain_link_materialized").
			WithSubject(output.Subject{
				Deployment: opts.Deployment,
				BackupID:   m.BackupID,
				Tenant:     m.Tenant,
			}).
			WithBody(map[string]any{
				"index":          i,
				"chain_length":   len(chain),
				"file_count":     m.NumFiles(),
				"bytes_written":  bw,
				"chunks_fetched": ck,
				"is_anchor":      i == 0,
			}))
	}
	if resumedLinks > 0 {
		emit(output.NewEvent(output.SeverityInfo, "restore", "chain_links_resumed_total").
			WithBody(map[string]any{
				"resumed":      resumedLinks,
				"chain_length": len(chain),
				"hint":         "the previous attempt's staging was reused; pass --reset-chain-staging to force a fresh materialise",
			}))
	}

	// 7. pg_combinebackup expects OutputDir not to exist. preflightTarget
	//    already accepted "non-existent OR empty"; if the dir is
	//    present and empty, remove it so pg_combinebackup can create
	//    it from scratch. Non-empty + AllowOverwrite=true is the only
	//    case we allow: in that case we error out structurally
	//    because pg_combinebackup will refuse, and the operator
	//    needs to know.
	if info, statErr := os.Stat(opts.TargetDir); statErr == nil {
		if !info.IsDir() {
			return nil, output.NewError("preflight.target_not_dir",
				fmt.Sprintf("restore chain: target %q exists but is not a directory", opts.TargetDir))
		}
		entries, _ := os.ReadDir(opts.TargetDir)
		if len(entries) > 0 {
			return nil, output.NewError("preflight.chain_target_not_empty",
				fmt.Sprintf("restore chain: pg_combinebackup requires the target dir to not pre-exist or to be empty; %q is non-empty", opts.TargetDir)).
				WithSuggestion(&output.Suggestion{
					Human: "remove the target dir entirely (`rm -rf <dir>`) and re-run; chain restore is atomic and cannot merge into an existing data dir",
				})
		}
		// Empty existing dir → remove so pg_combinebackup can mkdir.
		if rmErr := os.Remove(opts.TargetDir); rmErr != nil {
			return nil, output.NewError("restore.target_remove_failed",
				fmt.Sprintf("restore chain: cannot remove empty target dir %q: %v", opts.TargetDir, rmErr)).Wrap(rmErr)
		}
	}

	// 8. Run pg_combinebackup. Captured stderr is surfaced verbatim
	//    on failure so operators can copy/paste the underlying error.
	//
	// Atomic output (data-loss audit path #5): pg_combinebackup writes
	// into a SIBLING staging dir, which we rename into place only after
	// it succeeds. Writing straight into TargetDir would, on a mid-merge
	// failure or crash, leave a partial, plausible-looking datadir an
	// operator might mistakenly start PG against. The staging dir shares
	// TargetDir's parent (same filesystem) so the finalizing rename is
	// atomic; a failed/crashed merge leaves TargetDir absent.
	if err := preflightTablespaceTargets(tablespaceDestinations(leaf, opts.TablespaceRemap), opts.AllowOverwrite); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(opts.TargetDir), 0o700); err != nil {
		return nil, fmt.Errorf("restore chain: create target parent: %w", err)
	}
	combineScratch, err := os.MkdirTemp(filepath.Dir(opts.TargetDir), ".pg_hardstorage-combine-")
	if err != nil {
		return nil, fmt.Errorf("restore chain: create merge staging: %w", err)
	}
	defer os.RemoveAll(combineScratch)
	combineOut := filepath.Join(combineScratch, "data")
	stderr := &cappedBuffer{max: maxToolOutputBytes}
	combineCtx, combineSpan := tracing.Tracer().Start(chainCtx, "pg_combinebackup",
		trace.WithAttributes(
			attribute.Int("input_dirs", len(inputDirs)),
			attribute.String("output_dir", opts.TargetDir),
		))
	if err := combine.Run(combineCtx, combine.CombineOptions{
		// Pin the version-matched binary discovered above so a
		// later PATH change between preflight and now can't slip
		// a wrong-major binary in.
		PGCombineBackupPath: combineBin,
		InputDirs:           inputDirs,
		OutputDir:           combineOut,
		// Every tablespace of the leaf is staged per link (see
		// materializeManifestInto), so pg_combinebackup would by
		// default write the merged tablespace back into the LEAF's
		// staging dir. Map each one from there to its real
		// destination — the recorded location, or the operator's
		// --tablespace-mapping target. pg_combinebackup's olddir is
		// the tablespace path as it exists in the final input, so
		// the operator's OLD=NEW (original locations) cannot be
		// passed through verbatim.
		ExtraArgs: chainTablespaceCombineArgs(leaf, inputDirs[len(inputDirs)-1], opts.TablespaceRemap),
		Stderr:    stderr,
	}); err != nil {
		combineSpan.SetStatus(codes.Error, err.Error())
		combineSpan.End()
		if stderr.Len() > 0 {
			emit(output.NewEvent(output.SeverityError, "restore", "pg_combinebackup_stderr").
				WithBody(map[string]any{"stderr": stderr.String()}))
		}
		return nil, err
	}
	combineSpan.End()

	// --db-include / --db-exclude on a chain: the links are restored in
	// full (an incremental file of an excluded database is not
	// something pg_combinebackup can be given zeroes for), and the
	// selection is applied to the merged output BEFORE it is moved into
	// place. Names resolve against the merged pg_database, i.e. as of
	// the leaf backup. A bad name leaves TargetDir absent and the
	// staging intact, so a corrected re-run only repeats the merge.
	var dbPlan *dbselect.Plan
	var zeroedFiles int
	if !opts.Databases.Empty() {
		var derr error
		if dbPlan, derr = resolveDBSelectionFromDir(combineOut, opts.Databases); derr == nil {
			zeroedFiles, derr = zeroExcludedOnDisk(combineOut, dbPlan, !opts.ScratchTarget)
		}
		if derr != nil {
			if _, ok := output.AsOutputError(derr); ok {
				return nil, derr
			}
			return nil, output.NewError("restore.db_selection_failed",
				fmt.Sprintf("restore chain: apply database selection: %v", derr)).Wrap(derr)
		}
		emit(output.NewEvent(output.SeverityNotice, "restore", "db_selection").
			WithSubject(output.Subject{Deployment: opts.Deployment, BackupID: opts.BackupID}).
			WithBody(dbSelectionEventBody(dbPlan)))
	}

	// Finalize: atomically move the completed merge into place. Only
	// now does TargetDir come into existence with a COMPLETE datadir.
	if err := os.Rename(combineOut, opts.TargetDir); err != nil {
		return nil, output.NewError("restore.combine_finalize",
			fmt.Sprintf("restore chain: finalize merged output into %q: %v", opts.TargetDir, err)).Wrap(err)
	}
	// pg_combinebackup fsyncs the datadir's contents, but nothing
	// fsyncs the dentry this rename created in the PARENT. A power
	// loss between here and the operator starting PG would take the
	// finished datadir with it and leave the staging name behind.
	if err := fsutil.SyncDir(filepath.Dir(opts.TargetDir)); err != nil {
		return nil, output.NewError("restore.combine_finalize",
			fmt.Sprintf("restore chain: fsync parent of %q: %v", opts.TargetDir, err)).Wrap(err)
	}

	// pg_combinebackup succeeded — flag chainSucceeded so the
	// deferred staging-cleanup runs.  Failures past this point
	// (recovery-file write, audit emission) leave staging in
	// place, but those operations don't need staging anyway, so
	// preserving it on those failure modes is a harmless cost in
	// exchange for never accidentally wiping a successful merge's
	// inputs.
	chainSucceeded = true

	// L2 — in-process pg_verifybackup over the MERGED output.
	// pg_combinebackup writes a fresh backup_manifest into its output
	// describing the flattened datadir; we hash every file it lists
	// and compare, catching a missing / truncated / corrupted file
	// the merge produced.  The full-restore path runs the same gate
	// (see Restore ~L584); the chain path ran none.  Same TDE skip as
	// the full path: under source-TDE the on-disk bytes are
	// ciphertext and PG's plaintext checksums cannot match in-process.
	// Read the merged manifest from disk (we don't carry it in a
	// manifest struct for the chain).  See issue #16.
	if leaf.SourceTDE != nil {
		emit(output.NewEvent(output.SeverityNotice, "restore", "verifybackup_skipped_tde").
			WithSubject(output.Subject{Deployment: leaf.Deployment, BackupID: leaf.BackupID}).
			WithBody(map[string]any{
				"reason": "source PG had TDE enabled at backup time; merged bytes are ciphertext and PG's plaintext checksums cannot match in-process. Boot the restored datadir under a TDE-capable PG with key access to run a meaningful pg_verifybackup.",
				"engine": leaf.SourceTDE.Engine,
			}))
	} else if mergedManifest, rerr := os.Open(filepath.Join(opts.TargetDir, "backup_manifest")); rerr == nil {
		// Streamed: the merged manifest of a 100 TB cluster is tens of GB.
		defer mergedManifest.Close()
		if vbRes, vberr := verifybackup.VerifyReaderWithOptions(chainCtx, mergedManifest, opts.TargetDir, verifybackup.Options{
			SizeOnly: func(rel string) bool { return dbPlan.ZeroFile(rel, 0) },
		}); vberr != nil {
			if errors.Is(vberr, verifybackup.ErrNoManifest) {
				emit(output.NewEvent(output.SeverityNotice, "restore", "verifybackup_skipped_no_manifest").
					WithSubject(output.Subject{Deployment: leaf.Deployment, BackupID: leaf.BackupID}).
					WithBody(map[string]any{"reason": "merged output has no backup_manifest; in-process verifybackup unavailable"}))
			} else if errors.Is(vberr, verifybackup.ErrEmptyManifest) {
				// pg_combinebackup wrote this manifest moments ago,
				// describing the datadir it just produced. If it lists
				// no files the merge is broken, which is precisely what
				// this gate exists to catch — so it fails rather than
				// reporting "verifybackup_ok, 0 files checked".
				return nil, output.NewError("restore.verifybackup_empty_manifest",
					fmt.Sprintf("restore chain: %v", vberr)).Wrap(vberr).
					WithSuggestion(&output.Suggestion{
						Human: "pg_combinebackup produced a backup_manifest listing no files, so the merged datadir could not be verified. Do not start PostgreSQL against it; re-run the chain restore and check the pg_combinebackup version and stderr.",
					})
			} else {
				return nil, output.NewError("restore.verifybackup_failed",
					fmt.Sprintf("restore chain: %v", vberr)).Wrap(vberr)
			}
		} else if vbRes != nil {
			emit(output.NewEvent(output.SeverityInfo, "restore", "verifybackup_ok").
				WithSubject(output.Subject{Deployment: leaf.Deployment, BackupID: leaf.BackupID}).
				WithBody(map[string]any{
					"files_checked": vbRes.FilesChecked,
					"bytes_hashed":  vbRes.BytesHashed,
					"algorithm":     vbRes.Algorithm,
				}))
		}
	} else {
		emit(output.NewEvent(output.SeverityNotice, "restore", "verifybackup_skipped_no_manifest").
			WithSubject(output.Subject{Deployment: leaf.Deployment, BackupID: leaf.BackupID}).
			WithBody(map[string]any{"reason": fmt.Sprintf("could not read merged backup_manifest: %v", rerr)}))
	}

	// 9. PITR plumbing — same posture as full restore.
	if opts.Recovery != nil && opts.Recovery.Enable {
		if err := WriteRecoveryFiles(opts.TargetDir, *opts.Recovery); err != nil {
			return nil, output.NewError("restore.recovery_write",
				fmt.Sprintf("restore chain: write recovery files: %v", err)).Wrap(err)
		}
		emit(output.NewEvent(output.SeverityInfo, "restore", "recovery_armed").
			WithSubject(output.Subject{Deployment: leaf.Deployment, BackupID: leaf.BackupID}).
			WithBody(map[string]any{
				"target_lsn":  opts.Recovery.TargetLSN,
				"target_time": formatRecoveryTime(opts.Recovery.TargetTime),
				"target_name": opts.Recovery.TargetName,
				"action":      defaultIfEmpty(opts.Recovery.Action, "pause"),
				"timeline":    defaultIfEmpty(opts.Recovery.Timeline, "latest"),
				"inclusive":   opts.Recovery.Inclusive,
			}))
	} else {
		// 9b. NON-PITR chain restore still needs standby.signal +
		// recovery_target='immediate' + a restore_command, exactly
		// like the full-restore path (see WriteAutoRecovery ~L649).
		// A chain's merged datadir has the same "trailing WAL segment
		// not bundled" property as a full snapshot, so without this
		// PG FATALs at startup or waits forever in standby.  The full
		// path grew this else-branch; the chain path had no else at
		// all, so a plain chain restore shipped an unbootable datadir.
		// See issue #15.
		if err := WriteAutoRecovery(opts.TargetDir, leaf.Deployment, opts.RepoURL, leaf.SystemIdentifier); err != nil {
			return nil, output.NewError("restore.auto_recovery_write",
				fmt.Sprintf("restore chain: stage auto-recovery: %v", err)).Wrap(err)
		}
		emit(output.NewEvent(output.SeverityInfo, "restore", "auto_recovery_armed").
			WithSubject(output.Subject{Deployment: leaf.Deployment, BackupID: leaf.BackupID}).
			WithBody(map[string]any{
				"signal":          "standby.signal",
				"recovery_target": "immediate",
				"restore_command": "wired",
			}))
	}

	// L2b — external pg_verifybackup before the boot test, as on the
	// full-restore path (see Options.PGVerifyBackup).
	pgVerify, refused, pgvErr := runPGVerifyGate(chainCtx, opts.PGVerifyBackup, leaf, opts.TargetDir,
		excludedDBDirs(opts.TargetDir, dbPlan)...)
	if pgvErr != nil {
		return refused, pgvErr
	}

	// L3 — post-restore cluster-start smoke test, honouring
	// Options.VerifyMode exactly like the full-restore path (see
	// Restore ~L671).  The chain path previously ran no L3 and never
	// honoured VerifyMode="required", so a merged datadir that PG
	// refuses to start (dangling tablespace symlink, missing empty
	// dir, broken perms) shipped as "success".  Default OFF for the
	// library; the CLI flips it to "auto".  See issue #16.
	if opts.VerifyMode == "" {
		opts.VerifyMode = string(postverify.ModeOff)
	}
	if mode, perr := postverify.ParseMode(opts.VerifyMode); perr != nil {
		return nil, output.NewError("restore.verify_mode_invalid",
			"restore chain: "+perr.Error()).Wrap(perr)
	} else if mode != postverify.ModeOff {
		recoveryArmed := opts.Recovery != nil && opts.Recovery.Enable
		pvRes, pverr := postverify.Verify(chainCtx, postverify.Options{
			Mode:           mode,
			PGUser:         opts.StartCheckUser,
			DataDir:        opts.TargetDir,
			PGMajorVersion: leaf.PGVersion,
			RecoveryArmed:  recoveryArmed,
			RepoURL:        opts.RepoURL,
			Deployment:     leaf.Deployment,
			SeedSysID:      leaf.SystemIdentifier,
			// Excluded databases cannot be dumped (zeroed relations).
			ExcludeDatabases: dbPlan.ExcludedNames(),
		})
		if pverr != nil {
			return nil, output.NewError("restore.postverify_failed",
				fmt.Sprintf("restore chain: %v", pverr)).Wrap(pverr)
		}
		if pvRes.Skipped {
			emit(output.NewEvent(output.SeverityWarning, "restore", "postverify_skipped").
				WithSubject(output.Subject{Deployment: leaf.Deployment, BackupID: leaf.BackupID}).
				WithBody(map[string]any{
					"reason": pvRes.SkipReason,
					"mode":   string(mode),
					"hint":   postverifySkipHint(pvRes.SkipReason),
				}))
		} else {
			body := map[string]any{
				"mode":           string(mode),
				"start_ms":       pvRes.StartDuration.Milliseconds(),
				"queries_ran":    pvRes.QueriesRan,
				"recovery_armed": recoveryArmed,
			}
			if pvRes.DumpRan {
				body["dump_ran"] = true
				body["dump_ms"] = pvRes.DumpDuration.Milliseconds()
			}
			emit(output.NewEvent(output.SeverityInfo, "restore", "postverify_ok").
				WithSubject(output.Subject{Deployment: leaf.Deployment, BackupID: leaf.BackupID}).
				WithBody(body))
		}
	}

	stoppedAt := time.Now().UTC()
	res := &Result{
		BackupID:          leaf.BackupID,
		Deployment:        leaf.Deployment,
		TargetDir:         opts.TargetDir,
		FileCount:         sumFileCount(chain),
		BytesWritten:      totalBytes,
		ChunksFetched:     totalChunks,
		BackupLabelSize:   len(leaf.BackupLabel),
		TablespaceMapSize: len(leaf.TablespaceMap),
		StartedAt:         startedAt,
		StoppedAt:         stoppedAt,
		Duration:          stoppedAt.Sub(startedAt),
		Verify:            pgVerify,
		DatabaseSelection: newDatabaseSelection(dbPlan, zeroedFiles),
	}
	emit(output.NewEvent(output.SeverityInfo, "restore", "completed").
		WithSubject(output.Subject{Deployment: leaf.Deployment, BackupID: leaf.BackupID}).
		WithBody(map[string]any{
			"chain_length":   len(chain),
			"file_count":     res.FileCount,
			"bytes_written":  res.BytesWritten,
			"chunks_fetched": res.ChunksFetched,
			"duration_ms":    res.Duration.Milliseconds(),
			"incremental":    true,
		}))

	// 10. Audit (best-effort, mirrors the full-restore path).
	auditStore := audit.NewStoreWithRetention(sp, repoMeta.WORM)
	auditEv := &audit.Event{
		Action: "restore.complete",
		Actor:  opts.Actor,
		Tenant: leaf.Tenant,
		Subject: audit.Subject{
			Deployment: leaf.Deployment,
			BackupID:   leaf.BackupID,
			Tenant:     leaf.Tenant,
			Repo:       opts.RepoURL,
		},
		Body: map[string]any{
			"target_dir":     opts.TargetDir,
			"chain_length":   len(chain),
			"file_count":     res.FileCount,
			"bytes_written":  res.BytesWritten,
			"chunks_fetched": res.ChunksFetched,
			"duration_ms":    res.Duration.Milliseconds(),
			"incremental":    true,
			"recovery_armed": opts.Recovery != nil && opts.Recovery.Enable,
		},
	}
	if dbPlan != nil {
		auditEv.Body["db_selection"] = dbSelectionEventBody(dbPlan)
	}
	if err := auditStore.Append(chainCtx, auditEv); err != nil {
		emit(output.NewEvent(output.SeverityWarning, "restore", "audit_append_failed").
			WithSubject(output.Subject{Deployment: leaf.Deployment, BackupID: leaf.BackupID}).
			WithBody(map[string]any{"error": err.Error()}))
	}
	return res, nil
}

// materializeManifestInto materialises every FileEntry of m into
// dir, plus the special files pg_combinebackup needs to recognise
// the dir as a valid backup input: backup_label, tablespace_map,
// and PG's own backup_manifest blob (PGBackupManifest).
//
// Returns (bytesWritten, chunksFetched, error). Used only by the
// chain-restore path; the regular full-restore loop materialises
// inline because it interleaves checkpointing.
func materializeManifestInto(ctx context.Context, cas *repo.CAS, m *backup.Manifest, dir string, durable bool) (int64, int, error) {
	var totalBytes int64
	var totalChunks int

	// Re-create every empty PGDATA dir the manifest captured
	// (pg_tblspc/, pg_dynshmem/, pg_replslot/, pg_serial/,
	// pg_snapshots/, pg_subtrans/, pg_twophase/, pg_wal/, ...).
	// pg_combinebackup REQUIRES these dirs to be present in
	// every input (full + each incremental) — without
	// pg_tblspc/ it bails out with
	//   could not open directory ".../pg_tblspc": No such file
	//   or directory
	// The full-restore path runs the same loop after its tar
	// extraction (see restore.go ~L412); the chain-staging
	// path used to skip it, which broke every incremental
	// restore against PG 17 silently — issue surfaced when the
	// incremental-lifecycle integration test first ran end-to-
	// end against a real PG.  Idempotent: MkdirAll on an
	// existing dir is a no-op.
	tsRoots := chainTablespaceRoots(m, dir)
	for _, d := range m.Dirs {
		if d.Path == "" {
			continue
		}
		// A tablespace's empty dirs belong under its staging root,
		// like its files (see below).
		root, err := fileDestRoot(dir, tsRoots, d.TablespaceOID)
		if err != nil {
			return totalBytes, totalChunks, err
		}
		full, err := safeJoinTarget(root, d.Path)
		if err != nil {
			return totalBytes, totalChunks,
				fmt.Errorf("chain materialise: dir %s: %w", d.Path, err)
		}
		mode := os.FileMode(d.Mode)
		if mode == 0 {
			mode = 0o700 // PG's default datadir mode
		}
		if err := os.MkdirAll(full, mode); err != nil {
			return totalBytes, totalChunks,
				fmt.Errorf("chain materialise: mkdir %s: %w", d.Path, err)
		}
	}

	// Non-default tablespaces: pg_combinebackup takes plain-format
	// inputs, where each tablespace is reached through a
	// pg_tblspc/<oid> symlink to that backup's own copy of it. Stage
	// each link's tablespace files in a per-link directory (never the
	// real destination: every link has its own version of the same
	// relative paths) and point the link's pg_tblspc/<oid> at it. A
	// file's Path is relative to its tablespace root, so writing it
	// under the link root instead — as this used to — misplaced the
	// data and let same-named files of different tablespaces
	// overwrite each other, while pg_combinebackup never saw the
	// tablespace at all.
	if err := materializeAll(ctx, cas, m, durable,
		func(f *backup.FileEntry) (string, bool, error) {
			root, err := fileDestRoot(dir, tsRoots, f.TablespaceOID)
			return root, false, err
		},
		func(_ *backup.FileEntry, bw int64, ck int) error {
			totalBytes += bw
			totalChunks += ck
			return nil
		}); err != nil {
		return totalBytes, totalChunks, err
	}
	if err := writeTablespaceSymlinks(dir, tsRoots); err != nil {
		return totalBytes, totalChunks, err
	}
	if m.BackupLabel != "" {
		if err := writeSpecial(dir, "backup_label", []byte(m.BackupLabel)); err != nil {
			return totalBytes, totalChunks, err
		}
	}
	// tablespace_map is deliberately NOT written into a staged link:
	// plain-format backups carry symlinks instead, and a map naming
	// the ORIGINAL locations would travel into the merged output and
	// make PostgreSQL re-point pg_tblspc there at startup, undoing the
	// symlinks pg_combinebackup wrote to the real destinations.
	if m.TablespaceMap != "" && len(tsRoots) == 0 {
		if err := writeSpecial(dir, "tablespace_map", []byte(m.TablespaceMap)); err != nil {
			return totalBytes, totalChunks, err
		}
	}
	// pg_combinebackup hard-requires backup_manifest (PG's own JSON
	// shape) in every input dir — both for the full anchor and for
	// every incremental link. Manifests committed before that do
	// not carry PGBackupManifest; the runner refuses to take a child
	// incremental without it, so by the time we're walking a chain
	// here we expect every link to carry one.
	if len(m.PGBackupManifest) == 0 {
		return totalBytes, totalChunks, output.NewError("chain.missing_pg_manifest",
			fmt.Sprintf("restore chain: link %q has no pg_backup_manifest field; pg_combinebackup will refuse it", m.BackupID)).
			WithSuggestion(&output.Suggestion{
				Human: "this backup pre-dates the PGBackupManifest field. Restoring it as a standalone backup still works; it cannot anchor or appear in an incremental chain. Take a fresh full backup to enable incrementals from this point forward.",
			})
	}
	if err := writeSpecial(dir, "backup_manifest", m.PGBackupManifest); err != nil {
		return totalBytes, totalChunks, err
	}
	return totalBytes, totalChunks, nil
}

// chainTablespaceStagingRoot is where a staged chain link keeps its
// non-default tablespaces: a sibling of the link dir (so a wipe of
// one cannot reach into the other), one subdirectory per OID.
func chainTablespaceStagingRoot(linkDir string) string {
	return linkDir + ".tblspc"
}

// chainTablespaceRoots maps each non-default tablespace of m (the
// ones tablespaceDestRoots would restore outside PGDATA) to its
// per-link staging directory under linkDir.
func chainTablespaceRoots(m *backup.Manifest, linkDir string) map[uint32]string {
	out := map[uint32]string{}
	for oid := range tablespaceDestRoots(m, nil) {
		out[oid] = filepath.Join(chainTablespaceStagingRoot(linkDir), strconv.FormatUint(uint64(oid), 10))
	}
	return out
}

// chainTablespaceCombineArgs returns pg_combinebackup
// --tablespace-mapping flags moving each of the leaf's tablespaces
// from its staging dir in the final input (leafDir) to its real
// destination (recorded location, after the operator's remap).
func chainTablespaceCombineArgs(leaf *backup.Manifest, leafDir string, remap TablespaceRemap) []string {
	staged := chainTablespaceRoots(leaf, leafDir)
	dests := tablespaceDestRoots(leaf, remap)
	oids := make([]uint32, 0, len(dests))
	for oid := range dests {
		oids = append(oids, oid)
	}
	sort.Slice(oids, func(i, j int) bool { return oids[i] < oids[j] })
	out := make([]string, 0, len(oids))
	for _, oid := range oids {
		out = append(out, fmt.Sprintf("--tablespace-mapping=%s=%s", staged[oid], dests[oid]))
	}
	return out
}

// sumFileCount totals the FileEntry count across every chain link.
// Used as the "file_count" exposed to the operator: it represents
// the cumulative file work the chain materialised, not the merged
// output's file count (which we don't trivially know without
// re-walking the merged dir post-pg_combinebackup).
func sumFileCount(chain combine.Chain) int {
	var n int
	for _, m := range chain {
		n += m.NumFiles()
	}
	return n
}

// chainStagingPath returns the directory the chain restore uses to
// materialise links.  When the operator pinned a custom path via
// Options.ChainStagingRoot we honour it verbatim; otherwise we
// derive a stable path from os.TempDir keyed on (deployment,
// leaf_backup_id) so every retry of the same restore lands on the
// same directory and its per-link completion markers.
//
// Explicit roots contain a separate work directory for each chain.
func chainStagingPath(opts Options) (string, error) {
	if opts.Deployment == "" || opts.BackupID == "" {
		return "", errors.New("chain staging: Deployment and BackupID required to derive default path")
	}
	// Filename-safe key: deployment IDs are well-formed; backup
	// IDs are timestamp-shaped (e.g. db1.full.20260428T0900Z) so
	// they're already filesystem-safe.  The path is derived (stable
	// across retries) so resume works — but that also makes it
	// predictable, so secureStagingDir enforces owner+mode before we
	// trust anything already at this path.  Nest under a per-uid
	// parent so a hostile user can't squat the exact path before us
	// (they'd have to own our uid-scoped parent, which they can't
	// create with our uid).
	if opts.ChainStagingRoot != "" {
		// Avoid combining long user-supplied names into one path component.
		// Separate repositories and targets can use the same parent.
		id := sha256.Sum256([]byte(strings.Join([]string{
			opts.RepoURL, opts.Deployment, opts.BackupID, opts.TargetDir,
		}, "\x00")))
		return filepath.Join(opts.ChainStagingRoot, fmt.Sprintf("pg_hardstorage-restore-chain-%x", id[:16])), nil
	}
	dir := fmt.Sprintf("pg_hardstorage-restore-chain-%s-%s", opts.Deployment, opts.BackupID)
	parent := fmt.Sprintf("pg_hardstorage-restore-%d", os.Getuid())
	return filepath.Join(os.TempDir(), parent, dir), nil
}

const chainStagingOwnerMarker = ".pg_hardstorage_chain_staging"

func claimChainStaging(dir string) error {
	marker := filepath.Join(dir, chainStagingOwnerMarker)
	if info, err := os.Lstat(marker); err == nil && info.Mode().IsRegular() {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	if len(entries) != 0 {
		return fmt.Errorf("restore: refusing to use unrecognised non-empty chain staging %q", dir)
	}
	return fsutil.WriteFileSync(marker, []byte("pg_hardstorage chain staging\n"), 0o600)
}

func clearChainStaging(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name() != chainStagingOwnerMarker {
			if err := os.RemoveAll(filepath.Join(dir, entry.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

// secureStagingDir makes stagingRoot exist as a private (0700)
// directory that the current user owns, without ever trusting a
// pre-existing directory created by someone else.
//
// The default staging path is predictable (see chainStagingPath), so
// on a shared host a hostile local user could pre-create it — a plain
// MkdirAll would happily adopt that dir, exposing the bytes we stage
// and letting the attacker plant forged completion markers.  We
// therefore:
//
//   - MkdirAll the PARENT with 0700 (the uid-scoped parent from
//     chainStagingPath; harmless for an operator-pinned path).
//   - Try to create the leaf with os.Mkdir + 0700 (Mkdir, unlike
//     MkdirAll, FAILS if the leaf already exists — so we notice a
//     squatted dir instead of silently adopting it).
//   - If the leaf already exists, lstat it and REFUSE unless it is a
//     real directory (not a symlink), owned by our uid, with mode
//     exactly 0700.  A dir that passes these checks is one WE created
//     on a previous attempt — legitimate resume — so we keep it.
func secureStagingDir(stagingRoot string) error {
	if parent := filepath.Dir(stagingRoot); parent != "" && parent != "." {
		if err := os.MkdirAll(parent, 0o700); err != nil {
			return output.NewError("internal",
				fmt.Sprintf("restore: mkdir staging parent %q: %v", parent, err)).Wrap(err)
		}
	}
	err := os.Mkdir(stagingRoot, 0o700)
	if err == nil {
		return nil
	}
	if !errors.Is(err, stdfs.ErrExist) {
		return output.NewError("internal",
			fmt.Sprintf("restore: mkdir staging %q: %v", stagingRoot, err)).Wrap(err)
	}
	// Pre-existing: verify it is ours and private before reusing it.
	info, lerr := os.Lstat(stagingRoot)
	if lerr != nil {
		return output.NewError("internal",
			fmt.Sprintf("restore: stat staging %q: %v", stagingRoot, lerr)).Wrap(lerr)
	}
	if info.Mode()&stdfs.ModeSymlink != 0 || !info.IsDir() {
		return output.NewError("restore.staging_insecure",
			fmt.Sprintf("restore: staging path %q exists and is not a plain directory (symlink or non-dir); refusing to stage into it", stagingRoot)).
			WithSuggestion(&output.Suggestion{
				Human: "remove the offending path or pass --chain-staging-root pointing at a directory only you can write, then retry (--reset-chain-staging forces a clean start)",
			})
	}
	if info.Mode().Perm() != 0o700 {
		return output.NewError("restore.staging_insecure",
			fmt.Sprintf("restore: staging dir %q has mode %#o, want 0700; refusing to reuse a world/group-accessible staging dir", stagingRoot, info.Mode().Perm())).
			WithSuggestion(&output.Suggestion{
				Human: "another process (possibly another user) may have created it; remove it or pass --chain-staging-root / --reset-chain-staging",
			})
	}
	if uid, foreign := stagingForeignOwner(info); foreign {
		return output.NewError("restore.staging_insecure",
			fmt.Sprintf("restore: staging dir %q is owned by uid %d, not the current uid %d; refusing to stage into another user's directory", stagingRoot, uid, os.Getuid())).
			WithSuggestion(&output.Suggestion{
				Human: "a different user created this staging dir; remove it or pass --chain-staging-root pointing at a directory only you own",
			})
	}
	return nil
}

// readChainLinkMarker attempts to load + parse a chain-link
// completion marker.  Returns (zero, false) on any failure
// (missing file, malformed JSON, schema mismatch) — the caller
// then re-materialises the link.  Best-effort by design: a stale
// or corrupt marker MUST NOT cause silent acceptance of a partial
// link.
func readChainLinkMarker(linkDir string) (chainLinkMarker, bool) {
	body, err := os.ReadFile(filepath.Join(linkDir, chainLinkCompleteFilename))
	if err != nil {
		return chainLinkMarker{}, false
	}
	var m chainLinkMarker
	if err := stdjson.Unmarshal(body, &m); err != nil {
		return chainLinkMarker{}, false
	}
	if m.Schema != chainLinkMarkerSchema {
		return chainLinkMarker{}, false
	}
	return m, true
}

// writeChainLinkMarker persists the completion marker for a
// successfully-materialised link.  fsync via fsutil.WriteFileSync
// so the marker survives a power loss between materialise and
// the parent's process exit.
func writeChainLinkMarker(linkDir string, m chainLinkMarker) error {
	body, err := stdjson.MarshalIndent(&m, "", "  ")
	if err != nil {
		return err
	}
	return fsutil.WriteFileSync(filepath.Join(linkDir, chainLinkCompleteFilename), body, 0o600)
}

// totalChunkCountForManifest returns the count of chunk
// references across every file in the manifest.  Used as the
// freshness check for chain-link completion markers — a
// mismatched count means staging from a different chain (or a
// broken materialise) and forces re-materialise.
func totalChunkCountForManifest(m *backup.Manifest) int {
	if m == nil {
		return 0
	}
	return int(m.NumChunkRefs())
}

// postverifySkipHint picks advice that matches WHY the boot check was
// skipped. It used to say "install postgresql-client/server" for every
// skip — including the one where PostgreSQL is installed and the host
// merely lacks an extension the source cluster preloaded, for which
// that advice sends the operator the wrong way.
func postverifySkipHint(reason string) string {
	if strings.Contains(reason, "preloads") {
		return "the restored data is fine; install the named extension on this host, or pass --start-check=off to silence"
	}
	return "install postgresql-client/server on the runner host or pass --start-check=off to silence"
}
