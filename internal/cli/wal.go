// wal.go — CLI surface for WAL segment push/fetch and auxiliary file handling.
package cli

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/jackc/pglogrepl"
	"github.com/spf13/cobra"

	"github.com/cybertec-postgresql/pg_hardstorage/internal/backup"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/backup/keystore"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/backup/runner"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/fsutil"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/kms"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/output"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/paths"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/pg"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/pg/replication"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/pg/walsink"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/plugin/encryption"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/plugin/encryption/aesgcm"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/plugin/storage"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/repo"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/repo/casdefault"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/repo/sharedkey"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/restore"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/wal/inventory"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/wal/timeline"
)

// newWalCmd builds the `wal` command tree. v0.1 ships `wal stream`
// as a real working command; the other verbs (push / fetch / list /
// repair) remain stubs and follow in later slices.
//
// `wal` and its children are not implemented as a single big command
// because each sub-verb has materially different inputs and output
// shapes — splitting them keeps the Go code in step with the user-
// facing CLI tree.
func newWalCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "wal",
		Short: "WAL transport: continuous streaming, push/fetch, list, repair",
		Long: `WAL transport plumbing.

The streaming subcommand connects via the PostgreSQL replication
protocol over a libpq connection — no host-level access to the database
is needed. It targets PostgreSQL you run yourself; fully-managed DBaaS
(RDS, Cloud SQL, ...) do not expose BASE_BACKUP / physical replication
and are not supported.
`,
	}
	c.AddCommand(newWalStreamCmd())
	c.AddCommand(newWalPreflightCmd())
	c.AddCommand(newWalFetchCmd())
	c.AddCommand(newWalListCmd())
	c.AddCommand(newWalAuditCmd())
	c.AddCommand(newWalPruneCmd())
	c.AddCommand(newWalRepairCmd())
	c.AddCommand(newWalPushCmd())
	c.AddCommand(newWalGapsCmd())
	c.AddCommand(newWalGapPurgeCmd())
	return c
}

// newWalPushCmd implements `pg_hardstorage wal push <deployment>
// <segment-path>`. PG invokes this from archive_command, substituting
// %p for the segment file's path:
//
//	archive_command = 'pg_hardstorage wal push db1 %p --repo s3://...'
//
// Idempotent (re-pushes a no-op via RenameIfNotExists). Refuses to
// push if the repo is in read-only mode. Refuses .history files in
// v0.1 — PG's archive_command swallows non-zero exit and retries, so
// our refusal becomes a structured-event log line and PG eventually
// gives up via archive_timeout / archive_failures.
func newWalPushCmd() *cobra.Command {
	var (
		repoURL          string
		pgConn           string
		tde              bool
		kekRef           string
		kmsConfig        map[string]string
		walSegSizeMB     int
		allowSysIDChange bool
	)
	c := &cobra.Command{
		Use:   "push <deployment> <segment-path>",
		Short: "Archive one segment via archive_command (PG-invoked)",
		Long: `Push one PostgreSQL WAL segment file into the repository.

PG invokes this command from archive_command during normal operation:

  archive_command = 'pg_hardstorage wal push db1 %p --repo <url>'

The %p substitution is a path on the PG host; we read the file, chunk
it through the CAS, and commit a segment manifest atomically. Re-pushes
of an already-committed segment are no-ops.

system_identifier — stamped on every segment manifest so cross-cluster
repo contamination is detectable — is derived in this order:

  1. --system-identifier <decimal> if supplied (zero-cost path).
     This is the unsigned-decimal value pg_control_system() reports
     (SELECT system_identifier FROM pg_control_system()) — the SAME
     form rule 2 derives from the segment header. Passing it in any
     other base would mismatch header-derived pushes and trip a
     spurious splitbrain.system_identifier_mismatch.
  2. Otherwise read directly from the segment file's first-page
     XLogLongPageHeader.xlp_sysid — every WAL segment PG writes
     carries it.  No libpq round-trip per call.
  3. Otherwise --pg-connection <dsn> if supplied (legacy path).

The default canonical archive_command shape — repo only, no extra
flags — works because of (2).

Transparent Data Encryption (TDE):

  Pass --tde when the source PostgreSQL has TDE enabled (CYBERTEC
  PGEE, pg_tde, EDB TDE).  Under TDE the segment file on disk is
  ciphertext, so the on-segment header read (precedence rule 2
  above) is meaningless — it would either fail outright OR return
  bogus bytes that happen to look header-shaped.  --tde skips
  rule 2 unconditionally; you MUST supply --system-identifier or
  --pg-connection.

Exit codes:
  0  - segment archived (or already present)
  >0 - error; PG will retry per archive_timeout`,
		Args:         cobra.ExactArgs(2),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runWalPush(cmd, walPushOptions{
				deployment:  args[0],
				segmentPath: args[1],
				repoURL:     repoURL,
				pgConn:      pgConn,
				systemID:    cmd.Flag("system-identifier").Value.String(),
				tde:         tde,
				kekRef:      kekRef,
				kmsConfig:   kmsConfig,
				segSize:     int64(walSegSizeMB) << 20,

				allowSysIDChange: allowSysIDChange,
			})
		},
	}
	c.Flags().StringVar(&repoURL, "repo", "",
		"repository URL (file://, s3://, ...) — must already exist (required)")
	_ = c.MarkFlagRequired("repo")
	c.Flags().StringVar(&pgConn, "pg-connection", "",
		"libpq connection string — used once to fetch the system_identifier")
	c.Flags().String("system-identifier", "",
		"explicit pg_control system_identifier (skip libpq round-trip)")
	c.Flags().BoolVar(&tde, "tde", false,
		"the source PG has Transparent Data Encryption enabled; skip on-segment header parsing (requires --system-identifier or --pg-connection). See docs/explanation/tde-awareness.md.")
	c.Flags().StringVar(&kekRef, "kek", "",
		"KEK reference for WAL encryption under a cloud KMS (e.g. aws-kms://...); MUST match the deployment's base-backup KEKRef. Local-KEK encryption is automatic when a keyring kek.bin is present.")
	c.Flags().StringToStringVar(&kmsConfig, "kms-config", nil,
		"cloud KMS provider config (region/endpoint/credentials); only consulted when --kek is a cloud scheme — the same values base backups use.")
	c.Flags().IntVar(&walSegSizeMB, "wal-segsize", 16,
		"cluster wal_segment_size in megabytes (matches initdb --wal-segsize); a segment file whose length differs from this is refused as truncated/corrupt")
	c.Flags().BoolVar(&allowSysIDChange, "allow-system-identifier-change", false,
		"continue archiving into this deployment even though the cluster's system_identifier differs from the WAL already archived (i.e. a DIFFERENT cluster — pg_upgrade, restore onto new storage, cloned datadir). Off by default: interleaving two clusters under one lineage corrupts PITR.")
	return c
}

type walPushOptions struct {
	deployment  string
	segmentPath string
	repoURL     string
	pgConn      string
	systemID    string
	tde         bool
	kekRef      string
	kmsConfig   map[string]string
	segSize     int64 // declared wal_segment_size in bytes; 0 → 16 MiB
	// allowSysIDChange lets a deliberate pg_upgrade continue archiving
	// into an existing deployment. Same escape hatch, same name, as
	// `wal stream`.
	allowSysIDChange bool
}

func runWalPush(cmd *cobra.Command, opts walPushOptions) error {
	d := DispatcherFrom(cmd)
	if err := validateWALDeployment("wal push", opts.deployment); err != nil {
		return err
	}
	// Validate an explicit --system-identifier up front (before the
	// repo round-trip): it is stamped verbatim onto the segment
	// manifest and compared for equality against header-derived pushes
	// (FormatUint, unsigned decimal). A hex value or a typo would
	// otherwise be accepted silently and only surface later as a
	// confusing splitbrain.system_identifier_mismatch when a sibling
	// segment was stamped from the header.
	if opts.systemID != "" && !validSystemIdentifier(opts.systemID) {
		return output.NewError("usage.bad_system_identifier",
			fmt.Sprintf("wal push: --system-identifier %q must be a positive unsigned-decimal integer "+
				"(the value `SELECT system_identifier FROM pg_control_system()` reports)", opts.systemID)).
			Wrap(output.ErrUsage)
	}
	repoMeta, sp, err := repo.Open(cmd.Context(), opts.repoURL)
	if err != nil {
		return mapRepoOpenErr(opts.repoURL, err)
	}
	defer sp.Close()
	if err := assertRepoWritable(cmd.Context(), sp, "wal push"); err != nil {
		return err
	}

	// archive_command receives both real WAL segments AND the
	// small companion files PG emits — `.backup` (backup-history)
	// and `.history` (timeline-history).  The companion files have
	// no segment header to derive system_identifier from, so the
	// canonical-shape archive_command had no path forward for them
	// before issue #10 — every `.backup`-archive call failed and PG
	// retried until `archive_failures` tripped.  Detect them by
	// suffix and route through the dedicated verbatim-copy path.
	if kind := walsink.ClassifyArchiveInput(filepath.Base(opts.segmentPath)); kind != walsink.AuxiliaryNone {
		key, _, perr := walsink.PushAuxiliaryFile(cmd.Context(), sp, opts.segmentPath, walsink.PushOptions{
			Deployment: opts.deployment,
			WORM:       repoMeta.WORM,
		})
		if perr != nil {
			return mapWalPushError(opts.segmentPath, perr)
		}
		return d.Result(output.NewResult(cmd.CommandPath()).WithBody(walPushAuxResultBody{
			Deployment: opts.deployment,
			FileName:   filepath.Base(opts.segmentPath),
			Kind:       auxiliaryKindString(kind),
			RepoKey:    key,
		}))
	}

	// Resolve system_identifier.  Precedence:
	//  1. Explicit --system-identifier flag
	//  2. The segment file's own XLogLongPageHeader.xlp_sysid
	//     (issue #8: archive_command should not need libpq) —
	//     SKIPPED UNDER --tde because the file is ciphertext.
	//  3. --pg-connection libpq round-trip
	//
	// The segment-file fallback makes the canonical archive_command
	// shape work without any extra flags:
	//
	//   archive_command = 'pg_hardstorage wal push db1 %p --repo <url>'
	//
	// every WAL segment PG hands the archiver carries the
	// cluster's system identifier in its first page header, so
	// the agent can stamp the manifest without a side-channel
	// connection.
	//
	// Under TDE (--tde) the segment file is ciphertext on disk;
	// reading 32 bytes at offset 0 returns random-looking bytes
	// that would either fail the XLP_LONG_HEADER check or, worse,
	// happen to satisfy it and stamp a bogus xlp_sysid on the
	// manifest.  We skip rule 2 unconditionally and require the
	// operator to use rule 1 or rule 3.
	sysID := opts.systemID
	if sysID == "" && !opts.tde {
		if id, ferr := walsink.ReadSystemIdentifierFromSegment(opts.segmentPath); ferr == nil {
			sysID = id
		} else if opts.pgConn == "" {
			return output.NewError("usage.missing_flag",
				"wal push: cannot derive system_identifier — segment header read failed and no --pg-connection / --system-identifier given").
				WithSuggestion(&output.Suggestion{
					Human:   "the canonical archive_command shape derives the system_identifier from the segment file itself; this fell back because: " + ferr.Error(),
					Command: "pg_hardstorage doctor",
				}).Wrap(output.ErrUsage)
		}
	}
	if sysID == "" && opts.tde && opts.pgConn == "" {
		// TDE skipped rule 2 and the operator gave neither rule 1
		// nor rule 3 — refuse loudly so the cron archive_command
		// fails fast rather than stamping ciphertext-derived junk.
		return output.NewError("usage.missing_flag",
			"wal push --tde: cannot derive system_identifier — segment header is ciphertext under TDE and no --pg-connection / --system-identifier given").
			WithSuggestion(&output.Suggestion{
				Human:   "set --system-identifier <decimal> (recommended for archive_command; obtain once via `SELECT system_identifier FROM pg_control_system()`) or pass --pg-connection so we can fetch it per push",
				DocURL:  "docs/explanation/tde-awareness.md",
				Command: "pg_hardstorage doctor " + opts.deployment,
			}).Wrap(output.ErrUsage)
	}
	if sysID == "" {
		id, err := identifySystem(cmd.Context(), opts.pgConn)
		if err != nil {
			return err
		}
		sysID = id.SystemID
	}

	// Refuse a segment from a DIFFERENT cluster than the one this
	// deployment already holds WAL for.
	//
	// `wal stream` has guarded this since the pg_upgrade work; push did
	// not, and the only thing standing in its way was
	// verifyExistingManifest — which compares identifiers solely when
	// the SAME segment number is already archived. That is a duplicate
	// check, not a continuity check, so a foreign cluster whose segment
	// numbers happened not to collide archived into the deployment
	// unopposed. Measured before this guard: exit 0.
	//
	// The consequence is not merely a polluted archive. Every resume
	// and gap computation we make reads the archive frontier via
	// inventory.HighestArchivedLSN, which returns the highest segment's
	// end LSN WITHOUT regard to which cluster wrote it. A foreign
	// segment at a higher number therefore drags the frontier forward,
	// and `wal stream` resumes past WAL the real cluster has not
	// archived yet — silently, since from the streamer's side the
	// frontier looks perfectly ordinary.
	if err := guardSystemIdentifier(cmd.Context(), sp, "wal push", opts.deployment, sysID, opts.allowSysIDChange); err != nil {
		return err
	}

	// WORM thread: when the repo carries a retention policy, both
	// chunks (via casdefault.NewWithRetention) and the per-segment
	// manifest (via walsink.PushOptions.WORM) get the policy
	// propagated. now is captured here once per push so chunks +
	// manifest of THIS segment share the same retention deadline,
	// matching the pattern the backup runner uses.
	wormNow := time.Now().UTC()
	// Encrypt the segment under the deployment's shared DEK when a local KEK
	// exists, so WAL is no longer plaintext at rest (issue #106). The CAS and
	// the manifest envelope MUST use the same DEK; buildWALEncryption returns
	// both. nil enc → plaintext push (no KEK), preserving prior behaviour.
	dekRetainUntil, dekMode := wormDEKParams(repoMeta, wormNow)
	enc, encInfo, err := resolveWALEncryption(cmd.Context(), sp, opts.deployment, opts.kekRef, opts.kmsConfig, dekRetainUntil, dekMode)
	if err != nil {
		return output.NewError("wal.encryption_setup_failed",
			fmt.Sprintf("wal push: %v", err)).Wrap(err)
	}
	var cas *repo.CAS
	if enc != nil {
		cas = casdefault.NewEncryptedWithRetention(sp, enc, repoMeta.WORM, wormNow,
			casdefault.WithCompressionLevel(repoMeta.Compression))
	} else {
		cas = casdefault.NewWithRetention(sp, repoMeta.WORM, wormNow,
			casdefault.WithCompressionLevel(repoMeta.Compression))
	}
	m, err := walsink.PushSegmentFile(cmd.Context(), cas, sp, opts.segmentPath, walsink.PushOptions{
		Deployment:       opts.deployment,
		SystemIdentifier: sysID,
		WORM:             repoMeta.WORM,
		Encryption:       encInfo,
		SegmentSize:      opts.segSize,
	})
	if err != nil {
		return mapWalPushError(opts.segmentPath, err)
	}

	return d.Result(output.NewResult(cmd.CommandPath()).WithBody(walPushResultBody{
		Deployment:  opts.deployment,
		SegmentName: m.SegmentName,
		Timeline:    m.Timeline,
		StartLSN:    m.StartLSN,
		EndLSN:      m.EndLSN,
		ChunkCount:  len(m.Chunks),
		BytesIn:     m.SegmentSize,
	}))
}

func mapWalPushError(path string, err error) error {
	if errors.Is(err, walsink.ErrNotASegmentFile) {
		return output.NewError("notfound.wal_segment_name",
			fmt.Sprintf("wal push: %v", err)).
			WithSuggestion(&output.Suggestion{
				Human: "this archive_command input is neither a canonical 16 MiB WAL segment nor a recognised companion file (.backup / .history / .partial) — check the %f PG passed",
			}).Wrap(err)
	}
	// Split-brain must surface as its documented code. walsink reports it
	// as a message prefix ("splitbrain.content_mismatch: ...") and this
	// function used to wrap everything as wal.push_failed, so the code an
	// operator's automation was told to route on — docs/reference/
	// error-codes.md, `splitbrain.*` — never appeared. That is the
	// signal for two clusters archiving into one lineage; it has to be
	// matchable without parsing prose.
	if code := splitBrainCode(err); code != "" {
		return output.NewError(code, fmt.Sprintf("wal push: %v", err)).
			WithSuggestion(&output.Suggestion{
				Human: "another writer has already archived this WAL with different content — two clusters are archiving into one lineage, or the archive was altered. Stop archiving from this node and follow runbook R7 (docs/reference/runbooks/R7-patroni-split-brain.md) before retrying",
			}).Wrap(err)
	}
	return output.NewError("wal.push_failed",
		fmt.Sprintf("wal push: %v", err)).Wrap(err)
}

type walPushResultBody struct {
	Deployment  string `json:"deployment"`
	SegmentName string `json:"segment_name"`
	Timeline    uint32 `json:"timeline"`
	StartLSN    string `json:"start_lsn"`
	EndLSN      string `json:"end_lsn"`
	ChunkCount  int    `json:"chunk_count"`
	BytesIn     int64  `json:"bytes_in"`
}

// WriteText renders the WAL push result as a single-line confirmation to w.
func (b walPushResultBody) WriteText(w io.Writer) error {
	_, err := fmt.Fprintf(w,
		"✓ wal push %s (TLI %d, %d chunks, %s)",
		b.SegmentName, b.Timeline, b.ChunkCount, humanBytes(b.BytesIn))
	return err
}

// walPushAuxResultBody is the success body for an auxiliary
// (`.backup` / `.history`) archive_command invocation.  Distinct
// schema from walPushResultBody so JSON consumers can tell the two
// apart at a glance — no chunk count, no LSN, no segment name.
type walPushAuxResultBody struct {
	Deployment string `json:"deployment"`
	FileName   string `json:"file_name"`
	Kind       string `json:"kind"`
	RepoKey    string `json:"repo_key"`
}

// WriteText renders the auxiliary-file push result as a single-line
// confirmation to w.
func (b walPushAuxResultBody) WriteText(w io.Writer) error {
	_, err := fmt.Fprintf(w,
		"✓ wal push %s (%s, archived to %s)",
		b.FileName, b.Kind, b.RepoKey)
	return err
}

func auxiliaryKindString(k walsink.AuxiliaryFileKind) string {
	switch k {
	case walsink.AuxiliaryBackup:
		return "backup-history"
	case walsink.AuxiliaryHistory:
		return "timeline-history"
	case walsink.AuxiliaryPartial:
		return "partial-segment"
	default:
		return "unknown"
	}
}

// newWalFetchCmd implements `pg_hardstorage wal fetch <deployment>
// <segment-name> <target-path>`. PostgreSQL invokes this from
// restore_command during recovery, substituting %f for the segment
// name and %p for the destination path.
//
// PG-contract semantics:
//
//   - Exit 0 on successful retrieval (segment exists in repo and was
//     written byte-for-byte to <target-path>).
//   - Exit non-zero when the segment isn't in the repo. PG treats
//     this as "no more WAL available" and stops recovery. We return
//     a "notfound" structured error with code "wal.fetch.not_found".
//   - Companion files PG archives — `.history` (timeline navigation),
//     `.backup` (backup-history), `.partial` (a timeline's last partial
//     segment on promotion) — are stored verbatim by `wal push` (issue #10)
//     and served here via the auxiliary path. A request for one not in the
//     repo still hits the not-found path, which PG handles gracefully (a
//     missing `.history` just means "stay on the requested timeline").
//
// Atomicity: the segment is reassembled into <target-path>.tmp and
// atomically renamed. PG's recovery treats partial files as
// truncation, so atomic rename matters.
func newWalFetchCmd() *cobra.Command {
	var (
		repoURL     string
		expectSysID string
	)
	c := &cobra.Command{
		Use:   "fetch <deployment> <segment-name> <target-path>",
		Short: "Fetch one WAL segment from the repository (restore_command shim)",
		Long: `Reassemble one PostgreSQL WAL segment from the repository's
content-addressed chunk store into <target-path>.

PostgreSQL invokes this command from restore_command during recovery;
the canonical configuration line is:

  restore_command = 'pg_hardstorage wal fetch <deployment> %f %p --repo <url>'

The deployment + repo identify the source; %f and %p are PG's
substitutions for the segment file name and the target path
respectively.

Exit codes:
  0  - segment retrieved and written
  6  - segment not in repo (ExitNotFound)
  >0 - other error (network, repo missing, etc.)

IMPORTANT: at end-of-archive this command exits 6, NOT 1, and if you
hand-write a restore_command you must translate the codes yourself.
PostgreSQL hears only two things from restore_command: a plain nonzero
exit means "file not available" — which during unbounded recovery
means END OF ARCHIVE: stop, promote, report success — and a
termination by signal aborts recovery. So (1) map 6 -> 1, the honest
"no more WAL" answer, and (2) do NOT let any other failure exit
plainly: a storage outage or key failure that exits 1..255 reads as a
clean end-of-archive and PostgreSQL promotes a silently truncated
cluster. The line ` + "`pg_hardstorage restore`" + ` writes does both via the
shim '...; ec=$?; [ $ec = 0 ] && exit 0; [ $ec = 6 ] && exit 1;
kill -s ABRT $$' (one-shot recovery; standby restore_commands keep the
lenient '[ $ec = 6 ] && exit 1 || exit $ec' because a standby polls
forever and nonzero legitimately means "not archived yet").`,
		Args:         cobra.ExactArgs(3),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runWalFetch(cmd, walFetchOptions{
				deployment:  args[0],
				segmentName: args[1],
				targetPath:  args[2],
				repoURL:     repoURL,
				expectSysID: expectSysID,
			})
		},
	}
	c.Flags().StringVar(&repoURL, "repo", "",
		"repository URL (file://, s3://, ...) — must already exist (required)")
	_ = c.MarkFlagRequired("repo")
	c.Flags().StringVar(&expectSysID, "expect-system-identifier", "",
		"refuse any WAL segment whose manifest records a different pg_control system_identifier — belt-and-braces against a deployment name reused across clusters; restore_command generated by `restore` passes the seed backup's identifier automatically")
	return c
}

type walFetchOptions struct {
	deployment  string
	segmentName string
	targetPath  string
	repoURL     string
	// expectSysID, when non-empty, refuses segments recorded under a
	// different cluster identity — see checkFetchSystemIdentifier.
	expectSysID string
}

// runWalFetch is the body of `wal fetch`. PG invokes this once per
// segment during recovery; it must be quiet on success (PG ignores
// stdout). Errors flow through the normal Result/Error path so
// `--output json` consumers (e.g. test harnesses) get structured
// information.
func runWalFetch(cmd *cobra.Command, opts walFetchOptions) error {
	d := DispatcherFrom(cmd)
	if err := validateWALDeployment("wal fetch", opts.deployment); err != nil {
		return err
	}

	// Open repo. The same error mapping as `wal stream`.
	_, sp, err := repo.Open(cmd.Context(), opts.repoURL)
	if err != nil {
		return mapRepoOpenErr(opts.repoURL, err)
	}
	defer sp.Close()

	// Auxiliary files (`.backup` / `.history`) are stored verbatim
	// alongside segment manifests since issue #10 — when PG asks
	// for one, retrieve the raw bytes and write them straight to
	// %p. Recovery uses `.history` to navigate timelines; `.backup`
	// requests are rare but operators sometimes hit them when
	// resurrecting an external base backup, and "fetch what we
	// archived" is the obvious symmetric behaviour.
	if kind := walsink.ClassifyArchiveInput(opts.segmentName); kind != walsink.AuxiliaryNone {
		return runWalFetchAuxiliary(cmd, sp, opts, kind)
	}

	// Validate the segment name shape. We accept the canonical 24-
	// character hex form. Anything else is reported as not-found so
	// PG's recovery behaves naturally. Code prefix "notfound." maps
	// to ExitNotFound (6) per the v1 exit-code contract.
	tli, _, ok := parseSegmentNameForFetch(opts.segmentName)
	if !ok {
		return output.NewError("notfound.wal_segment_name",
			fmt.Sprintf("wal fetch: %q is not a canonical WAL segment name", opts.segmentName))
	}

	// Locate the manifest. SegmentPath embeds the timeline+name
	// canonical layout; we read the manifest body verbatim, parse,
	// then walk its chunks.
	key := walsink.SegmentPath(opts.deployment, tli, opts.segmentName)
	rc, err := sp.Get(cmd.Context(), key)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return output.NewError("notfound.wal_segment",
				fmt.Sprintf("wal fetch: segment %s not in repo", opts.segmentName))
		}
		return output.NewError("wal.fetch.read_failed",
			fmt.Sprintf("wal fetch: read manifest %q: %v", key, err)).Wrap(err)
	}
	body, err := storage.ReadAllLimited(rc, storage.MaxRecordBytes)
	_ = rc.Close()
	if err != nil {
		return output.NewError("wal.fetch.read_failed",
			fmt.Sprintf("wal fetch: read manifest body: %v", err)).Wrap(err)
	}

	m, err := walsink.ParseSegmentManifest(body)
	if err != nil {
		return output.NewError("wal.fetch.bad_manifest",
			fmt.Sprintf("wal fetch: parse manifest: %v", err)).Wrap(err)
	}
	// Recompute the expected contiguous segment number from the
	// requested name using the MANIFEST'S recorded segment size — PG
	// packs 4 GiB / size segments per log-id, so segment_number depends
	// on the cluster's wal_segment_size. Using the segNum from
	// parseSegmentNameForFetch (which assumes the 16 MiB default) would
	// falsely reject every non-default-size cluster here.
	// Refuse a manifest whose recorded segment size is not one PG can
	// have. segment_number is derived from it, so a bogus size yields a
	// bogus expectation and the mismatch below would blame the caller's
	// segment name for a manifest that is itself corrupt — pointing the
	// operator at the wrong thing during a WAL fetch. wal_list applies
	// the same check when it reads a size off disk.
	if !walsink.ValidSegmentSize(m.SegmentSize) {
		return output.NewError("wal.fetch.bad_manifest",
			fmt.Sprintf("wal fetch: manifest records segment_size=%d, which no PostgreSQL "+
				"cluster can have (must be a power of two from 1 MiB to 1 GiB) — the manifest "+
				"is corrupt", m.SegmentSize))
	}
	_, expectedSegNum, _ := walsink.ParseSegmentName(opts.segmentName, m.SegmentSize)
	if m.SegmentNumber != expectedSegNum {
		// No .Wrap here: err is nil at this point (ParseSegmentManifest
		// succeeded). Wrapping nil would give the structured error an
		// empty Unwrap chain — this mismatch is self-contained.
		return output.NewError("wal.fetch.manifest_mismatch",
			fmt.Sprintf("wal fetch: manifest segment_number=%d but caller asked for %d (segment %q, size %d)",
				m.SegmentNumber, expectedSegNum, opts.segmentName, m.SegmentSize))
	}
	// The manifest is unsigned, so confirm it is the one this key is
	// supposed to hold: a manifest copied from another timeline, segment
	// or deployment would otherwise assemble hash-valid but WRONG WAL.
	if m.Timeline != tli || m.SegmentName != opts.segmentName ||
		(m.Deployment != "" && m.Deployment != opts.deployment) {
		return output.NewError("wal.fetch.manifest_mismatch",
			fmt.Sprintf("wal fetch: manifest at %s describes %s/%s timeline %d, not %s/%s timeline %d (replayed or misplaced segment manifest)",
				key, m.Deployment, m.SegmentName, m.Timeline, opts.deployment, opts.segmentName, tli))
	}
	if err := checkFetchSystemIdentifier(opts.expectSysID, m.SystemIdentifier, opts.segmentName); err != nil {
		return err
	}

	// Reassemble bytes through the CAS, write atomically.
	//
	// Pick the CAS from the segment's own posture:
	//   - Encrypted segment (issue #106): the manifest carries its envelope,
	//     so resolve the shared DEK from THAT and decrypt — this works even
	//     when no base backup exists yet (WAL-first). A missing keyring /
	//     unresolvable DEK is a hard error: the chunks are ciphertext and
	//     can't be reassembled without the key.
	//   - Plaintext segment: a plain CAS. But the chunk store is shared with
	//     base backups (content-addressed by PLAINTEXT hash), so a
	//     plaintext-era WAL segment can dedup against an ENCRYPTED backup
	//     chunk; the plain CAS then fails with encryption.ErrUnknownAlgorithm.
	//     Only on that specific error do we fall back to the deployment's
	//     shared DEK resolved from a base-backup manifest. The all-plaintext
	//     common case pays nothing.
	if m.Encryption != nil {
		encCAS, reason := decryptingCASFromEnvelope(cmd.Context(), sp,
			m.Encryption.Scheme, m.Encryption.KEKRef, m.Encryption.WrappedDEK)
		if encCAS == nil {
			// The reason matters more here than almost anywhere: this
			// runs inside restore_command, in a minimal recovery
			// environment, and "could not be resolved" collapses a
			// half-dozen distinct faults — keyring path unresolvable,
			// kek.bin absent, kek.bin REFUSED for its file mode (the
			// keystore requires 0600), wrong KEK, KMS unreachable —
			// each with a different fix. An operator mid-recovery gets
			// one shot at reading this line before PG gives up on the
			// segment.
			return output.NewError("wal.fetch.decrypt_unavailable",
				fmt.Sprintf("wal fetch: segment %q is encrypted but its DEK could not be resolved (%s) — recovery needs key access, same as an encrypted base-backup restore", opts.segmentName, reason))
		}
		if err := writeSegmentAtomically(cmd.Context(), encCAS, m, opts.targetPath); err != nil {
			return err
		}
	} else {
		cas := casdefault.New(sp)
		err = writeSegmentAtomically(cmd.Context(), cas, m, opts.targetPath)
		if err != nil && errors.Is(err, encryption.ErrUnknownAlgorithm) {
			if encCAS, ok := buildWALDecryptingCAS(cmd.Context(), sp, opts.deployment); ok {
				err = writeSegmentAtomically(cmd.Context(), encCAS, m, opts.targetPath)
			}
		}
		if err != nil {
			return err
		}
	}

	// Success. Emit a Result so JSON consumers get a structured
	// document; PG's stdout is ignored so this is operator-tooling
	// only.
	return d.Result(output.NewResult(cmd.CommandPath()).WithBody(walFetchResultBody{
		Deployment:  opts.deployment,
		SegmentName: m.SegmentName,
		Timeline:    m.Timeline,
		StartLSN:    m.StartLSN,
		EndLSN:      m.EndLSN,
		BytesOut:    m.SegmentSize,
		ChunkCount:  len(m.Chunks),
		TargetPath:  opts.targetPath,
	}))
}

// fetchAuxBody reads an auxiliary file's bytes from the repo. The primary
// location is the archive_command aux path (AuxiliaryFilePath). For a
// `.history` request that misses there, it falls back to the streaming-HA
// follower's timeline store (wal/<dep>/timelines/<decimal-tli>.history) — the
// follower captures `.history` files on a failover into THAT store, separate
// from the archive aux path, so without this fallback a `wal stream`-only
// (no archive_command) HA deployment can't fetch the timeline-history file PG
// needs to navigate past the failover during a PITR. Either location is
// authoritative; we serve whichever has it.
func fetchAuxBody(ctx context.Context, sp storage.StoragePlugin, key string, kind walsink.AuxiliaryFileKind, deployment, segmentName string) ([]byte, error) {
	rc, err := sp.Get(ctx, key)
	if err == nil {
		defer rc.Close()
		return storage.ReadAllLimited(rc, storage.MaxRecordBytes)
	}
	if !errors.Is(err, storage.ErrNotFound) {
		return nil, err
	}
	if kind == walsink.AuxiliaryHistory {
		if tli, ok := historyRequestTLI(segmentName); ok {
			b, terr := timeline.New(sp).Get(ctx, deployment, tli)
			if terr == nil {
				return b, nil // found in the follower's timeline store
			}
			// Only a genuine miss in BOTH places is NotFound. Any other
			// timeline-store failure must surface: reporting it as "no such
			// file" lets PG, under recovery_target_timeline='latest',
			// silently stay on the pre-failover timeline. The caller maps a
			// non-NotFound error to wal.fetch.read_failed, which aborts
			// recovery so the operator can retry once storage is healthy.
			if !errors.Is(terr, storage.ErrNotFound) {
				return nil, fmt.Errorf("timeline store: %w", terr)
			}
		}
	}
	return nil, err // original NotFound from the aux path
}

// historyRequestTLI parses the timeline from a PG history-file request name
// (`00000002.history`, 8 hex chars) into the uint32 the follower's timeline
// store keys on. Returns false when name isn't a `<hex>.history`.
func historyRequestTLI(name string) (uint32, bool) {
	s := strings.TrimSuffix(name, ".history")
	if s == name || s == "" {
		return 0, false
	}
	v, err := strconv.ParseUint(s, 16, 32)
	if err != nil {
		return 0, false
	}
	return uint32(v), true
}

// runWalFetchAuxiliary streams an archived `.backup` or `.history`
// file from the repo to the target path PG passed.  Symmetric to
// PushAuxiliaryFile (issue #10): no chunk reassembly, no manifest
// parsing — just a verbatim copy with the same atomic-rename
// guarantees as the segment path so a crash during recovery never
// leaves PG looking at a truncated history file.
func runWalFetchAuxiliary(cmd *cobra.Command, sp storage.StoragePlugin, opts walFetchOptions, kind walsink.AuxiliaryFileKind) error {
	d := DispatcherFrom(cmd)
	// The aux basename flows straight into the repo key
	// (AuxiliaryFilePath interpolates it), so — like the 24-hex
	// segment-name gate — reject a name carrying path separators or a
	// ".." traversal component. Real PG aux names ("00000003.history",
	// "<24hex>.<offset>.backup") never contain these. The storage layer
	// already refuses escaping keys, but matching the segment path's
	// posture keeps the failure a clean NotFound (exit 6, "no such
	// file" — the recovery-natural signal) instead of a read_failed
	// (exit 1) and avoids leaning on every backend's key sanitiser.
	if !safeAuxBasename(opts.segmentName) {
		return output.NewError("notfound.wal_segment_name",
			fmt.Sprintf("wal fetch: %q is not a valid auxiliary file name", opts.segmentName))
	}
	key := walsink.AuxiliaryFilePath(opts.deployment, opts.segmentName, kind)
	body, err := fetchAuxBody(cmd.Context(), sp, key, kind, opts.deployment, opts.segmentName)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			// Recovery treats not-found here as "no such
			// timeline / no backup-history archived" — for
			// `.history` PG continues without it, which is
			// what we want when the cluster is on the original
			// timeline and never promoted.
			return output.NewError("notfound.wal_segment",
				fmt.Sprintf("wal fetch: %s not in repo", opts.segmentName))
		}
		return output.NewError("wal.fetch.read_failed",
			fmt.Sprintf("wal fetch: read aux file %q: %v", key, err)).Wrap(err)
	}

	tmp := opts.targetPath + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return output.NewError("wal.fetch.target_open",
			fmt.Sprintf("wal fetch: open %q: %v", tmp, err)).Wrap(err)
	}
	cleanup := func() { _ = os.Remove(tmp) }
	if _, err := f.Write(body); err != nil {
		_ = f.Close()
		cleanup()
		return output.NewError("wal.fetch.write_failed",
			fmt.Sprintf("wal fetch: write to %q: %v", tmp, err)).Wrap(err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		cleanup()
		return output.NewError("wal.fetch.fsync_failed",
			fmt.Sprintf("wal fetch: fsync: %v", err)).Wrap(err)
	}
	if err := f.Close(); err != nil {
		cleanup()
		return output.NewError("wal.fetch.close_failed",
			fmt.Sprintf("wal fetch: close: %v", err)).Wrap(err)
	}
	if err := os.Rename(tmp, opts.targetPath); err != nil {
		cleanup()
		return output.NewError("wal.fetch.rename_failed",
			fmt.Sprintf("wal fetch: rename %q -> %q: %v", tmp, opts.targetPath, err)).Wrap(err)
	}
	if err := fsutil.SyncDir(filepath.Dir(opts.targetPath)); err != nil {
		return output.NewError("wal.fetch.fsync_failed",
			fmt.Sprintf("wal fetch: fsync parent dir: %v", err)).Wrap(err)
	}
	return d.Result(output.NewResult(cmd.CommandPath()).WithBody(walFetchAuxResultBody{
		Deployment: opts.deployment,
		FileName:   opts.segmentName,
		Kind:       auxiliaryKindString(kind),
		BytesOut:   int64(len(body)),
		TargetPath: opts.targetPath,
	}))
}

// walFetchAuxResultBody is the success body for an auxiliary
// fetch.  Distinct from walFetchResultBody so JSON consumers can
// tell segment vs aux apart without sniffing field shapes.
type walFetchAuxResultBody struct {
	Deployment string `json:"deployment"`
	FileName   string `json:"file_name"`
	Kind       string `json:"kind"`
	BytesOut   int64  `json:"bytes_out"`
	TargetPath string `json:"target_path"`
}

// WriteText renders the auxiliary-file fetch result as a single-line
// confirmation to w.
func (b walFetchAuxResultBody) WriteText(w io.Writer) error {
	_, err := fmt.Fprintf(w,
		"✓ wal fetch %s -> %s (%s, %s)",
		b.FileName, b.TargetPath, b.Kind, humanBytes(b.BytesOut))
	return err
}

// parseSegmentNameForFetch validates the 24-char canonical name and
// extracts (timeline, segment_number). Returns ok=false for anything
// that doesn't match — including ".history" file requests, which
// fall through to a not-found response.
// slotNameCharsSafe reports whether s is composed solely of
// [A-Za-z0-9_] and is 1–63 chars — the character class PG permits in a
// replication slot name. Deliberately does NOT impose ValidIdentifier's
// "must start with a letter/underscore" rule: PG allows digit-start
// slot names, so enforcing that here would refuse a pre-existing valid
// slot. The sole purpose is to reject the injection surface
// (whitespace, quotes, ';', '/', backslash, control chars) before the
// name reaches an unquoted replication-protocol command.
func slotNameCharsSafe(s string) bool {
	if s == "" || len(s) > 63 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '_':
		case c >= '0' && c <= '9':
		case c >= 'a' && c <= 'z':
		case c >= 'A' && c <= 'Z':
		default:
			return false
		}
	}
	return true
}

// validSystemIdentifier reports whether s is a PG system_identifier in
// the canonical unsigned-decimal form: a positive uint64. Rejects
// empty, zero (no real cluster reports 0 — the segment-header path
// refuses it too), hex, signs, and any non-digit garbage.
func validSystemIdentifier(s string) bool {
	n, err := strconv.ParseUint(s, 10, 64)
	return err == nil && n != 0
}

// safeAuxBasename reports whether name is a plain filename safe to
// interpolate into a repo key: non-empty, no path separators, and no
// ".." traversal component. Legitimate ".history"/".backup" names
// contain only hex, single dots, and the suffix — never "/", "\", or
// "..".
func safeAuxBasename(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	if strings.ContainsAny(name, `/\`) {
		return false
	}
	if strings.Contains(name, "..") {
		return false
	}
	return true
}

func parseSegmentNameForFetch(name string) (uint32, uint64, bool) {
	if len(name) != 24 {
		return 0, 0, false
	}
	tli, err1 := parseHex32(name[:8])
	if err1 != nil {
		return 0, 0, false
	}
	segNum, ok := parseSegmentNumber(name)
	if !ok {
		return 0, 0, false
	}
	return tli, segNum, true
}

// buildWALDecryptingCAS returns a CAS that can decrypt chunks written
// under the deployment's shared DEK — needed when a plaintext WAL segment
// deduped against an encrypted base-backup chunk in the shared
// chunks/sha256/ namespace. The DEK is the single key every encrypted
// backup under one KEK shares, so any backup manifest's envelope yields
// it; we resolve the KEK from the keyring (local custody) or the cloud
// KMS, mirroring a base-backup restore.
//
// Best-effort: any failure to find an encrypted manifest or resolve the
// DEK returns ok=false, and the caller keeps the original plaintext-CAS
// error. That's the right posture — an environment that can't reach the
// keyring here also can't restore the encrypted base backup, so the
// failure is consistent and the error already names the unreadable chunk.
func buildWALDecryptingCAS(ctx context.Context, sp storage.StoragePlugin, deployment string) (*repo.CAS, bool) {
	var info *backup.EncryptionInfo
	for m, lerr := range backup.NewManifestStore(sp).ListAttestationlessAuto(ctx, deployment) {
		if lerr != nil || m == nil || m.Encryption == nil {
			continue
		}
		info = m.Encryption
		break
	}
	if info == nil {
		return nil, false
	}
	cas, _ := decryptingCASFromEnvelope(ctx, sp, info.Scheme, info.KEKRef, info.WrappedDEK)
	return cas, cas != nil
}

// decryptingCASFromEnvelope resolves the plaintext DEK described by a single
// envelope (scheme / kekRef / base64 wrapped DEK) — via cloud KMS or the local
// keyring, mirroring a base-backup restore — and returns a CAS that decrypts
// chunks with it, or (nil, reason) naming exactly which step refused.
//
// The reason string exists because this used to be a bare ok=false, and
// a debugging session inside a recovery container burned three
// container-boot cycles distinguishing "keyring path unresolvable" from
// "kek.bin has mode 0644; require 0600" — a distinction the keystore
// reports precisely and this function used to discard. wal fetch runs
// inside restore_command, in the most minimal environment the product
// ever sees; its errors must carry everything the operator needs,
// because there is no second command to run for detail. Shared by the
// segment-manifest envelope path (issue #106) and the backup-manifest
// fallback.
func decryptingCASFromEnvelope(ctx context.Context, sp storage.StoragePlugin, scheme, kekRef, wrappedB64 string) (*repo.CAS, string) {
	if scheme != "aes-256-gcm" {
		return nil, fmt.Sprintf("unsupported encryption scheme %q", scheme)
	}
	wrapped, err := base64.StdEncoding.DecodeString(wrappedB64)
	if err != nil {
		return nil, fmt.Sprintf("wrapped DEK is not valid base64: %v", err)
	}

	var dek []byte
	if s := kms.SchemeOf(kekRef); s != "" && s != "local" {
		// Provider settings come from the `kms.providers` entry matching
		// this manifest's own KEKRef.
		d, uerr := keystore.UnwrapDEK(ctx, kekRef, wrapped, keystore.UnwrapOpts{
			ProviderConfig: deploymentKMSResolver(nil)(kekRef),
		})
		if uerr != nil {
			return nil, fmt.Sprintf("KMS unwrap via %s failed: %v", kekRef, uerr)
		}
		dek = d
	} else {
		pth, perr := paths.Resolve(paths.DefaultOptions())
		if perr != nil {
			return nil, fmt.Sprintf("keyring path unresolvable: %v", perr)
		}
		if pth.Keyring.Value == "" {
			return nil, "no keyring directory configured (set PG_HARDSTORAGE_KEYRING_DIR in the recovery environment)"
		}
		if !keystore.KEKExists(pth.Keyring.Value) {
			return nil, fmt.Sprintf("no readable %s in keyring %s", keystore.KEKFileName, pth.Keyring.Value)
		}
		kek, kerr := keystore.KEKResolver(pth.Keyring.Value)(kekRef)
		if kerr != nil {
			return nil, fmt.Sprintf("KEK load from %s failed: %v", pth.Keyring.Value, kerr)
		}
		d, uerr := encryption.Unwrap(kek, wrapped)
		if uerr != nil {
			return nil, fmt.Sprintf("DEK unwrap failed (wrong KEK for ref %q?): %v", kekRef, uerr)
		}
		dek = d[:]
	}

	enc, err := aesgcm.New(dek)
	if err != nil {
		return nil, fmt.Sprintf("cipher init: %v", err)
	}
	return casdefault.NewEncrypted(sp, enc), ""
}

// deploymentBackupKEKRef returns the KEKRef of the deployment's first
// encrypted base-backup manifest, if any. Used to detect the deployment's
// established encryption posture so WAL doesn't encrypt under a KEK that
// diverges from the backups. Manifests are read without verification (same
// posture as buildWALDecryptingCAS — the KEKRef only steers posture, the
// unwrap step is the real gate).
func deploymentBackupKEKRef(ctx context.Context, sp storage.StoragePlugin, deployment string) (string, bool) {
	for m, lerr := range backup.NewManifestStore(sp).ListAttestationlessAuto(ctx, deployment) {
		if lerr != nil || m == nil || m.Encryption == nil {
			continue
		}
		return m.Encryption.KEKRef, true
	}
	return "", false
}

// buildWALEncryption resolves the deployment's shared DEK from cfg and returns
// an encryptor plus the envelope to stamp on segment manifests, so WAL segments
// are encrypted at rest under the SAME key base backups use (issues #106/#108).
//
// cfg comes from the same resolveBackupEncryption builder backups use, so the
// key-custody model matches exactly:
//   - local KEK (cfg.KEK set, KEKRef "local:default") — wrap/unwrap in-process.
//   - cloud KMS (cfg.Provider set) — wrap/unwrap via the provider.
//   - cfg == nil — no encryption configured (no keyring, no --kek): plaintext.
//
// The shared DEK is minted via sharedkey.ResolveOrMint, which serialises
// the mint through an atomic single-winner PUT on a well-known shared-DEK
// object (seeded from existing base-backup / WAL manifests for legacy
// repos). This makes concurrent WAL streaming and base backups converge on
// ONE DEK even when neither has committed a manifest yet — the earlier
// scan-then-mint could have each writer mint a DIFFERENT DEK, leaving a
// full-page image that deduped against a base chunk unrestorable (issue
// #31). A prior DEK that cfg can't unwrap FAILS the write rather than
// forking a fresh DEK that would leave deduped chunks unrestorable (issue #28).
//
// Divergence guard: if the deployment's established backups use a DIFFERENT
// KEKRef than cfg, WAL stays plaintext rather than diverge (e.g. a leftover
// local kek.bin while backups are cloud-KMS, or a mismatched --kek). The
// read-side mitigation still covers any cross-posture chunk collision.

// wormDEKParams resolves the shared-DEK retention deadline + mode from the
// repo's WORM policy (zero time on a non-WORM repo). The shared DEK must be
// Object-Locked at least as long as any backup it decrypts.
func wormDEKParams(repoMeta *repo.Metadata, now time.Time) (time.Time, storage.WORMMode) {
	if repoMeta == nil || repoMeta.WORM.IsZero() {
		return time.Time{}, ""
	}
	return repoMeta.WORM.RetainUntil(now), storage.WORMMode(repoMeta.WORM.Mode)
}

func buildWALEncryption(ctx context.Context, sp storage.StoragePlugin, deployment string, cfg *runner.EncryptionConfig, dekRetainUntil time.Time, dekMode storage.WORMMode) (encryption.Encryptor, *walsink.EncryptionInfo, error) {
	if cfg == nil {
		return nil, nil, nil // no encryption configured → plaintext WAL
	}
	if established, ok := deploymentBackupKEKRef(ctx, sp, deployment); ok && established != cfg.KEKRef {
		return nil, nil, nil // mismatched posture → stay plaintext (avoid divergence)
	}

	// Custody-specific wrap/unwrap — the only thing that differs between the
	// local-KEK and cloud-KMS paths.
	var unwrap sharedkey.Unwrapper
	var wrap func(dek [encryption.KeyLen]byte) ([]byte, error)
	if cfg.Provider != nil {
		unwrap = func(w []byte) ([]byte, error) { return cfg.Provider.UnwrapDEK(ctx, w) }
		wrap = func(dek [encryption.KeyLen]byte) ([]byte, error) { return cfg.Provider.WrapDEK(ctx, dek[:]) }
	} else {
		kek := cfg.KEK
		unwrap = func(w []byte) ([]byte, error) {
			d, uerr := encryption.Unwrap(kek, w)
			if uerr != nil {
				return nil, uerr
			}
			return d[:], nil
		}
		wrap = func(dek [encryption.KeyLen]byte) ([]byte, error) { return encryption.Wrap(kek, dek) }
	}

	// ResolveOrMint mints the shared DEK atomically (single-winner PUT on
	// the shared-DEK object), so WAL streaming starting concurrently with a
	// base backup converges on ONE DEK. The old Resolve-then-mint path let
	// each writer mint its own DEK when neither had committed a manifest
	// yet, so a WAL full-page image that dedups against a base chunk was
	// stored under a different DEK than the backup manifest referenced it
	// by — leaving the backup unrestorable (issue #31).
	res, rerr := sharedkey.ResolveOrMint(ctx, sp, cfg.KEKRef, unwrap, wrap, dekRetainUntil, dekMode)
	if rerr != nil {
		return nil, nil, fmt.Errorf("wal: cannot determine or mint the shared DEK; refusing to write WAL that the CAS's plaintext-hash dedup would leave unrestorable: %w", rerr)
	}
	if res.UnusableCandidate {
		return nil, nil, fmt.Errorf("wal: a prior DEK for KEK %q exists but could not be unwrapped; refusing to write WAL under a fresh DEK that would leave deduped chunks unrestorable (verify the KEK material matches this repo)", cfg.KEKRef)
	}
	if !res.Have {
		return nil, nil, fmt.Errorf("wal: shared-DEK resolution returned no key for KEK %q", cfg.KEKRef)
	}
	dek := res.DEK

	wrapped, werr := wrap(dek)
	if werr != nil {
		return nil, nil, fmt.Errorf("wal: wrap DEK: %w", werr)
	}
	enc, eerr := aesgcm.New(dek[:])
	if eerr != nil {
		return nil, nil, fmt.Errorf("wal: build encryptor: %w", eerr)
	}
	env := &walsink.EncryptionInfo{
		Scheme:          enc.Name(),
		KEKRef:          cfg.KEKRef,
		WrappedDEK:      base64.StdEncoding.EncodeToString(wrapped),
		EnvelopeVersion: 2,
	}
	return enc, env, nil
}

// resolveWALEncryption builds the WAL encryption config the same way backups
// do (resolveBackupEncryption), then resolves the shared DEK into an encryptor
// + envelope. It owns the cloud-KMS provider's lifecycle: the provider is only
// needed to wrap/unwrap the DEK here, so it is closed before returning — the
// returned encryptor is DEK-based and outlives it (important for `wal stream`,
// which then runs for a long time). Empty kekRef + no keyring → plaintext.
func resolveWALEncryption(ctx context.Context, sp storage.StoragePlugin, deployment, kekRef string, kmsConfig map[string]string, dekRetainUntil time.Time, dekMode storage.WORMMode) (encryption.Encryptor, *walsink.EncryptionInfo, error) {
	keyringDir := ""
	if pth, perr := paths.Resolve(paths.DefaultOptions()); perr == nil {
		keyringDir = pth.Keyring.Value
	}
	// WAL must ride the same KEK as the base backups it interleaves
	// with, so the deployment's kek_ref applies here exactly as it does
	// to `backup`. archive_command *can* carry --kek, but that pins the
	// KEK (and any --kms-config credential) in postgresql.conf, where
	// rotating it means a config reload on the source primary — which
	// is what made config-side resolution the blocker for cloud-KMS WAL
	// (issue #44).
	kekRef, kmsCfg := deploymentKMS(deployment, kekRef, kmsConfig)
	cfg, err := resolveBackupEncryption(ctx, keyringDir, false, false, kekRef, kmsCfg)
	if err != nil {
		return nil, nil, err
	}
	if cfg != nil && cfg.Provider != nil {
		defer cfg.Provider.Close()
	}
	return buildWALEncryption(ctx, sp, deployment, cfg, dekRetainUntil, dekMode)
}

// writeSegmentAtomically reassembles m's chunks from cas into
// <targetPath>.tmp and renames to targetPath. fsync before rename so
// a crash during recovery doesn't leave a half-written segment file
// behind that PG might pick up on next start.
func writeSegmentAtomically(ctx context.Context, cas *repo.CAS, m *walsink.SegmentManifest, targetPath string) error {
	tmp := targetPath + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return output.NewError("wal.fetch.target_open",
			fmt.Sprintf("wal fetch: open %q: %v", tmp, err)).Wrap(err)
	}
	cleanup := func() { _ = os.Remove(tmp) }

	var written int64
	for _, c := range m.Chunks {
		if err := ctx.Err(); err != nil {
			_ = f.Close()
			cleanup()
			return err
		}
		// The chunk's recorded offset MUST equal where we're about to
		// write it: chunks are a contiguous, ascending, gap-free cover of
		// the segment. WAL segment manifests aren't signed, so a corrupt,
		// tampered, or out-of-order chunk list would otherwise assemble
		// bytes (each hash-verified, so individually correct) into the
		// WRONG positions and still pass the total-size check below —
		// silently-corrupt WAL that PG would replay. Refuse instead.
		if c.Offset != written {
			_ = f.Close()
			cleanup()
			return output.NewError("verify.chunk_offset_mismatch",
				fmt.Sprintf("wal fetch: chunk %s offset=%d but assembly is at %d (non-contiguous/out-of-order chunk list — corrupt manifest)",
					c.Hash, c.Offset, written))
		}
		bs, err := cas.GetChunkBytes(ctx, c.Hash)
		if err != nil {
			_ = f.Close()
			cleanup()
			return walFetchChunkError(c.Hash.String(), err)
		}
		if int64(len(bs)) != c.Len {
			_ = f.Close()
			cleanup()
			return output.NewError("verify.chunk_size_mismatch",
				fmt.Sprintf("wal fetch: chunk %s len=%d, manifest says %d",
					c.Hash, len(bs), c.Len))
		}
		if _, err := f.Write(bs); err != nil {
			_ = f.Close()
			cleanup()
			return output.NewError("wal.fetch.write_failed",
				fmt.Sprintf("wal fetch: write to %q: %v", tmp, err)).Wrap(err)
		}
		written += int64(len(bs))
	}

	if written != m.SegmentSize {
		_ = f.Close()
		cleanup()
		return output.NewError("verify.short_assembly",
			fmt.Sprintf("wal fetch: assembled %d bytes, segment_size says %d",
				written, m.SegmentSize))
	}

	if err := f.Sync(); err != nil {
		_ = f.Close()
		cleanup()
		return output.NewError("wal.fetch.fsync_failed",
			fmt.Sprintf("wal fetch: fsync: %v", err)).Wrap(err)
	}
	if err := f.Close(); err != nil {
		cleanup()
		return output.NewError("wal.fetch.close_failed",
			fmt.Sprintf("wal fetch: close: %v", err)).Wrap(err)
	}
	if err := os.Rename(tmp, targetPath); err != nil {
		cleanup()
		return output.NewError("wal.fetch.rename_failed",
			fmt.Sprintf("wal fetch: rename %q -> %q: %v", tmp, targetPath, err)).Wrap(err)
	}
	// Sync the parent directory so the rename(2) survives a power
	// loss.  POSIX file fsync flushes the file's data + inode but
	// NOT the parent dentry list — without this, PG might find no
	// segment file even though we believe the rename succeeded.
	if err := fsutil.SyncDir(filepath.Dir(targetPath)); err != nil {
		return output.NewError("wal.fetch.fsync_failed",
			fmt.Sprintf("wal fetch: fsync parent dir: %v", err)).Wrap(err)
	}
	return nil
}

// walFetchResultBody is the typed Result body for `wal fetch` success.
type walFetchResultBody struct {
	Deployment  string `json:"deployment"`
	SegmentName string `json:"segment_name"`
	Timeline    uint32 `json:"timeline"`
	StartLSN    string `json:"start_lsn"`
	EndLSN      string `json:"end_lsn"`
	BytesOut    int64  `json:"bytes_out"`
	ChunkCount  int    `json:"chunk_count"`
	TargetPath  string `json:"target_path"`
}

// WriteText for the fetch result. Quiet — PG ignores stdout, but
// `pg_hardstorage wal fetch ... --output text` invoked manually at a
// terminal benefits from a 1-line summary.
func (b walFetchResultBody) WriteText(w io.Writer) error {
	_, err := fmt.Fprintf(w,
		"✓ wal fetch %s -> %s (%d chunks, %s)",
		b.SegmentName, b.TargetPath, b.ChunkCount, humanBytes(b.BytesOut))
	return err
}

// newWalStreamCmd implements `pg_hardstorage wal stream <deployment>`.
func newWalStreamCmd() *cobra.Command {
	var opts walStreamOptions
	c := &cobra.Command{
		Use:   "stream <deployment>",
		Short: "Continuously stream WAL into the repository",
		Long: `Stream PostgreSQL's WAL into the configured repository.

The agent connects via the replication protocol on a libpq
connection, ensures the persistent physical replication slot exists
(creating it if absent), and runs an indefinite receive loop.

Each completed 16 MiB segment is content-addressed through the CAS
and committed atomically. The slot's confirmed_flush_lsn is advanced
only after a segment commits — a crash between commits causes
PostgreSQL to resend the segment's bytes on the next start, so the
pipeline is gap-free and idempotent across restarts.

Send SIGINT or SIGTERM (Ctrl-C in an interactive shell) to stop
streaming cleanly. Any partially-buffered segment is discarded; the
slot retains the bytes for the next run.

Resume LSN is determined automatically:
  * If --start-lsn is given, it is used verbatim (must be segment-aligned).
  * Otherwise the highest already-committed segment in the repository
    is used (resume-where-we-left-off).
  * On a fresh deployment with no committed segments, LSN 0/0 is
    passed and PostgreSQL starts from the slot's restart_lsn.`,
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.deployment = args[0]
			return runWalStream(cmd, opts)
		},
	}
	c.Flags().StringVar(&opts.pgConn, "pg-connection", "",
		"libpq connection string for the source PostgreSQL (required)")
	_ = c.MarkFlagRequired("pg-connection")
	c.Flags().StringVar(&opts.repoURL, "repo", "",
		"repository URL (file://, s3://, ...) — must already exist (required)")
	_ = c.MarkFlagRequired("repo")
	c.Flags().StringVar(&opts.slotName, "slot", "",
		"replication slot name (default: pg_hardstorage_<deployment>)")
	c.Flags().StringVar(&opts.startLSN, "start-lsn", "",
		"explicit start LSN (e.g. 0/3000000); overrides resume-from-repo logic")
	DurationDaysVar(c.Flags(), &opts.statusInterval, "status-interval", 10*time.Second,
		"how often to send Standby Status Updates to PostgreSQL")
	OffDurationVar(c.Flags(), &opts.inactivityTimeout, "inactivity-timeout", 0,
		"abort the stream if no message arrives in this duration (0 = streaming default of 5 minutes, which tolerates PG's default wal_sender_timeout=60s with a 10× margin). \"off\" disables the client-side watchdog; required when the source PG has wal_sender_timeout=0 (issue #12)")
	c.Flags().BoolVar(&opts.noInactivityTimeout, "no-inactivity-timeout", false,
		"same as --inactivity-timeout off")
	markFlagDeprecated(c.Flags(), "no-inactivity-timeout", "use --inactivity-timeout off instead")
	c.Flags().BoolVar(&opts.once, "once", false,
		"exit after the first segment commits (useful for testing)")
	c.Flags().BoolVar(&opts.skipPreflight, "skip-preflight", false,
		"skip the PG-configuration preflight (catches wal_level / max_wal_senders / role.replication issues before opening the stream)")
	c.Flags().BoolVar(&opts.noSlot, "no-slot", false,
		"stream without a replication slot (UNSAFE — PG can recycle WAL out from under the streamer; use only for archive-only setups that retain WAL another way)")
	c.Flags().BoolVar(&opts.noReconnect, "no-reconnect", false,
		"exit on stream connection break instead of reconnecting; default behaviour reconnects with exponential backoff (1s → 30s) using EnsureSlot resume — survives Patroni failovers and PG bounces transparently")
	DurationDaysVar(c.Flags(), &opts.maxReconnectBackoff, "max-reconnect-backoff", 30*time.Second,
		"upper bound on the auto-reconnect backoff (initial 1s, doubles on each failure)")
	c.Flags().IntVar(&opts.uploadConcurrency, "upload-concurrency", 0,
		"chunk uploads kept in flight (1..64; default 16). Uploads wait on storage round trips, not CPU, so a high-latency object store benefits from more; 1 is serial")
	c.Flags().StringVar(&opts.durability, "durability", "per-segment",
		"WAL durability: per-segment (one syncfs per 16 MiB segment, the fast default) "+
			"| per-chunk (fsync every chunk — slower, the 'fsync every object' opt-in)")
	c.Flags().StringVar(&opts.kekRef, "kek", "",
		"KEK reference for WAL encryption under a cloud KMS (e.g. aws-kms://...); MUST match the deployment's base-backup KEKRef. Local-KEK encryption is automatic when a keyring kek.bin is present.")
	c.Flags().StringToStringVar(&opts.kmsConfig, "kms-config", nil,
		"cloud KMS provider config (region/endpoint/credentials); only consulted when --kek is a cloud scheme — the same values base backups use.")
	c.Flags().BoolVar(&opts.allowStandbySource, "allow-standby-source", false,
		"stream from a server that is in recovery (a standby) instead of refusing. Off by default: after a failover a single-host --pg-connection reconnects to the DEMOTED node, and PostgreSQL allows replication from a standby — so the archive silently trails the real primary. Use this only when archiving from a replica is deliberate.")
	c.Flags().BoolVar(&opts.allowSysIDChange, "allow-system-identifier-change", false,
		"proceed even when the cluster's pg_control system identifier differs from the "+
			"deployment's already-archived WAL (the pg_upgrade / clone / restore signature). "+
			"By default this is refused to stop two clusters' WAL being interleaved under one "+
			"lineage; set it only when deliberately continuing the deployment onto a new cluster")
	c.Flags().BoolVarP(&opts.verbose, "verbose", "v", false,
		"emit one wal.stream.progress event per --status-interval covering "+
			"the segment just committed, the partial PG is currently writing, "+
			"and the interval throughput.  Off by default (the streamer's "+
			"existing output is a single starting event + the eventual "+
			"stopped event); set this for an interactive view of a long-"+
			"running stream.  Suppressed under --output json — JSON consumers "+
			"should read the structured stream's other events instead.")
	return c
}

// resolveDurability maps the --durability flag to a walsink mode,
// rejecting unknown values. Empty defaults to per-segment.
func resolveDurability(s string) (walsink.DurabilityMode, error) {
	switch s {
	case "", string(walsink.DurabilityPerSegment):
		return walsink.DurabilityPerSegment, nil
	case string(walsink.DurabilityPerChunk):
		return walsink.DurabilityPerChunk, nil
	default:
		return "", fmt.Errorf("wal stream: unknown --durability %q (want per-segment | per-chunk)", s)
	}
}

type walStreamOptions struct {
	deployment          string
	pgConn              string
	repoURL             string
	slotName            string
	startLSN            string
	statusInterval      time.Duration
	inactivityTimeout   time.Duration
	once                bool
	skipPreflight       bool
	noSlot              bool
	noReconnect         bool
	maxReconnectBackoff time.Duration
	noInactivityTimeout bool
	durability          string
	uploadConcurrency   int // --upload-concurrency (0 = default)
	// kekRef + kmsConfig select WAL encryption under a cloud KMS (issue
	// #108). Empty kekRef keeps the automatic local-KEK posture (a keyring
	// kek.bin encrypts WAL transparently). A cloud kekRef MUST match the
	// deployment's base-backup KEKRef so the shared DEK converges.
	kekRef    string
	kmsConfig map[string]string
	// segmentSize is the cluster's probed wal_segment_size in bytes,
	// re-probed by verifyStreamSource on every attempt and threaded into
	// the walsink + the resume/alignment math. streamAttempt never
	// proceeds with it unset.
	segmentSize int64
	// allowSysIDChange overrides the system-identifier preflight: by
	// default `wal stream` refuses to archive into a deployment whose
	// existing WAL was stamped with a DIFFERENT pg_control system
	// identifier (the pg_upgrade / clone / restore signature). Setting
	// this proceeds anyway — only for an operator who deliberately
	// wants to continue the deployment onto a new cluster.
	allowSysIDChange bool

	// allowStandbySource permits streaming from a server in recovery.
	// Off by default: see guardSourceIsPrimary.
	allowStandbySource bool
	// verbose enables periodic `wal.stream.progress` events
	// (one per --status-interval) covering the segment just
	// committed, the partial PG is currently writing, and the
	// recent throughput.  Issue #53 — the streamer's default
	// output is the one-shot starting event plus the eventual
	// stopped event, which looks idle for hours of healthy
	// streaming; verbose mode gives the operator something to
	// watch.
	verbose bool
}

// probeSegmentSize reads the cluster's wal_segment_size — the value the
// streamer must chop and name segments with — and FAILS when it cannot.
//
// It used to fall back to the 16 MiB default on a connect or query
// failure, on the theory that a flaky probe should not block a valid
// stream. But it ran once, at startup: a cluster that was unreachable at
// that moment and reachable a second later streamed its whole life on the
// assumption, and on a cluster built with `initdb --wal-segsize 64MB`
// that names every segment wrongly. A FRESH deployment has no archived
// WAL for guardSegmentSize to contradict, so nothing noticed until a
// restore failed. The size is never assumed now; verifyStreamSource
// probes on every attempt, and a failure here is an ordinary retryable
// setup error — the reconnect loop's backoff, not a guess, covers the
// flaky case.
//
// A probed value that is not a valid WAL segment size (a power of two in
// [1 MiB, 1 GiB]) is refused permanently: PG cannot produce such a size,
// so it signals a broken probe or a non-PG endpoint rather than a real
// cluster, and streaming would mis-name segments.
func probeSegmentSize(ctx context.Context, dsn string) (int64, error) {
	c, err := pg.Connect(ctx, dsn, pg.ModeRegular)
	if err != nil {
		return 0, output.NewError("connect.regular",
			fmt.Sprintf("wal stream: connect to read wal_segment_size: %v", err)).Wrap(err)
	}
	defer c.Close(ctx)
	got, err := pg.QueryWALSegmentSize(ctx, c)
	if err != nil {
		return 0, output.NewError("wal.segment_size_probe_failed",
			fmt.Sprintf("wal stream: could not read wal_segment_size from the cluster: %v — refusing to "+
				"stream on an assumed size, which would mis-name every segment of a cluster built with "+
				"`initdb --wal-segsize`", err)).Wrap(err)
	}
	if !walsink.ValidSegmentSize(got) {
		return 0, output.NewError("preflight.wal_segment_size",
			fmt.Sprintf("wal stream: cluster reports wal_segment_size=%s (%d bytes), which is not a valid WAL "+
				"segment size — PG uses a power of two in [1 MiB, 1 GiB]. Refusing to stream rather than "+
				"mis-name segments.", walSegSizeHuman(got), got))
	}
	return got, nil
}

// verifyStreamSource runs the source guards against the cluster an
// attempt actually reached, and returns the wal_segment_size to stream
// with. It runs on EVERY attempt, after IDENTIFY_SYSTEM and before
// anything is written for that cluster.
//
// Running these once at startup was not enough. The startup checks were
// best-effort — an unreachable PostgreSQL skipped the system-identifier
// guard and made the size probe assume 16 MiB — and the reconnect loop
// then happily pinned whatever cluster it reached first: a re-initdb'd
// or pg_upgrade'd cluster's WAL went into the old lineage, a 64 MiB
// cluster's WAL was chopped at 16 MiB. The reconnect loop exists to
// survive failovers and VIP repoints, which are exactly the events that
// can land the DSN somewhere new, so every attempt is checked:
//
//   - against the repo's recorded identifier (guardSystemIdentifier),
//     which catches a foreign cluster even on the very first attempt;
//   - against the identifier this process first streamed from
//     (checkSysIDContinuity), which catches a switch on a FRESH
//     deployment where the repo has nothing recorded yet — and does so
//     BEFORE streaming, not after an attempt has already archived it;
//   - and for wal_segment_size, freshly probed and compared with what
//     the deployment was archived at (guardSegmentSize).
func verifyStreamSource(ctx context.Context, sp storage.StoragePlugin, opts walStreamOptions, liveSysID string, pinnedSysID *string) (int64, error) {
	if err := guardSystemIdentifier(ctx, sp, "wal stream", opts.deployment, liveSysID, opts.allowSysIDChange); err != nil {
		return 0, err
	}
	if pinnedSysID != nil && liveSysID != "" {
		if err := checkSysIDContinuity(pinnedSysID, liveSysID, opts.deployment, opts.allowSysIDChange); err != nil {
			return 0, err
		}
	}
	segSize, err := probeSegmentSize(ctx, opts.pgConn)
	if err != nil {
		return 0, err
	}
	if err := guardSegmentSize(ctx, sp, "wal stream", opts.deployment, segSize); err != nil {
		return 0, err
	}
	return segSize, nil
}

// guardSystemIdentifier refuses to stream when the live cluster's
// system_identifier differs from the one the deployment's existing WAL
// was archived under. liveSysID == "" or allowChange == true skips the
// check; a probe/read failure or a deployment with no WAL yet also
// skips (conservative — never block a valid stream on a flaky
// preflight, and the first-ever stream establishes the baseline).
func guardSystemIdentifier(ctx context.Context, sp storage.StoragePlugin, who, deployment, liveSysID string, allowChange bool) error {
	if liveSysID == "" || allowChange {
		return nil
	}
	recorded, found, err := deploymentRecordedSysID(ctx, sp, deployment)
	if err != nil || !found || recorded == liveSysID {
		return nil
	}
	return output.NewError("preflight.system_identifier_changed",
		fmt.Sprintf("%s: this cluster's system_identifier is %s, but deployment %q previously "+
			"archived WAL under %s. A changed system identifier means a DIFFERENT cluster — typically a "+
			"pg_upgrade, a restore onto new storage, or a cloned datadir. Streaming the new cluster's WAL "+
			"into the existing lineage would interleave two incompatible clusters under one timeline and "+
			"corrupt point-in-time recovery. Refusing.", who, liveSysID, deployment, recorded)).
		WithSuggestion(&output.Suggestion{
			Human: "back up the new (e.g. pg_upgrade'd) cluster under a FRESH deployment name: the old lineage stays intact for PITR of the pre-upgrade cluster, and a new full backup establishes the new one. Only if you deliberately want to continue THIS deployment onto the new cluster, re-run with --allow-system-identifier-change.",
		})
}

// deploymentRecordedSysID returns the pg_control system_identifier the
// deployment's already-archived WAL was stamped with, read from the
// first committed segment manifest under wal/<deployment>/. found=false
// when no segment has been archived yet. The identifier is cluster-wide
// and stable across timelines, so any one segment manifest is
// representative; we stop at the first readable one.
func deploymentRecordedSysID(ctx context.Context, sp storage.StoragePlugin, deployment string) (string, bool, error) {
	m, found, err := firstSegmentManifestWhere(ctx, sp, deployment,
		func(m *walsink.SegmentManifest) bool { return m.SystemIdentifier != "" })
	if err != nil || !found {
		return "", false, err
	}
	return m.SystemIdentifier, true, nil
}

// guardSegmentSize refuses to stream into a deployment whose already-
// archived WAL was written with a DIFFERENT wal_segment_size.
//
// Segment size shapes both the chop boundary and the segment NAME (PG
// packs 4 GiB / size segments per log-id), so interleaving two sizes
// under one lineage produces names that collide or skip and breaks
// point-in-time recovery — the same failure the system_identifier guard
// beside this one exists to prevent.
//
// Unlike that guard there is no --allow override, because unlike a
// system identifier this value cannot legitimately change: wal_segment_size
// is fixed by initdb --wal-segsize and is immutable for the life of a
// cluster. Same cluster therefore ALWAYS means same size. The live size
// is always freshly probed (verifyStreamSource never assumes one), so a
// mismatch means the ARCHIVE is wrong: WAL written at an assumed 16 MiB
// by a build whose probe fell back when it could not connect, or a
// different cluster admitted under --allow-system-identifier-change.
// (A genuine re-initdb changes the system identifier, so the guard above
// catches that case first and offers the right remedy.)
//
// Fails OPEN when nothing is archived yet or no manifest is readable:
// same posture as every other pre-flight here, and there is nothing to
// contradict.
func guardSegmentSize(ctx context.Context, sp storage.StoragePlugin, who, deployment string, liveSize int64) error {
	if !walsink.ValidSegmentSize(liveSize) {
		return nil // the caller already refuses an invalid size
	}
	recorded, found, err := deploymentRecordedSegSize(ctx, sp, deployment)
	if err != nil || !found || recorded == liveSize {
		return nil
	}
	return output.NewError("preflight.wal_segment_size_changed",
		fmt.Sprintf("%s: about to stream deployment %q with wal_segment_size=%s (%d bytes), but its "+
			"already-archived WAL was written with %s (%d bytes). Segment size determines segment "+
			"NAMES as well as their length, so mixing two sizes in one lineage produces names that "+
			"collide or skip and breaks point-in-time recovery. wal_segment_size is set by initdb and "+
			"cannot change on a live cluster, and the live value was just read from the server, so the "+
			"archive does not belong to this cluster at this size. Refusing.",
			who, deployment, walSegSizeHuman(liveSize), liveSize,
			walSegSizeHuman(recorded), recorded)).
		WithSuggestion(&output.Suggestion{
			Human: "confirm the cluster's value with `SHOW wal_segment_size` and compare it with the archived segments (`pg_hardstorage wal list`). If this is a different cluster — a re-initdb changes wal_segment_size and the system_identifier together — archive it under a FRESH deployment name so the existing lineage stays intact for PITR. If the archived segments were written at a wrongly assumed size, they will not restore: start a fresh deployment with a new full backup.",
		})
}

// deploymentRecordedSegSize returns the wal_segment_size the deployment's
// already-archived WAL was stamped with. found=false when nothing has been
// archived yet, or when no manifest records a size this build considers
// valid.
func deploymentRecordedSegSize(ctx context.Context, sp storage.StoragePlugin, deployment string) (int64, bool, error) {
	m, found, err := firstSegmentManifestWhere(ctx, sp, deployment,
		func(m *walsink.SegmentManifest) bool { return walsink.ValidSegmentSize(m.SegmentSize) })
	if err != nil || !found {
		return 0, false, err
	}
	return m.SegmentSize, true, nil
}

// firstSegmentManifestWhere returns the first per-segment manifest under
// wal/<deployment>/ that satisfies accept.
//
// Shared by the system-identifier and segment-size guards so the key
// filtering lives in ONE place. That filtering is load-bearing, not
// incidental: both guards fail OPEN when found=false, so a skip rule that
// is too broad silently disables them. The temp check is BASENAME-scoped,
// never full-key, because a deployment whose NAME contains ".json.tmp."
// (validateStorageID permits dots) would otherwise have every segment
// skipped and every guard quietly switched off.
func firstSegmentManifestWhere(ctx context.Context, sp storage.StoragePlugin, deployment string,
	accept func(*walsink.SegmentManifest) bool,
) (*walsink.SegmentManifest, bool, error) {
	prefix := fmt.Sprintf("wal/%s/", deployment)
	for info, lerr := range sp.List(ctx, prefix) {
		if lerr != nil {
			return nil, false, lerr
		}
		if cerr := ctx.Err(); cerr != nil {
			return nil, false, cerr
		}
		key := info.Key
		// Per-segment manifests only: skip in-flight tmp files and the
		// history/ aux tree (history files carry no cluster metadata).
		if !strings.HasSuffix(key, ".json") || segmentKeyBasenameIsTemp(key) {
			continue
		}
		if strings.Contains(key, "/history/") {
			continue
		}
		rc, err := sp.Get(ctx, key)
		if err != nil {
			// Racing prune/delete between List and Get — try the next key.
			continue
		}
		raw, rerr := storage.ReadAllLimited(rc, storage.MaxRecordBytes)
		_ = rc.Close()
		if rerr != nil {
			continue
		}
		m, perr := walsink.ParseSegmentManifest(raw)
		if perr != nil || !accept(m) {
			continue
		}
		return m, true, nil
	}
	return nil, false, nil
}

// walSegSizeHuman renders a power-of-two byte count the way PG does (16MB,
// 64MB, 1GB, 1MB), falling back to a raw count for anything unaligned.
func walSegSizeHuman(b int64) string {
	switch {
	case b >= 1<<30 && b%(1<<30) == 0:
		return fmt.Sprintf("%dGB", b/(1<<30))
	case b >= 1<<20 && b%(1<<20) == 0:
		return fmt.Sprintf("%dMB", b/(1<<20))
	case b >= 1<<10 && b%(1<<10) == 0:
		return fmt.Sprintf("%dkB", b/(1<<10))
	default:
		return fmt.Sprintf("%d bytes", b)
	}
}

func runWalStream(cmd *cobra.Command, opts walStreamOptions) error {
	d := DispatcherFrom(cmd)
	if err := validateWALDeployment("wal stream", opts.deployment); err != nil {
		return err
	}

	if opts.statusInterval < 0 {
		return output.NewError("usage.bad_flag", "wal stream: --status-interval must be non-negative").Wrap(output.ErrUsage)
	}
	if _, err := resolveDurability(opts.durability); err != nil {
		return output.NewError("usage.bad_flag", err.Error()).Wrap(output.ErrUsage)
	}
	if opts.uploadConcurrency < 0 || opts.uploadConcurrency > repo.MaxUploadConcurrency {
		return output.NewError("usage.bad_flag",
			fmt.Sprintf("--upload-concurrency %d: want 1..%d (0 = default %d)",
				opts.uploadConcurrency, repo.MaxUploadConcurrency, repo.DefaultUploadConcurrency)).Wrap(output.ErrUsage)
	}
	if opts.slotName == "" {
		// PG replication slot names are [a-z0-9_]+ — hyphens
		// in the deployment name (e.g. "l3-pitr-forward") would
		// produce slot names PG rejects with SQLSTATE 42601
		// (syntax error).  Translate hyphens to underscores so
		// the deployment naming convention can stay free of
		// the slot-syntax constraint.
		safe := strings.ReplaceAll(opts.deployment, "-", "_")
		opts.slotName = "pg_hardstorage_" + safe
	}
	// Defence in depth: the slot name is interpolated UNQUOTED into the
	// replication-protocol commands (pglogrepl's CREATE_REPLICATION_SLOT
	// / START_REPLICATION — and EnsureSlot's "slot already exists" path
	// reaches START without running the create-side ValidIdentifier
	// gate). The downstream create path is already safe, but validate
	// here at the boundary too so a `--slot` (or a deployment-derived
	// default) carrying whitespace, quotes, ';', or control characters
	// can never steer the protocol tokenizer. We reject ONLY characters
	// outside [A-Za-z0-9_] — that blocks the entire injection surface
	// while still accepting anything PG itself could accept as a slot
	// name (it permits digit-start and is at most as strict on case),
	// so no pre-existing valid slot is newly refused.
	if !slotNameCharsSafe(opts.slotName) {
		return output.NewError("usage.bad_slot_name",
			fmt.Sprintf("wal stream: slot name %q must be 1–63 characters of [A-Za-z0-9_] "+
				"(PG replication slot grammar); derived from the deployment when --slot is omitted",
				opts.slotName)).Wrap(output.ErrUsage)
	}

	// Validate --start-lsn shape early.  Without this, an operator
	// typing `--start-lsn hm` would burn through preflight + connect
	// + ensureSlot first and surface a connect-time error with
	// exit 1 — masking the real problem (a typo) behind a
	// transport-class failure.  Mirrors the issue #78 fix for
	// --to-lsn.  The full segment-alignment check + assertion that
	// start >= slot.restart_lsn still lives in resolveStartLSN —
	// this guard only catches the shape-level garbage that should
	// never reach the streamer at all.
	if opts.startLSN != "" {
		// pglogrepl.ParseLSN silently truncates trailing garbage —
		// "0/3000028x" would parse to 0x3000028.  The strict
		// "<hex>/<hex>" shape check (shared with --to-lsn, see
		// internal/restore/LooksLikeLSN) goes ahead of the parser.
		if !restore.LooksLikeLSN(opts.startLSN) {
			return output.NewError("usage.bad_lsn",
				fmt.Sprintf("wal stream: --start-lsn %q: expected hex form like 0/3000028",
					opts.startLSN)).Wrap(output.ErrUsage)
		}
		if _, err := pglogrepl.ParseLSN(opts.startLSN); err != nil {
			return output.NewError("usage.bad_lsn",
				fmt.Sprintf("wal stream: --start-lsn %q: %v", opts.startLSN, err)).
				Wrap(output.ErrUsage)
		}
	}

	// 1. Open repo first — fail fast on misconfiguration before we
	//    touch PostgreSQL.
	//
	// DETACHED from the root signal context (values preserved): the
	// root command installs signal.NotifyContext, whose FIRST SIGINT
	// would cancel this ctx — and with it streamCtx — before the wal
	// handler below could run pg_switch_wal, killing the documented
	// graceful drain on every real Ctrl-C and letting the sink take
	// the hard-abort branch with repoCtx already cancelled
	// (concurrency audit). installSignalCancel is the SOLE
	// signal-to-cancel authority for the stream: first signal =
	// graceful (switch + flush, self-bounded ~10s), second = hard.
	repoCtx := context.WithoutCancel(cmd.Context())
	repoMeta, sp, err := repo.Open(repoCtx, opts.repoURL)
	if err != nil {
		return mapRepoOpenErr(opts.repoURL, err)
	}
	defer sp.Close()
	if err := assertRepoWritable(repoCtx, sp, "wal stream"); err != nil {
		return err
	}

	// Preflight: refuse to stream into a deployment whose existing WAL
	// belongs to a DIFFERENT cluster. A changed pg_control system
	// identifier is the signature of a pg_upgrade, a restore onto fresh
	// storage, or a cloned datadir — the new cluster's WAL is NOT a
	// continuation of the old lineage and interleaving them under one
	// timeline would corrupt PITR (a recovery could fetch segments from
	// the wrong cluster). A promotion/failover keeps the SAME sysid, so
	// this never trips on normal HA events.
	//
	// This startup check is only an EARLY refusal — it stops a wrong
	// cluster before encryption setup below touches the deployment's key
	// material — and it is skipped when PostgreSQL is unreachable. The
	// authoritative check is verifyStreamSource, which every attempt runs
	// against the cluster it actually reached, together with the
	// wal_segment_size probe and guard; neither is ever assumed.
	if liveID, idErr := identifySystem(repoCtx, opts.pgConn); idErr == nil {
		if err := guardSystemIdentifier(repoCtx, sp, "wal stream", opts.deployment, liveID.SystemID, opts.allowSysIDChange); err != nil {
			return err
		}
	}

	// Encrypt streamed WAL under the deployment's shared DEK when a local KEK
	// exists, closing the plaintext-at-rest gap that the startup warning used
	// to flag (issue #106). buildWALEncryption resolves or mints the shared
	// DEK (converging with base backups in either order) and returns the
	// encryptor plus the envelope stamped on every segment manifest. A nil
	// encryptor means no local KEK — the stream stays plaintext, exactly as
	// before.
	dekRetainUntil, dekMode := wormDEKParams(repoMeta, time.Now().UTC())
	walEnc, walEncInfo, err := resolveWALEncryption(repoCtx, sp, opts.deployment, opts.kekRef, opts.kmsConfig, dekRetainUntil, dekMode)
	if err != nil {
		return output.NewError("wal.encryption_setup_failed",
			fmt.Sprintf("wal stream: %v", err)).Wrap(err)
	}

	// Durability mode (validated up-front by runWalStream) decides
	// how the streamer's CAS is built:
	//   per-segment — chunks DurabilityDeferred; finalizeSegment
	//                 flushes one cas.Barrier per 16 MiB segment
	//                 before the manifest commit (~1 syncfs/segment).
	//   per-chunk   — chunks DurabilityInline; every chunk fsync'd.
	durabilityMode, _ := resolveDurability(opts.durability)
	casOpts := []casdefault.Option{
		casdefault.WithCompressionLevel(repoMeta.Compression),
	}
	if durabilityMode != walsink.DurabilityPerChunk {
		casOpts = append(casOpts, casdefault.WithChunkDurability(storage.DurabilityDeferred))
	}
	// WORM: a stream can run for weeks, so the chunk deadline must be
	// recomputed per-Put (NewWithRetentionClock) — a fixed one set here
	// would under-lock later WAL, leaving it deletable before term while
	// its manifest (locked per-segment with the current time) stays
	// immutable. `wal push` uses the fixed-deadline form because it handles
	// one segment. On a non-WORM repo the policy is zero and these fall
	// back to the plain constructors (no retention).
	wormClock := func() time.Time { return time.Now().UTC() }
	var cas *repo.CAS
	if walEnc != nil {
		cas = casdefault.NewEncryptedWithRetentionClock(sp, walEnc, repoMeta.WORM, wormClock, casOpts...)
	} else {
		cas = casdefault.NewWithRetentionClock(sp, repoMeta.WORM, wormClock, casOpts...)
	}

	// 2. Cancellable streaming context + signal handler.  Ctrl-C
	//    cancels the context, which terminates the retry loop and
	//    in-flight Stream call cleanly.  The shutdown struct
	//    carries the live sink and DSN so the signal handler can
	//    run pg_switch_wal + wait for the in-flight segment to
	//    flush before cancelling — the property that lets PITR
	//    target the most recent operator-visible LSN.
	streamCtx, cancel := context.WithCancel(repoCtx)
	defer cancel()
	shutdown := &walShutdown{gracefulDone: make(chan struct{})}
	dsnCopy := opts.pgConn
	shutdown.dsn.Store(&dsnCopy)
	installSignalCancel(streamCtx, cancel, shutdown)

	rendererName := d.Renderer().Name()
	suppressEvents := rendererName == "json"
	emit := func(e *output.Event) {
		// Progress chatter is suppressed under --output json: a JSON
		// consumer parses the final Result, not the event stream.
		//
		// A WARNING or ERROR is not chatter. Suppressing those meant a
		// streamer that could not commit anything reconnected forever
		// while emitting nothing an operator could see — the slot
		// active, chunks accumulating, `wal list` empty, and no output
		// at all (issue #45). JSON is the obvious renderer for a
		// Kubernetes deployment, so the failure was invisible exactly
		// where it was most likely to happen.
		if !shouldEmitEvent(suppressEvents, e.Severity) {
			return
		}
		// Every event this stream emits concerns its deployment. Sinks
		// render Subject.Deployment, so an alert without it (an email
		// reading only "wal.stream/reconnecting") left an operator with
		// several deployments unable to tell which one (issue #70).
		_ = d.Event(streamCtx, stampDeployment(e, opts.deployment))
	}

	// 4. Per-attempt resume loop.  Each iteration re-runs
	//    identifySystem (timeline may have changed), ensureSlot
	//    (Strategy A/B/C), resolveStartLSN, then opens a fresh
	//    streaming connection and calls replication.Stream.
	//
	//    On clean ctx cancellation (signal received) the loop
	//    returns the success result body.  On stream connection
	//    break with --no-reconnect, the loop returns the wrapped
	//    error.  Otherwise the loop sleeps with exponential
	//    backoff and retries — this is the supervisor-free
	//    "keep streaming" property: a Patroni failover or PG
	//    bounce surfaces as a Stream error, and the next retry
	//    iteration finds the new leader (leader-aware DSN),
	//    runs EnsureSlot (Strategy A finds the propagated slot,
	//    Strategy C recreates with RESERVE_WAL), validates the
	//    resume LSN against the new slot's restart_lsn, and
	//    resumes streaming.
	startedAt := time.Now().UTC()
	const initialBackoff = time.Second
	var (
		firstStartLSN  pglogrepl.LSN
		firstStartSet  bool
		latestSynced   pglogrepl.LSN
		latestBuffered pglogrepl.LSN
		latestTimeline uint32
		attempt        int
		lastStreamErr  error // streamErr of the final attempt, for the honest clean_stop
		streamSysID    string
	)
	// The DECISIONS (permanent vs retryable, no-progress accounting,
	// backoff curves, when to stop) live in streamRetryPolicy — pure
	// and driven directly by wal_stream_retry_policy_test.go. This
	// loop performs only the I/O around them.
	policy := newStreamRetryPolicy(opts.noReconnect, initialBackoff, opts.maxReconnectBackoff)
retryLoop:
	for {
		if streamCtx.Err() != nil {
			break
		}
		attempt++
		attemptWallStart := time.Now()
		// streamSysID pins the system identifier this process first
		// streamed from. streamAttempt checks it (with the repo's recorded
		// identifier and the wal_segment_size) BEFORE streaming, on every
		// attempt — see verifyStreamSource. It used to be checked here,
		// after the attempt returned, which let the attempt that reached a
		// different cluster archive its WAL first and refuse afterwards.
		streamErr, syncedAtExit, bufferedAtExit, attemptStart, attemptTLI, _, attemptErr := streamAttempt(streamCtx, repoCtx, sp, cas, repoMeta, opts, d, emit, attempt, shutdown, walEncInfo, &streamSysID)
		if attemptErr == nil {
			lastStreamErr = streamErr
			if !firstStartSet {
				firstStartLSN = attemptStart
				firstStartSet = true
			}
			if syncedAtExit > latestSynced {
				latestSynced = syncedAtExit
			}
			if bufferedAtExit > latestBuffered {
				latestBuffered = bufferedAtExit
			}
			latestTimeline = attemptTLI
		}

		dec := policy.decide(attemptOutcome{
			SetupErr:    attemptErr,
			StreamErr:   streamErr,
			Synced:      syncedAtExit,
			AttemptWall: time.Since(attemptWallStart),
			CtxErr:      streamCtx.Err(),
		})
		switch dec.Action {
		case retryBreak:
			break retryLoop
		case retryReturnSetupErr:
			return attemptErr
		case retryReturnStreamErr:
			return output.NewError("wal.stream_error",
				fmt.Sprintf("wal stream: %v", streamErr)).Wrap(streamErr)
		case retryReturnStop:
			return output.NewError(dec.StopCode, dec.StopMsg).Wrap(streamErr)
		case retryContinue:
			body := map[string]any{
				"attempt": attempt,
				"backoff": dec.EmitBackoff.String(),
				"reason":  dec.Reason,
			}
			if attemptErr != nil {
				body["error"] = attemptErr.Error()
			} else {
				body["error"] = streamErr.Error()
				body["synced_lsn"] = syncedAtExit.String()
			}
			emit(output.NewEvent(output.SeverityWarning, "wal.stream", "reconnecting").
				WithBody(body))
			if !sleepBackoff(streamCtx, dec.SleepFor) {
				break retryLoop
			}
		}
	}

	stoppedAt := time.Now().UTC()
	// If a graceful stop is in flight, WAIT for it before judging the
	// stop: gracefulStopAndCancel stores switchLSN up to ~10s after the
	// signal (connect + pg_switch_wal + flush-wait), and reading it
	// mid-flight frequently saw 0 → a falsely optimistic clean_stop
	// with no stopped_with_unarchived_wal warning (concurrency audit).
	// Self-bounded: the goroutine's own timeouts cap this wait; the
	// extra timer is a belt-and-suspenders backstop only.
	if shutdown.gracefulStarted.Load() {
		select {
		case <-shutdown.gracefulDone:
		case <-time.After(15 * time.Second):
		}
	}
	// clean_stop must be honest: the streamer stopped cleanly only if
	// it exited without a hard error AND archived all WAL up to the
	// point a graceful stop's pg_switch_wal fixed. A streamer that
	// stopped with WAL still un-archived must NOT claim a clean stop —
	// an operator would otherwise believe that gap is safely in the
	// repo when a restore past synced_lsn would in fact fail.
	cleanStop := true
	var lagBytes uint64
	if lastStreamErr != nil && !errors.Is(lastStreamErr, context.Canceled) {
		cleanStop = false
	}
	if sw := shutdown.switchLSN.Load(); sw != 0 && uint64(latestSynced) < sw {
		cleanStop = false
		lagBytes = sw - uint64(latestSynced)
	}
	// Clamp both byte counters to >= 0.  latestSynced or latestBuffered
	// can legitimately be below firstStartLSN — most often when the
	// stream stopped before any 16 MiB segment had a chance to commit
	// (latestSynced stays at 0).  Reporting a negative count is a
	// reporting bug (issue #76), not a real LSN inversion.
	bytesAdvanced := int64(0)
	if uint64(latestSynced) > uint64(firstStartLSN) {
		bytesAdvanced = int64(uint64(latestSynced) - uint64(firstStartLSN))
	}
	bytesReceived := int64(0)
	if uint64(latestBuffered) > uint64(firstStartLSN) {
		bytesReceived = int64(uint64(latestBuffered) - uint64(firstStartLSN))
	}
	body := walStreamResultBody{
		Deployment:    opts.deployment,
		Slot:          opts.slotName,
		Timeline:      latestTimeline,
		StartLSN:      firstStartLSN.String(),
		SyncedLSN:     latestSynced.String(),
		ReceivedLSN:   latestBuffered.String(),
		BytesAdvanced: bytesAdvanced,
		BytesReceived: bytesReceived,
		StartedAt:     startedAt,
		StoppedAt:     stoppedAt,
		DurationMS:    stoppedAt.Sub(startedAt).Milliseconds(),
		CleanStop:     cleanStop,
	}
	if lagBytes > 0 {
		emit(output.NewEvent(output.SeverityWarning, "wal.stream", "stopped_with_unarchived_wal").
			WithSubject(output.Subject{Deployment: opts.deployment, Timeline: latestTimeline}).
			WithBody(map[string]any{
				"synced_lsn": latestSynced.String(),
				"lag_bytes":  lagBytes,
				"message": "the stream stopped before archiving all WAL up to the switch point; " +
					"the un-archived WAL is NOT in the repo — a restore past synced_lsn will fail " +
					"until the streamer is resumed and allowed to catch up",
			}))
	}
	// Operator-friendly note when we received bytes but stopped mid-
	// segment — `bytes_advanced` of 0 with a non-zero `bytes_received`
	// otherwise reads as "nothing happened" when actually the slot
	// observed activity, just not enough to cross a 16 MiB boundary.
	// PG resends the buffered bytes from `start_lsn` on the next
	// stream, so durability is preserved; this event makes the state
	// visible in the audit trail.
	if bytesAdvanced == 0 && bytesReceived > 0 {
		emit(output.NewEvent(output.SeverityInfo, "wal.stream", "stopped_mid_segment").
			WithSubject(output.Subject{Deployment: opts.deployment, Timeline: latestTimeline}).
			WithBody(map[string]any{
				"start_lsn":      firstStartLSN.String(),
				"received_lsn":   latestBuffered.String(),
				"bytes_received": bytesReceived,
				"message": "received bytes are buffered into a partial 16 MiB segment and were not committed; " +
					"PG will resend them from start_lsn on the next stream — slot durability is preserved",
			}))
	}
	emit(output.NewEvent(output.SeverityNotice, "wal.stream", "stopped").
		WithSubject(output.Subject{
			Deployment: opts.deployment,
			Timeline:   latestTimeline,
			LSN:        latestSynced.String(),
		}).
		WithBody(map[string]any{
			"duration_ms":    body.DurationMS,
			"bytes_advanced": body.BytesAdvanced,
			"bytes_received": body.BytesReceived,
			"received_lsn":   body.ReceivedLSN,
			"attempts":       attempt,
		}))
	return d.Result(output.NewResult(cmd.CommandPath()).WithBody(body))
}

// streamAttempt runs one connect-and-stream cycle: re-runs
// IDENTIFY_SYSTEM, ensureSlot, resolveStartLSN, opens a fresh
// replication connection, and calls replication.Stream.  Returns
// the Stream call's error (or context.Canceled on clean stop), the
// sink's SyncedLSN at exit, and metadata about the attempt for
// the caller's accounting.
//
// The setupErr return is non-nil when the attempt failed BEFORE
// reaching replication.Stream — preflight, ensureSlot,
// resolveStartLSN, or connect failure.  These are retryable in
// the same shape as Stream errors (a Patroni failover often
// surfaces as a connect-error first), so the caller treats them
// the same way.
func streamAttempt(
	streamCtx, repoCtx context.Context,
	sp storage.StoragePlugin,
	cas *repo.CAS,
	repoMeta *repo.Metadata,
	opts walStreamOptions,
	d *output.Dispatcher,
	emit func(*output.Event),
	attempt int,
	shutdown *walShutdown,
	encInfo *walsink.EncryptionInfo,
	pinnedSysID *string,
) (streamErr error, synced, buffered pglogrepl.LSN, startLSN pglogrepl.LSN, timeline uint32, identityID string, setupErr error) {
	// Preflight runs on every attempt by default — the new
	// leader after a Patroni failover may have different
	// configuration than the old, and "preflight passed at
	// startup" doesn't imply "preflight passes now".  Skipped
	// when --skip-preflight is set.
	if !opts.skipPreflight {
		role := inferRoleFromDSN(opts.pgConn)
		pf, perr := runPreflight(repoCtx, opts.pgConn, role, opts.slotName)
		if perr != nil {
			return nil, 0, 0, 0, 0, "", output.NewError("wal.preflight_failed",
				fmt.Sprintf("wal stream attempt %d: preflight: %v", attempt, perr)).Wrap(perr)
		}
		// Only emit findings on the first attempt and on any
		// fatal-finding attempts — repeating the info-level
		// findings on every reconnect would be noise.
		if attempt == 1 || pf.HasFatal() {
			for _, f := range pf.Findings {
				sev := output.SeverityNotice
				switch f.Severity {
				case replication.PreflightFatal:
					sev = output.SeverityError
				case replication.PreflightWarning:
					sev = output.SeverityWarning
				case replication.PreflightInfo:
					sev = output.SeverityInfo
				}
				_ = d.Event(repoCtx, output.NewEvent(sev, "wal.preflight", f.Code).
					WithBody(map[string]any{
						"message":    f.Message,
						"observed":   f.Observed,
						"required":   f.Required,
						"suggestion": f.Suggestion,
					}))
			}
		}
		if pf.HasFatal() {
			return nil, 0, 0, 0, 0, "", output.NewError("wal.preflight_fatal",
				"wal stream: preflight detected at least one fatal misconfiguration; refusing to start").
				WithSuggestion(&output.Suggestion{
					Human: "address each fatal finding emitted above, OR pass --skip-preflight to override (NOT recommended)",
				})
		}
	}

	identity, err := identifySystem(repoCtx, opts.pgConn)
	if err != nil {
		return nil, 0, 0, 0, 0, "", err
	}
	timeline = uint32(identity.Timeline)
	identityID = identity.SystemID

	// Which cluster did this attempt reach, and at what segment size?
	// Checked here, before anything is captured, written or streamed for
	// it — see verifyStreamSource for why once-at-startup was not enough.
	// opts is this attempt's copy, so the probed size flows into the
	// resume math, the gap record and the sink below.
	segSize, err := verifyStreamSource(repoCtx, sp, opts, identityID, pinnedSysID)
	if err != nil {
		return nil, 0, 0, 0, timeline, identityID, err
	}
	opts.segmentSize = segSize

	// Refuse to stream from a standby before doing anything else with
	// this connection. Deliberately NOT part of the preflight: the
	// preflight lints configuration and can be waived with
	// --skip-preflight, while this is a correctness guard about WHICH
	// SERVER we are talking to, and waiving it is exactly how the
	// silent case returns.
	if err := guardSourceIsPrimary(repoCtx, d, opts); err != nil {
		return nil, 0, 0, 0, timeline, identityID, err
	}

	// Capture the timeline history BEFORE resolving the resume point,
	// and deliberately so.
	//
	// resolveStartLSN can refuse — a streamer that missed one or more
	// promotions may find the WAL it needs already recycled, and
	// wal.start_before_slot_restart_lsn is the correct answer there.
	// But a streamer that cannot stream is exactly the one whose
	// ancestry nobody else is recording, and the history files are what
	// make a PITR from an older backup possible at all. Capturing first
	// means the refusal costs the operator WAL they had already lost,
	// not the chain that lets them recover what they still have.
	//
	// Measured: after two promotions with the streamer down, it logs
	// wal.timeline.history_captured for timeline 3 and only then
	// refuses with wal.start_before_slot_restart_lsn.
	//
	// PG asks for `<tli>.history` by its archive name through
	// restore_command when a PITR needs to walk past a failover, and
	// this is the ONLY producer in a `wal stream`-only deployment: the
	// follower Coordinator that also captures it runs solely under
	// `agent` with Patroni configured, and a streaming-only HA setup
	// has no archive_command either. Without it the failure is quiet
	// in the worst way. Our default recovery_target_timeline is
	// 'latest', which makes PG follow the highest timeline it can
	// resolve history FOR — so a missing file does not fail the
	// restore, it silently recovers along the pre-failover timeline
	// and promotes a database missing everything written after the
	// promotion. The operator asked for latest and got less, with no
	// error anywhere.
	//
	// Best-effort, but never silent. Refusing to stream because a
	// history file could not be stored would trade a PITR limitation
	// for losing all subsequent WAL, which is plainly worse. So a
	// failure warns and streaming continues — the same posture as the
	// audit appends.
	captureStreamTimelineHistory(repoCtx, d, sp, repoMeta.WORM, opts, timeline)

	if attempt == 1 {
		// Same durability honesty as the backup runner: on a backend
		// with neither a real Barrier nor inline-durable Puts
		// (sftp/scp), segment "commits" reach only the remote page
		// cache — yet the slot's restart_lsn advances past them, so a
		// storage-host power loss loses WAL that PG has already been
		// told is safe and has recycled. Warn loudly.
		if caps := sp.Capabilities(); !caps.InlineDurable && !caps.DurabilityBarrier {
			_ = d.Event(repoCtx, output.NewEvent(output.SeverityWarning, "wal.durability", "unenforceable").
				WithBody(map[string]any{
					"message": "this storage backend can neither fsync on demand nor guarantee durable writes: a storage-host power loss can lose WAL segments the replication slot has already advanced past (PG will have recycled them — unhealable gap). Prefer a backend with real durability (file/s3) for WAL archiving.",
				}))
		}
	}

	var slotInfo *replication.SlotInfo
	if opts.noSlot {
		if attempt == 1 {
			_ = d.Event(repoCtx, output.NewEvent(output.SeverityWarning, "wal.slot", "disabled").
				WithBody(map[string]any{
					"message": "streaming without a replication slot — PG can recycle WAL out from under the streamer; use only when WAL retention is guaranteed another way (e.g. wal_keep_size)",
				}))
		}
	} else {
		slotInfo, err = ensureSlot(repoCtx, opts.pgConn, opts.slotName)
		if err != nil {
			return nil, 0, 0, 0, 0, "", err
		}
	}

	startLSN, resumeNote, err := resolveStartLSN(repoCtx, sp, opts, timeline, slotInfo, emit)
	if err != nil {
		return nil, 0, 0, 0, timeline, identityID, err
	}
	if resumeNote == "fresh-slot-restart-lsn" {
		recordPreStreamGap(repoCtx, d, sp, opts, timeline, startLSN)
	}

	// WHICH timeline does startLSN live on? Nearly always the one the
	// server just reported — but resolveStartLSN's cross-timeline arm
	// can hand back a frontier that predates this timeline's fork, and
	// naming the current timeline for such an LSN asks PostgreSQL for a
	// segment file that has never existed. It answers "already been
	// removed" (it cannot tell recycled from never-created), which is
	// classified as terminal, and the streamer stops for good with the
	// WAL still sitting on disk under the older timeline's name.
	// Caught by the chaos gate after a demotion storm left the streamer
	// reconnecting across two promotions.
	streamTLI := resolveStreamTimeline(repoCtx, historyStore(sp), opts.deployment, timeline, startLSN,
		walsink.NormSegmentSize(opts.segmentSize), emit)

	// opts.durability was validated by runWalStream, so the error
	// here cannot fire — resolve it again to avoid threading the
	// mode through streamAttempt's already-long signature.
	durabilityMode, _ := resolveDurability(opts.durability)
	sink, err := walsink.New(cas, sp, walsink.Options{
		Deployment: opts.deployment,
		// The timeline being STREAMED, which is what these segments
		// belong to — not necessarily the one the server is on.
		// Labelling old-timeline WAL with the new timeline's id would
		// file it under a lineage it was never part of.
		Timeline:         streamTLI,
		SystemIdentifier: identityID,
		SegmentSize:      opts.segmentSize,
		// Hand the sink the position we are about to ask PG for, so it
		// can check the OPENING record too. A new Sink is built on every
		// reconnect attempt, so without this the first record after each
		// reconnect is accepted at any LSN and every later record is
		// then measured against that — a stream that resumed past a hole
		// looks contiguous forever after.
		ExpectedFirstLSN: startLSN,
		Durability:       durabilityMode,
		ChunkConcurrency: opts.uploadConcurrency,
		// WORM thread: the streaming CAS already locks chunks
		// (casdefault.NewWithRetention above), but the segment MANIFEST
		// must be locked too — otherwise it can be deleted/overwritten
		// before its retention deadline, stranding the WORM-locked chunks
		// and making the segment unrecoverable (WORM bypassed for streamed
		// WAL). Mirrors the `wal push` path (PushOptions.WORM).
		WORM: repoMeta.WORM,
		// Stamp the shared-DEK envelope on each segment manifest so restore
		// resolves the DEK from the segment alone (issue #106). nil when the
		// stream is plaintext. The CAS above is built to match.
		Encryption: encInfo,
	})
	if err != nil {
		return nil, 0, 0, startLSN, timeline, identityID, output.NewError("internal", err.Error()).Wrap(err)
	}
	// Safety net: the sink runs a background processor goroutine that
	// must be stopped on every exit path (a connect failure below
	// returns before replication.Stream). Close is idempotent, so the
	// explicit drain on the streaming path is unaffected.
	defer func() { _ = sink.Close(repoCtx) }()

	// Publish the live sink so the signal handler's graceful-stop
	// goroutine can poll its SyncedLSN.  Cleared at the end of the
	// attempt so a between-attempts signal doesn't poll a stale
	// sink whose SyncedLSN can't advance.
	if shutdown != nil {
		shutdown.sink.Store(sink)
		defer shutdown.sink.Store(nil)
	}

	// --once watcher: derive a child context with its own cancel so
	// the once-watcher can actually stop the stream when the first
	// segment commits.  The previous shape passed `func() {}` as the
	// cancel — observing the segment did nothing, the streaming loop
	// kept running until the package-level test timeout fired and
	// killed every goroutine.  Surfaced in CI as
	// `TestIntegration_WalStream_OneSegment timed out after 10m`.
	onceCtx := streamCtx
	if opts.once {
		var onceCancel context.CancelFunc
		onceCtx, onceCancel = context.WithCancel(streamCtx)
		defer onceCancel()
		go watchOnceCancel(onceCtx, onceCancel, sink, startLSN)
	}

	// Pin application_name to the slot name so PG records this
	// agent under a stable identity in pg_stat_replication — what an
	// operator would name in synchronous_standby_names, and what the
	// preflight's sync-standby check looks for.
	streamConn, err := pg.Connect(repoCtx, opts.pgConn, pg.ModeReplication,
		pg.WithApplicationName(opts.slotName))
	if err != nil {
		return nil, 0, 0, startLSN, timeline, identityID, output.NewError("connect.replication",
			fmt.Sprintf("wal stream: open replication conn: %v", err)).Wrap(err)
	}
	defer streamConn.Close(repoCtx)

	// Enrich the starting event with the static-config snapshot
	// operators ask for when debugging a stream — what's the repo
	// already holding, how is it compressed/encrypted, where do we
	// pick up.  Runtime metrics (throughput, latency) need
	// accumulation and arrive in the wal.stream.progress event.
	// See GH issue #42.
	body := map[string]any{
		"attempt":         attempt,
		"slot":            opts.slotName,
		"start_lsn":       startLSN.String(),
		"resume_strategy": resumeNote,
		"system_id":       identityID,
		"status_interval": opts.statusInterval.String(),
		"compression":     string(repoMeta.Compression),
	}
	// last_lsn_in_repo: the highest LSN already archived for this
	// (deployment, timeline) before this attempt opened.  Cheap
	// one-shot lookup at startup; failures degrade to omitting the
	// field rather than blocking the start (issue #42).
	if lastLSN, found, err := inventory.HighestArchivedLSN(repoCtx, sp, opts.deployment, streamTLI); err == nil && found {
		body["last_lsn_in_repo"] = lastLSN.String()
	}
	// Encryption posture: true when a local KEK engaged shared-DEK
	// envelope encryption for this stream (issue #106), false when the
	// stream is plaintext (no KEK). Reported honestly so the operator
	// sees the actual at-rest posture.
	body["encryption"] = encInfo != nil
	if encInfo != nil {
		body["encryption_type"] = encInfo.Scheme
	}
	if streamTLI != timeline {
		body["server_timeline"] = timeline
	}
	emit(output.NewEvent(output.SeverityInfo, "wal.stream", "starting").
		WithSubject(output.Subject{
			Deployment: opts.deployment,
			Timeline:   streamTLI,
		}).
		WithBody(body))

	// Interactive progress ticker — issue #53.  Wired AFTER the
	// starting event so the operator's terminal output reads
	// "starting → progress → progress → ... → stopped" in order.
	// Stop on every exit path (Stream may return cleanly, with
	// an error, or after onceCtx is cancelled) so the goroutine
	// can't outlive the streamAttempt.
	if opts.verbose && opts.statusInterval > 0 {
		ticker := newWalStreamProgressTicker(
			opts.statusInterval, sink, emit,
			opts.deployment, streamTLI, startLSN)
		ticker.Start(onceCtx)
		defer ticker.Stop()
	}

	streamErr = replication.Stream(onceCtx, streamConn, replication.StreamOptions{
		Slot:                 opts.slotName,
		StartLSN:             startLSN,
		Timeline:             streamTLI,
		StatusUpdateInterval: opts.statusInterval,
		InactivityTimeout:    resolveInactivityTimeout(opts),
	}, sink)

	// Drain the async sink: the receive side has stopped, but the
	// processor may still be chunking/committing handed-off segments.
	// Close commits every one of them so SyncedLSN reflects all WAL
	// that was received before the stream stopped. repoCtx is alive on
	// a graceful stop (full drain) and cancelled only on a hard
	// shutdown (prompt abort). A processing error must surface even on
	// a clean ctx-cancel stop, so it overrides a bare context.Canceled.
	if cerr := sink.Close(repoCtx); cerr != nil {
		if streamErr == nil || errors.Is(streamErr, context.Canceled) {
			streamErr = cerr
		}
	}
	synced = sink.SyncedLSN()
	buffered = sink.BufferedLSN()
	// The timeline reported back is the one that was STREAMED, not the
	// one the server sits on. They differ only while the reconnect is
	// walking the chain after a promotion, and there the caller pairs
	// this with synced_lsn in the stop summary and the
	// stopped_with_unarchived_wal warning — an LSN from one timeline
	// labelled with another would send an operator looking for the
	// un-archived WAL on a timeline that never held it.
	return streamErr, synced, buffered, startLSN, streamTLI, identityID, nil
}

// resolveInactivityTimeout translates the streamer's CLI flags into
// the streaming.Reader's tri-state convention:
//
//	> 0  — exact value (operator-supplied --inactivity-timeout)
//	= 0  — use streaming.DefaultInactivityTimeout
//	< 0  — disable the watchdog entirely (--inactivity-timeout off)
//
// The deprecated --no-inactivity-timeout bool still disables it; an
// explicit --inactivity-timeout wins over it, since an operator who
// passes both presumably wants the duration. Issue #12 documents the
// failure mode "off" is here to fix.
func resolveInactivityTimeout(opts walStreamOptions) time.Duration {
	if opts.inactivityTimeout != 0 {
		return opts.inactivityTimeout
	}
	if opts.noInactivityTimeout {
		return -1
	}
	return 0
}

// sleepBackoff sleeps for d, returning false if streamCtx is
// cancelled during the sleep (signalling a clean stop the caller
// should propagate by breaking out of the retry loop).
func sleepBackoff(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// nextBackoff doubles cur up to max.  Caller-provided max so
// tests can pin a small value.
func nextBackoff(cur, max time.Duration) time.Duration {
	next := cur * 2
	if max > 0 && next > max {
		next = max
	}
	return next
}

// minHealthyStreamDuration is how long a stream attempt must stay
// connected before a break is treated as a genuine reconnect (backoff
// resets to the floor) rather than a flap. Setup + START_REPLICATION
// take well under a second, so a connection that lasts at least this
// long actually streamed; one that breaks faster is flapping.
const minHealthyStreamDuration = 5 * time.Second

// nextStreamBreakBackoff decides the reconnect backoff after a stream
// attempt that CONNECTED and then broke. A connection that stayed up
// for at least minHealthyStreamDuration is a real reconnect — reset to
// the floor. One that broke almost immediately (a flapping slot, an
// instantly-failing connection, a PG that accepts then drops) keeps
// ESCALATING, so we don't spin in a tight full-setup reconnect loop
// burning CPU + connection churn every initialBackoff. (CPU-pathology
// audit #1.)
func nextStreamBreakBackoff(streamDuration, prevBackoff, initial, max time.Duration) time.Duration {
	if streamDuration >= minHealthyStreamDuration {
		return initial
	}
	return nextBackoff(prevBackoff, max)
}

// isPermanentStreamSetupError reports whether err describes a setup
// failure no amount of reconnecting can heal — the operator must
// intervene (drop the slot, pass --start-lsn, fix grants).  The retry
// loop short-circuits on these so the operator sees the structured
// error once instead of an unbounded "wal.stream.reconnecting" spam
// (issue #79).
//
// The set is deliberately small and conservative: only error codes
// whose remediation requires operator action are listed.  Transient
// classes (connect.replication, pg.identify_failed) stay on the retry
// path because a Patroni failover legitimately surfaces as those.
// checkSysIDContinuity pins the stream's system identifier to the first
// attempt's value and refuses any later attempt that reports a
// different one (unless the operator passed
// --allow-system-identifier-change). verifyStreamSource calls it before
// each attempt streams: without it, a reconnect after a DSN repoint to a
// different cluster interleaves foreign WAL into the deployment's
// lineage.
func checkSysIDContinuity(pinned *string, observed, deployment string, allowChange bool) error {
	if *pinned == "" {
		*pinned = observed
		return nil
	}
	if observed == *pinned || allowChange {
		return nil
	}
	return output.NewError("wal.system_identifier_changed",
		fmt.Sprintf("wal stream: system identifier changed across reconnect for %q: streaming began against cluster %s but the connection now reaches cluster %s — refusing to interleave a different cluster's WAL into this deployment's lineage", deployment, *pinned, observed)).
		WithSuggestion(&output.Suggestion{
			Human: "the DSN now resolves to a different PostgreSQL cluster (restored clone, re-initialized standby, or a repointed VIP/DNS entry). Point the DSN back at the original cluster, or — if the change is intentional — archive the new cluster under a NEW deployment name (or pass --allow-system-identifier-change after reading the pg_upgrade runbook).",
		})
}

// shouldEmitEvent decides whether an event survives the renderer.
//
// Severity is SYSLOG-ordered — LOWER is more severe (Emergency=0,
// Error=3, Warning=4, Info=6, Debug=7) — so "at least as severe as a
// warning" is `<=`. Writing it the intuitive way round suppresses
// errors and keeps progress chatter, which is the inverse of the
// intent and exactly the mistake this function exists to contain.
func shouldEmitEvent(suppress bool, sev output.Severity) bool {
	if !suppress {
		return true
	}
	return sev <= output.SeverityWarning
}

// decideStreamStop decides whether a failed streaming attempt ends the
// reconnect loop, and under which code.
//
// Split out from the loop so the decision can be tested directly:
// asserting the classifier in isolation says nothing about whether the
// loop consults it, and that gap is how a permanent failure was
// retried forever (issue #45).
func decideStreamStop(streamErr error, noProgress int) (code, msg string, stop bool) {
	if isWalRemovedError(streamErr) {
		e := startBeforeRestartError(streamErr)
		return "wal.start_before_slot_restart_lsn", e.Error(), true
	}
	// Split-brain keeps its documented code on the streaming path too;
	// it was reported as wal.stream_permanent, invisible to automation
	// routing on `splitbrain.*`.
	if code := splitBrainCode(streamErr); code != "" {
		return code, fmt.Sprintf("wal stream stopped: %v", streamErr), true
	}
	if isPermanentStreamError(streamErr) {
		return "wal.stream_permanent",
			fmt.Sprintf("wal stream stopped: %v", streamErr), true
	}
	if noProgress >= maxNoProgressAttempts {
		return "wal.stream_no_progress",
			fmt.Sprintf("wal stream made no progress in %d consecutive attempts; "+
				"last error: %v", noProgress, streamErr), true
	}
	return "", "", false
}

// maxNoProgressAttempts bounds a reconnect loop that is achieving
// nothing. Five attempts with the escalating backoff is long enough to
// ride out a failover (the loop's reason for existing) and short
// enough that a permanently-broken repository stops within minutes
// instead of running until the kernel intervenes.
const maxNoProgressAttempts = 5

// isPermanentStreamError reports whether a failure that happened while
// STREAMING will still be there after a reconnect.
//
// Distinct from isPermanentStreamSetupError, which classifies failures
// before the stream opens. Anything that broke mid-stream used to be
// retried unconditionally, so a repository backend that could not
// commit a manifest — the reported case was an S3-compatible store
// answering NotImplemented to a conditional COPY — produced an endless
// reconnect loop instead of one actionable failure (issue #45).
func isPermanentStreamError(err error) bool {
	// PostgreSQL reporting the requested WAL as removed is the
	// EVIDENCE-BASED form of the old predictive start-vs-restart_lsn
	// refusal (see warnIfStartBehindRestart): the archive's resume
	// point is genuinely recycled, reconnecting cannot fix it, and
	// the operator remediation is the classic re-anchor sequence.
	if isWalRemovedError(err) {
		return true
	}
	// A backend that does not implement an operation will not have
	// implemented it by the next attempt.
	if errors.Is(err, storage.ErrUnsupported) {
		return true
	}
	// Split-brain: two clusters archiving into one lineage. Retrying
	// does not resolve it and every attempt risks interleaving more
	// foreign WAL, so stopping is the safe direction.
	if splitBrainCode(err) != "" {
		return true
	}
	oe, ok := output.AsOutputError(err)
	if !ok {
		return false
	}
	// Operator-input errors, same reasoning as the setup path.
	if strings.HasPrefix(oe.Code, "usage.") {
		return true
	}
	return false
}

func isPermanentStreamSetupError(err error) bool {
	oe, ok := output.AsOutputError(err)
	if !ok {
		return false
	}
	// Every usage.* code is an operator-input error (bad DSN, bad LSN,
	// bad flag, ...) — retrying can never fix it. Before this blanket
	// rule, a literal `--pg-connection ...` placeholder pasted from a
	// hint retried `usage.bad_pg_dsn` forever with backoff instead of
	// failing fast.
	if strings.HasPrefix(oe.Code, "usage.") {
		return true
	}
	switch oe.Code {
	case "wal.slot_no_restart_lsn",
		// The source guards (verifyStreamSource) now run inside every
		// attempt instead of once before the loop, so their refusals
		// arrive here as setup errors. Each describes WHICH cluster the
		// DSN reaches, which no reconnect changes back — retrying would
		// only repeat the refusal forever.
		"preflight.system_identifier_changed",
		"wal.system_identifier_changed",
		"preflight.wal_segment_size",
		"preflight.wal_segment_size_changed":
		return true
	}
	return false
}

// identifySystem opens a short-lived replication-mode conn just to
// run IDENTIFY_SYSTEM. We don't reuse the streaming conn for this
// because the streaming conn is hijacked; running IDENTIFY_SYSTEM
// against it would fight the streaming.Reader's lifecycle.
func identifySystem(ctx context.Context, dsn string) (pg.SystemIdentity, error) {
	c, err := pg.Connect(ctx, dsn, pg.ModeReplication)
	if err != nil {
		return pg.SystemIdentity{}, output.NewError("connect.replication",
			fmt.Sprintf("wal stream: open replication conn for IDENTIFY_SYSTEM: %v", err)).Wrap(err)
	}
	defer c.Close(ctx)
	id, err := pg.IdentifySystem(ctx, c)
	if err != nil {
		return pg.SystemIdentity{}, output.NewError("pg.identify_failed",
			fmt.Sprintf("wal stream: IDENTIFY_SYSTEM: %v", err)).Wrap(err)
	}
	return id, nil
}

// ensureSlot finds-or-creates the persistent physical slot using
// RESERVE_WAL so that the slot's restart_lsn is populated immediately
// at creation time.  This is the property that makes the streamer
// safe against PG recycling WAL out from under it during the gap
// between slot create and START_REPLICATION — without RESERVE_WAL
// the slot doesn't pin any LSN until first START_REPLICATION, and a
// busy primary can recycle past the segment we'd ask for.
//
// Implementation reuses replication.EnsureSlot (the Patroni-aware
// continuity primitive); on a fresh single-node deployment that
// reduces to "create with RESERVE_WAL".  On resume it returns the
// existing slot's restart_lsn for the caller's safety check.
//
// Returns the slot's *current* state (restart_lsn populated) so
// runWalStream can validate the resume LSN against it.
func ensureSlot(ctx context.Context, dsn, slotName string) (*replication.SlotInfo, error) {
	regConn, err := pg.Connect(ctx, dsn, pg.ModeRegular)
	if err != nil {
		return nil, output.NewError("connect.regular",
			fmt.Sprintf("wal stream: open regular conn for slot probe: %v", err)).Wrap(err)
	}
	defer regConn.Close(ctx)

	replConn, err := pg.Connect(ctx, dsn, pg.ModeReplication)
	if err != nil {
		return nil, output.NewError("connect.replication",
			fmt.Sprintf("wal stream: open replication conn for slot create: %v", err)).Wrap(err)
	}
	defer replConn.Close(ctx)

	res, err := replication.EnsureSlot(ctx, regConn, replConn, slotName, 0)
	if err != nil {
		return nil, output.NewError("wal.slot_ensure_failed",
			fmt.Sprintf("wal stream: ensure slot %q: %v", slotName, err)).
			WithSuggestion(&output.Suggestion{
				Human: "the replication user needs the REPLICATION attribute and pg_hba.conf must permit `replication` from this host",
			}).Wrap(err)
	}
	if res == nil || res.Slot == nil {
		return nil, output.NewError("wal.slot_ensure_failed",
			fmt.Sprintf("wal stream: ensure slot %q returned no slot info", slotName))
	}
	if res.Slot.RestartLSN == "" {
		// RESERVE_WAL guarantees a populated restart_lsn on PG 15+.
		// An empty value here means either an ancient PG or a
		// concurrent DROP_REPLICATION_SLOT race; either way we
		// refuse to start streaming because the slot is not
		// pinning any WAL.
		return nil, output.NewError("wal.slot_no_restart_lsn",
			fmt.Sprintf("wal stream: slot %q has empty restart_lsn after ensure (slot is not pinning WAL — refusing to stream)",
				slotName)).
			WithSuggestion(&output.Suggestion{
				Human: "drop the slot manually (`SELECT pg_drop_replication_slot('" + slotName + "')`) and retry; the next start will recreate it with RESERVE_WAL",
			})
	}
	return res.Slot, nil
}

// resolveStartLSN computes the LSN to pass as START_REPLICATION's
// start position.  Precedence:
//
//  1. opts.startLSN (CLI flag) — explicit, parsed, must be segment-aligned.
//  2. Highest committed segment in the repo for this deployment+timeline.
//  3. Slot's restart_lsn (RESERVE_WAL) aligned UP to the next segment
//     boundary — fresh-deployment path.
//
// The slotInfo argument carries the slot's current restart_lsn so
// this function can both (a) ground the fresh-deployment case in a
// position PG provably retains and (b) refuse to return a value
// older than restart_lsn (which would mean PG already recycled what
// we'd ask for — the bug the proper-slot work fixes).
//
// Note string explains which path was taken so it lands in the
// start event's body for operator-visible diagnostics.
func resolveStartLSN(ctx context.Context, sp storage.StoragePlugin, opts walStreamOptions, timeline uint32, slotInfo *replication.SlotInfo, emit func(*output.Event)) (pglogrepl.LSN, string, error) {
	// Slot restart_lsn is the floor — any computed start LSN below
	// it would ask PG for WAL it may have already recycled (or, if
	// max_slot_wal_keep_size kicked in, definitely has).  Parse it
	// up front so the three precedence branches can validate
	// against the same value.
	var restartLSN pglogrepl.LSN
	if slotInfo != nil && slotInfo.RestartLSN != "" {
		parsed, perr := pglogrepl.ParseLSN(slotInfo.RestartLSN)
		if perr != nil {
			return 0, "", output.NewError("internal",
				fmt.Sprintf("wal stream: parse slot restart_lsn %q: %v", slotInfo.RestartLSN, perr)).Wrap(perr)
		}
		restartLSN = parsed
	}

	segSize := walsink.NormSegmentSize(opts.segmentSize)

	if opts.startLSN != "" {
		lsn, err := pglogrepl.ParseLSN(opts.startLSN)
		if err != nil {
			return 0, "", output.NewError("usage.bad_lsn",
				fmt.Sprintf("wal stream: --start-lsn %q: %v", opts.startLSN, err)).Wrap(output.ErrUsage)
		}
		if uint64(lsn)%uint64(segSize) != 0 {
			return 0, "", output.NewError("usage.unaligned_lsn",
				fmt.Sprintf("wal stream: --start-lsn %s is not segment-aligned (must be a multiple of %d)",
					opts.startLSN, segSize)).Wrap(output.ErrUsage)
		}
		warnIfStartBehindRestart(lsn, restartLSN, "explicit-flag", segSize, emit)
		return lsn, "explicit-flag", nil
	}

	// Resume point: the end LSN of the highest committed segment for
	// this deployment+timeline. inventory.HighestArchivedLSN reads it
	// from that segment's manifest, so it is exact and segment-size-
	// agnostic (no 16 MiB assumption, correct across a >4 GiB log-id
	// roll).
	endLSN, found, err := inventory.HighestArchivedLSN(ctx, sp, opts.deployment, timeline)
	if err != nil {
		return 0, "", output.NewError("repo.list_failed",
			fmt.Sprintf("wal stream: list committed segments: %v", err)).Wrap(err)
	}
	if found {
		warnIfStartBehindRestart(endLSN, restartLSN, "resume-from-repo", segSize, emit)
		return endLSN, "resume-from-repo", nil
	}

	// Nothing on THIS timeline.  Before calling that a fresh
	// deployment, look one timeline down: after a promotion the new
	// primary reports timeline N+1 via IDENTIFY_SYSTEM and nothing has
	// been archived under N+1 yet, so the lookup above misses for a
	// deployment that may have months of WAL under N.
	//
	// Treating the two alike is a silent data-loss bug.  The fresh
	// branch below anchors at the slot's restart_lsn — the new
	// leader's current position — so every byte between the old
	// timeline's frontier and there is skipped and never requested.
	// The stream then reports success: resume_strategy is recorded as
	// "fresh-slot-restart-lsn" and no error is raised anywhere.  A
	// later PITR through that window reads a hole.
	//
	// The previous timeline's frontier is a position the new primary
	// can still serve, because the lineages share history up to the
	// branch point.  So resume there and let POSTGRESQL decide. The
	// old floor check refused whenever the frontier sat below the
	// slot's restart_lsn — but restart_lsn is a retention FLOOR, not
	// an availability ceiling, and Patroni recreates permanent slots
	// at the PROMOTION point: after a DCS demotion storm the recreated
	// slot routinely sits above a perfectly servable frontier, and the
	// predictive refusal killed streamers in a self-healing situation
	// (caught by the chaos gate's dcs_outage fault, nightly #8). Now:
	// warn on the mismatch, ATTEMPT the stream, and let walsender's
	// own "requested WAL segment ... has already been removed" be the
	// evidence-based permanent stop (classified in
	// isPermanentStreamError with the original operator guidance).
	// Loud-if-actually-lost still beats silent — and self-healing
	// beats loud-but-wrong.
	priorLSN, priorTLI, priorFound, err := inventory.HighestArchivedLSNBefore(ctx, sp, opts.deployment, timeline)
	if err != nil {
		return 0, "", output.NewError("repo.list_failed",
			fmt.Sprintf("wal stream: scan prior timelines: %v", err)).Wrap(err)
	}
	if priorFound {
		note := fmt.Sprintf("resume-across-timeline-%d", priorTLI)
		// The old frontier is only a shared position up to where this
		// timeline's lineage FORKED from the old one. The old primary can
		// keep writing — and the streamer keep archiving — past that point
		// before it is fenced; those bytes are diverged history, and this
		// timeline holds different WAL at the same LSNs. Resuming at such a
		// frontier asked the new timeline for WAL from there onward, so its
		// own WAL between the fork and the frontier was never archived, and
		// segment-number gap detection saw the hand-off as contiguous.
		// Clamp to the start of the segment holding the switchpoint:
		// resolveStreamTimeline then opens it on the new timeline, whose
		// copy of that segment is the whole one (PostgreSQL copies the
		// pre-fork tail under the new name at promotion).
		//
		// No readable history → no clamp: that is the prior behaviour, and
		// resolveStreamTimeline already warns that history is unreadable.
		if forkSeg, ok := lineageForkSegmentStart(ctx, sp, opts.deployment, timeline, priorTLI, segSize); ok && forkSeg < priorLSN {
			if emit != nil {
				emit(output.NewEvent(output.SeverityWarning, "wal.timeline", "frontier_past_fork").
					WithSubject(output.Subject{Deployment: opts.deployment, Timeline: timeline}).
					WithBody(map[string]any{
						"prior_timeline": priorTLI,
						"prior_frontier": priorLSN.String(),
						"resume_lsn":     forkSeg.String(),
						"message": "the previous timeline was archived past the point this timeline " +
							"forked from it; that WAL is diverged history. Resuming from the fork " +
							"segment so this timeline's own WAL there is archived.",
					}))
			}
			priorLSN = forkSeg
			note += "-from-fork"
		}
		warnIfStartBehindRestart(priorLSN, restartLSN, note, segSize, emit)
		return priorLSN, note, nil
	}

	// Fresh deployment: no committed segments yet.  Use the slot's
	// restart_lsn as the anchor — PG provably retains WAL from
	// restart_lsn onwards (RESERVE_WAL on slot create), and the
	// segment CONTAINING restart_lsn is retained too (slot pinned
	// it).  Align DOWN to that segment's start boundary so:
	//
	//   - walsink's segment-aligned commit invariant holds;
	//   - the start LSN never outruns PG's current WAL flush
	//     position (which would surface as "requested starting
	//     point X is ahead of the WAL flush position Y");
	//   - we get the bytes from segment-start through restart_lsn
	//     "for free" — they're already retained inside the
	//     retained segment.
	//
	// Aligning UP would push the start past PG's current flush
	// position on a quiet primary and fail with the
	// ahead-of-flush error above.  Aligning DOWN is what makes
	// the slot's retention guarantee operational.
	if restartLSN > 0 {
		alignedDown := pglogrepl.LSN(uint64(restartLSN) &^ uint64(segSize-1))
		return alignedDown, "fresh-slot-restart-lsn", nil
	}
	// Fresh deployment with no slot: start at the cluster's current
	// WAL insert LSN. A query failure must NOT fall back to LSN 0 —
	// a zero start disables walsink's first-record contiguity gate
	// (Options.ExpectedFirstLSN == 0), and under --no-slot PG may
	// recycle WAL out from under the streamer, so a reconnect whose
	// first record arrives past a hole would then look contiguous
	// forever: a silent archive gap. Returning an error instead lets
	// the reconnect loop retry (transient blips self-heal) and a
	// persistent failure surfaces as a loud stop.
	curLSN, qerr := queryCurrentWalInsertLSN(ctx, opts.pgConn)
	if qerr != nil {
		return 0, "", output.NewError("wal.current_lsn_failed",
			fmt.Sprintf("wal stream: fresh no-slot start: pg_current_wal_insert_lsn() failed: %v (refusing to fall back to LSN 0: a zero start disables the first-record contiguity guard)", qerr)).Wrap(qerr)
	}
	alignedLSN := pglogrepl.LSN(uint64(curLSN) &^ uint64(segSize-1))
	return alignedLSN, "fresh-no-slot-current", nil
}

// assertStartGEQRestart refuses to return a start LSN whose
// containing WAL segment is older than the segment containing the
// slot's restart_lsn.  PG retains WAL by segment, not by byte: the
// segment containing restart_lsn is pinned, segments before it are
// recyclable.  The check therefore compares segment-floors, not
// raw LSNs — start_lsn aligned DOWN to its segment must be ≥
// restart_lsn aligned DOWN to its segment.
//
// Why segment-floor comparison: a fresh-slot start LSN of
// alignedDown(restart_lsn) is below restart_lsn in raw bytes (e.g.
// restart_lsn = 0/3000800 → aligned-down = 0/3000000), but
// references the same segment PG provably retains.  A raw-LSN
// "start >= restart" check would refuse this safe case and mask
// the real bug it's meant to catch (asking for a segment older
// than the slot's pinned one).
//
// restartLSN of 0 means "no slot info" (legacy --no-slot path) — in
// that case we accept any start position because we have nothing
// to compare against.  All callers that pass real slot info will
// have a non-zero restartLSN.
func warnIfStartBehindRestart(start, restartLSN pglogrepl.LSN, branch string, segSize int64, emit func(*output.Event)) {
	if restartLSN == 0 {
		return
	}
	startSeg := uint64(start) &^ uint64(segSize-1)
	restartSeg := uint64(restartLSN) &^ uint64(segSize-1)
	if startSeg >= restartSeg {
		return
	}
	if emit == nil {
		return
	}
	emit(output.NewEvent(output.SeverityWarning, "wal.stream", "start_behind_slot_restart_lsn").
		WithBody(map[string]any{
			"start_lsn":   start.String(),
			"restart_lsn": restartLSN.String(),
			"branch":      branch,
			"message": "computed start sits below the slot's restart_lsn. restart_lsn is a " +
				"retention floor, not proof of recycling — Patroni recreates permanent slots at " +
				"the promotion point, so after a failover this gap is usually still on disk. " +
				"Attempting the stream; if the WAL is truly gone, walsender refuses loudly and " +
				"that refusal is terminal (wal.start_before_slot_restart_lsn).",
		}))
}

// startBeforeRestartError is the evidence-based form of the old
// predictive refusal: raised when POSTGRESQL ITSELF reports the
// requested WAL as removed. Same code, same operator guidance.
func startBeforeRestartError(cause error) error {
	return output.NewError("wal.start_before_slot_restart_lsn",
		fmt.Sprintf("wal stream: PostgreSQL reports the requested WAL as already removed — the archive's resume point has been recycled on the primary: %v", cause)).
		WithSuggestion(&output.Suggestion{
			Human: "the WAL between the highest archived segment and the slot's restart_lsn is unrecoverable — taking a fresh full backup ALONE does not heal this (the wal-stream resume looks at archived segments, not at backups). To restart cleanly: (1) take a fresh full backup (`pg_hardstorage backup <deployment>`), (2) drop the replication slot (`SELECT pg_drop_replication_slot('" + "<slot>" + "')` on the primary — the next `wal stream` recreates it with RESERVE_WAL anchored at PG's current position), (3) restart `wal stream`. Alternatively pass `--start-lsn=<segment-aligned LSN at or after restart_lsn>` to acknowledge the gap and resume from there.",
		}).Wrap(cause)
}

// queryCurrentWalInsertLSN runs `SELECT pg_current_wal_insert_lsn()`
// against pgConn and returns the result.  Used by the fresh-slot
// path of resolveStartLSN to pick a start LSN that PG actually
// has on disk, instead of the literal LSN 0/0 which PG interprets
// as "segment 0" (long since recycled on a running cluster).
func queryCurrentWalInsertLSN(ctx context.Context, pgConn string) (pglogrepl.LSN, error) {
	conn, err := pg.Connect(ctx, pgConn, pg.ModeRegular)
	if err != nil {
		return 0, fmt.Errorf("connect: %w", err)
	}
	defer conn.Close(context.Background())
	var lsnText string
	rows, err := conn.PgConn().Exec(ctx, "SELECT pg_current_wal_insert_lsn()::text").ReadAll()
	if err != nil {
		return 0, fmt.Errorf("exec: %w", err)
	}
	if len(rows) == 0 || len(rows[0].Rows) == 0 || len(rows[0].Rows[0]) == 0 {
		return 0, fmt.Errorf("empty result from pg_current_wal_insert_lsn()")
	}
	lsnText = string(rows[0].Rows[0][0])
	parsed, err := pglogrepl.ParseLSN(lsnText)
	if err != nil {
		return 0, fmt.Errorf("parse %q: %w", lsnText, err)
	}
	return parsed, nil
}

// highestCommittedSegment walks wal/<deployment>/<timeline-hex>/ and
// returns the highest segment number whose `<name>.json` manifest
// exists. found=false when there are no segments at all.
//
// This is intentionally cheap: we don't read manifest bodies, we
// only need the segment-number encoded in the file name.
func highestCommittedSegment(ctx context.Context, sp storage.StoragePlugin, deployment string, timeline uint32) (uint64, bool, error) {
	prefix := fmt.Sprintf("wal/%s/%08X/", deployment, timeline)
	var maxSeg uint64
	any := false
	for info, err := range sp.List(ctx, prefix) {
		if err != nil {
			return 0, false, err
		}
		// Cooperative cancellation: same shape as the gc walks.
		// Long WAL retention windows can produce hundreds of
		// thousands of segments per timeline; the operator's
		// Ctrl-C should reach this loop without waiting for the
		// underlying List to complete.
		if err := ctx.Err(); err != nil {
			return 0, false, err
		}
		// Extract the bare 24-char segment name. info.Key looks like
		// "wal/<dep>/<TLI>/<24chars>.json".
		key := info.Key
		const wantSuffix = ".json"
		if !strings.HasSuffix(key, wantSuffix) {
			continue
		}
		// Skip in-flight tmp files (foo.json.tmp.*).
		if segmentKeyBasenameIsTemp(key) {
			continue
		}
		base := key[len(prefix) : len(key)-len(wantSuffix)]
		if len(base) != 24 {
			// Defensive: ignore anything that doesn't look like a
			// canonical segment name. Lets the repo grow auxiliary
			// metadata files alongside without breaking us.
			continue
		}
		segNum, ok := parseSegmentNumber(base)
		if !ok {
			continue
		}
		if !any || segNum > maxSeg {
			maxSeg = segNum
			any = true
		}
	}
	return maxSeg, any, nil
}

// parseSegmentNumber extracts the segment number from a 24-char
// canonical PG WAL segment name. Layout:
//
//	TTTTTTTT LLLLLLLL SSSSSSSS
//	timeline log_id   seg_in_log
//
// segment_number = log_id * 256 + seg_in_log (256 = segments-per-log
// for the canonical 16 MiB segment size).
func parseSegmentNumber(name string) (uint64, bool) {
	if len(name) != 24 {
		return 0, false
	}
	logID, err1 := parseHex32(name[8:16])
	segLo, err2 := parseHex32(name[16:24])
	if err1 != nil || err2 != nil {
		return 0, false
	}
	const segmentsPerLog = 256
	return uint64(logID)*segmentsPerLog + uint64(segLo), true
}

func parseHex32(s string) (uint32, error) {
	if len(s) != 8 {
		return 0, fmt.Errorf("hex32: want 8 chars, got %d", len(s))
	}
	var v uint32
	for i := 0; i < 8; i++ {
		c := s[i]
		var d uint32
		switch {
		case c >= '0' && c <= '9':
			d = uint32(c - '0')
		case c >= 'a' && c <= 'f':
			d = uint32(c-'a') + 10
		case c >= 'A' && c <= 'F':
			d = uint32(c-'A') + 10
		default:
			return 0, fmt.Errorf("hex32: non-hex character %q at index %d", c, i)
		}
		v = (v << 4) | d
	}
	return v, nil
}

// installSignalCancel cancels ctx on SIGINT or SIGTERM, after first
// running a graceful-stop sequence that lets the streamer finalize
// the segment containing the operator's stop point.
//
// Without this, a signal-driven cancel discards whatever WAL the
// streamer was assembling in memory (per-segment commits are
// atomic; partial segments are not), leaving the most recent few
// MB of WAL outside the repo.  PITR targets that fell inside the
// last segment then fail recovery with "recovery ended before
// configured recovery target was reached".
//
// The graceful sequence:
//
//  1. Open a fresh regular-mode conn (the replication conn is
//     hijacked by the streamer's receive loop).
//  2. Run `SELECT pg_switch_wal()` — PG closes the current
//     segment at its current insert position, returns that LSN
//     (the "switch LSN").
//  3. Poll the live sink's SyncedLSN until it advances past the
//     switch LSN, or a 5-second deadline expires.
//  4. Cancel the streaming context.
//
// On signal #2 (operator impatient), cancel immediately without
// waiting for the flush.
//
// shutdown.sink is read atomically because with auto-reconnect
// the sink object changes between attempts.  An empty sink ptr
// (set when the streamer is between attempts) skips the wait —
// there's no in-flight segment to finalize.
func installSignalCancel(ctx context.Context, cancel context.CancelFunc, shutdown *walShutdown) {
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		defer signal.Stop(sig)
		select {
		case <-sig:
		case <-ctx.Done():
			// The stream ended on its own (error, --once). Mark the
			// graceful path as never-started so nobody waits on it.
			close(shutdown.gracefulDone)
			return
		}
		// First signal: graceful. gracefulStarted lets the result
		// path know it must WAIT for gracefulDone before reading
		// switchLSN — reading it mid-flight produced a racy, falsely
		// optimistic clean_stop (concurrency audit).
		shutdown.gracefulStarted.Store(true)
		go func() {
			defer close(shutdown.gracefulDone)
			gracefulStopAndCancel(shutdown, cancel)
		}()
		// Second signal: cancel immediately without waiting for
		// the flush.  The graceful goroutine above is already
		// racing to finish; whichever wins, cancel is idempotent.
		select {
		case <-sig:
			cancel()
		case <-ctx.Done():
		}
	}()
}

// walShutdown is the shared state the signal handler reads when
// orchestrating a graceful stop.  Updated by the per-attempt loop
// as the live sink and DSN change.
type walShutdown struct {
	sink atomic.Pointer[walsink.Sink]
	dsn  atomic.Pointer[string]
	// switchLSN is the LSN pg_switch_wal returned during a graceful
	// stop. 0 means no graceful stop ran (a hard cancel, --once, or a
	// stream error). When non-zero it is the bar the streamer's
	// SyncedLSN must have reached for the stop to count as clean.
	switchLSN atomic.Uint64
	// gracefulStarted flips when the first signal launches the
	// graceful-stop goroutine; gracefulDone closes when that goroutine
	// (or the no-signal exit path) finishes. The result path waits on
	// it so clean_stop/switchLSN are read only after pg_switch_wal had
	// its chance to record the bar — not mid-flight.
	gracefulStarted atomic.Bool
	gracefulDone    chan struct{}
}

// gracefulStopAndCancel implements the signal-driven graceful stop
// sequence (see installSignalCancel).  Runs until either:
//   - the live sink's SyncedLSN advances past pg_switch_wal's
//     switch LSN, OR
//   - a 5-second wall-clock deadline expires.
//
// In all cases it calls cancel() at the end so the streamer's
// retry loop terminates.  Errors from PG (switch_wal not
// permitted on a replica, conn refused, etc.) cause a fast cancel
// without flush — best-effort.
func gracefulStopAndCancel(shutdown *walShutdown, cancel context.CancelFunc) {
	defer cancel()
	if shutdown == nil {
		return
	}
	dsnPtr := shutdown.dsn.Load()
	if dsnPtr == nil || *dsnPtr == "" {
		return
	}
	ctx, cleanup := context.WithTimeout(context.Background(), 5*time.Second)
	defer cleanup()
	c, err := pg.Connect(ctx, *dsnPtr, pg.ModeRegular)
	if err != nil {
		return
	}
	defer c.Close(ctx)
	res := c.PgConn().ExecParams(ctx, "SELECT pg_switch_wal()::text",
		nil, nil, nil, nil).Read()
	if res.Err != nil || len(res.Rows) == 0 {
		return
	}
	switchLSN, perr := pglogrepl.ParseLSN(string(res.Rows[0][0]))
	if perr != nil {
		return
	}
	// Record the switch point so the stopped-stream result can report
	// honestly whether the streamer archived everything up to it.
	shutdown.switchLSN.Store(uint64(switchLSN))
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		s := shutdown.sink.Load()
		if s != nil && uint64(s.SyncedLSN()) >= uint64(switchLSN) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// watchOnceCancel polls SyncedLSN and cancels after the first
// segment commit (SyncedLSN > startLSN). The poll cadence is short
// so the test-and-development feedback loop stays tight; the cost is
// trivially small (one atomic load every 50 ms).
func watchOnceCancel(ctx context.Context, cancel context.CancelFunc, sink *walsink.Sink, start pglogrepl.LSN) {
	t := time.NewTicker(50 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if uint64(sink.SyncedLSN()) > uint64(start) {
				cancel()
				return
			}
		}
	}
}

// walFetchChunkError classifies a failed chunk read for `wal fetch`.
// All three used to be wal.fetch.chunk_missing, so a chunk that was
// present but damaged was reported to automation as absent — and the
// runbook for "missing" (push the segment again) cannot repair damage:
// the push deduplicates against the very chunk that is corrupt.
func walFetchChunkError(hash string, err error) error {
	switch {
	case errors.Is(err, storage.ErrNotFound):
		return output.NewError("wal.fetch.chunk_missing",
			fmt.Sprintf("wal fetch: chunk %s is not in the repository: %v", hash, err)).Wrap(err)
	case errors.Is(err, repo.ErrChunkCorrupt):
		return output.NewError("verify.checksum_mismatch",
			fmt.Sprintf("wal fetch: chunk %s is present but corrupt: %v", hash, err)).
			WithSuggestion(&output.Suggestion{
				Human: "archiving the segment again will not help (it deduplicates against the damaged chunk). " +
					"Find every damaged chunk with `pg_hardstorage repo scrub --full`, then heal them from a replica: " +
					"`pg_hardstorage repair scrub --heal --replica <url>`",
			}).Wrap(err)
	default:
		return output.NewError("wal.fetch.chunk_unreadable",
			fmt.Sprintf("wal fetch: read chunk %s: %v", hash, err)).Wrap(err)
	}
}

// validateWALDeployment is the first thing every `wal` subcommand does
// with its <deployment> argument. The name becomes a component of every
// key under wal/, and it used to be interpolated unchecked: `wal push
// ../audit` wrote segment manifests into the audit tree (breaking
// verify-chain), `../chunks` into the chunk store, and two spellings
// such as `../x` and `a/../../x` shared one namespace. The backup path
// and the HTTP API already refused these with the same code.
func validateWALDeployment(op, deployment string) error {
	if err := walsink.ValidateDeployment(deployment); err != nil {
		return output.NewError("usage.bad_deployment",
			fmt.Sprintf("%s: deployment %q is not a valid name: path separators, control characters and the components \".\" / \"..\" are not allowed", op, deployment)).
			WithSuggestion(&output.Suggestion{
				Human: "pass the deployment name exactly as it appears in pg_hardstorage.yaml or `pg_hardstorage list`",
			}).Wrap(output.ErrUsage)
	}
	return nil
}

// mapRepoOpenErr translates repo.Open failures into the structured
// errors the CLI contract uses; mirrors the runner's mapRepoErr.
func mapRepoOpenErr(repoURL string, err error) error {
	if errors.Is(err, repo.ErrNotARepo) {
		return output.NewError("notfound.repo",
			fmt.Sprintf("wal stream: no pg_hardstorage repository at %s", redactRepoURL(repoURL))).
			WithSuggestion(&output.Suggestion{
				Human:   "create the repository first",
				Command: "pg_hardstorage repo init " + repoURL,
			}).Wrap(err)
	}
	if errors.Is(err, storage.ErrUnknownScheme) {
		return output.NewError("usage.unknown_scheme", err.Error()).Wrap(output.ErrUsage)
	}
	// An error the repo layer already classified (a damaged HSREPO)
	// keeps its code.
	if oe, ok := output.AsOutputError(err); ok {
		return oe
	}
	return output.NewError("repo.open_failed",
		fmt.Sprintf("wal stream: open repo %s: %v", repoURL, err)).Wrap(err)
}

// walStreamResultBody is the typed Result body for `wal stream`. The
// shape is stable per the v1 schema commitment.
type walStreamResultBody struct {
	Deployment string `json:"deployment"`
	Slot       string `json:"slot"`
	Timeline   uint32 `json:"timeline"`
	StartLSN   string `json:"start_lsn"`
	// SyncedLSN is the end LSN of the most recently committed 16 MiB
	// segment.  When zero, no segment completed during this run;
	// ReceivedLSN may still be non-zero in that case.
	SyncedLSN string `json:"synced_lsn"`
	// ReceivedLSN is the highest end-of-record LSN the streamer
	// observed from the upstream — including bytes that are buffered
	// into a partial segment and were NOT committed.  Reported for
	// diagnostics so an operator who stops mid-segment can see that
	// the streamer was actively receiving bytes even though no
	// segment crossed the commit boundary.  PG retransmits buffered
	// bytes from StartLSN on the next stream, so durability is
	// preserved.
	ReceivedLSN string `json:"received_lsn"`
	// BytesAdvanced is the number of WAL bytes whose containing
	// segment landed in the repo this run.  Always >= 0.
	BytesAdvanced int64 `json:"bytes_advanced"`
	// BytesReceived is the number of WAL bytes the streamer received
	// from the upstream this run (committed + buffered).  Always >= 0.
	BytesReceived int64     `json:"bytes_received"`
	StartedAt     time.Time `json:"started_at"`
	StoppedAt     time.Time `json:"stopped_at"`
	DurationMS    int64     `json:"duration_ms"`
	CleanStop     bool      `json:"clean_stop"`
}

// WriteText is the text-renderer hook. Compact and operator-readable.
func (b walStreamResultBody) WriteText(w io.Writer) error {
	bw := &strings.Builder{}
	if b.CleanStop {
		fmt.Fprintln(bw, "✓ WAL stream stopped cleanly")
	} else {
		fmt.Fprintln(bw, "✗ WAL stream terminated")
	}
	fmt.Fprintf(bw, "  Deployment:   %s\n", b.Deployment)
	fmt.Fprintf(bw, "  Slot:         %s\n", b.Slot)
	fmt.Fprintf(bw, "  Timeline:     %d\n", b.Timeline)
	fmt.Fprintf(bw, "  Start LSN:    %s\n", b.StartLSN)
	fmt.Fprintf(bw, "  Synced LSN:   %s\n", b.SyncedLSN)
	// Only show ReceivedLSN / Received when it differs meaningfully
	// from the committed view — keeps the happy-path summary compact
	// while preserving the diagnostic value on a mid-segment stop.
	if b.BytesReceived != b.BytesAdvanced {
		fmt.Fprintf(bw, "  Received LSN: %s\n", b.ReceivedLSN)
		fmt.Fprintf(bw, "  Received:     %s (buffered, not committed; PG resends on next stream)\n",
			humanBytes(b.BytesReceived))
	}
	fmt.Fprintf(bw, "  Advanced:     %s\n", humanBytes(b.BytesAdvanced))
	fmt.Fprintf(bw, "  Duration:     %s", time.Duration(b.DurationMS)*time.Millisecond)
	_, err := io.WriteString(w, bw.String())
	return err
}

// captureStreamTimelineHistory stores the timeline-history files a
// later PITR needs to walk from the base backup up to `tli`.
//
// It captures the WHOLE ancestry, not just `tli`, and that is the point
// rather than thoroughness for its own sake. PostgreSQL discovers the
// newest timeline by probing restore_command for successive history
// files and stopping at the FIRST miss (findNewestTimeLine in
// xlogrecovery.c). One absent file therefore does not lose one
// timeline — it truncates the chain from there on. With
// recovery_target_timeline='latest', our default, that is silent: PG
// concludes the newest timeline is the one before the hole, recovers
// along it, and reports success having dropped everything after.
//
// A hole is easy to produce. Capturing only the streamed timeline
// leaves nothing behind for any promotion that happens while the
// streamer is down — an agent restart, a deploy, a crash. Measured
// against a real cluster with two promotions and the streamer absent
// for the middle one: 00000003.history present, 00000002.history
// missing, and PG would have recovered along timeline 1.
//
// Timeline 1 has no parent and therefore no history file; PG reports
// that as ErrNoHistoryForTLI1 and it is not a problem, so it is not
// reported as one.
//
// Files already in the store are skipped without asking PG, so the
// steady-state cost of a reconnect is one cheap existence check per
// timeline rather than a round trip.
//
// Best-effort, but never silent. Refusing to stream because a history
// file could not be stored would trade a PITR limitation for losing
// all subsequent WAL, which is plainly worse. So a failure warns and
// streaming continues — the same posture as the audit appends.
func captureStreamTimelineHistory(ctx context.Context, d *output.Dispatcher, sp storage.StoragePlugin, worm *repo.WORMPolicy, opts walStreamOptions, tli uint32) {
	if tli <= 1 || opts.pgConn == "" || sp == nil {
		return
	}
	warn := func(forTLI uint32, reason string) {
		_ = d.Event(ctx, output.NewEvent(output.SeverityWarning, "wal.timeline", "history_not_captured").
			WithSubject(output.Subject{Deployment: opts.deployment, Timeline: forTLI}).
			WithBody(map[string]any{
				"error": reason,
				"message": "could not store the timeline-history file for this timeline. " +
					"Streaming continues, but a point-in-time restore that needs to cross this " +
					"failover cannot resolve the branch point: PostgreSQL probes history files " +
					"in ascending order and stops at the first one it cannot fetch, so with " +
					"recovery_target_timeline='latest' it will silently recover along an " +
					"EARLIER timeline instead of failing, promoting a database missing " +
					"everything written after that point.",
			}))
	}

	// WORM: these .history files are captured during a failover and are
	// never pruned — a compliance repo must Object-Lock them like its WAL,
	// or a PITR that must cross this promotion loses the branch-point
	// record. Nil policy (non-WORM repo) is identical to timeline.New.
	store := timeline.NewWithRetention(sp, worm)

	// Which of the ancestry do we not already hold? Checked before
	// opening a connection, so an up-to-date archive costs no round
	// trips at all.
	var want []uint32
	for t := tli; t >= 2; t-- {
		if _, err := store.Get(ctx, opts.deployment, t); err == nil {
			continue
		}
		want = append(want, t)
	}
	if len(want) == 0 {
		return
	}

	repl, err := pg.Connect(ctx, opts.pgConn, pg.ModeReplication)
	if err != nil {
		warn(tli, err.Error())
		return
	}
	defer repl.Close(ctx)

	var captured []uint32
	for _, t := range want {
		th, terr := pg.TimelineHistoryFor(ctx, repl, t)
		if terr != nil {
			if errors.Is(terr, pg.ErrNoHistoryForTLI1) {
				continue
			}
			warn(t, terr.Error())
			continue
		}
		if perr := store.Put(ctx, opts.deployment, t, th.Content); perr != nil {
			warn(t, perr.Error())
			continue
		}
		captured = append(captured, t)
	}
	if len(captured) > 0 {
		_ = d.Event(ctx, output.NewEvent(output.SeverityInfo, "wal.timeline", "history_captured").
			WithSubject(output.Subject{Deployment: opts.deployment, Timeline: tli}).
			WithBody(map[string]any{"timelines": captured}))
	}
}

// splitBrainCode returns the documented splitbrain.* code carried by err,
// or "" when err is not a split-brain refusal. The code is a field of
// walsink.SplitBrainError, read with errors.As — not text scraped from
// the message, which silently changed the code whenever the wording did.
func splitBrainCode(err error) string {
	return walsink.SplitBrainCode(err)
}

// stampDeployment sets the event's deployment when the emitter left it
// empty. An event that already names one keeps it.
func stampDeployment(e *output.Event, deployment string) *output.Event {
	if e.Subject.Deployment == "" {
		e.Subject.Deployment = deployment
	}
	return e
}
