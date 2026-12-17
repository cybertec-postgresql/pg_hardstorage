# Changelog

All notable changes to `pg_hardstorage` are documented here.
The format follows [Keep a Changelog](https://keepachangelog.com/) and the
project uses [Semantic Versioning](https://semver.org/).

`pg_hardstorage` commits to a 24-month backward-compatibility window on every
on-disk and on-the-wire schema (backup manifests, configuration, output JSON,
and the on-disk chunk envelope): an agent built against a given schema version
keeps reading that version for at least 24 months after a successor lands.

## [1.7.3] — Unreleased

### Fixed

- Incremental restores isolate each chain's work in its own directory. Resetting the work for one chain preserves other files in the staging parent. The combined backup is built in a private directory before it is moved into place.
- Recovery drills reject original tablespace paths and non-empty scratch destinations. On failure, cleanup leaves pre-existing tablespace directories alone.
- Manifest cleanup on repositories with conditional writes coordinates with `backup undelete` and rechecks tombstones, dependent backups, and holds before purging.
- `restore --to-latest` replays available archived WAL and promotes. `pause` and `shutdown` require an explicit recovery target. Local boot verification accepts `--start-check-user` for clusters with a custom bootstrap role.
- Control-plane restores validate tablespace mappings. Use explicit `--tablespace-mapping` entries for remote restores. `--tablespace-mapping-all` is available for local restores.
- `wal stream` rejects a negative `--status-interval`. `repair scrub --heal` reports failures writing its result.
- SCP and SFTP apply the connection timeout through the SSH handshake, including when reconnecting to a peer that accepts TCP and then stops responding.

### Documentation

- Corrected the CLI reference, man pages, and operator documentation for restore, verification, repair, envelope encryption, KMS rotation, and plugin support.

### Security

- Repository URLs are redacted wherever a command shows them (text and JSON results, error messages, suggested commands): secret query parameters such as azblob's `account_key=`, SAS `sig=` and S3 signature/session tokens, and a `user:password@` userinfo, print as `****`. A URL without secrets is shown unchanged; the config file keeps the real URL.
- Updated release and package builds to Go 1.26.12 and updated `golang.org/x/net` to v0.64.0 for fixes in HTTP and multipart processing.

## [1.7.2] — 2026-12-09

A fix for backups to stores that answer 503 often (#108) and for a
misreported cancellation in `wal stream`. Nothing on disk or on the
wire changes.

### Fixed

- **S3: a store that answers 503 often no longer aborts the backup**
  (#108). The AWS SDK's retry quota (500 tokens, 5 per retry, shared by
  every request) ran dry after about 100 retries against Backblaze B2,
  and every later request then failed at once with "retry quota
  exceeded". The client now has no retry quota; `AWS_MAX_ATTEMPTS` and
  the backoff bound the retries, and `AWS_RETRY_MODE=adaptive` keeps its
  rate limiter. `ServiceUnavailable` counts as a throttle, so adaptive
  mode slows down on it.
- **`wal stream` no longer reports "inactivity timeout (after 5m0s)" when
  it is cancelled.** A cancellation could reach the connection before the
  context of the read in progress, and the interrupted read was reported
  as the watchdog firing, a few milliseconds into the stream.
- **Test harness:** the Patroni topology retries `docker compose up`
  once with fresh ports and reports the end of compose's output when it
  fails, not the beginning.

## [1.7.1] — 2026-12-04

Fixes for #102, #103, #104 and #105, selective database restore (#101),
fixes for killed and memory-limited backups, SELinux hosts and `llm ask`,
and consistent flag names (old spellings keep working). Nothing on disk
or on the wire changes: a 1.7.0 binary reads every repository this
release writes and the other way round.

### Added

- **Restore only some databases of a cluster: `restore --db-include` /
  `--db-exclude`** (#101), pgBackRest's selective restore. `--db-include
  app` (repeatable) restores `app` plus `global/` and the system
  databases (template0, template1, postgres); `--db-exclude scratch`
  restores everything but `scratch`. The two are mutually exclusive.
  The relation files and relation map of every database left out are
  written as zero-filled sparse files of their original size, so they
  cost neither download nor disk: PostgreSQL starts, replays WAL through
  them (point-in-time recovery works as usual), refuses connections to
  those databases with `FATAL: relation mapping file ... contains
  invalid data`, and lets you `DROP DATABASE` them. Database names are
  read from the backup's own `pg_database` catalog (with `pg_xact` for
  row visibility) — the manifest format is unchanged, and backups taken
  by earlier releases work. A numeric database OID is accepted too; an
  unknown name is refused (`usage.unknown_database`) with the list of
  databases the backup holds, before anything is written. The result
  reports `database_selection` (restored, excluded, zeroed file count).
  The restore's integrity gates know about the zeroed files: the
  in-process `backup_manifest` check verifies their presence and size
  only, `--verify` runs `pg_verifybackup -i` over the excluded database
  directories, and `--start-check=dump` passes `--exclude-database` to
  `pg_dumpall`. Incremental chains are supported: every link is
  materialised in full and the selection is applied to the merged
  output before it is moved into place, so a chain restore saves no
  download. Not available with `--preview` or control-plane dispatch.
  Databases created after the backup was taken come back through WAL
  replay and are always restored in full.

### Fixed

- **Windows, `fs://` repository:** overwriting a file that was being read
  at that moment failed with a rename error, which made `repo gc --apply`
  stop without deleting. The rename is now retried for up to two seconds.

- **`llm ask` failed when the model used all its tool calls.** After the
  eighth tool call in one question the command gave up with
  `llm.chat_failed` ("tool-call budget exhausted"), throwing away what the
  lookups had found; in a 70-question run against a DeepSeek model this
  was 3 to 5 of the answers. It now asks the model once more, with no
  tools offered, to answer from what it has, marks the result
  `tool_budget_exhausted: true` (and says so in text output), and emits an
  `llm.tool_budget_exhausted` event. It still fails if that final answer
  is empty.

- **A killed backup no longer blocks the next one for 15 minutes.** A
  `backup` that was SIGKILLed (OOM killer, `kill -9`, container eviction)
  never released its lease, so every following backup of that deployment
  failed with "another backup is already in progress" until the lease's
  15-minute TTL ran out. The lease owner now also records the holder's
  process start time, kernel boot ID and PID namespace
  (`<host>/pid-<pid>/start-…/boot-…/pidns-…`), and a backup started on the
  same host, in the same PID namespace, takes the lease over at once
  when it can prove that process is gone (exited, PID reused, or zombie).
  The takeover goes through the usual break claim and is reported as a
  `backup.lease_stale_broken` warning event. A holder on another machine
  or in another container, a live process, or anything the check cannot
  read is still treated as live until the lease expires. Nothing in the
  repository format changes: the extra detail lives in the existing
  `owner` string, which older binaries treat as opaque (they keep waiting
  for expiry, as before). The "already in progress" error now also says
  how to clear a stale lease by hand.

- **Backups no longer get OOM-killed in small containers.** The binary
  now sets Go's soft memory limit (`GOMEMLIMIT`) to 75 % of the cgroup
  memory limit it runs under (cgroup v2 `memory.max` along the process's
  cgroup path, or cgroup v1 `memory.limit_in_bytes`), so the garbage
  collector runs before the kernel kills the process. A backup of a
  755 MB PostgreSQL 17 database under a 128 MB limit was killed before;
  it now completes at 101 MiB peak (276 MiB without a limit). An OOM-killed
  backup also held its lease for 15 minutes. An explicit `GOMEMLIMIT` in
  the environment, including `GOMEMLIMIT=off`, still takes precedence.

- **A deleted backup's manifest stayed in the repository forever** (#102).
  `repo gc --apply` reclaimed the chunks of a soft-deleted backup once its
  tombstone passed `--tombstone-grace`, but never removed the manifest,
  its `_replicas/` copy or the tombstone, so every deleted backup kept a
  directory under `manifests/<deployment>/backups/`. `repo gc --apply`
  now removes them once the deletion is older than the new
  `--deleted-manifest-retention` (default 7 days, never less than the
  tombstone grace, negative keeps them forever), after a sweep that ran
  to the end. The extra days keep `backup undelete --force` able to
  recover what a deleted backup contained. Backups under legal hold, or
  with a live incremental descendant, are kept. The dry run lists what
  `--apply` would remove (`deleted_manifests`, `deleted_manifest_ids`).
  `backup undelete` of a removed backup now fails with `notfound.backup`
  instead of reporting it already live.
- **`backup delete` takes several backup IDs** (#102):
  `backup delete <deployment> <id> <id>... --yes` tombstones them in one
  batch with one chain-protection check, all or nothing on a hold or
  chain refusal; an unknown ID fails the call before anything is
  deleted. `--cascade` and `--require-approval` still take one ID.
- **`list` took minutes on a deployment with a few hundred backups**
  (#103). It read and parsed every manifest twice (once to verify, once
  more for the size and dedup columns), one manifest after the other.
  It now reads each manifest once and up to eight at a time: 300
  backups on a local repository list in 1.2 s instead of 11.6 s, and
  per-object latency on object storage now overlaps.
- **Text output mixed time zones** (#104). Most timestamps were UTC, but
  some rendered in the host's zone (`schedule`'s lease start, RFC 3339
  values carrying a local offset) and `list`'s WHEN column had no zone
  at all. Human-readable output is now UTC throughout and says so
  (`WHEN (UTC)`, `... UTC`, `Z`); JSON output was already UTC.

- **`wal stream` stays connected to an idle database** (#105). The
  walsender sends nothing while standby status updates keep arriving,
  and ours never asked for a reply, so on a database without writes the
  5 min inactivity watchdog fired and five attempts without progress
  stopped the streamer with `wal.stream_no_progress`: a restart about
  every 25 minutes under a supervisor. A status update that follows an
  interval without any server message now requests a reply, as
  walreceiver does, which PG answers whatever `wal_sender_timeout` is.
- **`verify --full` failed on every SELinux-enforcing host** (RHEL,
  Fedora, Rocky): the docker sandbox bind-mounted the restored data
  directory with the host's label, so `pg_verifybackup` in the container
  stopped at `could not open file .../backup_manifest: Permission
  denied`. The sandbox container now runs with SELinux label separation
  off (`label=disable`); the mounts stay read-only and no host file is
  relabelled.

### Changed

- **Flag names made consistent; the old names keep working.** Each old
  spelling is a deprecated alias: it sets the same value, prints a
  deprecation notice on stderr (never on stdout, so `-o json` output
  stays parseable) and no longer shows in `--help`, so existing scripts
  and cron lines do not break.

  | Command | Old | New |
  |---|---|---|
  | `partial restore`, `partial inspect`, `partial dump`, `standby create` | `--backup` | `--backup-id` (as on `recovery drill`, `repo bundle export`, `audit *`) |
  | `timetravel cleanup` | `--remove-targets` | `--remove-target` (as on `timetravel destroy`, `standby destroy`) |
  | `backup graph` | `--include-tombstoned` | `--include-deleted` (as on `list`, `show`) |
  | `integrity run` | `--percent`, `--count` | `--sample-percent`, `--sample-count` |
  | `verify` | `--sample` | `--sample-count` |
  | `repair scrub` | `--limit` | `--sample-count` |
  | `dsa locate` | `--window-from`, `--window-to` | `--since`, `--until`, which now also take durations (`30d`) |
  | `restore` | `--verify-restore` | `--start-check` |
  | `wal stream` | `--no-inactivity-timeout` | `--inactivity-timeout off` |
  | `deployment add`, `deployment edit` | `--skip-probe` | `--skip-preflight` (as on `wal stream`) |
  | `compat translate` | `--out-file` | `--out` (as on `audit export-bundle`, `repo bundle export`, `llm export-session`) |
  | `recovery readiness` | `--rpo-seconds`, `--rto-seconds` (integer seconds) | `--rpo`, `--rto` (durations such as `15m`, `1h`, `7d`, as on `slo set`) |
  | `recovery drill` | `--rto-seconds` | `--rto` (duration) |
  | `compliance report`, `forecast`, `recovery readiness`, `recovery drill`, `recovery drill history`, `recovery windows`, `repo replicate verify` | `--format json\|markdown` | `-o text\|json\|markdown` (the global flag) |
  | `backup graph` | `--format json\|markdown\|dot\|tree` | `-o json\|markdown`, `--layout dot\|tree` |
  | `audit verify-bundle` | `--format json\|text` | `-o json\|text` |

  `restore --verify` and `--start-check` both document the values
  `auto|off|required` (`--start-check` also `dump`); the old `skip` /
  `require` are still accepted. `--since` / `--until` on every command
  also accept a plain date (`2024-01-01`, midnight UTC).
- **`-o markdown` prints the full report on the report commands.**
  `compliance report`, `forecast`, `recovery readiness`, `recovery
  drill`, `recovery drill history`, `recovery windows`, `repo replicate
  verify` and `backup graph` used to need `--format markdown -o text`
  for their Markdown report; `-o markdown` gave the generic envelope
  with the JSON body in a code fence. `-o markdown` is now the report,
  `-o text` the compact summary, `-o json` unchanged. `--format
  markdown` still works, and without `-o` it now means `-o markdown`,
  so `... --format markdown > report.md` writes Markdown instead of
  JSON. `backup graph --layout dot` (or the old `--format dot`) implies
  `-o text`, so `backup graph db1 --layout dot | dot -Tsvg` works
  without `-o text`. `audit verify-bundle --format` was never read; it
  now selects the output like `-o`.
- **`slo set --rpo/--rto` also accept weeks (`2w`)**, like every other
  duration flag. `recovery readiness --rpo/--rto` and `recovery drill
  --rto` take the same values.
- **The `--apply` commands accept `--dry-run`.** `repo gc`, `repo
  compact`, `rotate`, `wal prune`, `kms rotate`, `repair chunks` and
  `timetable emit` preview by default and act only with `--apply`; that
  is unchanged. `--dry-run` on them only states the default, so scripts
  can pass `--dry-run` on every command. It is not listed in their
  `--help` (where `--dry-run` keeps meaning "this command acts by
  default"), and `--dry-run --apply` is refused with exit 2. `--yes` is
  not a synonym for `--apply`. The conventions are described at the top
  of the CLI reference (`docs/reference/cli/index.md`).
- **`backup --no-encryption`** is accepted as another spelling of
  `--no-encrypt`, matching the `--no-encryption` toggles of `compliance
  report`, `recovery readiness` and `recovery drill` (which skip the
  encryption section or KEK lookup there, not encryption of anything).
- **Clearer help for 19 flags** whose text was two or three words
  (`llm explain --provider/--endpoint/--model`, `approval list --op`,
  `--tenant` and `--principal` filters, `deployment edit --repo`,
  `server --tls-key`, `forecast --no-fleet`, ...).
- **`--quiet` / `-q` works.** It was accepted by every command and did
  nothing. It now hides progress and informational events; warnings,
  errors and the result are still printed, and sinks and the audit log
  still receive every event.
- **`--cpu-profile`, `--mem-profile`, `--profile-port` and
  `--otel-stdout` are hidden from `--help`.** They still work on every
  command; they are documented under "Profiling" in
  `docs/operations/monitoring.md`.

- **`wal list` explains the segment PostgreSQL is writing** (#103). Only
  complete segments are committed, so the newest file in `pg_wal` is
  never listed — N files in `pg_wal` against N-1 in the repository is
  the steady state, not a lag. `wal list --help` and its text output
  now say so, and point at `archive_timeout` to bound how long a quiet
  database's WAL waits.

### Documentation

- `verify` no longer documents a `verify prepare-image` command that
  does not exist, and spells out the deployment argument. The security
  pages no longer claim defences the code does not have (a cgroup
  self-limit, `mlock`, a supervisor, panic capture).

### Security

- Built with Go 1.26.11, which fixes GO-2026-6859 in `net/http`. Every
  pin (`go.mod`, CI, `.deb`/`.rpm` builders) is 1.26.11.

### Dependencies

- `go.opentelemetry.io/otel` and `otel/sdk` 1.47.0 (`otel/trace` was
  already at 1.47.0).

### Testing

- Scenarios skip, instead of failing, when the host cannot run them:
  `requires: host_pg_matches_topology` (the `partial dump` sandbox needs
  a `pg_ctl` of the backup's major) and the step option
  `skip_unless: systemd`. The Arch testbed image's `postgres` account no
  longer carries an expired-account flag, which broke the soak's
  recovery after a `cgroup_squeeze` fault.

## [1.7.0] — 2026-11-09

### Security

- **Built with Go 1.26.10 and `golang.org/x/net` v0.62.0.** The previous
  toolchain (1.26.6) left 12 standard-library vulnerabilities reachable
  from our code: `net/http` and http2 (also in `x/net`), `crypto/tls`,
  `crypto/x509` (GO-2026-6809), `html/template`, `mime/multipart`. The
  release workflows were on Go 1.26.5, and the `.deb`/`.rpm` builder
  images installed Go 1.26.0 with `GOTOOLCHAIN=local`, so packages did
  not get the toolchain `go.mod` asked for; every pin is now 1.26.10.
  `golang.org/x/crypto` moves to v0.58.0.
- **`github.com/klauspost/compress` 1.20.2** (from 1.18.7): GO-2026-6865,
  a panic on two-block frames in the zstd/fse/huff0 path, was reachable
  from the zstd compression plugin. Found by the govulncheck gate on CI.

- **`wal` commands accepted a deployment name that escaped the `wal/`
  prefix.** The name was interpolated into storage keys unchecked, so
  `wal push ../audit <segment>` wrote a segment manifest into the audit
  tree (after which `audit verify-chain` reported the chain broken),
  `../chunks` wrote into the chunk store, and `../x` and `a/../../x`
  were two names for one namespace. Writes stayed inside the repository
  root. Every `wal` subcommand, the WAL sinks and the logical sink now
  refuse a name with a path separator or control character, or equal to
  `.` / `..`, with `usage.bad_deployment` (exit 2) before anything
  reaches storage — the rule `backup` and the HTTP API already applied.
  Names that are a single key component are unaffected.
- **Redacting a malformed connection string could panic.** `Redact`
  located the secret keyword in a lower-cased copy and cut the original
  at that offset; bytes that are not valid UTF-8 change length when
  lower-cased, so the offset could lie past the end.

### Fixed

- **A restore survives a lossier link, and says so when it does not.**
  A chunk body that breaks off mid-read is now fetched up to four more
  times (five attempts, as a streamed manifest already had) instead of
  two more. Judged per restore rather than per chunk, three attempts
  were thin: at one broken body in a hundred a chunk still failed once
  in a million reads, which a restore of a million chunks met more often
  than not; validation against a proxy cutting 5 % of chunk bodies
  failed 2 of 6 restores with three attempts and 0 of 6 with five. A
  restore that fails in materialisation is reported as `restore.failed`
  (the code the control-plane path already used) instead of `internal`.

- **`repo init` and every later write work on an S3-compatible store that
  rejects `If-None-Match: *`** (#98). Alibaba Cloud OSS answers a
  conditional `PutObject` with `400 NotImplemented` instead of honouring
  or ignoring the header, so nothing could be written. For an endpoint
  that is not vouched for with `?conditional_put=native` the plugin now
  takes that answer as the store's capability statement: it emulates
  `IfNotExists` with a read before the write (`HeadObject`, then an
  unconditional `PutObject` / `CompleteMultipartUpload` / `CopyObject`)
  and sends the header to that endpoint no more. The capability was
  already reported as `ConditionalPut=false` there, so the callers that
  need a single winner were on their read-back paths all along; the
  backup lease still has to be waived explicitly (`--allow-concurrent`
  or `allow_unenforceable_lease`), and its refusal now names those
  knobs instead of an internal field. A vouched endpoint that answers
  `NotImplemented` fails with a message naming the parameter to drop
  rather than being downgraded silently.

- **A base backup no longer aborts on a chunk that is already locked
  longer than it needs.** Adopting a deduplicated chunk extends its WORM
  lock to the backup's deadline; S3 Object Lock refuses that request when
  the existing lock runs later, which `wal stream` causes routinely (it
  locks shared chunks under its moving deadline plus headroom while a
  long base backup holds a fixed one). The refusal failed the whole
  backup, after hours. The CAS now reads the lock back
  (`storage.RetentionAware`, S3 `GetObjectRetention`) and adopts the
  chunk when the existing lock covers the deadline in an equal or
  stronger mode; otherwise it fails as before. The writer additionally
  needs `s3:GetObjectRetention`; when that read is denied the error now
  says so (#95, #96). The same refusal withheld manifests in `repo
  replicate` when a chunk at the destination was already held longer;
  it is accepted there too. Azure and GCS report existing locks as well
  (`Locked` policies and GCS retention are refused like S3's).

- **On Azure, re-locking a chunk in governance mode could shorten its
  lock.** Azure replaces an `Unlocked` immutability policy with whatever
  the next request asks for, earlier dates included, where S3 refuses.
  A base backup that reused a chunk `wal stream` held longer moved the
  chunk's deadline back to its own, before the WAL segment's. The
  existing policy is now read first and left alone when it already
  covers the requested deadline.

- **An explicit `keep_daily: 0` (or `keep_weekly`, `keep_monthly`,
  `keep_yearly`, `keep_fulls`) in a deployment's `retention` block was
  replaced by the default.** The scheduled rotate then kept 7 dailies
  (4 weeklies, 12 monthlies, 5 yearlies, 14 fulls) the config had
  switched off, while `rotate --keep-daily 0` did what it said. A count
  that is written is now used as written, 0 included, and a conf.d
  overlay can set one to 0; a count that is absent still takes the
  default or inherits the base value. **If a config carries a literal
  `0` only as a placeholder, remove the key before upgrading** — it now
  means "keep none in this bucket". Negative counts are refused.
- **Config-editing commands destroyed the comments in
  `pg_hardstorage.yaml`** (`deployment add`, sink / notify / schedule
  edits, `init` on an existing file) while the file's own header said
  hand edits were preserved. Edits are now merged into the existing
  document: comments, key order, quoting and indentation of everything
  the edit did not touch are kept, and the file keeps its permission
  bits instead of being reset to 0600.
- **`anomaly check -o json` shipped `"schema": ""`**; it now carries
  `pg_hardstorage.anomaly.v1`.
- **A damaged `HSREPO` was reported as an internal error** with a raw
  JSON parse message. It is now `verify.repo_marker_corrupt` (exit 9)
  on every command, with the repair in the suggestion.
- **Read commands on a host with an empty keyring always answered
  `notfound.signing_key`**, whatever was wrong with the repository.
  The repository is now opened first, so a wrong URL is
  `notfound.repo` and a damaged marker is `verify.repo_marker_corrupt`.
- **`repo check` and `repo audit` reported a repository holding only
  archived WAL as having no deployments.** Both now list every
  deployment with a backup or archived WAL, with a `wal_segments`
  count per deployment (and repository-wide in `repo check`).
- **`wal fetch` reported a corrupt chunk as `wal.fetch.chunk_missing`.**
  A chunk that is present but damaged is now `verify.checksum_mismatch`
  (exit 9) and one that cannot be read or decrypted is
  `wal.fetch.chunk_unreadable`; `chunk_missing` means the object is
  absent.
- **`splitbrain.*` codes were recovered from the error message with a
  regular expression**, so rewording the message would have silently
  turned them into `wal.push_failed`. The code is now a field of a
  typed error.
- **Operator-facing messages contained a stray `+`** ("carries the+
  WAL-gap metadata", "pre-dates the+ PGBackupManifest field", …).
- `spill.HashSet.Add` reported the all-zero key as already present once
  the set had spilled to disk.
- `TestSweep_CheckpointWindowCappedByFenceMaxWait` failed on fast hosts:
  it expected a time cap to force one checkpoint per delete slice
  without spending the time. The sweep was correct; the test now is.

- **Backups failed with "inactivity timeout" when the server's start
  checkpoint took longer than 90 s.** PostgreSQL sends nothing on the
  BASE_BACKUP connection until the checkpoint finishes, so many dirty
  buffers on a busy disk (seen: 103 s for an incremental backup) hit
  the 90 s stream watchdog. The wait for the start LSN now has its own
  30-minute window, and a timeout there names the start checkpoint;
  once data flows the 90 s window applies again.

- **`verify --full` failed on any backup with a non-default tablespace
  when run on the database host.** Its scratch restore put tablespaces
  at their recorded paths, so the restore refused with
  `preflight.tablespace_not_empty`; on another host it wrote them there
  and never removed them. The scratch restore, in the CLI and in agent
  verify jobs, now keeps PGDATA and every tablespace under its temp
  directory and mounts the tablespace directories into the sandbox.

- **Backup and `wal stream` throughput was capped near 20 GB/h on
  CPU-limited hosts (#90).** Upload concurrency was `min(GOMAXPROCS, 8)`,
  and since Go 1.25 GOMAXPROCS follows the cgroup CPU limit, so a pod
  limited to 500m–1 core kept two chunk uploads in flight while the CPU
  sat idle: roughly 100 chunks/s against a remote object store. A chunk
  write waits on the storage round trip, not on CPU, so both writers now
  default to 16 uploads in flight regardless of core count. The new
  `--upload-concurrency` flag on `backup` and `wal stream` (1..64) tunes
  it.
- **Backups uploaded small files one at a time (#90).** Each file
  waited for its last chunk before the next tar entry was read, so the
  thousands of one-chunk files in a typical PGDATA (small relations,
  FSM/VM forks) cost one full storage round trip each. The upload pool
  now spans file boundaries within a tablespace; manifest entries are
  still emitted in tar order. A backup that fails or is cancelled during
  the data transfer now waits for its in-flight uploads before closing
  the repository. Before, an upload that landed late could panic the
  process.
- **The primary terminated `wal stream`'s walsender under load (#90).**
  Status updates went out every 10 s, which is longer than CloudNativePG's
  default `wal_sender_timeout` of 5 s. PostgreSQL's own reply-requested
  keepalives sit behind unread WAL while the streamer is busy, so they
  did not help. The walsender was killed every few minutes, the stream
  fell behind, and `max_slot_wal_keep_size` could invalidate the slot.
  `wal stream` now reads `wal_sender_timeout` from the walsender and caps
  the status interval at a third of it (at least 100 ms).
- **The first backup into a fresh `file://` repository spent most of
  its time on directory fsyncs.** Every new chunk directory
  (`chunks/sha256/aa/bb`, up to 65,536 of them) was fsynced along with
  its parent as it was created. On ext4 those fsyncs serialise on the
  journal: a 47 GB backup ran at 66 MB/s, against 115 MB/s with the
  directories already in place. On
  Linux the end-of-backup barrier already calls `syncfs`, which persists
  new directory entries too, so deferred chunk writes now create their
  directories without a per-directory fsync. Other platforms keep the
  per-directory fsync.
- **`verify --full` took minutes on many-file backups (#90).** It restores
  into a throwaway directory before running `pg_verifybackup`, and that
  restore wrote one file at a time and fsynced each one. On a 68k-file
  backup it took 1,212 s; it now takes about 55 s. The scratch restore no
  longer fsyncs, since nobody starts a cluster from it. The agent's
  scheduled verify gets the same change.
- **Restores write files in parallel (#90).** `restore` used to write one
  file at a time, verifying and decompressing each file's chunks on a
  single core and paying one fsync latency per file. Files are now
  written on a pool of 16. Every file is still fsynced, and the resume
  checkpoint records a file only after it is on disk. A 68k-file restore
  went from 22 s to 10 s with fsync costs excluded; with fsync the
  overlap matters far more.

- **`restore` and `verify` read chunks one at a time (#97).** Against an
  object store that is one round trip per chunk: 25-36 chunks/s on
  azblob, 19-24 hours for a 2.5 TiB restore on a host whose CPU, disks
  and network were idle, and the same rate for `verify --sample`. Both
  now keep 16 chunk reads in flight (also within one file, so a restore
  does not slow down once fewer than 16 files remain), delivered in
  order; `partial restore` and `verify --existence-only` likewise. A new
  `--fetch-concurrency` flag (1..64) on `restore` and `verify` tunes it.
  The budget covers all files being written, and memory is one chunk
  per read in flight.

- **One dropped connection ended a restore (#97).** A restore streams the
  manifest for as long as it runs, and a reset on that connection
  (`manifest: parse: read tcp ...: connection reset by peer`, 69 minutes
  in) failed the run. Streamed manifest reads now re-open the object at
  the byte they had reached (a ranged request on S3, Azure and GCS) and
  give up only after five attempts in a row without progress. A chunk
  whose body breaks off mid-read is fetched again, up to four times.

- **sftp and scp repositories kept empty directories after `repo gc`
  (#89).** Only the fs backend pruned the chunk and manifest directories
  a sweep had emptied; on sftp and scp a writer failed when its
  directory vanished between its `mkdir` and its write, so pruning was
  left out. Both writers now re-create a directory that a concurrent
  prune removed (sftp retries the walk, the staging-file create and the
  rename; scp runs `mkdir` and the write as one remote command in a
  bounded loop, which also saves one SSH session per object), and both
  backends prune like fs: empty directories only, deepest first, never
  the repository root. The first `repo gc --apply` after upgrading
  removes what earlier sweeps left. scp additionally needs `rmdir` on
  the remote host.

- **`audit export-bundle` held its whole window in memory (#87):** the
  events, their NDJSON form and the canonical signing input, about twice
  the window's size on the heap. Events now go through an external
  sorter into one temp file that is memory-mapped for the Ed25519
  signature and then streamed into the archive; heap use no longer grows
  with the window (30,000 events: 36 MiB before, 2 MiB now). The bundle
  format is unchanged, byte for byte: 1.6.0 verifies bundles written by
  this release and the other way round. The export needs temp space of
  about twice the uncompressed events under `$TMPDIR`; on Windows the
  signing input is still held in RAM. `audit verify-bundle` still reads
  a bundle into memory and refuses an `events.ndjson` over 1 GiB.

- **`scp://` repositories failed under the new upload and read
  concurrency.** Every remote command is an SSH session, and a stock
  sshd allows 10 per connection (`MaxSessions`). With 16 chunk uploads
  or reads in flight the server refused channels (`ssh: rejected:
  connect failed ("open failed")`), and a refusal that outlasted the
  0.3 s retry failed the backup or restore. The backend now keeps at
  most 8 sessions open and queues the rest, and retries a refused open
  for about four seconds. Found by the release validation
  (`TestFaultSoak/scp`); `sftp://` is not affected, it uses one channel.

- **A `file://` writer could fail with "no such file or directory" while
  `repo gc` pruned empty directories on a busy disk.** A writer whose
  directory was pruned re-created it durably (an fsync per new
  component) before creating its file. While those fsyncs ran the
  directory was still empty, and a prune still walking the tree could
  remove it again, a hundred times in a row. The directory is now
  re-created without syncing, the file or link is created at once, which
  pins the directory, and the new directory entries are synced after
  that. Found by the release validation at IO pressure above 50%; the
  window existed since 1.6.0.

### Changed

- **Windows: directory fsync is a no-op.** Every durable write in the
  file-system plugin and in `fsutil` fsyncs the file, then its parent
  directory. On Windows the directory step failed with "Access is denied"
  (`FlushFileBuffers` refuses a read-only directory handle), which made
  every repository write on Windows fail. NTFS journals directory
  metadata itself; the file-level fsync is unchanged.
- **Windows: `file://` repositories accept drive paths** — `C:\repo`,
  `file://C:\repo` and `file:///C:/repo` all open the same root. The URL
  parser used to read the drive letter as a host and the colon as a port
  and reject the path.
- **The evaluation stack and the test fixtures run their S3 endpoint on
  `pgsty/silo`**, Pigsty's maintained fork of the MinIO server. MinIO,
  Inc. archived the upstream project and withdrew the `minio/minio` and
  `minio/mc` images from Docker Hub and quay.io, so a fresh
  `docker compose up` failed at the image pull. The S3 API, the
  `MINIO_*` variables, the `/minio/health/*` routes and the `/data`
  layout are unchanged; the bucket bootstrap uses the `mc` the Silo
  image bundles. The eval stack no longer publishes a web console on
  port 9001 (the fork, like late MinIO, ships none).
- **S3 multipart uploads send up to 4 parts in parallel** instead of one
  at a time, bounded by 256 MiB of part buffers (previously one 64 MiB
  buffer). Objects over 64 MiB — the manifests of very large clusters —
  were bound by parts × round trip.
- `repo bundle import` takes its destination as `--repo`, mirroring
  `repo bundle export --repo … --out …`. `--to` is still accepted.
- `recovery drill --help` now says what `--format` does: it selects the
  layout of the text report, never JSON (`-o json` does).
- The CLI reference states the `--apply` / `--dry-run` rule, and a test
  enforces that no command carries both.
- The storage contract suites (S3, GCS, Azure, SFTP) are skipped under
  `go test -short`, bound every emulator start to 3 minutes, and stop
  waiting once a sink has failed to start twice in a row.
  `PG_HARDSTORAGE_DEMAND_DOCKER=1` still forces them.
- The audit-bundle size-limit tests run against scaled-down limits
  instead of building a 4 GiB archive: 21 s became milliseconds, and
  `go test -race ./internal/audit/` no longer runs into its deadline.
- Removed unused code found by `staticcheck` / `unused` (about 40
  functions, fields and dead assignments).
- **The Homebrew cask no longer uses the deprecated `postflight`
  block (#91).** The quarantine-attribute removal on macOS is declared
  through goreleaser's `install_steps` (2.19 or later) and lands in the
  cask as `postflight_steps`.

## [1.6.0] — 2026-10-27

### Fixed

- **CLI hardening merged from the July quality pass.** `restore` now
  validates `--verify` / `--verify-restore` before any dispatch and the
  agent's restore executor validates and honours a `verify_restore` job
  arg; capacity preflight, `rotate` (negative GFS counts), `repair scrub`
  (negative `--limit`), `threshold` and several rare numeric flags are
  range-checked up front; `integrity run --skip-sign` is genuinely
  read-only (no read-only-repo bypass, no audit append);
  `ManifestStore.UndeleteForce` validates its deployment/backup-id
  reference like every other entry point. The July pass's repository-wide
  mutation lock, its single-record encryption domain, its plaintext-writer
  refusal and its control-plane flag filter (HEAD's per-verb refusal list is richer) were
  NOT adopted: the gc commit fence, per-KEK shared-DEK slots and
  read-side posture mitigation already cover those hazards without making
  every backup and WAL commit fail while a gc runs.
- **Memory on the 100 TB paths is bounded by spill budgets, not database
  size.** A pass over every command that held a per-chunk, per-file or
  per-segment list in memory (backup, restore, PITR, retention, verify,
  `repo gc`, `repair chunks --orphans`, `repo wipe`, `repo replicate`,
  `repo check`, `integrity`, `wal prune`, `partial`) replaced the lists
  with streams, 1-bit-per-segment bitmaps, counters with bounded samples,
  or disk-spilling sets (see [Very large
  databases](how-to/operating/very-large-databases.md)). Commands
  that only need a manifest's header (`list`, `status`, `capacity`,
  `cost`, `forecast`, `slo`, `doctor`, `fleet search`, `recovery`
  windows, `timetravel`, `restore --to`, retention, ...) no longer parse
  its file entries. User-visible consequences:
  - Failure and mismatch lists in `verify`, `integrity`, `repo check`,
    `repo scrub` and `repair scrub` are capped (scrub: the first 1000
    hashes, `mismatches_truncated`); the counts stay exact.
  - `integrity` samples chunks with an O(1)-memory streaming selection,
    so the same `--seed` now picks different chunks than before.
  - `wal list` and `wal audit` keep 16 bytes per segment and gain
    `--limit` (default 100000) with `segment_count` and
    `segments_truncated` in the result; the audit-log head fallback and
    `audit search` are bounded.
  - Spill sets check free space before flushing or merging and fail with
    "not enough free space ... set TMPDIR" instead of ENOSPC mid-run, and
    warn once when the spill directory is on tmpfs/ramfs.
  - Repository objects read whole by design (approvals, JIT grants,
    SCIM/ACL/threshold/insider records, drill history, integrity run
    records, Patroni and ticketing responses, the doctor head pointer)
    are capped at `storage.MaxRecordBytes` (64 MiB); a PostgreSQL server
    message body is capped at 256 MiB; `scp` and docker verify output is
    capped.
- **`restore` resume no longer holds the completed-file list in memory.**
  Completed files are appended to `.pg_hardstorage_restore_done.log` in
  the target directory (next to `.pg_hardstorage_restore_state.json`,
  which now records only the committed log length) and consulted through
  a spill set. A checkpoint written by an earlier version, with an inline
  `completed_files` list, is still read and migrated. Re-running the same
  command resumes; a torn log tail from a crash is ignored.
  `partial` restore materialises matching files in one streaming pass.
- **`repo gc --apply` re-lists manifests once per sweep window, not once
  per 4096 deletions.** One fence checkpoint (run-record bump, pin read,
  lease check, rescan of newly committed manifests) now covers
  consecutive delete slices for up to a fifth of `GCFenceMaxWait`
  (adaptive), so a repository with hundreds of millions of orphans is no
  longer dominated by rescans. The exclusion invariants are unchanged:
  writers still wait for the in-flight checkpoint. Sidecar replica
  manifests of huge manifests are streamed, and a failed one is counted
  instead of silently skipped. The orphan list in the result is a sample.

- **Backups of very large databases no longer hit the 1 GiB manifest
  ceiling.** A manifest is ~115 bytes per chunk, so a 200 TB database
  (about 3.3 billion chunks at the default 64 KiB average) is a ~380 GB
  document; every reader capped manifests at 1 GiB and loaded them whole,
  which stopped working near 0.6 TB. No on-disk format change: the same
  manifests are written and read, and existing repositories are untouched.
  - Backups spool file entries to disk as the tar stream is chunked and
    sign a memory-mapped canonical copy (`CommitSpooled`, byte-identical
    to `Commit`). Restore, `restore --preview`, `verify`, `list`, `show`,
    `integrity`, `repo check`/`scrub`/`repair`, `partial`, `backup
    compare`, `backup graph`, `capacity`, `cost`, `forecast`, `anomaly`
    and `recovery` walk manifests as streams (`ReadAuto`/`ListAuto`); a
    manifest under 64 MiB still takes the old single-read path.
  - `repo gc` marks references with a disk-spilling exact set and streams
    the manifests; `repo replicate` and `replicate verify` stream large
    manifests and copy them as streams.
  - Dedup hints are a Bloom filter, the encryption-key reuse probe reads
    only the manifest head (it used to fail past 1 GiB, silently turning
    off dedup for encrypted repositories), and the adopted-chunk set that
    the commit gate and the GC fence walk is no longer a map.
  - The S3 plugin uploads objects over 64 MiB as multipart (a single PUT
    is capped at 5 GiB), keeping `If-None-Match` on completion.
  - Memory is bounded by the spill budgets (`spill.DefaultMemEntries`),
    not by database size: a 6M-reference (1.4 GB) manifest is committed,
    verified and walked at a 52 MiB heap peak.
- **No command refuses a multi-GB manifest any more (#81).** 1.5.0 failed
  on a 4.2 GB manifest ("object exceeds the 1073741824-byte read limit")
  in `list`, `status`, `show`, `verify`, `repo check`, `restore`, `backup
  delete`, `doctor` and `repair manifest`. The streaming readers of the
  earlier entries cover those; this closes what was left, and an
  end-to-end test now runs every manifest-reading command against a
  manifest far above shrunken read caps. An existing oversized manifest
  is read as it is; no backup has to be re-taken.
  - `repair manifest` and `repair attestation` verify, copy and re-sign
    manifests as streams (a re-signed copy is staged in `$TMPDIR`)
    instead of reading them whole with no cap.
  - `repo bundle export` / `import` no longer refuse a manifest or its
    replica over 1 GiB (the replica was also held in memory).
  - `kms shred`'s affected-backup scan no longer skips an oversized
    replica manifest, which understated what the shred destroys.
  - A manifest whose primary object is gone is now streamed from the
    replica when the replica is large (it hit the held-read cap).
  - `backup.MaxManifestBytes` and `storage.MaxMetadataBytes` are
    variables instead of constants, so tests can shrink them; their
    defaults (1 GiB) only bound objects that are read whole by design.
- **`schedule` no longer presents an unapplied schedule as running
  (#80).** The agent builds its task list at start; after editing
  `pg_hardstorage.yaml` (or `schedule <deployment> <expr>`) it keeps the
  old schedule until restarted, but `schedule` showed only the new one.
  The agent now records the schedules it loaded in
  `<state dir>/agent-loaded-schedule.json`; while it runs, `schedule`
  marks every differing slot `NOT RUNNING YET: agent still runs ...`
  (JSON: `pending_restart`, `agent_running`, `agent.restart_required`) and
  says a restart is needed. A record from a crashed agent is ignored.
- **Spill-set hardening found by the pre-release review.**
  - A spill file truncated or unreadable behind the set's back used to
    answer "absent" for the members it held; `Has` now answers "present"
    and records the error, so a GC keeps the chunk (fail closed).
  - After a failed flush (spill volume full) every `Add` re-sorted the
    whole heap buffer and retried, so a backup crawled instead of
    failing. Flushes now back off as the buffer doubles, and adopting a
    chunk into a broken spilled adoption set fails that chunk — and the
    backup — immediately.
  - The manifest spool reports a spill I/O error as such (not as a
    "duplicate file path") and refuses to commit when its path set or
    unique-chunk counters lost data; the adoption gate refuses to pass
    when its walk stopped early; `repo gc`'s reference set closes
    explicitly.
  - `show` reports a corrupt manifest as `verify.manifest_signature`
    instead of `internal`.

- **`repo bundle export --include-wal` always refused** (#77). No backup
  records `wal_required`, so the export had nothing to pull. It now
  derives the segments each backup needs from its start and stop LSN,
  fails if one is not archived, and carries each segment's chunks (the
  bundle previously held only the segment manifests).
- **`repo replicate` could not use different credentials for two `s3://`
  URLs** (#76). `s3://` URLs accept `profile=NAME` and
  `credentials_env=PREFIX` to authenticate one URL on its own.
- **The sftp subsystem handshake had no deadline** (#73). A peer that
  authenticated but never answered the SFTP version exchange hung the
  first `Open` and every reconnect. It is now bounded like the other
  data-plane reads.
- **sftp/scp data-plane reads had no deadline** (#72). A wedged read on
  a live connection hung forever; it now fails after 60 s of no progress
  and the next operation reconnects. This is the likely cause of the
  stalled `restore_command` in #71.

- **Security hardening pass (v1.6 validation).** A manifest copied over
  another backup's key (rollback/replay) is refused: its deployment and
  backup id must match the key. Credentials in repo URLs (`user:pw@`,
  `?sig=`, `?token=`, `?secret_key=`) are scrubbed from errors, suggestions
  and events. The restore boot test and the partial-restore sandbox start
  with `archive_mode=off`, so a verified restore can no longer push a
  timeline-2 history file and WAL into the production archive. Keyword-form
  DSN passwords are masked; `kms rotate`/`kms verify` key files and the
  approver private key must be owner-only regular files (KEKs 32 bytes,
  non-zero); `wal fetch` checks the segment manifest's timeline, name and
  deployment; restore masks setuid/setgid/sticky bits.
- **`repo gc` leaves a clean repo:** the fs backend prunes the empty
  `chunks/` and `manifests/` directories gc leaves behind; the pin set
  honours the configured spill directory; spill and orphan-log leftovers of
  a killed gc older than 7 days are reaped on `--apply`.
- **Leaks:** a backup cancelled during the lease settle window no longer
  holds its lease for the full TTL (it blocked every later backup with
  `conflict.backup_in_progress`); the scheduler no longer relaunches a
  task whose abandoned run is still alive (a wedged task now stays
  skipped until it returns); the zstd compressor caps encoder state at 8
  (it grew with core count); a failed spill flush removes its run file.
- **Memory on huge manifests:** `backup compare` and `audit
  verify-chain`/`summary`/`search` stream through disk-backed sorted runs
  instead of in-memory maps; `spill.DefaultMemEntries` is 1M (was 4M);
  `wal list`/`wal audit` cap gap rows at 100,000 (`gaps_truncated`, counts
  stay exact); the PostgreSQL `backup_manifest` ceiling is 1 GiB (was
  256 MiB) and is held once; the s3events and webhook logical sinks also
  flush at `BatchBytes` (default 16 MiB).

### Added

- **`restore --tablespace-mapping-all <dir>`, `recovery drill
  --tablespace-mapping-all <dir>` and `drill.tablespace_mapping_all` (#79)**
  restore every non-default tablespace to `<dir>/<tablespace-oid>`
  (pgBackRest's `--tablespace-map-all`), including tablespaces added after
  the command or schedule was written. Explicit `--tablespace-mapping` /
  `drill.tablespace_mapping` entries win for the tablespaces they name.
  The scheduled drill applies it, so a deployment with several
  tablespaces needs one line instead of one per tablespace.
- **`deployments[].backup.chunk_size` and `backup.timeout`** give the
  agent's scheduled backups what `backup --chunk-size` gives the CLI, and
  a way to raise the per-run ceiling (twice the schedule interval,
  clamped to 1 h..48 h, unless set; `every: 6h` gave 12 h, which a
  multi-TB full backup can exceed).
- **`backup --chunk-size`** sets the average chunk size (16 KiB–16 MiB,
  default 64 KiB). A 1 MiB average cuts a 200 TB database from ~3.3
  billion chunks to ~210 million. Boundaries change with the size, so
  keep one value per deployment.
- `backup.TakeOptions.SpoolDir`: where the manifest spool lives (needs
  free space of about the manifest size, twice while signing).

- **`backup:` block per deployment** (#75): `include_wal`, `fast` and
  `encrypt` set the options of the agent's scheduled backups.

### Changed

- **Test fixtures:** the sftp and ssh-exec sink containers run with `RLIMIT_NOFILE` capped; an unbounded limit made sshd sessions spin and stalled the SFTP handshake on some Docker hosts.

### Known limits

- Signing and verifying need the whole canonical manifest as one buffer
  (Ed25519 is not streamable); it is memory-mapped, so it costs disk and
  page cache, not heap — and a platform without `mmap` (Windows) must
  hold it in RAM.
- Every verified read of a huge manifest is a full pass over it (hours at
  200 TB); there is no per-file index.
- WAL segment manifests are unsigned: an attacker with write access to
  the repo can forge a hash-valid WAL chain that PITR would replay.
  Signing the chain needs a format change (planned for v1.7).
- A PITR-restored cluster keeps `archive_mode` as configured; decide
  whether it may archive into the production repo before starting it.
- The PostgreSQL `backup_manifest` is embedded in the backup manifest
  header, so a gigabyte-scale one costs gigabytes of memory; `audit
  export-bundle` holds its window in memory.
- sftp and scp repos keep empty directories after gc.

## [1.5.1] — 2026-10-05

A patch release. It fixes a streamer holding a Patroni demote over slow
links (#69), alerts that did not name their deployment (#70), and the
Homebrew cask publishing that failed for 1.5.0. Nothing on disk or on
the wire changes; 1.5.0 repositories are used as-is.

### Fixed

- **`wal stream` could hold a Patroni demote indefinitely when the
  streamer was not on the same host as PostgreSQL** (#69). While a
  primary shuts down, its walsender trades keepalives with the streamer
  until the streamer confirms a flush it cannot give (the shutdown
  checkpoint lands in a partial segment). The issue #34 detector ends
  the stream on that spin, but it required 200 keepalives within a
  one-shot 2 s window. The spin runs at one keepalive per network round
  trip, so across subnets it never reached the threshold, and the window
  never reset. The streamer answered forever, and the demoting node
  stayed in "demote in progress" until the streamer was restarted. The
  window now slides (100 keepalives per 10 s), which detects round trips
  up to ~100 ms. A healthy primary pings seconds apart and stays far
  below.
- **Alerts from `wal stream` and the agent's scheduled tasks named no
  deployment** (#70). An email reading only `wal.stream/reconnecting`
  gave no clue which deployment it was about. Every `wal stream` event
  now carries its deployment, and `agent` `task.started`/`task.finished`
  carry the task's deployment. Sinks already render it.
- **The Homebrew cask is published through a pull request.** The
  `homebrew-tap` repository's `main` requires a reviewed PR, so
  goreleaser's direct push was rejected (409). The v1.5.0 release run
  failed after every asset had uploaded, and Homebrew stayed on 1.4.2
  until the cask went in by hand. goreleaser now pushes the cask to a
  `pg_hardstorage-<version>` branch and opens a PR. The release workflow's
  Homebrew smoke test reports an open tap PR as a warning, with the
  command to run once it is merged, instead of failing.
  `HOMEBREW_TAP_TOKEN` needs `pull_requests:write` in addition to
  `contents:write`.

- **Two timeline conversions could wrap on out-of-range input.** A
  parsed `uint32` timeline was narrowed to a signed 32-bit value without
  a bound in `fleet search timeline:` and when starting replication.
  No real cluster has 2^31 timelines; both now refuse such a value
  instead of wrapping it (flagged by CodeQL).

## [1.5.0] — 2026-09-30

### Added

- **Sink config keys are declared and checked.** Every sink plugin
  declares the config keys it reads; start-up warns
  (`sink.unknown_config_keys`) about keys a plugin ignores, instead of
  silently dropping a misspelt setting. Documentation examples are held
  to the declared keys by a test.
- **`repo gc` reaps staging files left by crashed writers**
  (`.deferred-`/`.excl-`/`.hstmp-`, invisible to List) once they are
  older than 24h (`staging_reaped` in the result).
- **Storage: `StagingReapAware`** optional interface (fs, sftp, scp).
- **`--retention-interval`, `--max-backup-gap`,
  `--retention-max-deferrals`** for the soak harness (`run_testing.sh`,
  `pg_hardstorage_testkit validate`), and `--keep-repo`: a passing soak
  now removes its repository.
- **Scenario `cli_run` steps take `stop_after:`**, which sends SIGTERM
  after the given duration. Long-running verbs (`logical stream`)
  normally end when an operator stops them, and this lets a step end them
  the same way. A step that hits its `timeout:` now fails with "timed out
  after …" instead of "exit -1". The logical-replication scenarios use
  this: they had relied on the inactivity watchdog to end a drained
  stream, and a quiet stream now asks for keepalives, so the watchdog no
  longer fires.
- **A systemd unit for the WAL streamer** (#56, reported by @marsqd).
  `deploy/systemd/pg_hardstorage-wal-stream@.service` runs
  `pg_hardstorage wal stream %i` — templated on the deployment, since
  that is a positional argument — and is packaged by all four recipes
  (goreleaser/nfpm, debian, Arch, RPM).

### Fixed

- **Full-code review (2026-09-24).** A read-only review of the whole Go
  code base found ~205 defects; all are fixed below, each with a
  regression test that fails without the fix. The most serious:

  **Restore / PITR / WAL**
  - compat shims: `wal-g wal-fetch` and `pgbackrest archive-get` exited 1
    ("segment not in archive") on *any* failure — an S3 outage or a
    missing env made PostgreSQL end recovery and promote early. They now
    exit 126 unless the segment is genuinely absent.
  - compat shims: pgbackrest/barman/wal-g/barman-cloud restores stopped
    at the backup point (`recovery_target='immediate'`) where the
    upstream tools replay all archived WAL; they now pass `--to-latest`.
    `pgbackrest --type=standby` builds a standby; unsupported types are
    refused; target times without a UTC offset are refused.
  - `kms rotate` rewraps WAL segment manifests (and soft-deleted
    backups); it used to leave all pre-rotation WAL undecryptable.
  - Incremental-chain restore of a cluster with tablespaces misplaced the
    tablespace data and created no `pg_tblspc` links, yet reported
    success.
  - Recovery settings appended to `postgresql.auto.conf` were never
    removed, so a restored-then-promoted cluster poisoned later restores
    ("multiple recovery targets"; `--to-latest` stopping at the old
    consistency point).
  - `restore --preview --control-plane` ran a real remote restore.
  - `wal fetch` turned a transient timeline-store read error into "not
    found", so recovery could silently stay on the pre-failover
    timeline.
  - `wal stream` skipped its system-identifier guard and assumed a 16 MiB
    segment size when PostgreSQL was unreachable at start-up; both are
    now checked on every reconnect. After a failover it resumes from the
    new timeline's fork segment, and gap detection is timeline-aware.
  - An LSN recovery target past the end of the archived WAL is refused up
    front (`restore.target_unreachable`); PostgreSQL would have replayed
    to the archive's end and refused to start. `timetravel create` built
    such sessions. Found by a scenario once it ran against a real backup.
  - The boot test ran before `pg_verifybackup` in the restored target, so
    `--verify` failed every booted restore; it now runs first and leaves
    the target untouched.
  - `restore` / `partial` / recovery drills: chain restore with a trailing
    slash in `--target`, resume with tablespaces, drills of backups with
    tablespaces, fake PITR-window holes at the frontier, cloud-KMS
    deployments reported NOT READY, `estimated_rto_ms` in nanoseconds,
    exclusive timetravel targets.

  **Repository / GC / storage**
  - GCS treated any error text containing "412" as "already exists", so a
    backup could reference a chunk that was never stored.
  - `repo gc --apply` now excludes concurrent writers: it publishes a run
    record, settles, and checks writer pins, backup leases and new
    manifests before every delete batch. Backups, `wal stream`/`wal push`,
    logical streams, replicate and bundle import fence their commits over
    deduplicated chunks. `repo gc` is also much faster (one List per
    prefix, no per-orphan Stat, no per-delete directory fsync: 11.3 s →
    1.6 s on a 20k-orphan fs repository) and no longer aborts when a
    manifest is deleted mid-walk.
  - The CAS no longer trusts an in-memory "seen" entry for a chunk gc may
    have deleted (long-lived `wal stream`); on WORM repositories adopting
    an existing chunk extends its retention lock.
  - S3 without conditional put (custom endpoints) committed WAL/timeline
    manifests without their WORM lock; SFTP overwrites deleted the
    destination first; SFTP/SCP never fsynced; SCP had no reconnect;
    409 ConditionalRequestConflict was not retried.
  - `repo scrub`/`repair scrub`: encrypted WAL was reported as bit rot;
    unverifiable manifests and a missing KEK were hidden behind "no
    integrity failures".
  - `repo replicate` refreshes manifests rewritten at the source, and its
    exit code and summary count every failure; `replicate verify` checks
    WAL chunks.
  - Azure Key Vault: DEKs wrapped before a key rotation could not be
    unwrapped. PKCS#11 providers in one process logged each other out.
    KMS errors are classified (unreachable / access denied / wrong key)
    instead of all reporting `kek_mismatch`.

  **Backup**
  - `--stall-timeout` killed healthy backups that streamed longer than
    the timeout; stream data now counts as progress.
  - A failed stale-lease break left the lease wedged, silently stopping
    every later backup.
  - BASE_BACKUP timed out while `pg_backup_stop` waited for WAL archiving.
  - The manifest duplicate-key guard could be bypassed with keys that
    Go's JSON decoder folds (`ſ` → `s`).
  - `wal stream` preflight refused to restart when the slot table was full
    only because of its own slot, and refused superusers without
    REPLICATION.

  **Output, config, CLI**
  - `-o json` (the default when stdout is not a terminal) printed several
    JSON documents from many commands; stdout now carries exactly one,
    events go to stderr (a test walks the whole command tree).
  - `-c <file>` pointing at a missing file loaded an empty config.
    Config-editing commands wrote conf.d drop-ins and `PG_HARDSTORAGE_CONFIG`
    content into the main file.
  - DSN passwords leaked through `deployment list` (`password = x`),
    `init`'s JSON result, psql's argv (`redact`, `db install-extension`),
    `compat translate` and PKCS#11 KEKRef errors.
  - Read-only verbs (`list`, `doctor`, `restore`, `repair`, …) created a
    signing keypair when the keyring was empty; only `init`, `backup` and
    scheduled backups do now (`notfound.signing_key`).
  - `repo check` names the manifests that fail verification.
  - Many smaller exit-code, error-code and help-text corrections.

  **LLM helper, sinks, governance, soak harness**
  - Model-supplied tool arguments could smuggle global flags into the
    child process (`--cpu-profile=<file>` truncated arbitrary files);
    arguments are validated and passed after `--`, and `execute_command`
    checks commands against the real command tree.
  - Privacy modes now redact the system prompt, JSON-shaped secrets and
    MCP tool results.
  - The email sink could hang forever on a stalled relay; the CEF sink
    kept writing to a rotated file; Jira dedup matched fuzzily.
  - Soak harness: a permanently dead cell, a no-op fault or a mistyped
    `--faults` path could all yield a PASS; scenario steps silently
    dropped unknown keys; doctest checked only a block's last command.
- **`--cpu-profile`, `--mem-profile` and `--profile-port` were silently
  ignored after a subcommand flag.** They are read before the subcommand
  resolves, by a parse that stopped at the first flag it did not know —
  so `repo gc --repo X --cpu-profile p.pprof` profiled nothing while
  `--cpu-profile p.pprof repo gc --repo X` worked. They now work in any
  position.
- **`backup --include-wal` failed on a busy database.** `BASE_BACKUP`
  sends the WAL written during the backup at the end, and nothing pinned
  it meanwhile, so under sustained writes it was recycled first
  (`backup.wal_recycled`). With the soak's write load finally kept alive,
  that was 4 of 16 heavy-profile backups; in an A/B at ~5,000 tps with
  minimal WAL retention the old binary failed 2/2 and the new one
  succeeded 2/2, restoring to a consistent, promoted cluster with every
  row. Each `--include-wal` backup now creates a TEMPORARY physical
  replication slot with RESERVE_WAL on its own connection — as
  `pg_basebackup -X stream` does — which the server drops when the
  session ends. If no slot is available the backup proceeds as before
  and warns (`backup.wal_slot_unavailable`).

- **Four documented `pg_hardstorage.yaml` sections did not exist, and
  pasting any of them broke the whole configuration.** The monitoring
  guide's `observability:` block (tracing), the scaling guide's and
  `server --help`'s `server:` block, the plugin protocol's `plugins:`
  block (RPC timeout), and the LLM safety page's `approvals:` block
  (n-of-m thresholds). The config file is decoded strictly, so each made
  every command fail with "field … not found". Each page now documents
  the real mechanism: `--otel-endpoint` / `--otel-stdout`,
  `server --max-concurrent-jobs`, a fixed 30 s plugin RPC timeout, and
  `approval request --threshold`. Three documented environment variables
  were also read by nothing: `PG_HARDSTORAGE_REPO` (a backup "sent to the
  emergency repo" this way went to the configured one),
  `PG_HARDSTORAGE_OTLP_ENDPOINT` / `_INSECURE`, and
  `PG_HARDSTORAGE_KEYRING_PASSPHRASE`. Removed. New tests fail the build
  on either kind of drift.

- **A backup whose WAL existed nowhere was reported as a success, and
  restoring it hung forever.** Without `--include-wal`, a base backup is
  restorable only once the WAL written during it is archived. With no
  archiving running — exactly the first-backup tutorial's setup —
  `backup` said `✓ Backup committed`, and `restore` produced a data
  directory whose recovery waited forever for the next segment (the
  tutorial's own doctest block was skipped with a note saying so).
  `backup` now flags such a backup: a `not_yet_restorable` warning, a
  `⚠ Not restorable yet` line, and `self_contained` / `wal_archived` /
  `restore_needs` in the JSON result. `restore` refuses it up front with
  **`preflight.backup_wal_missing` (exit 4)** instead of hanging;
  `--skip-gap-check` overrides. Both fire only when the backup embeds no
  WAL **and** the repository holds none on its timeline, so a deployment
  with working archiving never sees them. The tutorial now uses
  `--include-wal`, and its restore block runs in CI again.

- **`repo replicate` reported "replication clean" for a DR replica that
  could not restore.** WAL is replicated only with `--include-wal`; by
  default a replica of a WAL-archiving source holds backups that cannot
  become consistent there. The run now warns
  (`replicate.wal_not_replicated`, `wal_not_replicated: true`, and a
  `⚠ WAL not replicated` line), and restoring from such a replica is
  refused rather than hanging.

- **Usage errors ignored `-o json`.** An unknown flag or a wrong number
  of arguments — the commonest failures there are — printed a plain text
  line even when JSON output was requested, contradicting the promise
  that every error is structured. Parsing fails before the output
  dispatcher is installed, and a code comment claimed JSON consumers
  were covered anyway. The fallback now honours `-o`/`--output` (even
  when it appears after the bad flag) and `PG_HARDSTORAGE_OUTPUT`,
  emitting the normal envelope with its `usage.*` code. Text output is
  unchanged.

- **A split-brain was never reported with its documented code.** The
  error-code reference tells automation to route on `splitbrain.*` — the
  signal that two clusters are archiving into one lineage. `wal push`
  wrapped every such refusal as `wal.push_failed` and `wal stream`
  stopped with `wal.stream_permanent`; `splitbrain.content_mismatch`
  appeared only inside the message text, so no rule keyed on the code
  could match the most dangerous condition the archive detects. Both
  now emit the documented `splitbrain.<leaf>` code (exit 1, unchanged),
  and `wal push` points at runbook R7.

- **The RPM could not be built.** The #56 change placed the new WAL-stream
  unit's `%files` path inside `%install`, which rpmbuild runs as a shell
  script, and never listed the installed unit in `%files`. A packaging
  test that only checked the filename appeared somewhere in the spec
  passed; it now checks both sections.

- **The LLM helper's command validator rejected valid commands, then
  talked the model into invalid ones.** Every suggested command is
  checked against the live CLI and, on a warning, the model is asked to
  fix it. The validator knew only declared flag names, so it rejected
  `deployment add --pg-connection` (an accepted spelling of
  `--connection`); and it demanded `--repo` / `--pg-connection` on
  `backup db1`, which the CLI fills from the named deployment's config
  (#12). The retry prompt then told the model a correct command was
  wrong, and it "fixed" `--pg-connection` into `--conn` or `--pg-conn` —
  flags that really do not exist. A 64-question eval traced a large
  share of invented flags to this loop. Operators also saw warnings on
  the documented form. The validator now applies each command's own
  flag normalization and treats config-back-filled flags as supplied
  when the command's first argument is a deployment (as the runtime
  hook requires — `approval approve <request-id>` still needs
  `--repo`); a test pins that exemption to exactly the flags the hook
  fills.

- **A PostgreSQL connection failure was coded `storage.unreachable`.**
  Exit 8 is correct (transient; retry), but the code is what alert
  routing keys on, and it named the wrong system: "the database is in
  crash recovery" reached whoever owns the storage backend. `doctor`
  already called the same condition `pg.unreachable`, so one outage had
  two names. It is now `pg.unreachable` everywhere; a Patroni REST
  endpoint that is down is likewise `patroni.unreachable` rather than
  `storage.unreachable`. **Upgrade note:** automation matching the
  string `storage.unreachable` to detect a down database must match
  `pg.unreachable`; exit codes are unchanged.

- **"Requested WAL segment has already been removed" during a backup
  was reported as `internal`.** It is the most predictable failure a
  backup of a busy database has, with a two-line remedy, and it
  surfaced the first time the soak ran backups under sustained write
  load. PostgreSQL raises it without an errcode (XX000), so it landed in
  the "we don't know what this is" bucket. Now `backup.wal_recycled`,
  saying it is a sizing condition, not damage, that retry is safe, and
  how to prevent it (raise `wal_keep_size`; a running `wal stream`
  does not help, since its slot holds only WAL the streamer has not yet
  consumed).

- **Manual `rotate` ignored the deployment's `retention:` block and
  applied the built-in GFS defaults** (#66 follow-up, reported by
  @marsqd). A deployment declaring `policy: count, keep_fulls: 2` got a
  plan headed `Policy: gfs` that kept 7 of 8 backups. The agent's
  scheduled rotate always read the block; the manual command never did,
  though it back-filled `--repo` from the same deployment since #12 and
  so looked config-aware. One deployment, two retention policies,
  depending on who ran it.

  This mattered more after the #66 doc fix, which tells operators
  without the agent to cron `backup && rotate --apply` — a command that
  would have applied GFS, not the declared policy, and for a deployment
  configured to keep *more* than GFS, soft-deleted backups its own
  policy protects.

  Policy now resolves per deployment: any `--policy`/`--keep-*` flag
  defines the whole policy; otherwise the deployment's block, through
  the same builder the scheduled task uses; otherwise the GFS defaults.
  Each plan line says which (`from flags` / `from pg_hardstorage.yaml` /
  `from built-in default`), and a retention block that does not parse
  refuses rather than falling back — as does a `pg_hardstorage.yaml`
  that exists but will not load, unless explicit flags are given.
  **Behaviour change:** a bare
  `rotate <deployment>` on a deployment with a `retention:` block now
  follows that block — dry-run first.

- **A restore reported `postverify_failed` — "your backup did not
  survive" — when the truth was that the host lacked an extension the
  source cluster preloaded.** Backups taken from a Patroni/Spilo
  cluster carry `shared_preload_libraries = bg_mon,...` in their
  `postgresql.conf`. Restored onto stock PostgreSQL, the boot smoke
  test dies with

  ```
  FATAL:  could not access file "bg_mon": No such file or directory
  ```

  before the postmaster has looked at a single data page. The restored
  data is sound; only the smoke test could not run. Telling an
  operator mid-disaster-recovery that their backup is bad, when it is
  not, is the most expensive wrong answer this tool can give.

  A postmaster that will not start because *this host* is missing a
  library is now the same category as a host with no `pg_ctl` at all —
  undetermined, not failed. `Mode=auto` soft-skips with a reason
  naming the library and three ways to proceed; `Mode=required` still
  fails, because the operator asked for proof. Every other start
  failure — invalid checkpoint record, incompatible data files, bad
  permissions — stays a hard failure, pinned by tests, since catching
  those is why postverify exists.

- **`partial dump` connected to its sandbox as the host's login name,
  and honoured the backup's own `pg_hba.conf`.** Both are wrong for
  what the sandbox is: a throwaway cluster restored from the
  operator's backup, whose roles and auth policy belong to *their*
  source cluster.

  The connection role came from `$USER`, so the command worked only
  where the operator's login happened to match a role inside their own
  backup — and otherwise failed with PostgreSQL's
  `FATAL: role "<login>" does not exist`, which reads like a
  pg_hardstorage bug. Running as `root`, as a service account, or from
  CI failed by construction.

  The auth policy was the restored cluster's, so a `pg_hba.conf`
  demanding scram, md5, LDAP, GSSAPI or a client certificate — an
  ordinary production posture — made `partial dump` unusable, since
  pg_hardstorage holds no credential for the operator's own database.

  The sandbox now supplies its own trust-only `pg_hba.conf` (via
  `hba_file`, so the operator's file is never modified) and connects
  as `postgres` by default, with `--pg-user` for clusters `initdb`'d
  under another name. Trust is confined to a cluster with no TCP
  listener whose socket lives in a 0700 directory the process creates
  and deletes. A role that is not present is now
  `preflight.pg_role_missing` naming `--pg-user`, not a dump failure.

- **`partial dump` reported a table that does not exist as a tool
  failure, and its guard against that case was unreachable.** The
  command carried an empty-dump guard (issue #97) that turned "pg_dump
  matched nothing" into a structured refusal. It was written against
  pg_dump builds that exit 0 and emit nothing; every current build
  treats an unmatched `--table` as a hard error and exits 1, so the
  generic `partial.dump_pg_dump_failed` branch returned first and the
  guard could not run on any supported PostgreSQL.

  The operator therefore got `code: "partial.dump_pg_dump_failed"` and
  exit 1 — the bucket for *the dump broke* — for what is almost always
  a table living in a different database, the exact mistake `--database`
  exists to fix. Both discovery paths now raise the same refusal, with
  the same advice.

  Separately, that refusal routed to exit **1** even when it did fire:
  `partial.*` has no namespace route and no leaf route existed, so a
  not-found was indistinguishable from a crash by exit code alone.

  The gate that should have caught this
  (`L3_partial_dump_database_flag`) skips unless the host carries
  PostgreSQL **server** binaries, and no CI host did, so it had never
  run.

- **The documentation promised that retention runs after every backup,
  and it does not** (#66, reported by @marsqd). Two pages — the
  operator guide's retention section and the "Set retention" how-to —
  stated that `rotate` runs automatically on every backup commit.
  Nothing in the backup path has ever applied retention:
  `internal/backup/retention` is imported by exactly two non-test
  callers, the manual `rotate` command and the agent's *scheduled*
  rotate task.

  An operator who configured `retention` and a `backup` schedule, and
  took the documentation at its word, therefore accumulated every
  backup ever taken while believing a policy was in force — and would
  find out when the repository filled. The reporter's deployment had
  78 fulls under a `keep_for: 7d` policy.

  Both pages now say plainly that `backup` does not trigger `rotate`,
  that the two are independent jobs, and what to schedule (or chain in
  cron) to get retention actually applied. The behaviour is unchanged:
  this is a documentation fix, not a new implicit delete inside
  `backup`.

- **The documentation pointed at the agent units to supervise the WAL
  streamer, and the agent does not stream.** `pg_hardstorage.service`
  and `pg_hardstorage@.service` both run `pg_hardstorage agent`, which
  executes the scheduled backup and retention engine and never opens a
  WAL stream. An operator who followed the getting-started tutorial got
  periodic base backups and **no continuous archiving**, with nothing
  to indicate the always-on data plane was absent.

  Corrected in the getting-started tutorial (which now carries an
  explicit "this is not the agent unit" warning), the R1 runbook —
  whose `systemctl stop pg_hardstorage` would have left the slot held
  and PostgreSQL still blocked — and all three migration guides, each
  of which promised a replication slot and then enabled the agent.

- **Three runbooks referenced `pg_hardstorage-agent`**, a unit no
  package has ever shipped. Now `pg_hardstorage`.

- **A slow model was treated as a hung connection.** The
  OpenAI-compatible provider set `http.Client.Timeout` to 5 minutes,
  described as "a backstop for hung connections". It is not one:
  `Client.Timeout` bounds the whole exchange including the body, and
  an SSE client cannot distinguish a dead connection from a healthy
  stream still delivering tokens. Measured, one ordinary question
  streams for 265 s on a deepseek-v4 endpoint and 532 s on a qwen3.8
  one — both well-behaved, both killed at 300 s and reported as a
  context deadline, which reads as a network fault rather than as our
  own client hanging up. Every reasoning model was affected.

  Connect, TLS and response-header timeouts are now bounded
  individually, and the stream is watched for silence rather than
  elapsed time, with two budgets: up to 45 minutes for the first byte
  (a busy local endpoint can queue a request that long) and 5 minutes
  between bytes once the answer is flowing
  (`PG_HARDSTORAGE_LLM_FIRST_BYTE_TIMEOUT`,
  `PG_HARDSTORAGE_LLM_STALL_TIMEOUT`). A single two-minute budget was
  tried first and discarded 192 of 194 answers from a queued endpoint.
  The watchdog is bound to the request itself, so a connection that
  goes silent without closing is actually interrupted rather than
  merely noticed. A stalled stream now says which budget ran out.

- **The command validator's retry narrated itself into the answer.**
  When a reply named a bad flag, the session asked the model to
  revise, and nothing told it to keep that internal. Answers came
  back opening "Now I have the correct flags. Here's the revised
  answer." The operator never saw the first attempt, so the answer
  began by referring to a conversation that, from their side, never
  happened.

- **Nothing connected the unit files to the CLI verbs they invoke.**
  New tests assert that every unit in `deploy/systemd/` is referenced
  by every packaging recipe, that each `ExecStart` names a verb the CLI
  implements, and that some unit actually runs `wal stream` — the
  check that would have caught #56 when the docs were written.

- **The scenario runner never removed its temp dirs.** Without
  `--artefact-dir`, each run created `$TMPDIR/pg_hardstorage-testkit-*`
  and left it behind, pass or fail. One release's scenario campaigns
  left ~1,800 of them. A passing run now removes its own dir, unless the
  scenario sets `on_success: keep`. A failing run keeps its dir for
  triage, and an explicit `--artefact-dir` is never removed.
- **Soak harness: a kernel refusing an impossible cgroup_squeeze limit was
  counted as `fault_apply_failed`** (#64). With swap disabled, the kernel
  cannot reclaim a PostgreSQL cell down to 32 MiB, so it sometimes refuses
  the write. The injector now reports this as `ErrLimitUnreachable`, and
  the orchestrator records it as `fault_skipped_limit_unreachable`. A
  refusal with any other cause still fails the run.
- **Soak harness: cgroup_squeeze recovery lost the cell when a container
  restart raced it.** A container restart (Docker restart policy after an
  OOM) could kill the recovery's `docker exec` (exit 137) or refuse it
  ("is restarting"). The heavy and default campaign soaks both failed
  only for this reason. Recovery now retries up to 4 times, each retry
  starting the container and lifting the limit again, and fails only when
  the cell does not come back.

### Changed

- **Behaviour changes from the full-code review** — check before
  upgrading:
  - Approvals require a trusted approver roster
    (`PG_HARDSTORAGE_APPROVAL_ROSTER`) and at least
    `PG_HARDSTORAGE_APPROVAL_MIN_THRESHOLD` (default 2) approvals; with no
    roster every approval is refused. Approvals need an exact `--target`,
    are single-use and expire after their TTL.
  - Under `-o json`, events go to stderr (NDJSON); stdout carries only the
    result. `-o ndjson` still streams everything on stdout.
  - `restore`, `repair`, `jit` and `audit export-bundle` need the existing
    keyring (`notfound.signing_key`, exit 6): install it on DR hosts with
    `keyring install` before restoring.
  - The wal-g shim derives the deployment name the way the translator
    does: a dotted `PGHOST` maps to a sanitised name (new lineage), a
    Unix-socket `PGHOST` to `default`.
  - `repo gc` refusing over a live backup lease is
    `conflict.gc_backup_in_flight`, exit 7 (was `repo.gc.live_backup_lease`,
    exit 1). `repo check` read errors are `repo.check.manifests_unreadable`,
    exit 1 (were exit 9).
  - `partial restore` exits non-zero for a table it could not find and
    refuses incremental backups. `hold add` refuses to weaken an active
    hold (`--force`, audited). `repo wipe` refuses while legal holds exist.
  - LLM skills are no longer loaded from `./share/skills` in the working
    directory (`PG_HARDSTORAGE_SKILL_DIR`).
  - `audit verify-bundle` requires a trusted signer (local keyring key,
    `--trusted-key` or `--trusted-fingerprint`).
- **`repo gc --apply` deletes chunks 16 at a time.** It deleted them one
  by one, and each delete waits for its directory fsync — a journal
  commit, ~1.4 ms on a busy disk — so a sweep of 43,000 chunks took over
  a minute locally and 4–6 minutes on the heavy soak's loaded host; a
  remote backend paid a network round trip per chunk. Deletes stay
  individually durable; concurrent ones share commits and overlap
  latency (16,562 chunks: 8.7 s). Found by running retention in the
  soak for the first time.
- **The LLM helper's system prompt shrank from 150 KB to 64 KB.**
  `hotCommandPaths` baked the full `--help` of 38 commands into every
  prompt. Its comment estimated "~200-400 tokens" per entry; measured
  against the live binary it is ~1,000 — 38,309 tokens in total, so
  the list had been kept "tight" against a budget understating the
  cost threefold. Asking "is there an RPM?" shipped the full flag
  inventory of `restore`, `forecast` and `compliance report`.

  The cost is latency, not money: that much prefill on a reasoning
  endpoint is minutes of silence before the first token, which is
  indistinguishable from a hung client. The block is now budgeted
  (`PG_HARDSTORAGE_LLM_HOT_HELP_BYTES`, default 16 KB, `0` disables),
  and the overflow is named so the model calls `read_command_help` —
  a tool already registered and already advertised in that prompt —
  rather than guessing.

  Measured against a deepseek-v4 endpoint: "How do I take my first
  backup?" went from 764 s and failing to 316 s and answering.

### Security

- **Full-code review security fixes:** LLM tool argument injection and
  `execute_command` flag smuggling; approval-gate bypass (target-less,
  reusable, self-approved requests); `repair attestation` re-signing
  manifests signed by an untrusted key; `restore_roots` bypass through
  `tablespace_mapping`; `audit verify-bundle` accepting any self-signed
  bundle; strict air-gap mode not covering s3, gcs, aws-kms, azure-kv,
  vault-transit, email/syslog sinks and control-plane URLs; credentials
  in control-plane API responses; unbounded metric cardinality from
  unauthenticated requests; secrets in error messages, argv and output.
- **`google.golang.org/grpc` v1.83.1 → v1.83.2** (#57), clearing
  GO-2026-6443 (server panic via missing authority or Host headers),
  which `govulncheck` reported as REACHABLE through
  `transport.http2Server.HandleStreams`. v1.83.1 had arrived four days
  earlier in #55 as a fix for an *unreachable* advisory; it introduced
  a reachable one. The shipped binary scans clean again.

- OpenTelemetry bumps to 1.45.0 (#58, #59, #60): `otel/sdk`,
  `otlptrace`, `otlptrace/otlptracehttp`.

## [1.4.2] — 2026-09-08

Container images only, again — v1.4.1 did not actually publish any.
No code changes: the binary, packages and repository format remain
byte-identical to v1.4.0.

### Fixed

- **The container-publishing gate could never open.** The release
  workflow chose goreleaser's arguments with

      release --clean ${{ cond && '' || '--skip=docker' }}

  and an empty string is FALSY in GitHub Actions expressions. So
  `cond && ''` evaluates to `''` even when `cond` is true, the `||`
  falls through, and `--skip=docker` was passed unconditionally —
  whatever `PUBLISH_CONTAINERS` was set to.

  Nothing failed to reveal it. v1.4.1 set the variable, and the QEMU
  and Buildx steps — whose `if:` tests the same variable — ran and
  succeeded, so the run looked like it was publishing images. It was
  not: the goreleaser log still read `args: release --clean
  --skip=docker`, and `latest` stayed on 0.9.0 from May 2026.

  Both branches of the ternary now carry the full argument list, so
  neither can be falsy.

## [1.4.2] — 2026-09-08

Container images only. No code changes: the binary, packages and
repository format remain byte-identical to v1.4.0, which stays the
release of record for what changed.

### Fixed

- **The container-publishing gate could never open.** The release
  workflow chose goreleaser's arguments with

      release --clean ${{ cond && '' || '--skip=docker' }}

  and an empty string is FALSY in GitHub Actions expressions, so
  `cond && ''` is `''` even when `cond` is true and the `||` always
  fell through to `--skip=docker`. Setting `PUBLISH_CONTAINERS` could
  not have helped.

  Nothing surfaced it: the QEMU and Buildx steps test the same
  variable in an `if:`, and those work, so a run showed both green
  while goreleaser was still being told to skip docker. Both branches
  of the ternary now carry the full argument list.

- **GHCR images resume after eleven releases.** The container package
  was still owned by `pg_hardstorage-private`, the repository this
  project developed in before the public repo was created on
  2026-06-18. Images stopped at 0.9.0 on 2026-05-02, and every release
  from v1.0.0 on was silently image-less, because the public repo's
  Actions token has no write access to another repository's package —
  the `denied: permission_denied: write_package` that aborts an entire
  goreleaser run.

  The stale package (21 versions, 0.2.0–0.9.0) was deleted so this
  repository recreates and owns it. `latest` had been pointing at a
  May build; it now tracks the current release. The Helm chart
  (`charts/pg-hardstorage-sidecar/values.yaml`) and the SLSA
  verification docs reference this image, so both are live again.

## [1.4.1] — 2026-09-08

Container images only. No code changes: the binary, packages and
repository format are byte-identical to v1.4.0.

### Added

- **Container images are published to GHCR again.** Image publishing
  had been gated behind the `PUBLISH_CONTAINERS` repository variable
  since the org's Actions runners lacked package-write on ghcr.io: a
  failed push aborts the *whole* goreleaser run, so `--skip=docker`
  kept the binaries, `.deb`/`.rpm`, Homebrew cask and GitHub Release
  shipping while images did not. The last images published were
  0.9.0, in May 2026, which left `latest` pointing at a build eleven
  releases old.

  The variable is now set, so `ghcr.io/cybertec-postgresql/pg_hardstorage`
  carries `1.4.1` and a `latest` that means it. The Helm chart
  (`charts/pg-hardstorage-sidecar/values.yaml`) and the shim how-tos
  reference this image, so they point at something current again.

  v1.4.0 remains the release of record for what actually changed; this
  tag exists so the images match it.

## [1.4.0] — 2026-09-08

### Security

- **Bumped `golang.org/x/crypto` to v0.56.0** (from v0.53.0), which
  fixes two reachable denial-of-service issues in `x/crypto/ssh`:
  GO-2026-6355 (deadlocked established channel) and GO-2026-6354
  (deadlocked undecided channel). `govulncheck -mode=binary` reported
  both as reachable in the shipped binary through `ssh.Dial` /
  `ssh.NewClientConn` — the call path the `sftp://` and `scp://`
  storage backends use. The shipped binary now scans clean.

### Fixed

#### Compatibility shims and config translators

Findings from a compat-layer test pass against real pgBackRest 2.59.1,
Barman 3.20.0 and WAL-G, plus a 32-cell / 2 h chaos soak.

- **Every restore driven through a compat shim produced an unbootable
  cluster.** The shims dispatch the native CLI in-process, so
  `WriteAutoRecovery` ran inside the *shim* process and
  `os.Executable()` returned the shim's own path — which went verbatim
  into the restored cluster's `postgresql.auto.conf`. At recovery time
  PostgreSQL then ran `<shim> wal fetch …`; the multicall binary
  dispatches on `argv[0]`, did not recognise itself under that name,
  and exited 2. That is neither 0 (delivered) nor 6 (absent), so the
  embedded tail aborted the shell and PG died with *"child process was
  terminated by signal 6"*.

  The restore itself reported success. The failure surfaced only at
  first boot, and only to whoever tried to start the cluster.

  The companion-binary rewrite that already existed for
  `pg_hardstorage_simple` now covers every shim name, under both the
  built names and the upstream names operators symlink them to. As
  belt-and-braces for clusters restored by an older build, the
  multicall binary now serves native verbs under any name instead of
  refusing.

- **`barman-cloud-wal-restore` turned any fetch failure into a silent
  promotion.** It collapsed every native exit to 1. PostgreSQL reads
  every plain non-zero exit from a `restore_command` as *end of
  archive* — so an S3 outage, an expired credential, a keyring refused
  for its file mode, or a chunk swept by `gc` all reached a CNPG
  replica as "no more WAL", and the replica promoted with unreplayed
  WAL still sitting in the repository.

  This is the exact data-loss mode `walfetchcmd/tail.go` was written to
  prevent, reintroduced in the one path where this shim *is* the
  `restore_command`. It now forwards native 6 as exit 1 and returns
  126 for anything else: PostgreSQL's `wait_result_is_any_signal`
  treats a status above 125 as signal-ish and makes recovery fatal.

- **All three config translators emitted YAML the loader rejects.** The
  documented migration path is translate → drop in → use, and it could
  not work: `internal/config` decodes with `KnownFields(true)`, and the
  pgBackRest translator emitted `keep_full_count` plus an
  `encryption:` block, the Barman translator emitted `slot:`,
  `parallelism:`, `compression:` and `backup:`, and the WAL-G
  translator emitted `encryption.{kek_ref,passphrase_env}` — none of
  which exist in `DeploymentConfig`.

  Each now renders the real schema (`keep_fulls`, a flat `kek_ref`) or
  carries the setting as a comment naming the native equivalent. A new
  round-trip test pushes all three translators' output through the
  production loader, so this class of drift is a build failure rather
  than something an operator finds mid-migration.

- **`compat translate --output <path>` could not run at all.** The
  documented command in all three migration guides died with `unknown
  output format "/etc/pg_hardstorage/pg_hardstorage.yaml"`: the local
  `--output` (a file path) shadowed the root's persistent `-o/--output`
  (an output *format*), which `installDispatcher` reads via
  `cmd.Flags().GetString("output")`. The flag is now `--out-file`, and
  the guides are updated.

- **A pgBackRest stanza the translator could not map became a silently
  inoperable deployment.** A `pg1-path` stanza (no host/port/user —
  the common single-node shape) rendered a deployment block with zero
  fields, which YAML decodes as null, the loader accepts, and `lint`
  called `valid`. Every command against it then failed with a bare
  `usage.missing_flag`, far from the config that caused it.

  The translator now writes an `UNTRANSLATED` marker into the file
  itself (stdout is the mode operators pipe; stderr is not), and `lint`
  reports deployments missing `pg_connection` or `repo` instead of
  calling the file valid.

- **`pgbackrest --stanza=db1 backup` — the canonical cron line —
  failed.** Real pgBackRest keeps connection and repository in
  `pgbackrest.conf`, so a real cron carries only the stanza. The shim
  could build `--pg-connection` / `--repo` from flags alone, so it
  answered `usage.missing_flag`, contradicting the migration guide's
  promise that an existing cron runs unchanged. The stanza now falls
  back to the matching `pg_hardstorage.yaml` deployment, with explicit
  flags still winning.

- **`--retention-full` was parsed and then silently dropped.** No
  native argument, no warning: an operator's
  `backup --retention-full=7` appeared to run unchanged while retention
  reverted to the native default. Silent policy drift is the worst
  failure mode a backup tool has. Retention is applied by `rotate`, not
  `backup`, so the shim cannot forward it — but it now says so, and
  names both ways to set it.

- **`barman check --nagios` was broken in both directions.** The
  template read `.ok` and `.summary`, which the `doctor` result does
  not have, so it rendered `BARMAN CRITICAL - <no value>` for a
  *healthy* server; and `doctor` was invoked without
  `--exit-on-issues`, so the process exited 0 in every state — a server
  whose PostgreSQL was down monitored green. The line is now rendered
  from the real fields and carries Nagios' own exit codes.

- **`doctor <deployment>` ignored the deployment.** The positional has
  always been advertised; every probe walked the whole fleet, so the
  answer to "is db1 healthy?" was a fleet verdict — and
  `barman check <server>`, which dispatches straight to it, inherited
  that. `doctor` now scopes to the named deployment. A name that
  matches nothing still reports — an unconfigured host is exactly
  where doctor earns its keep — but says so with a
  `doctor.unknown_deployment` warning naming the deployments that do
  exist.

- **`doctor` never connected to PostgreSQL.** It inspected paths,
  repositories, keys and manifests — everything except the database.
  A deployment whose server was unreachable reported healthy, because
  nothing in the report had ever opened a connection (the
  manifest-derived version check reads the *last backup's* recorded
  version). A bounded per-deployment liveness probe now reports
  `pg.unreachable`.

- **`barman-wal-archive` demanded three positionals.** The classic
  `archive_command = 'barman-wal-archive db1 %p'` — the single most
  common drop-in point there is — failed immediately with `accepts
  3 arg(s), received 2`, and PostgreSQL retries a failing
  `archive_command` forever, so WAL piled up. Both shapes are accepted.

- **`barman list-backup --minimal` printed one blank line per backup.**
  The template named `{{.id}}`; the field marshals as `backup_id`. To
  the `list-backup -m | head -1` scripts the flag exists for, that is
  indistinguishable from "no backups" — and they extracted garbage.

- **`wal-g backup-push` failed out of the box on PG 15/16 and on
  unconfigured PG 17.** The shim always passed `--incremental-from
  latest`, mapping wal-g's tool-level delta default onto PostgreSQL's
  incremental protocol — which needs PG 17+ *and* `summarize_wal = on`
  (off by default). Both refusals arrive before the repository is
  consulted, so even the first push into a fresh repo failed. The shim
  now probes the server and takes a full backup, with a warning, when
  either prerequisite is missing.

- **Widely-used pgBackRest flags died as `unknown flag` with no
  remediation**, against a documented promise that anything unsupported
  refuses with a pointer at the native equivalent. `--version`,
  `--delta`, `--force`, `--dry-run`, `--subject`, `verify --online`,
  `--pg1-path`, `--repo2-*`, `--config`, the inline S3 credential flags,
  and pgBackRest's own `--target-time` / `--target-lsn` /
  `--target-name` are now either accepted, mapped, or refused by name.
  `--repo1-type=file` — pgBackRest's own spelling for a local repo, and
  the most common one — was rejected outright; it is an alias for
  `posix`. pgBackRest's canonical `=y` / `=n` boolean spelling now
  parses instead of failing with a raw `strconv.ParseBool` error.

- **Barman's global flags and several real verbs had no entry.**
  `-f json`, `-c`, `--color`, `--log-level`, `-q`, `-d`, `-v` all
  failed, and the short boolean forms blamed the *server name*
  (`unknown command "db2"`). `status` — a first-class Barman verb and a
  monitoring staple — was missing entirely, along with a dozen others.
  Plural aliases (`list-backups`, `show-backups`) now resolve.

- **The barman shim's own remediation pointed at a command that does
  not exist** (`pg_hardstorage compat translate-barman`), in exactly
  the failure mode where the operator needs it.

- **Source corruption was reported as `code: "internal"`.** A torn page
  caught by PostgreSQL 18's base-backup checksum verification surfaced
  with the code reserved for "we do not know what this is", so the most
  urgent signal the tool can emit — *your production data is damaged* —
  was indistinguishable from a bug in the tool, and automation keyed on
  error codes routed it accordingly. XX001 / XX002 now map to
  `source_corruption.*` with operator guidance. Likewise, restoring a
  backup id that does not exist now reports `notfound.backup` rather
  than `internal`.

- **The WAL-G shim, its translator, and the docs all taught a config
  path the loader rejects** — `encryption.kek_ref`, where the schema
  has a flat `kek_ref`. (`encryption.kek_ref` *is* real, but inside a
  backup manifest, not the config.) The migration guides also mapped
  `WALG_COMPRESSION_METHOD` to a `compression:` config field that does
  not exist, and promised pgBackRest-style incrementals without the
  PG 17+ caveat that makes them unavailable on a PG 15/16 fleet.

#### Soak harness

- **The WAL-stream sidecar was never restarted after a container
  fault**, so the soak's stated purpose went unmeasured on most cells.
  It is a `docker exec`, which dies with the container — and the
  `signal` fault primitive kills containers on purpose. The first
  signal fault in a cell ended continuous WAL archiving for the rest of
  that cell's run; 30 of 32 cells took at least one. The tell was in
  the report all along: cells whose first signal fired early carried
  1.3–2.3 GB of `wal_repo_lag_bytes` against 33–67 MB for cells that
  took none, and 7 of 32 deployments had no WAL in the repo at all.
  That was read as "the streamer fell behind". The streamer was not
  there. It is now supervised, and the report distinguishes "was
  interrupted" from "fell behind".

- **A cell could be dead for 44 minutes and still PASS.** The `signal`
  fault ran `docker start` and never checked it worked; nothing else
  watches a cell that is down with no fault in flight. One cell in the
  2 h soak was killed at 13:49:39, logged `fault_recovered` a minute
  later, and never ran again. Post-signal liveness is now verified with
  a bounded wait.

- **PG 18 × `torn_page` failed the catalogue's own pass criterion by
  construction.** PostgreSQL 18 verifies page checksums during
  `BASE_BACKUP`, so an injected torn page is refused at *backup* time
  rather than surfacing later at restore — an earlier and better
  detection, counted as `backup_failed`. Every such cell aborted on the
  first hit and burned the rest of its window; all five cell failures
  in the 2 h soak were this. It is now recorded as a detection.

- **`checkpoint_storm` could apply as a complete no-op** — wrong OS
  user, no `psql` in the image, PG down — while the report recorded it
  as applied, voiding any correlation drawn from it in either
  direction. The script now counts successful checkpoints and refuses
  zero.

- **Faults landing in another fault's down-window were counted as apply
  failures.** `docker_pause` and `fd_exhaustion` did not emit the
  `ErrTargetNotRunning` sentinel the orchestrator already knows how to
  skip on.

- **`fd_exhaustion` recovery restored a guessed `RLIMIT_NOFILE`**
  (65536:65536) instead of the target's own, leaving every cell that
  took the fault with a ceiling its image never configured — drift that
  outlived the fault and changed what later faults measured. The
  pre-fault limits are now captured and restored.

- **A soak report's `repo-data/` looks empty and is not.** Every
  subdirectory is owned by the in-container uid, so the host user
  cannot read it — and `du -sh` reports a few tens of kilobytes because
  it cannot descend either. The ownership contract, and both ways to
  read the tree, are now documented next to the data.

#### Other

- **`repo bundle export --include-wal` silently produced a bundle with
  no WAL.** The export draws its segment list from each manifest's
  `wal_required`, and nothing populates that field — the backup runner
  sets it to `nil` with the note *"empty in v0.1: WAL streaming lands in
  Slice 8"*. WAL streaming has since landed; the field did not follow.
  So the loop body never executed, and `BundleManifest.Timelines` —
  promised by the same option's doc as "plus every timeline-history
  file" — is never populated by anything either. The flag was inert in
  both halves.

  A base backup cannot reach a consistent state without the WAL between
  its start and stop LSN, so every bundle exported with `--include-wal`
  was unrestorable. This is an *air-gap* export: the failure surfaces at
  restore time, from the air-gapped copy.

  Export now refuses when the flag is set and no manifest yields any
  WAL, naming the cause and the alternatives. This is a refusal, not an
  implementation of `wal_required`: choosing which segments a backup
  requires is a design decision, and guessing it would produce a bundle
  that *looks* complete — strictly worse than one that refuses.

  The gap survived because the package's own `sampleManifest` sets
  `wal_required` to a segment list, so every bundle test exercised a
  manifest shape no backup this build writes.

- **A compliance report could print a negative WORM retention.** Both
  display paths repeated the unbounded `time.Duration(secs) *
  time.Second` multiply, so a repository still carrying the
  `31536000000` seconds that `1000y` used to resolve to rendered as
  `WORM: compliance (-1488191h9m7.419103232s)` on `compliance report`,
  and the same wrapped figure on `repo audit`. Both now go through
  `durationFromSeconds`, which clamps the same way enforcement does —
  the number reported is the number enforced, which is the only one an
  auditor can act on.

- **A WORM retention past ~292 years silently produced no lock at all.**
  `RetainUntil` computes `now.Add(RetentionSeconds * time.Second)`, and
  `time.Duration` is int64 *nanoseconds*, so it saturates around 292
  years. Past that the multiply wraps and the deadline lands in the
  past — `293y` → 1734-12-04, `1000y` → 1856-11-25. A backend handed an
  already-expired `ObjectLockRetainUntilDate` either rejects the PUT or
  accepts it as expired, so an operator who asked to keep data
  effectively forever (`1000y` is an ordinary way to spell that in an
  archival or SEC-17a-4(f) policy) got **no WORM protection**, silently.

  Two further wrap points fed the same outcome: `ParseWORMRetention`'s
  digit accumulator was unbounded, and the unit multiply wrapped. The
  `> 0` validation caught the results that happened to land negative and
  nothing else — `99999999999999999999d` overflowed to a *positive*
  6.2×10¹⁸ and passed. Worse, an input wrapping to a small positive
  value (`18446744073709551621m`, i.e. 2^64+5) resolved to **300
  seconds**: a twenty-digit retention becoming five minutes with no
  error.

  Fixed fail-closed at all three points. `RetainUntil` now *clamps*
  rather than overflowing, which is not redundant with the validation:
  `RetentionSeconds` is persisted in repo metadata and read back on
  every PUT, so a repository initialised before this limit was enforced
  still carries an oversized value. Clamping gives the longest
  representable protection; overflowing gives none.

- **`patroni.password_file` was accepted and ignored.** `PatroniConfig`
  has declared the field since it landed, config merge carries it, and
  `deployment list` names it explicitly as one of the "auth secrets
  (password, password_file)" it deliberately does not render — every
  signal an operator has says it is supported. Nothing read it:
  `patroniClientOpts` consulted `cfg.Password` alone.

  So an operator who kept the password out of the config file — the only
  reason the field exists — got `WithAuth(user, "")`. Patroni answers
  `401` on exactly the mutating endpoints the leader-follow coordinator
  needs (switchover, restart), while the config looks correct.

  The file now wins over the inline value, is read at use time so a
  rotation needs no restart, and is trimmed so an editor's trailing
  newline does not become part of the secret — the same semantics
  `llm.api_key_file` already had. An unreadable `password_file` is a hard
  error rather than a fall-back to no auth: the agent reports
  `patroni.auth_config_failed` and skips that deployment's follower
  rather than starting one that cannot act.

- **`wal stream` assumed the segment size in silence when it could not
  probe it.** `probeSegmentSize` falls back to the 16 MiB default when
  the cluster's `wal_segment_size` will not read. That assumption
  determines segment *names*, so on a cluster built with
  `initdb --wal-segsize 64MB` it names every archived segment wrongly.
  The new `guardSegmentSize` catches that once a deployment has archived
  WAL to compare against — but on a **fresh** deployment there is
  nothing to compare, so the assumption goes unchallenged until a
  restore fails.

  The two fallbacks now differ, as they should. A *connect* failure
  stays quiet: `streamAttempt` is about to report the identical failure
  with retry and backoff, so the stream never proceeds on the
  assumption, and warning there would fire on every transient blip. A
  *query* failure on a connected cluster — where the stream does
  proceed — now emits `wal.stream/segment_size_probe_failed` naming the
  assumed size and pointing at `--wal-segment-size`. Same "fail open,
  but never silently" posture as `guardSourceIsPrimary` beside it;
  blocking instead would be its own way to lose WAL, since the primary
  keeps recycling while archiving is stopped.

- **An unreadable job queue reported itself empty.**
  `JobRegistry.List` folded its backend error into its value — the only
  method there that did; `Enqueue`, `Get`, `Claim`, `AppendProgress`,
  `Complete` and `Cancel` all return theirs. On `MemoryBackend` `List`
  cannot fail, so the shape was invisible; on `PGBackend` it is a query,
  and a failed query became "no jobs".

  `GET /v1/jobs` answered `200` with `{"jobs": [], "count": 0}`, so a
  polling client could not tell an empty queue from an unreadable one.
  It now answers `500` with `internal.job_list_failed`.

  The metrics scrape is the one that would have gone unnoticed longest.
  The per-state census is deliberately seeded to zero for every state so
  an idle control plane still emits the full series set — right for
  idle, wrong for broken. With the error swallowed, a backend outage
  published exactly the same all-zero census as a healthy quiet one, so
  an alert on "queued jobs climbing" or "nothing has run in an hour"
  stayed silent precisely when the control plane could not see its own
  queue. The job gauges are now left at their previous values and a new
  `pg_hardstorage_jobs_census_failed` gauge goes to `1`; alert on it.

### Changed

- **`JobRegistry.List` now returns `([]Job, error)`.** Callers that
  previously treated a nil slice as "no jobs" must distinguish the
  error. This is an internal Go API, not part of the CLI or output-JSON
  compatibility surface.

- **`wal stream` could archive a deployment at the wrong
  `wal_segment_size`, renaming its WAL.** `probeSegmentSize` contains
  both halves of this side by side: it refuses a probed value that is
  not a valid segment size, saying *"Refusing to stream rather than
  mis-name segments"*, and immediately above it falls back to the 16 MiB
  default when the probe query returns nothing. On a cluster built with
  `initdb --wal-segsize 64MB`, that fallback produces exactly the
  mis-named segments the other branch refuses to produce — segment size
  determines segment *names* as well as their length, so mixing two
  sizes in one lineage yields names that collide or skip and PITR across
  the boundary breaks.

  Nothing downstream noticed. `SegmentSize` is recorded on every segment
  manifest and read back by `wal list`, and a segment name is checked
  against its *own* manifest's size, but nothing compared a new stream's
  size against what the deployment had already archived.

  `guardSegmentSize` now sits beside `guardSystemIdentifier` and
  prevents the same class of damage. It has no `--allow` override, and
  that asymmetry is deliberate: unlike a system identifier,
  `wal_segment_size` cannot legitimately change, being fixed by `initdb`
  for the life of a cluster — so a mismatch can only mean the size in
  use is wrong. A genuine re-initdb changes the system identifier too,
  so the guard above catches that first and offers the right remedy. It
  fails open when nothing is archived yet.

  The fallback itself is unchanged (it is right for a *connect* failure,
  where streaming would fail anyway), but its stated justification is
  corrected: the probe uses `pg_size_bytes`, available since PG 9.6, so
  "old PG" cannot be the reason — the reachable case is a transient
  query failure against a connected cluster.

- **A `--timeline` the pre-flight could not interpret switched the
  pre-flight off.** `preflightTimelineHistory` returned `nil` on a
  non-numeric timeline, with the comment "recovery.Validate owns the
  complaint". It does — but `validateRecovery` runs inside
  `WriteRecoveryFiles`, which is *step 6* of the restore, after the data
  directory has been fully materialised. So a malformed `--timeline`
  silently disabled the timeline-reachability check, the restore
  extracted the entire backup, and only then failed. The gate exists to
  "refuse while the operator can still re-archive it", which is not true
  after the restore has run.

  The refusal is scoped to the `Timeline` field alone, deliberately:
  validating the whole `Recovery` struct at that point puts a
  "RestoreCommand is required" complaint *ahead* of the WAL-gap refusal,
  and the gap refusal is the message an operator most needs first.

- **A WAL-gap record with unusable LSNs passed for "no gap".** The PITR
  gap pre-flight is the guard that stops a silently truncated recovery,
  and it already refuses to be silent about a gapstate listing error or
  a record that fails to JSON-decode. `checkOneGap` had a third way to
  lose a record and that one was silent: `if sErr != nil { return nil //
  malformed; skip }`.

  The unreadable counter does not cover it, and this is what makes it
  reachable — `gapstate.Record` stores `gap_start_lsn` / `gap_end_lsn` as
  plain strings and validates them neither on write nor on read. A
  record that is perfectly good JSON carrying a garbage LSN is therefore
  counted *readable*, raises no warning, and is dropped without a trace.
  The pre-flight concludes there is no gap and lets the PITR proceed
  into the window the record existed to describe. As the surrounding
  comment puts it: PG cannot tell a hole from the end of the archive, so
  it ends recovery at the hole, promotes, and reports success
  arbitrarily far behind.

  `checkOneGap` now reports malformed records, and the pre-flight emits
  `gap_record_malformed` naming each one, its source and its unparseable
  LSNs. The posture is deliberately unchanged — warn, do not block, as
  with every other degraded read on this path — what changes is that the
  operator learns the pre-flight ran against a record it could not
  evaluate. A malformed record on the *manifest* source is signed, so it
  indicates a defect at backup time rather than tampering, and the hint
  says so.

- **`repair scrub --heal` could copy a replica's corruption in and call
  it a repair.** Heal checked only that the replica's bytes *parse* as a
  chunk envelope. A parseable envelope is not an intact one — rot inside
  the compressed payload leaves the header perfectly well-formed — so a
  replica copy that no longer hashed to the address it was filed under
  was written over the local copy and counted as `Healed`.

  This was not an undetected corruption path: `repair scrub --heal`
  follows up with `reverifyChunksPlaintext`, which rebuilds a
  per-manifest CAS and re-reads each healed chunk, raising
  `verify.heal_unverified`. That backstop works and stays. What was
  missing is that the check is possible *before* the overwrite for every
  unencrypted chunk — `bundle.Import`, the other path that writes chunks
  into a repository from an outside source, has always taken a codec
  registry for exactly this purpose.

  `HealOptions` gains `Codecs`. Heal now decompresses an unencrypted
  chunk and refuses a copy whose content does not match its address,
  naming the replica so the operator repairs the right side rather than
  retrying a heal that cannot work; the local copy is left as found.
  Encrypted chunks still cannot be checked without a DEK, and are now
  counted in `HealResult.HealedUnverified` rather than folded into a
  clean-looking `Healed` — that count is exactly the set the post-heal
  re-verify still has to cover.

- **`verify.heal_incomplete` named no chunks.** It reported three counts
  and suggested "review the per-chunk failures in the result body" — but
  it is an error return, so the body carrying `HealResult.Failures` is
  never rendered. The operator was pointed at output that does not
  exist. The message now names each failing chunk and why, bounded the
  same way the sibling `heal_unverified` message has always bounded its
  hashes.

- **`GOTMPDIR` moved out of the package walk.** With `TMPDIR` inside the
  repo (deliberate — `/tmp`'s inode ceiling breaks long soak campaigns),
  the go command wrote its `go-build*/` trees to `test-runs/tmp/`, and
  those contain `.go` files copied from the toolchain. `./...` does not
  skip gitignored directories, so `go vet ./...` failed with four errors
  from Go's own `runtime/cgo`, and `go test ./...` failed outright at
  setup — `pattern ./...: stat .../go-build.../b070: directory not
  found` — when one of those transient trees vanished mid-walk. A vet
  that exits non-zero for reasons nobody can act on is a vet people
  learn to ignore. `GOTMPDIR` now points at a dot-prefixed sibling the
  go tool skips; `TMPDIR` stays exactly where it is documented to be.

- **Storage middlewares dropped the free-space capability, silently
  switching off the disk-space gate.** The optional-capability pattern
  is a type assertion: `RegionOf` asks whether the plugin implements
  `RegionAware`, `FreeSpaceOf` asks whether it implements
  `FreeSpaceAware`. A wrapper that does not implement one does *not*
  fall through to the inner plugin — it fails the assertion, and the
  helper returns its "backend does not support this" answer. The
  wrapper answers on behalf of a backend that would have answered
  differently.

  Both middlewares (`throttle`, `faultinject`) forwarded `Region` and
  neither forwarded `FreeSpace`. Only the `fs` plugin implements
  `FreeSpace`, so wrapping it turned a backend that *has* a disk-space
  probe into one reporting it unsupported, and `capacity.Preflight`
  recorded `PreflightUnsupported` with the note "backend does not expose
  free-space probe" — true of an object store, false here.
  `repo replicate --bwlimit` wraps its destination in `throttle`, so the
  shape is live even though no caller runs the pre-flight on a
  replication destination today.

  Both now delegate through `storage.FreeSpaceOf`, exactly as `Region`
  delegates through `RegionOf`, with compile-time assertions for every
  optional interface. A new tree-wide guard derives both sides from
  source — the optional interfaces are the `…Aware` interfaces declared
  in package `storage`, the middlewares are the types under
  `internal/plugin/storage` holding a `StoragePlugin` field — so a new
  optional interface or a new middleware is covered the day it lands.
  That the existing code forwarded one of the two members is the
  argument for the guard: the pattern was understood and a member was
  still missed.

- **An unreadable approval subtracted itself from "pending approvals".**
  `approval.Store.List` fetched each listed request and swallowed every
  failure with a bare `continue` — a body that would not decode, an auth
  failure, a transient storage error. `status` renders the result as a
  flat `Pending approvals: 0`, so a repository whose approval listing
  could not be read told the operator, on the primary at-a-glance
  screen, that nothing awaited sign-off. No tampering is required to
  reach it; a network blip mid-listing is enough.

  `Store.Get` already draws the right line one level down for approver
  votes — "a deleted approver key mid-list is benign; surface only
  genuine failures" — and the outer walk simply never applied it. It
  does now: `ErrNotFound` means the request was deleted between the
  listing and the fetch and is skipped; anything else returns, with the
  partial results alongside the error so best-effort callers keep what
  was readable.

  `status` distinguishes the two answers, printing
  `Pending approvals: at least N — THE LISTING COULD NOT BE READ IN FULL`
  and setting a new `pending_approvals_unknown` JSON field. The field is
  additive and `omitempty`, so a healthy run's output is byte-identical
  to before and the 24-month output-schema window is untouched.

  Also in `approval list`: statuses were computed by re-fetching every
  request `List` had just fetched (2N round trips) and recomputing
  against a fresh `time.Now()`, so a row could display a status
  contradicting the `--status` filter it had matched moments earlier.
  It now classifies the request already in hand, with one clock for the
  whole listing.

- **The repository audit's approval rollup counted nothing it claimed to
  count.** `summarizeApprovals` documented itself as classifying the
  approval lifecycle — "counts the lifecycle states … Pending /
  approved / expired / revoked" — and did not. It counted keys and
  returned `Total` alone; the four state fields were never assigned by
  any code path. The discarded clock parameter (`_ time.Time`) was the
  shape of the missing work: two of the four states are time-dependent.

  Because the fields are `omitempty` they did not render as zero — they
  vanished, so a repository with unresolved privileged operations
  audited as a bare `{"total":4}`. This report is compliance evidence;
  "0 pending approvals" asserts that every privileged operation has been
  resolved by someone.

  Classification now delegates to `approval.StatusOf`, newly exported so
  the audit uses the same derivation the approval store uses for its own
  filtering and gating rather than a second copy of the rules. The old
  comment declined to import the approval package fearing an import
  cycle; there is none. Two further honesty fixes ride along:
  `Unreadable` counts bodies that list but will not load (dropping them
  let a corrupt or tampered request vanish from the record), and
  `Incomplete`/`Error` mark a walk that failed partway, which previously
  rendered exactly like a repository with no approvals at all.

- **The soak gate reported every unrevertable fault as recovered.**
  `FaultStats.RecoveryFails` is rendered by the report
  (`- Recovery failures: %d`) and was incremented by nothing anywhere in
  the tree; the `recovery_failed` event was consumed by no aggregation,
  no report field and no gate check. Every soak printed zero regardless.

  Worse, the `fault_recovered` emit sat outside the error branch, so a
  fault that could not be undone emitted `recovery_failed` and then
  `fault_recovered` immediately behind it. `fault_recovered` is one of
  the three ops the watch TUI paints as healthy, and being last it
  became the cell's `LastOp` — a cell still sitting in the degraded
  state the fault created displayed green for the rest of the run, while
  every later failure in it looked like a product bug rather than a
  poisoned environment.

  `fault_recovered` is now emitted only when the revert succeeded,
  `CellReport.RecoveryFails` counts genuine revert failures per cell,
  and the orchestrator rolls them into `FaultStats.RecoveryFails`.
  Deadline-aborted recoveries remain excluded — a cancelled call during
  teardown is not a cleanup failure.

- **A progress report could make the agent that sent it look absent.**
  `AppendProgress` set `Job.UpdatedAt` from `ProgressEvent.At`. That
  field arrives in the agent's JSON body — `handleJobProgress` decodes
  it straight off the wire — so it is stamped by a clock on the database
  host. `UpdatedAt` is what `SweepAbandoned` keys abandonment on.

  So an agent whose clock ran behind the control plane's by more than
  the claim deadline was reclaimed *by the statement that recorded its
  progress*, and the job it was actively working failed with
  `abandoned: agent stopped reporting` — contradicted by the very row
  the message was written into. From there the documented cascade runs:
  a second agent claims the same job, two backups run concurrently
  against one cluster, and the first agent's `Complete` returns
  `ErrClaimLost`, discarding the finished work.

  This is the same failure the `started_at` → `updated_at` fix
  addressed, and that fix is intact; it closed the path where a job was
  reclaimed for running too **long**. This is the path where a job is
  reclaimed for running on a host whose clock is a few minutes **slow**.
  Clock skew between a database host and a control plane is ordinary and
  needs no misbehaviour to arise.

  `AppendProgress` was the only writer of `UpdatedAt` not using the
  server clock — `Claim`, `Complete`, `Cancel` and `SweepAbandoned` all
  use `time.Now()` — and the only one taking wire input. Both backends
  now stamp liveness with the receive clock; `ev.At` still rides
  verbatim inside the stored event, where it is the agent's real
  observation timestamp.

- **A signed manifest could say two different things at once.**
  `ParseAndVerify` does not compare the file on disk against the signed
  bytes — it cannot, because the attestation lives inside the file. It
  unmarshals the document, zeroes the attestation and *re-serialises*,
  then checks that reconstruction against the signature. Anything the
  struct does not represent falls out of the comparison.

  A repeated object key is exactly that. `encoding/json` binds the last
  occurrence, so a manifest carrying `"backup_id"` twice parses to the
  genuine value, re-serialises to the genuine bytes, and **verifies** —
  while a first-wins JSON reader, or an operator opening the file, sees
  the other value. `verify` would call such a backup cryptographically
  sound. `ParseAttestationless` accepted it too, and that is the path
  `repair attestation` reads through: re-signing an ambiguous document
  mints a genuine signature over it.

  Both readers now reject a manifest that repeats any object key, nested
  objects and objects inside arrays included, folding case because Go
  matches JSON keys to struct fields case-insensitively. The schema has
  no map fields, so every key is fixed and a repeat is never legitimate.

  Unknown fields remain accepted **by design**, now pinned by a test:
  `Schema` has been `pg_hardstorage.manifest.v1` since v1.0.0 and is
  exact-matched on read, yet fields have been added under it
  (`pg_backup_manifest`, `wal_gaps`). That tolerance is what lets an
  older binary read a newer repository's manifests, and it is required
  by the 24-month compatibility window above.

- **The durable job backend trimmed progress history silently.**
  `Job.ProgressDropped` exists for one stated reason: progress is
  bounded, and the counter "records how many were shed" so "the
  truncation isn't silent" (memory-leak audit #3). `MemoryBackend`
  maintains it.

  `PGBackend` received the **bound** from that audit — bug #23 added the
  matching 1000-event cap — but not its companion counter. There was no
  `progress_dropped` column, nothing incremented it, and `scanJob` left
  it zero. So on the backend that actually runs for months, a long job's
  progress was trimmed with no record, and an operator reading it saw
  the most recent events with nothing to say earlier ones had existed.
  For a backup or restore, that array is the record of what the agent
  did.

  Same shape as `PruneTerminal` in the same file: a bound added to the
  in-memory backend, and the durable one inheriting the bound without
  the honesty that came with it. The column is added with
  `ADD COLUMN IF NOT EXISTS` so existing installs migrate, and the
  increment rides the same single `UPDATE` as the trim.

- **Azure Blob and GCS implement WORM and declared that they did not,
  so every WORM backup on them was refused.** `Capabilities().WORM` is
  not documentation — two safety gates read it and refuse when it is
  false: `CAS.PutChunk` marks itself `retentionUnenforceable` and
  rejects every chunk when retention is configured on a backend
  reporting no WORM, and `Replicate` refuses a WORM-configured
  destination for the same reason. Both exist to stop an operator
  believing a backup is immutable when it is not.

  A backend that *does* enforce WORM but reports `false` inverts them.
  `azblob` implements `SetRetention` against Azure's
  `SetImmutabilityPolicy`, `gcs` against `ObjectRetention`, and both
  `Put` implementations apply the deadline inline — azblob's carries a
  comment explaining that the CAS "relies on Put to enforce it". The
  implementation was complete and deliberate on both. Only the
  declaration was missing.

  So a compliance operator on Azure or GCS could not take a WORM backup
  at all, was told their backend cannot enforce WORM — which is false —
  and the remedy they would reach for is the flag that *disables* the
  guard. Training an operator to run with the WORM footgun-guard
  permanently off is worse than the inconvenience it was meant to spare
  them, and it stays off if they later move to a backend that genuinely
  cannot enforce it.

  A guard now checks the claim against the implementation: a backend
  whose `SetRetention` is anything other than an unconditional
  `return storage.ErrUnsupported` must declare `WORM`, and one that
  declares it must implement it. Middlewares are skipped by property
  rather than by name — their `Capabilities` delegates to the wrapped
  plugin instead of returning a literal, so they cannot misstate
  anything.

- **`partial dump` silently omitted tables that were not there.**
  `buildPGDumpArgs` emits one `--table=<name>` per requested table, and
  `pg_dump` errors with "no matching tables were found" only when **no**
  pattern matches anything. When *some* match it dumps those, exits 0,
  and says nothing about the rest.

  So `partial dump --tables public.a,public.b,public.c` where only
  `public.a` exists produced a dump of `public.a`, exit 0, and an
  operator holding a file they believed contained three tables. The
  causes are ordinary — a typo, or a table created after the backup was
  taken and therefore absent from the sandbox.

  The all-missing case was already guarded: `runPartialDump`'s
  zero-byte check, added for issue #97, catches "pg_dump produced no
  output". That guard is what made the partial-match case easy to miss —
  the obvious half was covered, so the gap looked closed.

  `--strict-names` (PG 9.6+; this tool targets 14+) makes `pg_dump` fail
  when **any** pattern matches nothing, which is the general form of the
  same check. The zero-byte guard stays as belt-and-braces for older
  `pg_dump` builds.

- **The cluster-identity defence was armed only in its own unit test.**
  `patroni.FollowerOptions.ExpectedSystemID` makes the WAL follower
  refuse to follow a leader whose cluster reports a different
  `system_identifier` — *"misconfigured fleet — refusing to follow a
  different cluster's leader"*. `internal/patroni` has had that logic,
  and a test for it, since audit #24, whose own comment records that
  the field had previously been "stored but never read".

  It was still never **written**. A tree-wide search found
  `ExpectedSystemID` in exactly one place outside the follower:
  `internal/patroni/follower_test.go`. `Coordinator.Run` built its
  options with `Client`, `Interval`, `OnEvent` and `OnPollError`, and
  `follower.Options` had no field to carry it — so end to end the
  defence never ran.

  An agent pointed at the wrong Patroni endpoint therefore followed that
  cluster's leader, reconciled **this** deployment's replication slots
  against it, and persisted WAL-gap records computed from a foreign
  cluster's `restart_lsn` into `wal/<deployment>/gaps/` — records the
  PITR pre-flight then honours, refusing restores over ranges that were
  never gaps here.

  The agent now supplies the identifier from the repo's own record. When
  no committed backup carries one yet the defence stays inactive and
  says so (`patroni.identity_guard_inactive`), because a silently
  disabled defence is the bug being fixed.

- **A self-disabled WAL follower looked like a transient blip.** The
  identity mismatch is permanent — `poll` returns early forever after —
  but it was reported only through `OnPollError`, landing in
  `patroni_poll_failed` at **Warning**: the same event and severity as
  one failed HTTP call, fired exactly once. Monitoring saw a warning
  then silence, indistinguishable from recovery, while failover-gap
  detection had stopped for good. `Disable` also does not close
  `Done()`, so `Coordinator.Run` kept waiting and the agent kept
  reporting a healthy follower. It now emits `follower_disabled` at
  Error severity on the transition, and carries the reason into the
  final `stopped` event.

- **The post-restore catalog probe passed over destroyed catalogs
  whenever psql printed anything.** `probeSelect1` — twenty lines above
  `probeCatalogs` in the same file — documents the hazard precisely:

  > `CombinedOutput` interleaves psql's stderr NOTICEs/WARNINGs (e.g.
  > the collation-version mismatch warning when a cluster built against
  > one glibc is started on another — routine when restoring a
  > container-created backup onto a host) with the query result.

  and reads the *last* non-empty token accordingly. `probeCatalogs`
  compared the whole trimmed blob against `"0"`. With any diagnostic
  present that blob is neither `"0"` nor `""`, so the check passed —
  **including when the count really was 0**, which its own comment
  calls "catastrophic and means catalogs are toast".

  The failing combination is the ordinary one: restore a
  container-created backup onto a host, get a collation warning on every
  connection, and the L3 catalog check silently stops working.

  It now takes the last token and parses it as an integer, so a
  truncated or non-numeric answer is a failure rather than a pass. The
  healthy-with-warning case is pinned too — refusing there would break
  every container-to-host restore.

  Found via the coverage ratchet's own dead-corners list: `probeCatalogs`
  was recorded as having no test witness.

- **The PITR gap gate degraded silently when it could not read the live
  gap state.** `preflightWALGap` has three consumers of `gapstate`: the
  LSN-target path, the time/name-target refusal, and an advisory
  warning. All three fall back to manifest-embedded gaps when
  `gapstate.List` fails — which is the right call, since a transient
  backend error must not block a legitimate restore. Two of the three
  did it with a bare `_`.

  The unbounded path was the worst instance: no comment at all, and it
  is the one this file's own header singles out —

  > a STANDBY has no target by construction … and a standby is the
  > consumer that suffers most from a hole: it replays up to the
  > missing segment and then waits.

  Its refusal is what "turns the silent-truncation failure into a typed
  error". Degrading it without a word puts the operator back in exactly
  the failure the gate exists to prevent, while believing the gate ran.

  Both refusing paths now emit `gap_state_unreadable` — the same event
  and posture the LSN-target path already had — and still proceed. The
  purely advisory path stays silent on purpose: it runs immediately
  after the time-target refusal, which now reports the same failure, and
  a warning about a warning is noise.

- **A repository that had silently lost backups reported healthy.**
  Every commit writes the primary manifest and then a redundancy copy at
  `manifests/_replicas/<id>.manifest.json`, for the reason the store's
  own doc gives: *"if the primary is lost (a single misdirected
  `aws s3 rm`, say), the replica still has the bytes"*.
  `repair manifest <deployment> <backup-id>` restores the primary from
  it, re-verifying the signature first.

  But that recovery needs a backup ID, and a backup whose primary is
  gone appears in **no listing**. `ManifestStore.List` walks
  `manifests/<dep>/backups/`, so `list`, `status` and `restore` show
  nothing, and `repo check`'s live-manifest count simply got smaller.
  Nothing compared the two prefixes. The redundancy was unusable in the
  exact scenario it exists for: the bytes survived, and no command would
  tell the operator which backups to recover.

  For a health command that is the sharper half — `repo check` reported
  `healthy: true` and exit 0 over a repository that had lost backups,
  with the evidence sitting one prefix away.

  It now reports each orphaned replica by ID, with the recovery command,
  and refuses to call such a repo healthy. Tombstoned backups are *not*
  orphans: their primary manifest is intact and the tombstone is a
  separate marker, so counting them would make every soft-delete look
  like data loss.

- **A restore could overwrite a tablespace outside PGDATA without
  `--force`.** `preflightTablespaceTargets` iterated
  `remap.AppliedPaths()` — the *New* side of each
  `--tablespace-mapping`. A tablespace the operator did **not** remap is
  restored to the absolute path recorded in the manifest, i.e. the
  source host's path, and that path can exist on the target host: a
  re-restore into the same layout, a staging refresh, or two clusters
  sharing a conventional location such as
  `/var/lib/postgresql/tablespaces/fast`.

  Those destinations were unchecked entirely:

  - **without `--force`** the restore silently wrote over whatever was
    there — so the *safe* invocation could clobber data outside PGDATA
    while PGDATA itself was correctly refused;
  - **with `--force`** the directory was not cleared, so the previous
    occupant's files survived alongside the restored ones. That is the
    mixed, silently-corrupt result `clearDirContents` exists to prevent,
    in its own words "stale files from a previous occupant mixed with
    the restore: a silently-corrupt datadir";
  - and nothing noticed a **live** cluster, because the
    running-postmaster check reads `postmaster.pid` from PGDATA and a
    tablespace directory does not have one.

  The preflight now takes every resolved destination — each
  tablespace's actual restore path, remapped or not, plus any mapping
  target the operator named that this manifest does not use. Same
  contract as the main target: refused when non-empty, cleared under
  `--force`, absent or empty dirs untouched.

- **The GDPR locator dropped manifests it could not read, in a signed
  compliance report, and its own comment said otherwise.**
  `dsa.Locate` had:

      if err != nil {
          // One bad manifest doesn't kill the whole scan; but
          // we record it (the operator should investigate).
          continue
      }

  Nothing was recorded. `manifests_scanned` counts only what *was*
  read, so the shortfall was invisible.

  That matters more here than almost anywhere else. The report is
  signed, persisted at `dsa/reports/<id>.json`, and described by the
  package doc as the artefact "an Article 15 disclosure can later be
  cited and re-verified" with. Under **Article 15** it is a signed
  disclosure that may omit a backup holding the subject's data while
  claiming to enumerate every affected one. Under **Article 17** it
  names which KEKs to shred — so a backup omitted from it keeps its
  KEK, the subject's data *survives the erasure request*, and there is
  a signed artefact on file saying the request was handled.

  Skipping is still right; one corrupt manifest must not abort a
  compliance scan. The count is now recorded as `manifests_unreadable`,
  rendered with an explicit warning that the enumeration is incomplete,
  and **covered by the signature** so it cannot be stripped from a
  report that carried it.

  It is signed only when non-zero, which keeps the 24-month
  compatibility commitment exact: a clean report produces byte-identical
  signing input to one written before the field existed, so every stored
  report still verifies. A golden test pins those bytes — signing the
  field unconditionally would silently invalidate every stored Article
  15 disclosure, and no sign-then-verify test can catch that because
  both sides would agree on the new format.

  `dsa locate --deployment <typo>` is also now refused: it would
  otherwise walk nothing and mint a signed report enumerating zero
  affected backups, which under Article 17 is the instruction to shred
  nothing, filed as evidence.

- **Six functions that choose a backup discarded unreadable manifests
  silently — and a guard so there is no seventh.** A manifest that fails
  verification yields no timestamps and cannot be ranked, so a picker
  that drops it either returns a *different* backup or reports that none
  exists. Both were happening:

  | function | what it did |
  |---|---|
  | `restore.ResolveLatest` | "latest" resolved to an older backup |
  | `restore.ResolveBackupForTime` | PITR seeded from further back |
  | `timetravel.pickBackupForTarget` | seed chosen, then "no backup that far back" |
  | `verify`'s `pickLatestBackup` | verified an older backup as "latest" |
  | `recovery drill`'s picker | drilled an older backup than the newest |
  | `partial`'s two resolvers | "no backups for deployment" over a populated one |

  The first three were fixed in earlier commits, one at a time, before
  the shape was recognised. This closes the remaining three plus the two
  `simple` guided flows, whose menus quietly omitted backups and whose
  empty-state message read "no backups to restore" over a deployment
  whose backups merely failed verification — the worst place for it,
  since that flow's users are least placed to second-guess it.

  The guard is deliberately narrow. Reporting and aggregation walks
  (`cost`, `forecast`, `fleet search`, the compliance sections) may skip
  an unreadable manifest without ceremony: they summarise a population
  and one missing row is not a different answer. It fires only on
  selector-shaped functions, where the skipped manifest is not a missing
  row but possibly *the answer*. Widening it to every consumer flags 19
  legitimate sites, which is how a guard earns an exemption list longer
  than its findings and then gets deleted — pinned as a test case.

- **`timetravel` chose its seed backup by silently discarding manifests
  it could not read, and then misdescribed why.**
  `pickBackupForTarget` is the third copy of "find the newest backup at
  or before X" in the tree; the other two at least tracked a skip count,
  while this one had `if lerr != nil || mm == nil { continue }` with no
  bookkeeping at all. Two distinct wrong answers followed.

  If the manifest closest below the target was the unreadable one, an
  **older** seed was chosen and nothing said so — PG then replays more
  WAL to reach the requested moment, in the feature whose entire purpose
  is "show me the database as of moment X".

  If **every** manifest was unreadable, the error read *"no committed
  backup of `db1` is at-or-before `<time>`"* — telling the operator no
  backup exists that far back, when backups exist and merely could not
  be verified. That sends them to conclude their retention window is too
  short and stop looking, which is the opposite of the truth.

  Skips are now counted and surfaced on the session
  (`seed_skipped_manifests`, rendered by `timetravel create`), and the
  no-usable-seed error says which of the two situations it is. A
  manifest whose `stop_lsn` will not parse counts as unevaluated rather
  than as "stops past the target" — `Manifest.Validate` accepts a
  malformed `stop_lsn` (it compares LSNs only when both parse), so such
  a manifest verifies and commits cleanly and the branch is reachable.
  Manifests legitimately filtered for being newer than the target are
  *not* counted: they were read and evaluated, and counting them would
  make every ordinary session warn.

- **GC's tombstone set was keyed on the backup ID alone, so a
  tombstone in one deployment suppressed a live manifest in another.**
  `CollectReferences` built the set from
  `manifests/<dep>/backups/<id>/manifest.json.tombstone` using only the
  id, then skipped any live manifest whose id was in it. A live
  manifest in a different deployment sharing that id therefore dropped
  out of the reference set — its chunks looked unreferenced, and
  `repo gc --apply` would delete the data of a backup nobody deleted.

  Nothing enforces the relationship this relied on: `Manifest.Validate`
  requires `BackupID` and `Deployment` each to be non-empty and never
  compares them. The runner's generated ids
  (`<deployment>.<type>.<ts>.<rand>`) make a collision impossible in
  normal use, so this is a latent invariant rather than a live
  regression — but the safety of the most destructive path in the
  repository rested on a naming convention, two lines below a comment
  claiming "silent data loss is impossible".

  The key is now deployment-scoped, which makes the property structural
  and imposes no id format, so custom or legacy ids written by an
  integration keep working.

- **One unreadable object decided the cluster's WAL segment size.**
  `scanWALSegments` derives every segment *number* from
  `wal_segment_size` (`segNum = logID * 4GiB/size + segInLog`), and it
  learned that size by opening exactly one manifest — whichever the
  backend listed first — falling back silently to the 16 MiB default if
  that single `Get`, read or parse failed. A transient 503 or one torn
  object therefore decided the numbering for the whole command.

  The fallback is not a small error. On a 64 MiB cluster, assuming
  16 MiB spreads consecutive segments across a 256-stride grid, so
  `wal audit` reports a fabricated 192-segment gap at every log-id
  boundary — exit 9 plus a `wal.gap_detected` event written into the
  audit chain, on every cron run. On a 1 MiB cluster the assumption
  *collides* distinct segments onto one number, which can **mask a real
  gap** — the worse direction, and silent.

  The size is cluster-wide and constant, so any readable manifest
  answers it; several are now probed (bounded, since it answers a
  constant). When none can be read the command refuses rather than
  presenting the default as a fact. A manifest that parses but records
  no `segment_size` stays a legacy manifest, where the default is the
  right and historical answer — refusing there would break every repo
  written before the field existed.

- **The `wal audit` test fixtures had never produced a parseable
  manifest.** `plantWALSegment` wrote `"schema":
  "pg_hardstorage.walsink.v1"`; the constant is
  `"pg_hardstorage.wal_segment.v1"`. Every fixture manifest was
  rejected, so the entire `wal audit` suite had been exercising the
  "no manifest could be read" fallback rather than the normal path —
  invisible for as long as the fallback happened to guess the same
  16 MiB the fixture used. The fixture now builds a real manifest.

- **`integrity run --deployment <typo>` minted a signed attestation
  that checked nothing.** Same trap as `kms verify` and `repo replicate
  verify`, but the sharpest instance: the result is not merely printed,
  it is signed with the operator's key and persisted under
  `integrity/runs/<id>.json` — the artefact the command's own help
  describes as how "an auditor can prove the repo was intact at any
  historical attest time". An unknown name walked nothing, reported
  `Total: 0` with no failures and `StatusOK`, and that clean
  attestation was durably stored.

- **`audit verify-anchor` asked the event whether it had been
  tampered with.** The command's whole purpose is proving the local
  chain has not been rewritten since it was externally witnessed. It
  compared `anchor.ChainHeadHash` against `ev.Hash` — a field read out
  of the stored JSON. Rewriting an event's content while leaving that
  field at the anchored value therefore passed:

      before rewrite:  VerifyAnchor ok=true
      action changed:  VerifyAnchor ok=true   mismatch=""
                       VerifyChain  ok=false  hashMismatches=1

  `VerifyChain` recomputes and caught it; `VerifyAnchor` did not. The
  externally-witnessed check — the strongest claim the system makes —
  was weaker than the internal one.

  The hash is now recomputed before either comparison, and the two
  failures stay distinct: an event that does not hash to its own
  recorded value has been *rewritten in place*, while one that is
  self-consistent but differs from the anchor is *not the event that
  was witnessed*. They point at different investigations.

- **`audit verify-bundle` claimed to check the chain and did not.** Its
  own help text read *"Asserts the bundle's ed25519 signature is valid
  **+ the chain segment is contiguous**"*. Only the first half existed:
  the command verified the signature, schema, algorithm and signer
  fingerprint, and never opened `events.ndjson`. It then printed
  `✓ Bundle verified` alongside the manifest's head hash — a value it
  had compared against nothing.

  The signature proves the tarball is the one the key holder produced.
  It says nothing about whether the events inside form a valid chain,
  so a bundle exported from an already-broken chain verified clean and
  the auditor receiving it was told the segment was contiguous.

  The data was always in the bundle; the design left the walk to a
  human — *"An auditor walks events.ndjson and asserts each event's
  prev_hash matches the prior event's hash"*. It is now done in code.
  Every event is re-hashed (a mismatch is a hard failure regardless of
  filters), and prev_hash linkage is checked wherever the segment is
  sequence-contiguous.

  A filtered export holds a genuinely non-contiguous slice, so linkage
  cannot be asserted from it. That is reported as what it is rather
  than claimed as contiguity or condemned as a break — blessing a
  broken bundle and condemning every filtered one are both wrong, and
  each is pinned by its own test.

- **The audit chain could not detect the most obvious tamper.**
  `VerifyChain`'s checks are all internal to the events that are still
  there: each event's hash recomputes, each `prev_hash` matches the
  prior event's hash, each event sits in the shard its scope implies.

  Deleting an event in the *middle* therefore surfaces immediately —
  event N+1's `prev_hash` is left dangling. Deleting the events at the
  *end* leaves nothing dangling: the remainder is a perfectly valid,
  shorter chain, and every check passes. Measured on a six-event chain
  with the last two event files removed:

      intact:     checked=6 ok=true breaks=0 mismatches=0
      truncated:  checked=4 ok=true breaks=0 mismatches=0 misfiled=0

  That is the easiest tamper there is, and the one with the clearest
  motive: the events worth deleting are the ones recording what you
  just did, and those are always at the end. `audit verify-chain`
  answered `ok`.

  The head pointer is the only record of where the chain reached, so
  the tail is now checked against it — including the case where the
  head event was *replaced* with self-consistent content, which no
  internal check can see because there is no following event to
  disagree. Deleting the pointer as well does not restore the clean
  verdict: a missing pointer on a non-empty shard is itself a finding,
  because the check could not run and "could not run" is not "passed".
  The comparison is on highest *sequence*, not on event count — WORM
  retention prunes the oldest events while sequences climb, and a
  count-based check would fire on every pruned chain in the fleet.

- **`audit verify-chain` reported findings it had computed but never
  showed.** `Misfiled` — the relocated-event tamper signal — was
  computed by `VerifyChain` and dropped on the floor by the CLI body.
  A chain failing only that check exited 9 with a message reading
  "0 hash mismatch(es), 0 chain break(s)": the operator was told
  verification failed and shown nothing that failed. All finding
  classes are now carried into the body, the text renderer, and the
  error summary.

- **`partial inspect` answered "yes, 0 bytes" for a table it could not
  extract.** The command exists to answer, in its own package doc's
  words, *"would my partial restore work, and how big is it?"* — before
  the operator commits to the restore. It resolves each table's
  relfilenode against the **live** catalog and matches that path
  against a **backup's** manifest, and those two disagree whenever the
  relation was rewritten after the backup was taken: `VACUUM FULL`,
  `CLUSTER`, `TRUNCATE`, a rewriting `ALTER TABLE`. All routine.

  When they disagreed, no `FileEntry` matched and the mapping was left
  at `heap_bytes: 0, heap_chunks: 0, heap_segments: 0,
  not_found: false` — reported as a table that *is* in the backup and
  happens to be empty. `partial restore` already learned to call this
  `NotInBackup`; the view an operator consults **first** still said the
  restore would work.

  The mapping now carries `not_in_backup`, rendered both as a row
  marker and a summary line naming the likely cause and the two
  remedies (an older backup, or `--relfilenode-map`). The
  discriminator is segment count, not byte count: an empty table still
  has a heap file in the manifest, so keying on bytes would flag every
  empty table and send operators chasing a rewrite that never happened.

- **The bit-rot scrub examined the same chunks on every run, forever.**
  Both scrub commands describe themselves as sampling —
  `repo scrub` "samples N% of the repo's referenced chunks", default
  `--sample-percent 1`, recommended "for hourly cron"; `repair scrub`
  "samples N chunks (default 1000)". Neither did.

  The walk is fully deterministic (deployments sorted, manifests in key
  order — which is chronological — chunks in file order) and it simply
  stopped once `limit` chunks had been sampled. So every run re-hashed
  the identical prefix: at the documented default, the **oldest backups
  of the alphabetically-first deployment**, hour after hour. The newest
  backups — the ones an operator would actually restore from — were
  never scrubbed at all, and neither was any other deployment. Bit rot
  outside that fixed slice was invisible to the only tool whose job is
  to find it, while the output reported a sample percent that reads as
  rotating coverage.

  Runs now advance through the repo, one window per hour, so
  `ceil(total/limit)` runs cover every referenced chunk exactly once —
  about four days at the documented 1%-hourly default. `--full` and any
  run whose limit already covers the repo are untouched, and the chosen
  window is reported so an operator can watch coverage advance.

- **A scrub that could not read a single manifest reported a clean
  repo.** Found while building the fixture for the rotation fix above:
  an early version signed its manifest with an ad-hoc keypair, so the
  manifest walk rejected it, skipped it, and the scrub returned
  `sampled 0, mismatches 0, err nil` over eight referenced chunks — a
  clean bill of health for a repo it had never looked inside. The skip
  itself is right; the silence was not. The old comment reasoned that
  unreadable manifests "will surface in other tools (verify, list)",
  which is true and beside the point: the operator running scrub is
  running it *as* their integrity check. Unverifiable manifests are now
  counted, reported, and exit `verify.scrub_unverifiable_manifests`.

- **The dedup-vs-GC commit gate claimed a guarantee it did not
  deliver.** `verifyAdoptedChunks` re-Stats every chunk an incremental
  backup deduplicated against rather than wrote, and refuses the commit
  if one is gone. Both its header and its call site state the property
  in absolute terms — *"Both are timing guards; this one is not —
  whatever the interleaving, a manifest only commits over chunks that
  were present after the last of them was adopted."*

  That was not true. A `Stat` failing for a reason **other** than
  not-found — a 503 storm, a throttled bucket, which is precisely the
  condition under which a backup and a `repo gc --apply` are most
  likely to be racing — hit a branch that did nothing at all. The
  chunk's presence went unconfirmed, the gate returned `nil`, and the
  manifest committed as though fully verified.

  Proceeding is the right call and is kept: refusing would trade a
  *possible* gap for a certain one — no new backup at all. What was
  wrong is reporting a gate as passed when part of it never ran. The
  count is now returned and the run emits
  `backup.adopted_chunks_unverified` at Warning severity, and the two
  comments now say what is actually guaranteed. A not-found remains a
  hard refusal — that distinction is pinned by a test, since letting the
  new counter absorb it would swallow the exact failure the gate exists
  for.

- **`backup graph` invented a broken chain out of a corrupt manifest.**
  `BuildGraph` skips manifests that fail signature verification or
  cannot be read — right, since one corrupt manifest must not hide the
  rest of the topology, and `backup graph` is often the first thing an
  operator runs when something looks wrong. But the skip was silent, and
  silence here does not merely omit: it *fabricates*.

  A child whose parent was skipped gets no parent link, so it is
  reported as an orphan. With the parent manifest corrupted, the graph
  emitted:

      critical  chain.orphaned_incremental
      incremental "db1.incremental_lsn…" references parent
      "db1.full.f…" which is not present in the visible set
      → the parent has been deleted (or never committed) …
        Check `list --include-deleted` or `repo audit`

  The parent is present. It is sitting right there, merely unverifiable.
  The operator is sent hunting for a deletion that never happened,
  instead of at a manifest that fails signature verification — the wrong
  repair, and the wrong urgency.

  The graph now carries `unreadable_count` and records a critical
  `chain.manifests_unreadable` finding, deliberately appended *before*
  the orphan findings an incomplete graph manufactures, so the
  explanation is read ahead of the symptom.

- **The PITR time-target resolver had the same silent skip, and it
  bites harder.** `ResolveBackupForTime` answers "the *latest* backup at
  or before the target" — the seed PG replays forward from — and skipped
  unverifiable manifests exactly the way `ResolveLatest` did, using the
  count only to decide whether *every* manifest had failed.

  Here the skipped manifest may be precisely the one that would have
  won: the closest seed below the target. Falling back to an older one
  is not a neutral substitution — PG then replays every WAL segment
  between that older `stop_lsn` and the target, which is a longer span,
  more time, and more chance of meeting a pruned or gap-recorded stretch
  of archive.

  It also corrupted the other half of the answer.
  `NoBackupBeforeTimeError` told the operator "the deployment has N
  manifest(s), but every one was taken AFTER your `--to` target" — a
  claim about the *deployment* derived only from the manifests that
  happened to be readable. That message now says what it actually knows
  and points at `repo check` first.

  `ResolveBackupForTimeDetailed` returns the skipped count
  (`ResolveBackupForTime` keeps its signature); `restore` warns before
  running and the agent's restore executor refuses, matching the
  `latest` path.

- **"Restore the latest backup" could silently restore an older one.**
  `ResolveLatest` ranks manifests by `stopped_at` and skips any that
  fail signature verification or cannot be fetched. Skipping is
  deliberate and stays — one corrupt old manifest must not stop an
  operator finding a newer good backup, least of all mid-recovery — but
  the skip was **silent**.

  A manifest that fails to verify yields no `stopped_at`, so it cannot
  be ranked, so it may have been *newer* than the winner.
  `restore <dep> latest` then restored an older backup while the
  operator believed they had asked for the newest, and nothing said
  otherwise. The failure is worst in exactly the case that causes it:
  the newest manifest being the corrupt one.

  `ResolveLatestDetailed` now returns the skipped count alongside the
  ID (`ResolveLatest` keeps its signature and behaviour, so the change
  is additive), and all five callers act on it — differently, because
  the right answer differs:

  - `restore` **warns and proceeds**, emitting
    `restore.latest_resolved_with_skips` at Warning severity before the
    restore runs. Recovery must not be blocked by a metadata anomaly.
  - `standby create`, the agent's restore executor, and
    `backup --incremental-from=latest` **refuse**. None is an emergency
    path, and each would otherwise bake the wrong choice in — a standby
    diverges silently and stays diverged, an agent restore has nobody
    watching, and an incremental's parent anchors the whole chain.
  - The agent's verify executor **proceeds but records the count**:
    "the latest backup verifies" and "the latest *readable* backup
    verifies" are different results, and the second is a finding.

  The count cannot be narrowed to "only the ones that might have been
  newer" — establishing that would mean reading the manifest that just
  failed to read.

- **`backup undelete` reported "verified and restored" when the
  verification had not run.** Undelete re-checks the manifest's chunks
  *after* the marker flip, because the pre-flight ran while the backup
  was still hidden and a concurrent `repo gc --apply` sweeping in that
  window is the whole reason the second check exists.
  `CheckChunkExistence` is careful about the difference between "the
  chunk is gone" and "I cannot reach the backend" — on a real backend
  error it refuses to guess, because "answering missing would be
  wrong". Undelete then threw that distinction away:

      recheck, rcErr := ms.recheckResurrected(ctx, m)
      if rcErr != nil {
          // Transient verification failure is not evidence of loss
          return true, nil
      }

  A backend error came back as a plain success. The operator saw
  `restored: true`, the audit chain recorded a resurrection
  indistinguishable from a checked one, and nothing anywhere said the
  integrity gate had been skipped. The justification — "the chunks were
  present moments ago" — is the pre-flight's evidence, which is exactly
  the reasoning the surrounding comment rejects.

  The manifest still stays live: rolling it back means another write to
  the backend that just failed, and a half-undone undelete is worse
  than a visible one. What changed is that the caller is told. Undelete
  returns a new `UndeleteUnverifiedError` — deliberately distinct from
  `UndeleteChunksMissingError`, since "the chunks are gone" is terminal
  without `--force` while "I could not find out" is a retry — and
  `backup undelete` records the resurrection, stamps
  `chunks_unverified` on the result body and the audit event, and then
  exits `verify.undelete_unverified` rather than 0.

- **A `--deployment` filter that matched nothing produced a clean
  verdict.** `kms verify` and `repo replicate verify` both scope their
  walk by building a key prefix out of the flag —
  `manifests/<deployment>/backups/` — so an unknown name lists nothing,
  every counter lands on zero, nothing is classified as broken, and the
  command exits 0. `kms verify` printed the operator's own typo back as
  the scope it had checked; `repo replicate verify` answered
  `consistent` — "the replica has everything" — having compared
  nothing. A compliance job pointed at a renamed or retired deployment
  reports green forever, which is the worst failure mode a scheduled
  check can have: it is indistinguishable from working.

  Both now validate the name against the repo's deployments before the
  walk and refuse an unknown one with `usage.unknown_deployment`,
  listing the real names so a typo is obvious. The check is on the
  NAME, deliberately, and not on the resulting count — zero manifests
  is also the correct answer for a deployment that exists and has had
  every backup tombstoned, and refusing on an empty walk would break
  that legitimate run. It is not extended to `--kek-ref`: for the
  post-rotation audit that flag serves ("what is still wrapped under
  the old ref?"), zero matches is the success condition.

  Listing commands (`audit search`, `forecast`, `compliance`) are
  deliberately left alone — an empty filtered view is a legitimate
  answer there and no pass/fail is claimed.

## [1.3.5] — 2026-09-01

### Fixed

- **Retention deleted a backup precisely because it could not tell how
  old it was.** Every policy dates a manifest by `stopped_at`, and the
  zero time is not a date — it is the absence of one. Read as a date it
  means year 1, i.e. infinitely old, which is the worst possible
  reading for the one operation in this package that destroys data:
  `SimplePolicy` put it before any cutoff and `CountPolicy` sorted it
  last past `keep_fulls`, so both selected it for deletion. (GFS gave
  it a year-1 bucket of its own and kept it — accidentally, not on
  principle.)

  `Manifest.Validate` does not require `stopped_at`, and it runs only
  at commit, so a manifest in this shape can be committed and is never
  re-checked afterwards. The rest of the tree already takes the
  conservative side of exactly this question — `wal prune`'s keep-floor
  treats an unknown `created_at` as too-new-to-delete, and the
  recovery-window and reporting paths all guard with `IsZero`.
  Retention was the outlier, and it is the destructive one.

  A single guard in `finalize` — the choke point every policy runs
  through, including any added later — now keeps an undatable manifest
  and records the reason `undatable`, so `rotate --dry-run` shows the
  operator the backup and prompts them to find out why it has no stop
  time. Datable backups outside the window are still deleted; the
  guard does not turn retention off.

- **A restore's integrity gate reported success after checking zero
  files.** `verifybackup.Verify` is a loop over the PG
  `backup_manifest`'s file list, so a manifest that parses, carries a
  version and lists no files ran to completion with
  `files_checked: 0` and no error — and both restore call sites turned
  that into a `verifybackup_ok` event. The restore's only in-process
  integrity check announced a pass over a datadir it had never opened.

  The reachable path is the chain restore. It reads `backup_manifest`
  from `pg_combinebackup`'s *output* — a file written by an external
  tool during that very run, not a signed artefact — and the gate's job
  is stated as "catching a missing / truncated / corrupted file the
  merge produced". A merge broken enough to emit a degenerate manifest
  is exactly the case that slipped past.

  `Verify` now refuses a zero-file manifest with a distinct
  `ErrEmptyManifest`. No real cluster produces one (a PG datadir's
  manifest lists hundreds of files), so refusing costs nothing; the
  shape only appears when whatever wrote it is broken. An *absent*
  manifest stays a skip — legacy backups predate the field — and the
  two sentinels are deliberately kept distinguishable, since the
  restore paths treat one as a skip and the other as
  `restore.verifybackup_empty_manifest`.

  The vacuous-pass path had no test coverage at all, which is why it
  went unnoticed: no existing test broke when it was closed.

- **The repository KEK could be handed out before it was safely on
  disk.** `LoadOrGenerateKEK` generated the key, wrote it, fsynced it —
  and closed the file with a bare `defer f.Close()`. Close(2) is where a
  delayed-allocation, quota-bound or network filesystem finally reports
  ENOSPC/EDQUOT for writes the kernel accepted earlier, and that error
  was discarded. It also never fsynced the keyring directory, so the
  newly-created `kek.bin` dentry could be lost outright to a power cut.

  The consequence is the worst one this project has: the function
  returns the KEK *in memory*, the caller immediately uses it to wrap
  the shared DEK, and every chunk of the backup is sealed under it. If
  the on-disk copy never landed, that backup is encrypted with a key
  that exists nowhere — and nothing detects it at the time. The backup
  verifies, the manifest commits, the operator gets exit 0. The loss
  surfaces at the one moment it cannot be tolerated. Both the Close and
  the directory fsync are now checked, and `ShredKEK` fsyncs the
  directory after the unlink so a crypto-shred is durable too.

  Two smaller instances of the same shape went with it: the reproducer
  bundle writer (`WriteToFile`) and the testkit soak's
  `events.ndjson` — both could report success over a truncated file.

  A second AST guard in `internal/fsutil` now fails the build when a
  file opened for writing has its Close *only* deferred and discarded.
  It is scoped tightly to that shape, so the legitimate neighbours stay
  quiet: a writer handed to its owner (`checkpoint.NewWriter`,
  `cef.Sink`), a Close on a failure path that is already returning the
  error, and the deferred-capture-through-the-named-return idiom the
  restore materialisers use all pass. The guard did not exist for the
  rename fix above because a `create` has no rename to catch.

- **Seven hand-rolled atomic writes never fsynced the parent
  directory, so their renames could be lost to a power loss** — among
  them the manifest-signing keypair and the installed KEK. POSIX
  `fsync(fd)` flushes a file's data and inode but *not* the parent
  directory's dentry list, so `rename(2)` can be reported as successful
  and still vanish across a hard reboot. `internal/fsutil` exists
  precisely so call sites don't re-implement that dance; seven of them
  re-implemented it anyway and every copy dropped the same final step:

  - `internal/backup/keystore` — the Ed25519 manifest-signing keypair.
    Lose those two renames and the next `LoadOrGenerate` produces a
    *different* key, so every manifest signed with the old one stops
    verifying. Lose only one of the two and the tool refuses to start
    at all ("manage the pair together"). The keyring directory's own
    creation is now durable too — fsyncing files inside a directory
    that is itself not on disk buys nothing.
  - `keyring install` — copied the private key, KEK and public key with
    `io.Copy` and never called `Sync` at all. A truncated private key
    is worse than a missing one: both halves look present, the PEM
    fails to parse, and the agent refuses to start.
  - `restore` chain finalize — the completed `pg_combinebackup` datadir
    is moved into place with one rename; nothing flushed the parent.
  - `restore` resume checkpoint, `simple` deployment state, and the
    `simple setup` rewrite of the operator's `pg_hardstorage.yaml` —
    the last two also used `os.WriteFile`, which fsyncs nothing, so a
    crash could leave the previous config gone and a zero-length file
    in its place.
  - `internal/llm/history`, whose comment claimed "repo-grade
    atomicity".

  Six copies of one omission is a missing guard, not six mistakes, so
  the fix ships with one: an AST check in `internal/fsutil` fails the
  build if any function under `internal/` or `cmd/` calls `os.Rename`
  without also syncing a directory. It is deliberately coarse — it
  cannot prove the *right* directory was synced, only that the author
  considered it — and carries a short exemption list with reasons.

- **Air-gapped mode made the SFTP and SCP storage backends unusable.**
  `Policy.EndpointAllowed` refuses unrecognised URL schemes before any
  host classification runs, and `sftp`/`scp` were missing from the
  recognised list — but both backends hand it their whole repo URL
  (`sftp://host/path`). So with `airgap.mode: strict` every SFTP and SCP
  repo was refused outright, including hosts the operator had put in
  `airgap.allowlist`, and including RFC1918 addresses:

      sftp://10.0.0.5/backups
      airgap: endpoint not allowed in air-gapped mode: scheme "sftp"
      is not recognised by the air-gap policy

  while that same error told the operator to "add it to
  airgap.allowlist or use a loopback/RFC1918 address" — two remedies
  that could not work. An air-gapped site pulling backups to an
  internal NAS over SFTP is a mainstream configuration for exactly this
  deployment shape, so the combination that failed is the likely one.
  The refusal was fail-closed, so this was never a security hole; it
  made a documented feature combination impossible.

  Both schemes now fall through to host classification, which is a
  *check*, not an allowance: a public SFTP host is still refused.
  Object-store schemes (`s3`, `gs`, `azblob`) are deliberately left
  unrecognised — their URL host is the bucket name, not a network host,
  and those backends already submit their real https endpoint
  separately.

- **`retention.keep_for` in `pg_hardstorage.yaml` rejected the `d` and
  `w` units the documentation tells you to use** ([#54]). The CLI grew a
  day/week-aware duration parser for [#52] — because its own help text
  advertised `--keep-for 30d` and the flag refused it — but the YAML
  loader kept calling `time.ParseDuration`. So `rotate --keep-for 3d`
  worked while `keep_for: 3d` in the config did not:

      retention.keep_for "7w": time: unknown unit "w" in duration "7w"

  Four operator-facing documents show `keep_for: 30d`, so anyone
  following them hit it. The agent logged `task.add_failed` at
  **warning** and carried on, which meant retention silently stopped
  running for that deployment rather than failing loudly.

  The parser now lives in `internal/durationx` and is shared by the flag
  path and the config path, so they cannot drift again — `internal/
  schedule` could not import `internal/cli`, which is what made a shared
  parser impossible before. `schedule.every` and `patroni.interval` take
  the same parser: `every: 1d` is the natural way to write a daily
  schedule and failed identically. Every value that parsed before parses
  the same way; this only widens what is accepted.

  [#54]: https://github.com/cybertec-postgresql/pg_hardstorage/issues/54
  [#52]: https://github.com/cybertec-postgresql/pg_hardstorage/issues/52

- **The Postgres job backend never pruned finished jobs, so a
  configured retention silently did nothing.** `JobRegistry` sets a 24h
  `terminalRetention` for every backend and its sweeper asks the backend
  to prune via an optional-capability type assertion. Only the in-memory
  backend implemented it — added under "memory-leak audit #2" because
  its map would otherwise grow for the life of the process — so on the
  durable backend, which is the one that actually runs for months,
  `phs.jobs` kept every job ever dispatched and `WithTerminalRetention`
  was a knob with nothing behind it. `PGBackend.PruneTerminal` now
  implements the capability with semantics identical to the in-memory
  one, behind a partial index on terminal rows, and the shared
  `JobBackend` contract suite — which is what has kept the two backends'
  claim and completion paths in step — now covers pruning too, so a
  backend that omits it or gets the retention boundary wrong fails.

- **The logical CDC sink could silently drop records after an
  unacknowledged commit.** `commitManifest` treated `ErrAlreadyExists`
  at a batch's key as proof the batch was already archived
  ("Idempotent: a previous flush at this start_lsn already committed
  this batch"). `CommitExclusive` makes a single attempt and never
  retries, so that collision means an *earlier* flush wrote the key —
  and the stream kept delivering in between. Because a failed flush
  correctly retains its buffer and `start_lsn`, the retry carried the
  same start with **more** records; the collision was reported as
  success, `syncedLSN` advanced to the new end, and the buffer was
  dropped. The uncovered records were left in the CAS referenced by no
  manifest (so `repo gc` reaps them) while the slot's
  `confirmed_flush_lsn` moved past them and PostgreSQL released the WAL
  — gone from the archive, reported as archived. The trigger is ordinary
  for object storage: a PUT that lands server-side then fails on the
  response. The sink now confirms the existing manifest covers at least
  this batch before accepting the collision, and otherwise refuses
  without advancing `syncedLSN` or dropping the buffer — a visible stall
  instead of silent loss.

- **Chain protection skipped unparseable manifests, so deleting a
  backup could orphan a live incremental.** The snapshot that answers
  "would tombstoning X orphan anything?" reads every live manifest's
  `parent_backup_id`; a manifest whose body would not parse was skipped
  with the reasoning "a malformed manifest can't have a usable parent
  reference". That answers whether the corrupt manifest is usable, not
  whether deleting something else would strand it — so its parent edge
  vanished from the graph, `descendants()` came back empty, and
  `backup delete` tombstoned an anchor with a live child sitting on
  disk. The child became a dangling `chain.broken_tombstoned` link,
  discovered at restore. The same function already failed closed when a
  manifest could not be READ, and `wal prune`'s frontier walk refuses to
  prune at all rather than risk deleting WAL an undecodable manifest
  still needs; unparseable was the odd one out. It now refuses too,
  naming the manifest and pointing at `repair manifest`.

- **`wal prune --keep-since` silently protected nothing when a segment
  manifest had no `created_at`.** The keep-floor answers "is this
  segment newer than the operator's cutoff?" from the manifest's
  `created_at`; an unknown timestamp skipped the branch entirely, so the
  LSN rule went ahead and deleted WAL the operator had explicitly asked
  to retain. `repo gc` already decided which way an unknown timestamp
  rounds, in the same repository for the same kind of decision — "When
  ModTime is the zero value (backend doesn't expose it) we
  conservatively treat the tombstone as YOUNG ... so silent data loss is
  impossible" — and the two deletion paths disagreed. Unknown now means
  kept, and the new `segments_kept_by_unknown_age` counter (additive)
  plus a text-output warning tell an operator why prune stopped
  reclaiming space instead of leaving them to infer it.

- **A corrupt `segment_size` in a WAL manifest crashed the commands
  that read it.** `SegmentsPerLog` is `4 GiB / segment_size`, and
  `SegmentFileName` takes `segNum % SegmentsPerLog(...)`. PostgreSQL
  caps `wal_segment_size` at 1 GiB so the quotient is never zero for a
  real cluster — but the value also arrives from stored manifests
  (`wal fetch` passes `Manifest.SegmentSize` straight through), and a
  manifest declaring more than 4 GiB made the quotient zero and panicked
  the process with "integer divide by zero". `wal list` and `wal verify`
  died on exactly the corrupt manifest they exist to inspect.
  `SegmentsPerLog` now floors at 1, and `wal fetch` refuses a manifest
  whose recorded segment size is not one PostgreSQL can have — the check
  `wal list` and the WAL inventory already applied.

- **Hardening: `CAS.HasChunk` could prime the dedup cache past the
  cross-DEK adopt guard.** `PutChunk`'s fast path returns "deduplicated"
  straight out of the in-memory positive cache without re-checking that
  the chunk is readable under this backup's DEK — sound only because
  every writer that populates the cache checks adoptability first.
  `HasChunk` did not: it cached on a bare `Stat`, which proves presence,
  not readability. A caller asking "is this chunk here?" before writing
  would have primed the cache with a chunk written under a different
  KEKRef's DEK, and the next `PutChunk` would deduplicate against it —
  committing a manifest referencing chunks it cannot decrypt, so the
  backup exits 0 and fails only at restore. **No code path called
  `HasChunk`, so no release was affected**; the door was shut by
  accident rather than by design, and is now shut by construction.

- **`audit verify-bundle` decompressed an untrusted archive without any
  bound.** The command is pointed at a file the operator *received* — an
  auditor's copy, a partner's export, evidence attached to a ticket —
  and it piped `gzip.NewReader` straight into `tar.NewReader`, read
  every entry with an unbounded `io.ReadAll`, and held them all in a
  map. A few-megabyte tarball expanding to hundreds of gigabytes, or one
  carrying millions of tiny entries, exhausted the machine running the
  verification. A path-traversal check was already present, so hostile
  input had been considered; the size dimension had not. The
  repo-bundle importer has carried entry-count, per-entry and
  whole-bundle caps since input-validation audit #4 — this sibling path,
  the one that takes files from outside, now has the same. The limit
  rides on the *decompressed* stream rather than the file, because tar
  headers are attacker-controlled and a file-size bound does not
  constrain what a bomb expands to.

- **`partial restore` reported success after extracting nothing when a
  table had been rewritten since the backup.** A table's relfilenode is
  resolved against the *live* catalog (`pg_relation_filepath` on a real
  connection) while its files come from the *backup*, and the two
  diverge the moment the relation is rewritten — VACUUM FULL, CLUSTER,
  TRUNCATE, a rewriting ALTER TABLE. The family walk then looked up a
  path the manifest does not contain, found nothing, and returned no
  error: the operator asked a recovery tool to extract a table, got an
  empty target directory, and an exit code saying it worked. The only
  signal was `files_written: 0`, against a result that otherwise read as
  clean. The new `not_in_backup` field reports it — kept distinct from
  `not_found`, which means the table is absent from the catalog and has
  a different remedy — and the text output names the cause and the two
  ways out (an older backup, or the historical relfilenode via
  `--relfilenode-map`). A heap that lands while its TOAST relfilenode is
  missing is reported too: that one restores a table looking populated
  with every out-of-line value gone. The command now also exits non-zero
  in that case, so a scripted `partial restore && <use the data>` does
  not proceed over an empty target directory — the same reasoning
  `repo replicate` carries. A table missing from the *catalog* keeps its
  existing exit-0 behaviour, which is separately tested.

- **`partial restore` listed the files it wrote in map-iteration
  order**, so the reported `heap_files`/`toast_files` and the order
  segments were written to disk changed between runs over the same
  backup. Now sorted.

### Security

- **`jit list` could report a revoked break-glass token as active.** The
  revocation lookup dropped its error — `revoked, _ := s.IsRevoked(...)`
  — so a failed probe defaulted to "not revoked" and the entry's
  effective status came back `active`. Because the status filter runs on
  that value, `jit list --status active` would list a token whose
  revocation could not be confirmed alongside genuinely live ones. That
  is the surface an operator uses to confirm a revocation took effect
  during an incident, and it failed in the permissive direction.
  Enforcement was never affected — `VerifyAt` propagates the same error
  and refuses the token — which is why the reporting gap could sit here
  unnoticed. Entries now carry `revocation_unknown` and report status
  `unknown` rather than a status that implies the token is usable.

- **`threshold roster list` / `roster show` rendered a planted roster
  identically to a legitimate one.** Both fetched without a trust
  anchor, so a roster an attacker wrote into the repository — their own
  keypair, their own members, their own threshold — displayed exactly
  like one the operator created. Each entry now carries `trusted`, and
  the text output labels it. Deliberately NOT fixed by anchoring the
  fetch: `RosterStore.Get` fails for an untrusted roster and `List`
  skips entries whose `Get` fails, so anchoring would have silently
  omitted the planted roster from the very command an operator would use
  to spot it. Showing it labelled is the useful behaviour; hiding it is
  not. A regression test covers that specific wrong turn.

- **`threshold attest show` reported "quorum met" under a roster the
  operator never created.** The three read paths that consult a roster
  are `attest sign`, `attest verify` and `attest show`. The first two
  anchor the roster to the local operator key — `attest verify` even
  carries the reasoning: *"a 'quorum met' verdict is only meaningful
  under a roster this operator created. A forged roster (even one whose
  signatures all check out against its own members) must not verify as
  satisfied."* `attest show` computes and prints the same `quorum_met`
  verdict and fetched its roster with no anchor at all. Someone able to
  write to the repository plants a self-consistent roster — their own
  keypair, themselves the sole member, threshold 1 — signs an
  attestation under it, and the command an auditor runs to *check* the
  attestation confirms it. `sign` and `verify` each had a forged-roster
  test; `show` had none. It is now anchored like its siblings, and
  because it is also a forensics tool it still renders — but marked
  `roster_untrusted`, with every signature unverified and no verdict
  claimed. Enforcement was never affected: the attestation gate that
  actually blocks destructive operations always set the trust anchor.
  This was the human-facing verification surface.

- **Repository object reads are now bounded in `internal/repo`,
  `internal/wal/inventory`, `internal/wal/timeline` and
  `internal/wal/gapstate`.** The project already refuses unbounded
  `io.ReadAll` on objects pulled from a repository — `internal/backup`
  caps manifests, the CAS caps chunk envelopes, `basebackup` caps the
  streamed manifest, each citing an input-validation audit. Those four
  packages never got the treatment, not by decision but because
  `internal/backup` imports `internal/repo`, so they could not reach
  `backup.ReadAllLimited` without an import cycle — and they are exactly
  the packages that walk EVERY object in a repository (gc reference
  collection, replication, bundle export, WAL pruning, archived-LSN
  inventory). One oversized object under `manifests/` — a misdirected
  `aws s3 cp`, which `repair index` already documents as a real way that
  happens — would OOM the whole sweep. `storage.ReadAllLimited` now
  lives below all of them; metadata reads are capped at 1 GiB (matching
  `backup.MaxManifestBytes`) and chunk-body reads keep their existing
  256 MiB envelope ceiling. A follow-up pass closed six more in
  `internal/pg/walsink` (the split-brain verification reads) and
  `internal/audit` (events, head pointers and anchors — an oversized
  object under `audit/` would have OOM-ed `audit verify`, the command
  whose job is to tell an operator whether their audit log is intact);
  the auxiliary-file read uses walsink's own documented
  `MaxAuxiliaryFileSize` rather than the generic cap.

- **`wal prune` reported "Bytes deleted" for bytes it does not delete.**
  The command removes WAL segment *manifests*; the chunks stay until
  `repo gc` runs, so immediately after a prune every one of those bytes
  is still on disk. The figure is also the plaintext sum of
  `ChunkRef.Len`, while chunks are stored compressed and enveloped, and
  chunks are content-addressed so one still referenced by a live segment
  is never removed at all — the number over-stated the saving in three
  independent directions while implying it had already happened. An
  operator could decide not to expand a volume on the strength of it.
  The `bytes_deleted` JSON field keeps its name and meaning under the
  schema commitment and is now documented; the text output reports it as
  logical WAL unreferenced, with the chunks still on disk.

- **A corrupt WAL-gap record made the PITR gap pre-flight fail open.**
  `gapstate.List` skipped any gap object whose body would not parse and
  returned success, so `preflightWALGap` — the guard that refuses a
  restore whose target lands inside a known WAL gap — saw "no gap" and
  admitted the restore. PostgreSQL cannot distinguish a hole in the
  archive from its end, so it ends recovery at the hole, promotes, and
  reports success arbitrarily far behind: exactly the silent-truncation
  failure that guard exists to prevent. The skip was justified in the
  source with "doctor will surface the corruption via the audit-chain
  integrity check separately", which was not the case — nothing walks
  `wal/<deployment>/gaps/` for parseability. `List` still skips (one
  corrupt record must not black out `wal gaps`), but the new
  `ListUnreadable` reports how many were excluded, and the restore
  pre-flight now emits `restore.gap_state_unreadable` naming the count,
  so an operator learns the check ran against an incomplete picture.

- **`repo bundle export` did not fsync the parent directory.** The
  bundle's contents were synced and its close error checked, but the
  directory entry was left non-durable, so a crash immediately after the
  command reported success could leave no bundle at all — and a repo
  bundle is the air-gap artefact created precisely to survive losing the
  repository. `audit export-bundle` already synced the parent for this
  reason; this path was the odd one out.

- **Two more map-ordered outputs made identical runs disagree.**
  `verify`'s `Result.Algorithm` rendered a mixed-checksum backup's
  algorithm set in map order, so the same verification reported
  `mixed:SHA256,CRC32C,SHA512` on one run and
  `mixed:SHA512,SHA256,CRC32C` on the next — evidence recorded by a
  restore that cannot be diffed against itself. And `config check`'s
  "did you mean" suggestion resolved edit-distance ties, and its
  substring fallback, by whichever candidate map iteration happened to
  reach first, so two operators typing the same config typo were pointed
  at two different settings. Both now order their candidates.

- **`backup graph` rendered differently between identical runs when the
  chain contained a cycle.** The cycle breaker's own comment promised a
  "deterministic break point", but detectCycles chose its DFS entry
  points by ranging a map, so which member of a cycle was reported as
  its representative was a coin flip — measured on a 3-cycle, 200 runs
  over identical input named "a" 88 times, "b" 62 and "c" 50. The
  representative decides which back-edge is dropped, hence which node
  becomes a root, hence every descendant's depth, hence the dot and
  markdown renderings; and the `chain.cycle_detected` finding names a
  backup ID in its remediation text, so two operators inspecting the
  same corrupt repository were told to inspect two different backups.
  Entry points and the break loop are now ordered by backup ID, making
  the representative the sorted-first member of each cycle.

- **`repo replicate` counted manifest-replica copy failures nowhere, so a
  destination missing its entire disaster-recovery layer reported clean.**
  Replica sidecars (`manifests/_replicas/<id>.manifest.json`) are copied
  best-effort — a failure there is deliberately not a primary-replication
  failure — but the failure was recorded only in the per-key `failures`
  list, which is capped at 50. A run in which every sidecar failed
  therefore reported `manifests_failed: 0` with 50 truncated entries,
  and `repo replicate` printed `✓ replication clean` directly above
  fifty failure lines, while the destination held zero manifest
  replicas — the redundancy `repair manifest` recovers a corrupt primary
  from. A new unbounded `manifest_replicas_failed` counter (additive;
  existing fields keep their meaning) restores the documented posture
  that only per-key detail is capped, and the text output now names what
  was lost and states the true failure total instead of labelling a
  truncated list "First 50 failure(s)".

- **`approval status` no longer panics on a malformed approval record.**
  The status table abbreviated an approver's key fingerprint with an
  unguarded `KeyFingerprint[:12]`, but the Approvals slice is copied out
  of the on-disk request verbatim — no signature filter, no field
  validation — so a record whose `key_fingerprint` was shorter than 12
  characters (a truncated write, a hand-edited file, an empty field)
  crashed the command with an index-out-of-range. That is the command an
  operator runs to find out why a request is not approved, so it has to
  display the malformed record rather than die on it. Short fingerprints
  now render in full and an absent one is named explicitly.

- **`repair chunks` and `repair scrub` no longer drop their hash list
  silently.** The human-readable renderer printed the hashes only when
  there were 50 or fewer; past that it printed none and said nothing about
  the omission. A repository with 51 missing chunks therefore showed
  strictly *less* than one with 50 — the count, the words "this is a real
  corruption", and no way to tell a withheld list from an absent one. Both
  renderers now cap at 50 and state what they held back, pointing at
  `--json` for the full list (which always carried it). `repair scrub`'s
  mismatch list, previously uncapped, uses the same rendering.

## [1.3.4] — 2026-08-31

### Fixed

- **`azure-kv://` KEKs validate what the vault returns before storing it.**
  `WrapDEK` stored `resp.Result` unconditionally, so an empty or truncated
  vault response would have become the stored wrapped DEK — making every
  backup under it unrecoverable, silently, from write time on. Wrap output
  no longer than the plaintext is now refused, and `UnwrapDEK` requires a
  full-length DEK so a bad vault response is named directly instead of
  surfacing as repository-wide decryption failures. Completes the
  store-side posture already applied to the GCP (CRC32C) and PKCS#11
  (length identity) backends; AWS needs none (its SDK contract does not
  delegate response integrity to the client). The package's round-trip
  fixture also used a 30-byte "32-byte" DEK, which is why the missing
  length check went unnoticed — corrected to a real 32-byte key.

## [1.3.3] — 2026-08-30

### Fixed

- **Signed integrity-run and DSA-report digests are now length-prefixed,
  removing a canonical-encoding ambiguity — verification stays
  backward-compatible.** The signed bytes folded in a failure/affected-list
  digest that joined fields with `%s|%s|%s\n`; a field carrying `|` or `\n`
  (an err.Error() is routinely multi-line) let two different lists hash
  identically, so the signature did not unambiguously commit to its
  contents. New attestations sign with a length-prefixed digest; `VerifyRun`
  / `VerifyReport` accept either the new or the legacy encoding, so every
  attestation signed before this release still verifies.
- **A conf.d drop-in that overrides one retention/TDE/SLO field no longer
  drops the others.** `mergeDeployment` replaced these structs wholesale, so
  `retention: {keep_monthly: 60}` in an overlay zeroed the base's
  daily/weekly/yearly dimensions — which the agent's `defaultIfZero` then
  reverted to hardcoded defaults, silently weakening a base `keep_daily: 30`
  to 7 and pruning backups early. They now merge field-by-field, matching
  the drill-settings block that already did so for the same reason.

## [1.3.2] — 2026-08-29

### Fixed

- **TAP renderer: a newline in a test-point description can no longer inject
  test lines.** TAP is line-oriented (`ok/not ok N - desc`), and the
  description derives from an event's Op/Component; a CR/LF in it split one
  point into several, injecting fake `ok`/`not ok` lines that corrupt the
  pass/fail count a CI harness reconciles against the `1..N` plan.
  Descriptions are now kept to one line (CR/LF → space). The JUnit renderer,
  audited alongside, is safe by construction (`encoding/xml` escapes both
  the `message` attribute and `,chardata` body).

- **Markdown renderer: `DocURL` link targets are now scheme-gated like the
  HTML renderer's.** The markdown output emitted `[docs](<DocURL>)` with the
  raw suggestion URL, while the HTML renderer gates the *same* field through
  an http(s) allowlist — so markdown rendered in a browser turned a
  `javascript:`/`data:`/`file:` DocURL into a clickable XSS/exfiltration
  link. Non-http(s) schemes now render as inline code, matching HTML. The
  CSV renderer's formula-injection guard and the HTML renderer's escaping
  were audited in the same pass and are correct.

- **Email audit sink: CRLF in an event field can no longer inject mail
  headers.** The `Subject` line is built from the event's Component, Op and
  deployment name and written straight into the RFC 5322 header block with
  no CR/LF stripping, so a newline in a deployment name — e.g.
  `db1\r\nBcc: attacker@example.com` — forged arbitrary headers: a silent
  Bcc exfiltrating every incident mail, a spoofed From, or a split into the
  body. Header values are now sanitized (CR/LF collapsed to space) before
  emission. The third and highest-severity instance of the same
  manual-format escaping class as the CEF and syslog sinks.

- **Syslog audit sink: `]` in a structured-data value can no longer
  terminate the SD element early.** The RFC 5424 SD-PARAM block was built
  with Go's `%q`, which escapes `"` and `\` but not `]` — a printable byte
  it passes through — while the spec (§6.3.3) mandates escaping all three.
  A `]` reaching `component`/`op` closed the structured-data element
  prematurely: malformed SD / injection in a security feed, the same class
  as the CEF header fix. Values are now escaped per the RFC (`"`, `\`, `]`,
  plus newline/CR). Octet-counted TCP framing already protected the frame
  boundary; this protects the SD element within it.

- **CEF audit sink: newlines in a header field can no longer split one
  event into several.** `cefHeaderEscape` escaped `\` and `|` but not
  newline/CR, while the extension escaper (correctly) did — and CEF is
  line-oriented, so a newline reaching a header field (via an event's
  Component/Op, which form the CEF signature and name) split one audit
  record into multiple, i.e. event forgery / log injection in a security
  feed. The header now escapes newline/CR to match the extension path.
  Sibling notification sinks are JSON-encoded and escape control
  characters by construction; CEF was the only delimited-text format
  with manual escaping.

## [1.3.1] — 2026-08-28

### Fixed

- **`pkcs11://` KEKs refuse short HSM wrap output at store time.** AES-GCM
  ciphertext is exactly plaintext+tag, and PKCS#11 middleware's classic
  failure is a short output buffer returned without error — which, stored
  as the wrapped DEK, is a key nothing can ever unwrap. The GCM length
  identity (and an emptiness bound for RSA-OAEP) is now enforced before
  anything is stored, matching the store-side posture of the GCP CRC
  checks. Vault Transit was audited for the same class and needs nothing:
  its client already refuses nil/empty ciphertext, and the JSON transport
  rejects garbled bodies wholesale.

- **GCP KMS responses are now integrity-verified (CRC32C).** The GCP KMS
  API contract makes end-to-end response integrity the client's
  responsibility; `gcp-kms://` KEKs sent and checked no CRC32C fields at
  all, so an `Encrypt` response corrupted in transit would have been
  stored as the wrapped DEK — making every backup under that DEK
  unrecoverable, silently, from write time on. Requests now carry the
  plaintext/AAD CRCs (the server rejects mismatches), and responses are
  refused unless the server confirmed our CRCs and the returned
  ciphertext/plaintext matches its own. Found by the dead-corner coverage
  baseline: both cloud KMS backends had zero local execution, and the
  omission sat exactly there.

## [1.3.0] — 2026-08-27

### Security

- **`audit verify-bundle` now binds the recorded signer to the key that
  validates the bundle.** An audit-evidence bundle carries the events, a
  detached signature, and the public key in the same tarball, so the
  signature alone only ever proved "signed by whoever ships inside this
  file". An attacker who rewrote the events could re-sign them under their
  own key, drop in their own `public_key.pem`, and leave the operator's
  `public_key_fingerprint` untouched in `bundle.json` — the bundle verified
  and the identity an auditor reads was the victim's. `VerifyBundle` now
  refuses a bundle whose bundled key does not hash to the fingerprint the
  manifest records. Honest bundles are unaffected; a bundle produced before
  this change still verifies, because the exporter has always written the
  matching fingerprint.

- **A non-loopback control plane now refuses to start without
  authentication.** `requireAuth` skipped bearer-token checking whenever no
  token was configured — documented as "intended for behind-mTLS
  deployments", but nothing enforced it. A server could therefore bind a
  non-loopback address with plain TLS, no client-certificate verification
  and no token, exposing deployment enumeration, job enqueue, and
  `POST /v1/deployments/<n>/restores` with an arbitrary absolute
  `target_dir` to anyone who could reach the port. A non-loopback `listen`
  now requires either `auth.token_file` or `tls.client_ca_file`, checked in
  the constructor so a misconfiguration fails at startup rather than on the
  first request. Loopback is unchanged, so the out-of-box local CLI posture
  still works. **Operators running a server-TLS-only, non-loopback
  deployment must add one of the two before upgrading.**
- **A job-supplied repo URL is only trusted against the agent's declared
  repo.** All three executors fell back to the job's URL when the deployment
  had none, and applied the cross-repo guard only when the deployment
  declared one. A `wal stream`/doctor-only deployment therefore accepted any
  control-plane-supplied repo: `{"repo":"sftp://attacker/loot"}` made the
  agent take a fresh physical base backup and stream the live cluster into
  it, with no local warning. The agent now refuses a job-supplied repo when
  it has none configured, and the server rejects an off-allowlist repo with
  `400 usage.bad_repo`.
- **Repository credentials are redacted in deployment log lines.**
- **Deployment names and backup IDs are validated at the REST boundary**
  (F-0004), so a traversal name gets a clean `400` instead of a silent
  `200` plus an empty list, and a hostile backup ID fails at the API rather
  than deep inside the agent executor.
- **`scp` path containment is checked by resolution, not by banning the
  `..` substring** (F-0002). The old ban was escape-proof but over-strict:
  `validateStorageID` permits dots in deployment names, so a deployment
  called e.g. `db..prod` produced legal keys that `List`/`Delete` refused,
  silently breaking every `scp://` repo for that deployment.
- **Toolchain pinned to go1.26.6**, and `otel` → v1.44.0 / `x/net` →
  v0.56.0.

### Fixed

- **An interrupted `repair heal` can no longer leave a chunk missing, and a
  rotted replica can no longer "heal" a local chunk with unparseable
  bytes.** Heal replaced a corrupt local chunk by delete-then-conditional-
  put — the conditional put forced the delete, and a crash between the two
  left the chunk absent, strictly worse than the corruption heal set out to
  fix (the delete also failed outright on WORM repositories, where a
  retention-locked chunk refuses deletion). The replacement is one atomic
  overwrite put; a delete-counting test pins that nothing on the heal path
  deletes, ever. Heal also now refuses replica bytes that do not parse as a
  chunk envelope, naming the replica side in the failure — plaintext
  verification still belongs to the key-holding layer above
  (`verify.heal_unverified`), but installing provably-broken bytes is
  refusable without keys, and now is.

- **A backup-lease succession whose claim winner died is now diagnosable.**
  The break-claim design accepts one wedge: a reclaimer that wins the
  grant's claim and crashes before its takeover leaves every future backup
  of that deployment failing with "backup in progress", indefinitely, with
  nothing saying why. `doctor` now detects the state (stale lease + its
  consumed claim older than an hour) as CRITICAL `backup.lease_succession_wedged`,
  naming the exact claim object to delete and warning against touching the
  lease itself. `repair chunks --apply` also gained `repo gc`'s second
  lease scan, closing its re-collect window to the same width.

- **Two backups of one deployment could hold the backup lease at once.**
  The lease's succession discipline requires every overwrite of a stale
  lease to first win a grant-keyed break claim — but `Release` DELETED the
  lease object, which re-opened the claim-free create-if-absent fast path
  mid-succession: a reclaimer past its staleness recheck, the stalled
  holder's late release, and a fresh acquirer's create could interleave so
  that both the reclaimer and the acquirer held the lease simultaneously
  (the randomized lease soak caught it on S3: "2 holders at once").
  Concurrent backups are the precondition for the dedup-vs-GC race family
  every commit gate exists to prevent. `Release` now overwrites the lease
  with a released tombstone that preserves the grant identity, so every
  successor — reclaimer or fresh acquirer — funnels through the same break
  claim, and create-if-absent admits exactly one; the reclaim verify loop
  re-asserts over the previous holder's finite late writes. The gc lease
  scan skips released tombstones explicitly.

- **The gameday failover drill no longer passes a cluster whose slot did
  not survive the promotion.** The drill failed only on `gap_bytes > 0` or
  a missing slot, so `outcome=recreated` with a zero gap — the reconciler
  rebuilt the slot at the new leader's position during a quiet WAL window —
  passed. That verdict depended on how busy the database happened to be
  during the drill, for a misconfiguration (no `permanent_slots`) that does
  not: the next failover under load strands WAL. `recreated` now fails
  regardless of gap, with the `permanent_slots` remedy in the message.
  Caught by the patroni gate's own hollow-pass meta-test, which ran the
  drill against a misconfigured cluster during a quiet window and watched
  it pass.

- **`repo bundle import` closes its side of the dedup-vs-GC race.** A chunk
  the import adopts (already present in the destination repo, so nothing is
  rewritten) is an orphan there until a manifest from the bundle claims it —
  and a concurrent `repo gc --apply`, whose delete list can predate that
  manifest, could sweep it mid-import. The import then reported success over
  a manifest whose chunk was gone. The backup runner, the WAL sink and
  `repo replicate` all re-check adopted chunks at commit time; import now
  does too. The tar is single-pass, so a swept chunk cannot be rewritten in
  place — the import fails loudly naming the chunks, and re-running it heals
  (the manifests are in place, so the re-run writes the missing chunks for
  real and gc can no longer orphan them).

- **Every duration flag now accepts day and week units, enforced by an
  invariant test.** The `--keep-for 30d` class was fixed twice in this
  release and regrew between the fixes (`repair --min-chunk-age` diverged
  from `repo gc --min-chunk-age` within hours of the latter's fix), so the
  policy is now uniform — all ~35 duration flags parse `d`/`w` — and a test
  walks the entire command tree asserting it, so a new flag that rejects
  `1d` fails CI on the day it is added. The walk immediately found a sixth
  instance the hand audit missed: `doctor --drill-max-age`. Companion
  invariants pin flag-name/type consistency across commands (with an
  explicit, reasoned allowlist) and the shared `--since` grammar's
  presence in help texts. `--remove-target`/`--remove-targets` and
  `--connection`/`--pg-connection` are now interchangeable spellings on
  the commands that had one but not the other; the config back-fill that
  fills `--pg-connection` from the deployment catalogue now skips the
  `deployment` CRUD commands, which write that catalogue rather than
  consume it.

- **Four more flags rejected duration spellings their own docs or siblings
  used.** The `--keep-for 30d` fix (above) missed: `repo gc
  --tombstone-grace`, which is documented by `wal prune` as its twin
  ("matches repo gc") and must hold the same value — yet `2d` parsed on
  prune and errored on gc, inviting exactly the drift that breaks `backup
  undelete`; `repo gc --min-chunk-age` (same command, same retention
  scale); `gameday report --since`, whose help text advertises "default
  90d" while the parser rejected `90d`; and `dsa list` / `integrity list` /
  `insider list --since`, the only `--since` flags in the binary that took
  RFC3339 only, so the `7d` that works on `audit`, `compliance`, and
  `recovery drill history` was refused. All now accept the same grammar
  (RFC3339 where a timestamp makes sense, durations with day/week units),
  and the two parallel day-duration parsers were consolidated into the
  fuzz-hardened one.

- **`repo replicate` could commit a manifest over a chunk a concurrent
  `repo gc` on the replica had just swept.** Replicate adopts chunks already
  present at the destination by `Stat` — and until the manifest lands there,
  an adopted chunk is an orphan on the replica with whatever old mtime
  history left it, which is exactly what `repo gc --apply` sweeps (the age
  floor only protects young writes). A sweep in the window between adoption
  and manifest commit — a window spanning the rest of the copy — produced a
  replica that reports successful replication but fails restore on a missing
  chunk. The backup path has guarded this same race at commit time since the
  dedup work (`verifyAdoptedChunks`); replicate now does the equivalent:
  before committing a manifest that is new at the destination, every adopted
  chunk is re-checked and a vanished one is re-copied from the source (the
  new `chunks_recopied` counter records it firing). Re-running replicate over
  an up-to-date replica costs one extra `Stat` per manifest and nothing per
  chunk, because an already-committed manifest pins its chunks against gc.

- **`wal stream` no longer stops permanently when it resumes across a
  promotion.** A streamer that fell more than one segment behind and then
  reconnected after a failover computed the right resume LSN — the previous
  timeline's frontier — but opened `START_REPLICATION` on the timeline
  `IDENTIFY_SYSTEM` reported, the new one. A WAL segment file is named for
  both an LSN and a timeline, so this asked for a file such as
  `0000001D00000000000000A1`: timeline 29, at an offset below where timeline
  29 forked. That file has never existed and never can. PostgreSQL cannot
  tell "recycled" from "never created" and answers `requested WAL segment
  ... has already been removed`, which is correctly classified as terminal —
  so the streamer stopped for good, and the message sent the operator
  hunting for recycled WAL while the bytes were still on disk under the
  older timeline's name. The stream now opens on the timeline that actually
  contains the resume point, parsed from the `.history` file the streamer
  was already capturing (and, until now, only ever storing); PostgreSQL
  serves it forward and ends the stream at the branch point, and the
  existing reconnect walks the chain one promotion at a time up to the live
  timeline. A timeline is only streamed when it has at least one whole
  segment left before its branch point: PostgreSQL copies the old timeline's
  last partial segment to the new timeline's name at promotion, so streaming
  the old copy would stop mid-segment, commit nothing, and resume at the
  identical position forever. Segments are also filed under the timeline they belong to rather
  than the one the server happens to be on. Caught by the chaos gate after a
  DCS demotion storm left the streamer reconnecting through two promotions.
  Present since v1.0.0 and reachable since v1.2.4.

- **`recovery drill` could overwrite live tablespaces (issue #53).** The
  drill restores into a temporary directory it creates and removes, so it
  reads as a safe rehearsal — but a NON-DEFAULT tablespace is restored to
  the absolute path recorded in the manifest, not under that directory. On
  the host the backup came from, that path is the live tablespace, so
  drilling such a backup overwrote production data from the very command
  meant to prove the backup was sound. `restore` has `--tablespace-mapping`
  for this; the drill had no way to accept one. It now refuses a backup
  with non-default tablespaces unless a mapping covers it, naming the paths
  at risk, and refuses before any bytes are written.
- **Alibaba Cloud OSS repositories could not be created (issue #52).**
  `repo init 's3://…?endpoint=https://oss-….aliyuncs.com'` failed with
  `403 SecondLevelDomainForbidden: Please use virtual hosted style to
  access.` The addressing style was resolved as `path_style || endpoint
  != ""`, so a custom endpoint forced path-style and `path_style=false`
  could not turn it off — virtual-hosted addressing was unreachable. The
  parameter is now explicit in both directions; a custom endpoint still
  DEFAULTS to path-style, which is what MinIO and localstack need. A
  non-boolean value is refused rather than read as false.
- **`--keep-for 30d` and two more flags rejected the day units their own
  help advertised (issue #52).** `time.ParseDuration` has no day unit, so
  `rotate --keep-for 30d`, `capacity report --horizon 90d` and
  `wal prune --keep-since 14d` all failed with `unknown unit "d"` — the
  last had even had its help amended to tell operators to convert by hand
  ("e.g. 14d → 336h"). Duration flags on those commands, plus
  `wal prune --tombstone-grace`, now accept `d` and `w`. Days are 24h and
  weeks are 7 days: wall-clock, not calendar, so a retention window means
  the same thing whenever it runs. Plain Go durations are unchanged.

- **The audit-chain append loop can no longer spin forever.** `Store.Append`
  claims its sequence slot with a conditional put and relinks onto the
  winner when it loses the race. If a slot's stored event body reported a
  sequence at or below the one just attempted — a hand-edited event, a
  half-migrated legacy chain, an object restored into the wrong slot — the
  relink sent the loop back to the same occupied slot indefinitely, in a
  goroutine that held no lock and ignored cancellation. The loop now forces
  the sequence strictly forward, honours context cancellation on every
  iteration, and gives up after 1024 collisions with a diagnosable error.
- **Auxiliary WAL archive files (`.history`, `.backup`) get the same
  split-brain check segment manifests already get.** `PushAuxiliaryFile`
  treated "an object already exists at this key" as an idempotent
  `archive_command` retry without comparing content. Two clusters sharing a
  deployment name (a cloned datadir, a restored copy still archiving) write
  the same key with different bodies, so PG was told "archived" while the
  repo held the other cluster's timeline history — invisible until a restore
  read the wrong parent timeline. Conflicting content now fails with
  `splitbrain.content_mismatch`; identical bytes remain an idempotent
  success.
- **Integrity runs hold one referrer entry per backup, not per chunk
  reference.** The fleet-wide chunk→referrers map appended a backup ID for
  every chunk *occurrence*, so a manifest referencing one chunk thousands of
  times (a repeated all-zeroes page) paid thousands of entries for a single
  name — across every chunk, for the whole walk — only for the report to
  collapse them. Reported output is unchanged.

- **`repo bundle import` rejected every chunk of every real bundle.** A
  chunk key addresses the PLAINTEXT — `PutChunk` hashes the body, then
  compresses (zstd by default) and optionally encrypts before storing —
  while a bundle preserves the on-disk layout and therefore carries the
  STORED bytes. Import hashed what was in the tar and compared it to the
  key, which only agrees when the chunk was written with the `none` codec.
  Since every repository compresses by default, the air-gap bundle feature
  did not work at all. Import now decodes the envelope and verifies what the
  key actually addresses; a chunk whose plaintext does not hash to its key
  is still refused, so the anti-forgery guarantee is unchanged.
- **A backup could adopt a chunk it cannot decrypt in a multi-KEK
  repository.** The cross-DEK adopt guard probed once per CAS, on the
  reasoning that readability is a property of `(repo, DEK)`. That holds for
  a single-KEK repository and is false for a mixed one — which is exactly
  what the guard defends, since per-tenant KEKs sharing a repo is a
  supported configuration. A backup that adopted one of its own chunks first
  resolved the guard OK, and every later adoption of another tenant's chunk
  went unchecked: the manifest committed references to chunks the backup
  cannot read, so it exited 0 and failed only at restore. The guard now
  verifies the premise — one listing of the shared-DEK prefix — and checks
  every adoption in a multi-KEK repo, leaving the single-KEK fast path and
  its cost profile unchanged.
- **GCS answered "object missing" only at open, never mid-stream.** The
  plugin mapped `ErrObjectNotExist` to `storage.ErrNotFound` when opening a
  reader, but the client can also report it from the BODY read when an
  object is deleted between open and pull. The raw client error then escaped
  the plugin and every caller keyed on `ErrNotFound` stopped recognising a
  plain missing object — including `Lease.Acquire`, whose
  released-between-put-and-read retry never fired on GCS, turning a routine
  concurrent lease release into a failed backup.
- **`logs --since 24h` was rejected by journalctl.** The flag is documented
  as `DUR-OR-TS` with `"24h"` as its first example, and the value was passed
  through untouched; systemd requires a sign on a relative time, so the most
  obvious way to use the flag failed with a generic `internal` error. A bare
  duration is now negated ("that long ago"); every other spelling
  (`yesterday`, `1 hour ago`, absolute timestamps, already-signed values)
  passes through unchanged.
- **`backup` no longer panics when the wall clock steps backwards.** A
  backward NTP step or VM suspend/resume between two lease renewals made
  `now+ttl` fall at or before the stored expiry, tripping an invariant that
  killed the agent mid-backup. A renewal that cannot extend now keeps
  holding without writing — the body would be byte-identical, so no
  mutual-exclusion window narrows.
- **A backup can no longer start from LSN 0 or an empty recptr.** Two
  independent paths could produce a start LSN of zero when the LSN query
  failed on a fresh no-slot start, or when `BASE_BACKUP` returned an empty
  `recptr` (CORRUPT-1, CORRUPT-2). Both are refused.
- **`.history` / `.backup` archive files get the same split-brain check
  segment manifests already get**, so two clusters sharing a deployment name
  can no longer overwrite each other's timeline history invisibly.
- **Leaks:** an interrupted base backup tears down its open tablespace
  (previously leaking the sink's parser goroutine and its pipe for the
  process lifetime); the CAS adoption set is released after segment commit,
  so a long-lived `wal stream` no longer grows it without bound; stale
  agent-registry entries are pruned on heartbeat.

### Added

- **`recovery drill --tablespace-mapping`**, same syntax as `restore`:
  `--tablespace-mapping=<old-abs-path>=<new-abs-path>`, repeatable.
- **Per-deployment `drill:` configuration** for the SCHEDULED drill —
  `tablespace_mapping`, `skip_verify`, `temp_base`. The scheduled drill
  previously ran with fixed defaults and no way to influence it, which
  left an operator whose backups carry non-default tablespaces unable to
  drill safely at all. Parsed when the task is built, so a malformed
  mapping stops the agent from registering a task that could only ever
  fail, instead of surfacing at 03:00 as a drill failure.

- **`kms verify --require-encrypted`.** For a fleet whose policy is
  "everything is encrypted", a manifest that lost its encryption block is
  the event the audit exists to catch; the default posture counts it as an
  operator policy choice and exits 0. With the flag, unencrypted manifests
  are listed in `failures` and the command exits 9. The result body records
  the policy it was judged under.

### Changed

- **A scheduled or manual `recovery drill` of a backup with non-default
  tablespaces now FAILS unless a mapping is supplied.** Previously it
  proceeded and wrote over the recorded tablespace locations. Deployments
  affected by this need `drill.tablespace_mapping` in their configuration
  (or `--tablespace-mapping` on the command line); until then the drill
  reports the paths it would have overwritten and stops. **A drill that
  appeared to pass before may now fail — that is the bug surfacing, not a
  regression.**

- **Documentation: the audit log is a linear hash chain, not a Merkle
  tree.** SPEC, glossary, compliance mappings, and the explanation pages
  described the chain as "Merkle" and its export as a "Merkle proof". The
  implementation stores each event's predecessor hash the way git stores
  commits, and `audit export` ships a chain proof (head pointer plus the
  window's edge hashes), not an inclusion proof against a tree root. The
  tamper-evidence property is unchanged; what a third-party verifier
  recomputes is not.
- **Documentation: transparency-log anchoring and KMS provider coverage now
  match the runtime.** The shipped transparency log is the self-hosted,
  storage-backed one; external Rekor anchoring stays roadmap and is no
  longer described as a live cadence. `SECURITY.md` lists the KMS providers
  actually registered (AWS, GCP, Azure Key Vault, Vault Transit, PKCS#11,
  plus the local keyring) and states plainly that TPM-backed custody is not
  implemented.

- **`logs` on a unit systemd does not know now exits 6 (`notfound.unit`)
  instead of 0.** The previous detection keyed on journalctl exiting 1 for
  "no entries", which real journalctl does not do — it exits 0 both for a
  quiet unit and for one that does not exist, so the not-found branch was
  unreachable and `logs --unit no-such-unit` returned success with no lines.
  Existence is now decided by systemd (`LoadState`), and a unit that exists
  but is merely quiet is still not an error. **Anything scripted against the
  old exit 0 will see the change.**
- **Performance.** WAL pruning reads manifests only for the prunable prefix
  instead of every segment (binary search over ordering; over-pruning is
  impossible by construction). The chunker's hot path no longer copies the
  live tail after each chunk — a 4 MiB stream allocates ≤4 objects instead
  of 285, with bit-identical boundaries. The adopted-chunk commit gate fans
  out, the DEK-reuse manifest read is bounded, and `/readyz` caches its
  probe for 30 s.
- **CI workflows fire only on a `v*` tag push or manual dispatch**;
  per-PR/per-push triggers and cron schedules were removed. The recommended
  developer flow is `make ci` locally before tagging.
- **New developer targets:** `make test-scenarios` runs the whole
  174-scenario corpus (the previous target ran 12 of them, so the other 162
  were wired into nothing and had drifted); `make test-scenarios-lint`
  schema-checks all of them without Docker; `make test-stress` re-runs the
  ordering-sensitive packages without `-race`; every test target now prints
  the architecture it ran on.

## [1.2.4] — 2026-08-19

### Fixed

- **Numeric CLI options reject non-finite (`NaN` / `Inf`) values.** Go's
  flag parsing accepts `"NaN"`, `"Inf"`, and `"+Inf"` as valid `float64`s,
  so a numeric option could arrive non-finite and slip past a plain
  `x <= 0` / `x < 0` bound (every comparison with `NaN` is false, and `Inf`
  passes a lower bound), then feed a nonsensical multiplier or price into a
  gate. `--capacity-safety-factor`, `--safety-factor`, `--price-per-gb-month`,
  `--threshold`, `--spike-factor`, and `--max-mbps` now reject a non-finite
  value with a usage error. Salvaged from #30 (postgresql007).

### Added

- **`allow_unenforceable_lease` per-deployment config for backends without
  atomic conditional writes.** Ceph S3 and some MinIO deployments cannot
  perform an atomic conditional put, so the per-deployment backup lease
  cannot be acquired and an agent's *scheduled* backups fail with
  `backup.lease_failed`. The new `deployments.<name>.allow_unenforceable_lease`
  flag lets the operator proceed anyway — the scheduler skips the lease,
  mirroring the existing `backup --allow-concurrent` semantics. Safe when
  exactly one agent runner exists (the sidecar chart enforces and documents
  `replicas=1`); the operator takes explicit responsibility by setting it.
  Honoured on **both** agent backup paths — the control-plane executor and
  the in-process schedule that the sidecar chart's `pg_hardstorage agent`
  actually runs.

  🎉 **pg_hardstorage's first external contribution** — thank you
  [@flku-snp](https://github.com/flku-snp) (#47). The in-process-schedule
  wiring + its integration test were added as a follow-up so the option
  behaves the same in both agent modes.

## [1.2.3] — 2026-08-18

### Fixed

- **Restore of a backup with a non-default tablespace now creates the
  `pg_tblspc/<oid>` symlinks, so verify and startup succeed (#50).**
  A restore materialised a non-default tablespace's files at their
  (remapped) location and wrote `tablespace_map`, but never created the
  `pg_tblspc/<oid>` symlink in the restored data directory — the code
  assumed PostgreSQL would create those links at recovery start.
  However, the in-process `pg_verifybackup` (and PG startup) runs
  *before* recovery and resolves a tablespace file's `pg_tblspc/<oid>/…`
  path through that link, so the restore failed with
  `verifybackup_failed: file "pg_tblspc/…": file missing from restored
  datadir` and `pg_tblspc/` was left empty. `pg_basebackup` creates these
  symlinks itself; the restore now does too, pointing each at the same
  location `tablespace_map` records, before the verify gate. Covered by a
  new real-PostgreSQL integration test that creates a table in a
  non-default tablespace, backs it up, and restores it clean.
- **The post-restore boot smoke test skips clearly when `postgresql.conf`
  lives outside PGDATA (#50).** On the Debian/Ubuntu
  `/etc/postgresql/<v>/main` layout (or any cluster with an external
  `config_file`), `BASE_BACKUP` carries no `postgresql.conf` into the data
  directory, so the `pg_ctl start` smoke test failed with a cryptic
  "could not access the server configuration file". That is a
  configuration layout, not a broken backup: `postverify` now detects the
  absent `postgresql.conf` and skips with an actionable reason
  (`restore.postverify_skipped`) in the default mode — or fails
  `--verify-restore=require` with the same clear explanation — instead of
  the raw `pg_ctl` error. Normal restores keep `postgresql.conf` inside
  PGDATA and are unaffected.

## [1.2.2] — 2026-08-17

### Fixed

- **Storage janitors and guards no longer mishandle a deployment or
  backup ID that contains a `.tmp.` / `.json.tmp.` substring (silent
  data loss).** A deployment or backup ID may legitimately contain dots
  — only path separators and control characters are barred — but
  several storage walks matched the commit-staging-temp marker against
  the FULL object key instead of just the filename. A committed object
  under such a name (e.g. a backup `db1.full.tmp.abc` or a deployment
  `db.json.tmp.x`) could be mistaken for an in-flight staging temp and
  skipped or swept: `repo gc` could delete a live backup's manifest or
  reap a still-referenced chunk, `wal prune` could advance its frontier
  past a live backup and delete WAL it still needs, `repo replicate`
  could silently omit a backup from a DR replica, the archive-frontier
  lookups could report "nothing archived" (blinding failover-gap
  detection), and the foreign-cluster `system_identifier` guard could
  fail open. Every affected matcher is now scoped to the key's
  basename, so a committed object is never mistaken for a temp
  regardless of its deployment or backup name. Reachable only for the
  unusual (but valid) dot-`tmp` naming; no conventional deployment was
  affected.

- **`backup` no longer silently drops a TDE declaration — the
  `source_tde` manifest stamp works.** The runner could already record
  source Transparent Data Encryption on the manifest and `wal push`
  had a `--tde` flag, but the `backup` command wired up neither: it had
  no TDE flag and never read the deployment's `tde:` block, so
  `source_tde` was always `null` even for a declared-TDE deployment
  (CYBERTEC PGEE, pg_tde, EDB TDE), contradicting the TDE-awareness
  docs. `backup` now gains `--tde`, `--tde-engine`, and `--tde-key-ref`
  and also reads `tde.enabled` from the deployment config (the flags
  win when both are set); the declaration is stamped onto the manifest
  as `source_tde` and surfaced in the backup result JSON and text
  output. That stamp is what lets a later restore refuse a
  vanilla-PostgreSQL target loudly instead of writing a data dir full
  of ciphertext. The field is additive and omitted when TDE is not
  declared, so nothing changes for existing non-TDE deployments. Note
  this is posture metadata only: a backup and same-engine restore of a
  TDE cluster already worked with no flag, because `BASE_BACKUP` and
  replication deliver plaintext over the wire (the source engine
  decrypts above the replication boundary) — the flag records the
  source posture, it is not required for the backup to succeed. (#48)

- **Restore refuses a non-contiguous chunk list instead of writing
  scrambled bytes.** `materializeFile`, which rebuilds every file from
  its chunks, wrote them in slice order and checked only per-chunk
  length and total size — so a chunk list that was reordered or gapped
  but still summed to the file size would restore byte-scrambled data
  that passed every check, silently. It was safe in practice because
  `Manifest.Validate` enforces contiguity and restore re-runs it, but
  the byte-order of restored data should not rest on a single upstream
  guard. `materializeFile` now confirms each chunk's recorded offset
  matches the running write position and refuses otherwise — the same
  belt-and-braces posture as the restore-side identity check. Found by
  a direct-coverage pass on a function that previously had none.

- **The `--to` time parser rejects malformed 12-hour clocks instead of
  silently misreading them.** A 12-hour clock has hours 1..12, but the
  parser accepted `13am` (resolving to 13:00 — 1pm), `0am` (midnight),
  and `0pm` (noon): a plausible typo — meaning `1am`, typing `13am` —
  silently produced a `recovery_target_time` twelve hours off, which no
  downstream layer can catch once the instant is well-formed. Malformed
  12-hour hours are now rejected loudly. Found by a fuzz pass on the
  time parser; every valid form (`12am`→midnight, `12pm`→noon) is
  unchanged.

## [1.2.1] — 2026-08-09

### Fixed

- **The keystore accepts owner-only key files stricter than 0600,
  and the sidecar chart's keyring actually loads (#46).** Both
  permission gates (`kek.bin`, signing key) demanded exactly `0600`;
  a read-only `0400` — precisely what a mounted Kubernetes Secret
  with the chart's own `defaultMode` produces — was refused, so the
  keyring feature shipped in the chart could never start. The gates
  now refuse what they always meant to refuse: any group or other
  bit. On top, Kubernetes rewrites Secret-file modes under `fsGroup`
  (group-read gets OR'd in), so the chart no longer mounts Secrets at
  the keyring path at all: a new `install-keyring` initContainer runs
  the new `pg_hardstorage keyring install` command — built for
  distroless images — copying the material into an in-memory volume
  with owner-only modes. A misconfigured Secret now fails the init
  step loudly instead of producing a keyless pod. Credit to the
  issue-#46 reporter, whose follow-up measured the fsGroup behaviour
  before we shipped into it.

- **A recreated replication slot no longer kills the streamer.** The
  resume floor check refused whenever the computed start sat below the
  slot's `restart_lsn`, treating it as proof the WAL was recycled. It
  is not: `restart_lsn` is a retention floor, and Patroni recreates
  permanent slots at the promotion point — after a failover (the
  chaos gate's new DCS-outage fault found it on a demotion storm) the
  recreated slot routinely sits above a perfectly servable archive
  frontier, and the predictive refusal stopped `wal stream`
  permanently in a self-healing situation. The stream now warns on
  the mismatch and ATTEMPTS the resume; PostgreSQL is the arbiter. If
  the WAL is genuinely gone, walsender's own "requested WAL segment
  has already been removed" is classified as the terminal error with
  the same `wal.start_before_slot_restart_lsn` code and the same
  re-anchor remediation — real losses read exactly as before, only
  the false positives are gone.


## [1.2.0] — 2026-08-08

### Fixed

- **GCS operations fail in bounded time instead of retrying for the
  caller's lifetime.** The SDK's default retries idempotent operations
  until the context deadline with backoff pauses up to 30 seconds —
  and a `wal stream` holds its context for days, so a GCS outage
  parked operations indefinitely (the storage fault soak caught a
  worker 37 minutes asleep inside the SDK's retry loop). The client
  now caps retries at five attempts with a 5-second backoff ceiling:
  any single operation fails visibly within ~15 seconds, and the
  callers' own retry and refusal machinery — which knows how to say
  things out loud — takes it from there. Same family as the SFTP
  dead-connection fix.

### Fixed

- **The window between an existing backup and a stream's first start is
  now recorded — and a recovery that would cross it refuses.** `init
  --quick` (or any backup) followed by starting `wal stream` leaves WAL
  nothing covers: the backup bundles WAL to its own stop, and the fresh
  replication slot anchors wherever PostgreSQL is *when the slot is
  created*. A `--to-latest` or standby recovery from that backup replays
  the bundled WAL, asks `restore_command` for the next segment, gets
  "not in repo" — and PostgreSQL cannot distinguish a hole from the
  genuine end of the archive, so it ends recovery, **promotes**, and
  reports success arbitrarily far behind. `wal audit` is equally blind:
  it sees holes *between* archived segments, and this hole ends where
  archived WAL begins. Found by inspection while chasing a boot-proof
  failure (whose true cause turned out to be a test-workload fault): the
  common `init --quick`-then-stream flow is usually saved by the slot
  anchor aligning DOWN into the backup's final segment, but any longer
  pause before the first `wal stream` — an operator finishing setup, a
  deploy step between — leaves the window uncovered.

  Two halves, mirroring the Patroni failover-gap machinery: the stream's
  fresh-slot start persists the uncovered window as a gap record (with a
  CRITICAL event if persistence fails — a lost record is a restore that
  silently truncates later), and unbounded recovery (`--to-latest`,
  standby) now *refuses* with `restore.target_in_wal_gap` when a
  recorded gap lies at or beyond the backup's stop. Gaps entirely below
  the stop never refuse — that history is never replayed. Take a fresh
  backup to re-anchor PITR; `--skip-gap-check` remains the eyes-open
  override.

- **Time/name-target PITR no longer refuses over gaps its seed backup
  can never reach.** The `--to <time>` / named-restore-point gap
  preflight refused whenever the deployment had *any* recorded WAL gap.
  That blanket rule predated the seed backup's stop LSN being available
  at the check, and it composed badly with retention: gap records are
  per-deployment and outlive the backups they described, so once
  retention expired the generation a gap belonged to, **every**
  time-targeted restore of that deployment refused forever — over a
  window no surviving backup's replay could even enter (found composing
  the pre-stream-gap fix above with the retention janitors). The refusal
  and its advisory warning now apply the same bound the unbounded check
  uses: a gap ending at or below the chosen seed's stop is history the
  restore never replays and is ignored; gaps at or beyond the stop
  refuse exactly as before, and an unknown stop keeps the conservative
  blanket posture.

- **`backup undelete` re-checks the WAL, not just the chunks.** A
  tombstoned backup does not hold the WAL-prune frontier — that is the
  point of retention — so `wal prune --apply` legitimately deletes the
  archived segments right after a deleted backup's stop. Resurrecting
  that backup then handed back one that restores and boots perfectly,
  but whose `--to-latest`, standby, or time-target recovery replays its
  bundled WAL, asks `restore_command` for the next segment, and finds
  the pruned hole: PostgreSQL cannot distinguish it from the end of the
  archive, so a one-shot restore **promotes** silently behind and a
  standby freezes forever waiting. Pruning leaves no gap record, so
  none of the restore-side refusals could fire — the only signal was a
  Warning-severity contiguity event at restore time. Undelete now
  probes forward WAL coverage at the resurrection point and persists
  the missing window as a gap record (surfaced in the command's result
  as `wal_gap_recorded`), which routes the doomed restores into the
  existing typed `restore.target_in_wal_gap` refusal — with full
  seed-stop precision, so restores from newer backups are untouched,
  and `--skip-gap-check` remains the eyes-open override. The backup
  itself still resurrects: restoring *within* its own window is
  legitimate and unaffected.

- **The fresh-slot gap recorder no longer claims archived WAL as
  missing after a failover.** A Patroni failover destroys the
  streamer's replication slot on the new leader, so the reconnect
  creates a fresh slot — the same code path as a first-ever stream
  start, which records the uncovered window as a WAL gap. But the
  recorder opened that window at the *oldest live backup's stop*: in a
  deployment that had streamed for months, one failover recorded a gap
  spanning months of successfully archived WAL. Gap records are
  eternal, so every unbounded restore from every backup older than the
  failover then refused `restore.target_in_wal_gap` forever — a
  permanent false positive that pushes operators toward a reflexive
  `--skip-gap-check`, which also bypasses the refusals that are true.
  The window now opens at the **archive frontier** (current timeline
  first, then the nearest timeline below — the coordinator's own
  rule, never max-across, so diverged old-timeline WAL past the branch
  does not count as coverage), falling back to the oldest backup's
  stop only when nothing is archived — the original first-stream case,
  which is unchanged. When the archive already reaches the new slot's
  anchor, nothing is recorded at all.

- **Infrastructure failures during recovery no longer masquerade as
  end-of-archive.** PostgreSQL's `restore_command` contract is
  narrower than it looks: *every* plain nonzero exit means "that file
  is not available", and during unbounded recovery that means end of
  archive — stop, **promote**, report success. Only a termination by
  signal aborts recovery. The generated command passed non-not-found
  exit codes through in the belief they would surface as a crash; they
  never did. An S3 outage, an expired credential, a keyring refused
  for its file mode, a corrupted segment manifest, a chunk the
  janitors swept, even the agent binary missing from the recovery
  environment (shell exit 127) — each one silently ended recovery and
  promoted a truncated cluster; the verifier's sandbox could
  false-green the same way. The one-shot tail (PITR, `--to-latest`,
  time-travel, verify) now maps not-found to PG's expected exit 1 and
  self-terminates with `SIGABRT` on anything else, so recovery aborts
  loudly at the fault. Standby restore_commands keep the lenient
  pass-through (`BuildStandby`): a standby polls forever and "not
  archived yet" is exit-nonzero by contract — aborting there would
  crash a replica on every transient blip; a frozen standby is lag,
  which monitoring already sees, while a promoted-behind cluster is
  data loss.

- **Every restore_command now arms the cluster-identity check.** The
  check shipped armed on `restore` and the standby auto-recovery path;
  the four remaining generators — standby bootstrap, time-travel, the
  agent's restore executor, and the verifier's sandbox — passed an
  empty identity and generated identity-blind commands. All six sites
  now thread the seed backup's system_identifier (best-effort: an
  unreadable manifest leaves the check unarmed, never blocks). The
  standby variant composes with its lenient tail deliberately: a
  foreign-lineage standby freezes at the boundary logging the typed
  mismatch every poll instead of replaying foreign WAL. For the
  verifier this closes a correctness corner: a backup must not
  green-light by replaying WAL from a different lineage that shares
  the deployment name. A source-level guard enumerates all six sites
  and fails if any regresses to an unarmed builder.

- **The stream retry loop's decisions are now directly testable.**
  The loop's control flow — permanent-vs-retryable classification, the
  no-progress stop backstop, duration-aware backoff reset, the
  draining-primary fast path — was covered only by a hand-mirrored
  simulator that verified its own mirror and silently omitted the
  entire mid-stream half. The decisions now live in a pure state
  machine (`streamRetryPolicy`) the loop consults, tested directly:
  eleven cases including six the simulator never modeled. Behaviour
  preserved bit-for-bit, including the emitted-backoff asymmetry
  between the setup and stream-break paths.

- **Restores refuse foreign WAL at the first byte, by name.** The
  archive-side guards (`wal stream`, `wal push`) refuse a cluster's
  system-identifier change at write time — but an archive that already
  mixes lineages (a deployment name reused after a wipe, a pre-guard
  mix, an `--allow-system-identifier-change` archive) reaches
  recovery, and PostgreSQL notices only mid-replay, after the
  restore's wallclock is spent, with a FATAL that names neither the
  deployment nor the repair. `restore` and the standby auto-recovery
  path now thread the seed backup's identifier into the generated
  `restore_command` (`wal fetch --expect-system-identifier`), so the
  first foreign segment is refused with a typed
  `wal.fetch.system_identifier_mismatch` naming both identities — and
  the strict tail aborts recovery loudly right there. Best-effort and
  additive: an unreadable manifest or a pre-schema archive simply
  leaves the check unarmed, never blocks a restore.

- **The agent-kill drill classifies an impossible budget before
  running anything.** `recover_within` shorter than the drill's lease
  TTL is the operator's parameter, and is now reported as
  misconfiguration up front — previously the check sat after the
  drill's timing-sensitive lease steps, so on a loaded host the
  2-second probe lease could expire mid-drill and the operator saw a
  spurious product failure instead of their own budget.

- **An SFTP handle heals itself after a dead connection is torn
  down.** The keepalive fix above turns a dead peer into an error —
  but the handle it killed used to stay dead: a `wal stream` holds one
  storage plugin for days and the CLI opens the repository once,
  outside its retry loop, so a single 70-second network stall stopped
  archiving until an operator restarted the process. Every operation
  now passes through a reconnect gate: after a teardown, the next
  operation re-dials with the parameters `Open` stored (rate-limited
  to one attempt per interval, so an ongoing outage cannot stampede),
  and a genuinely unreachable server fails fast with a typed error.
  Measured recovery: the first operation after the network returns
  completes in under half a second.

- **A dead SFTP connection is now an error, not a forever-hang.**
  Caught live by the storage fault soak: `ssh.ClientConfig.Timeout`
  covers only the dial, and `pkg/sftp` sets no deadlines after it, so
  a peer that went silently away (NAT table expiry, power loss, a
  network partition) left every operation blocked indefinitely — a
  `wal fetch` inside `restore_command` hanging recovery (PostgreSQL
  waits on the command, so not even the signal tail can fire), a
  backup that never finishes and never fails, an archiver stalled
  while `pg_wal` fills the disk. The plugin now runs an SSH-level
  keepalive probe (the `ServerAliveInterval` idea): a reply proves the
  round-trip, a timeout counts a miss, and enough consecutive misses
  tear the connection down — transport first, since a graceful SFTP
  close writes on the same dead connection — which surfaces every
  parked and future call as a "connection lost" error within ~70
  seconds. TCP keepalives are armed as well (kernel defaults alone
  take hours). A healthy connection is never touched: the
  false-positive direction is covered by its own test.

- **A restore that cannot reach the newest timeline now refuses
  instead of silently stopping short.** PostgreSQL discovers the
  newest timeline by probing `<N>.history` files ascending and stops
  at the *first miss*: one history file that was never archived (a
  promotion race, a lost spool) or was lost later makes a
  `--to-latest` recovery silently end on an older timeline and promote
  — success reported, every segment archived on the newer timeline(s)
  ignored. A pinned `--timeline N` fails the same way without
  `N.history`, which carries the ancestry chain. The new preflight
  enumerates the timelines the archive holds segments for and refuses
  (`restore.timeline_history_unreachable`) when a history file needed
  to reach the requested timeline is in neither location `wal fetch`
  serves them from (the archive path and the streaming follower's
  timeline store) — naming the missing file and the `wal push` command
  that re-archives it. `--skip-gap-check` remains the eyes-open
  override.

### Added

- **`restore --to-latest`: end-of-archive recovery.** There was no CLI
  spelling for the most common disaster-recovery operation — restore the
  backup, then replay *every* archived WAL segment. A restore without a
  `--to*` target wrote no recovery files at all (while a doc comment
  claimed otherwise), so booting it silently ignored everything archived
  after the backup; and a fake far-future `--to` is no workaround, since
  PostgreSQL 13+ FATALs when a recovery target outruns the WAL.
  `--to-latest` writes `recovery.signal` + `restore_command` with no
  target — PostgreSQL's definition of replay-to-end — then applies
  `--to-action`. Conflicts with point targets are refused at flag level.

### Fixed

- **`wal fetch` decrypt failures now name the exact refusing step.**
  The error collapsed keyring-path-unresolvable, missing `kek.bin`, a
  kek.bin *refused for its file mode* (the keystore requires 0600),
  wrong KEK, and KMS-unreachable into one "could not be resolved"
  message. `wal fetch` runs inside `restore_command`, in the most
  minimal environment the product ever sees, mid-recovery — the
  operator gets one shot at reading that line, and each cause has a
  different fix.

- **Test-only:** `testkit.ExpectedPGMajor` silently coerced any
  unlisted major — including 19 — to 17, so a matrix believing it
  tested PG 19 was testing 17 under a 19 label. It now accepts any
  major in [15,29] verbatim and panics on garbage.

- **`backup undelete` warns that a policy rotate will re-delete the
  resurrected backup.** Rotation deleted it as policy-excess; an
  undelete makes it excess again, and the next `rotate --apply`
  re-tombstones it — measured, and policy-correct. What made it a trap
  was silence: an operator who just recovered a backup reasonably
  believes it stays recovered, and the next cron run undoes them. The
  success output now names the behaviour and the remedy — a hold, which
  both rotation and deletion respect — and the command help documents
  it.

- **`backup undelete` re-verifies chunks at the moment of resurrection,
  not just before it.** Undelete's restorability pre-flight ran while
  the manifest was still hidden, and a concurrent `repo gc --apply`
  sweep works from a reference snapshot taken before the undelete began
  — so the pre-flight passing guaranteed nothing about the seconds that
  followed. If gc's delete loop swept the chunks in that window, the
  undelete reported `restored=true` and the operator held a backup that
  lists as live and cannot restore. The chunks are now re-checked
  immediately after the tombstone marker is removed; on a miss the
  original marker is re-installed byte-for-byte (policy, reason and
  timestamps intact) and the call fails with the same
  `conflict.chunks_missing` refusal the pre-flight gives. The residual
  window shrinks from the duration of gc's delete loop to milliseconds.

- **The documented cascade unwind now works verbatim.** `backup delete
  --cascade` returns its `cascade_deleted` slice leaf-first — the
  correct order for deletion and exactly the wrong one for
  resurrection, because undelete refuses an incremental whose ancestor
  is still tombstoned. The docs told operators the slice "is exactly
  what you pass back to unwind a wrong cascade"; doing precisely that
  failed on the first ID. Batch undelete now resurrects ancestors
  before descendants automatically (within the batch; a tombstoned
  ancestor *outside* the batch still refuses, correctly), so the slice
  works as returned — the situation where an operator is following
  instructions verbatim under stress. Outcomes are still reported in
  the order given.

- **A backup can no longer commit a manifest over chunks a concurrent
  `repo gc --apply` deleted.** Deduplication adopts existing chunks via
  a `Stat` — it touches no object and refreshes no mtime, so gc's
  `--min-chunk-age` floor (which protects chunks a backup *wrote*) never
  sees it. If a tombstone expired mid-backup, its orphaned chunks could
  be adopted by the in-flight backup and then swept before the manifest
  committed: a brand-new backup, born unrestorable, reporting success.
  gc's guards (live-lease refusal, reference re-collect) are timing
  guards that shrink the window; none closes it, because the adopt is
  invisible to gc.

  Closed from the writer's side: the CAS now records every hash it
  adopted rather than wrote (hint-confirmed Stat hits and lost
  `IfNotExists` races), and the backup runner re-Stats exactly those
  immediately before manifest commit — refusing, loudly and retryably,
  if any is gone. The retry rewrites the chunk with a fresh mtime that
  the age floor then protects. gc additionally re-scans backup leases
  *after* its reference re-collect (a full manifest walk, minutes on a
  large repo), so a backup starting during that walk is noticed before
  the sweep rather than after.

  The same gate protects WAL, where it is the *only* protection: a
  streamer holds no backup lease, so gc's live-lease refusal never
  covers it, and identical plaintext genuinely recurs in WAL (an
  unchanged page resurfacing as a full-page image). Both `wal stream`
  and `wal push` now verify adopted chunk references before committing
  a segment manifest — a committed segment referencing a swept chunk is
  WAL that cannot be fetched at recovery while the archive looks
  gap-free.

- **A standby built over a holed archive is now warned about.** The WAL
  contiguity preflight ran only for LSN targets, and a standby has no
  target by construction — so it was never checked, while being the
  consumer that suffers most from a hole. For a one-shot restore a
  missing segment stops recovery loudly; for a standby it is the normal
  signal for "not archived yet, keep waiting", so PostgreSQL stays up,
  answers read queries and reports healthy while frozen at the gap.
  Nothing distinguishes it from a standby that is merely caught up, and
  an operator holding it for DR finds out at failover.

  The stated limitation — that non-LSN targets cannot be resolved to a
  segment range before recovery — is true for time and name targets,
  where only PostgreSQL knows the LSN, and those remain skipped. It was
  not true for unbounded recovery, whose upper bound is simply the
  archive frontier. Failovers are the usual source of such holes, which
  is what makes the standby case worth covering.

- **The timeline-history chain survives a promotion the streamer
  missed.** `wal stream` captured the history of the timeline it was
  following, which is enough only when a streamer witnesses every
  promotion. A failover during an agent restart, a deploy or a crash
  left no history file for that timeline — and a hole in the middle of
  the chain does not lose one timeline, it truncates the chain from
  there on: PostgreSQL discovers the newest timeline by probing
  `restore_command` for successive history files and stops at the FIRST
  miss. With `recovery_target_timeline='latest'` that is silent. PG
  concludes the newest timeline is the one before the hole, recovers
  along it, and reports success having dropped everything after.

  Measured against a real cluster with two promotions and the streamer
  absent for the middle one: `00000003.history` present,
  `00000002.history` missing, and a recovery would have landed on
  timeline 1. The capture now walks the whole ancestry, skipping files
  already stored so a caught-up archive costs no round trips, and runs
  before the resume point is resolved — a streamer that must refuse
  because its WAL was recycled is exactly the one whose ancestry nobody
  else is recording.

- **The WAL sink's contiguity guard now covers the opening record.** The
  stream-level check compares each record against the end of the
  previous one, and its baseline was unset until a record arrived. That
  is sound for one continuous stream, but `wal stream` builds a new sink
  on every reconnect attempt — so after each reconnect the first record
  was accepted at whatever position it carried, and every later record
  was measured against *that*. A stream that resumed past a hole looked
  perfectly contiguous for the rest of its life.

  The sink is now told the position the streamer asked PostgreSQL to
  resume from, and refuses an opening record that begins after it. Only
  that direction is a fault: a walsender may legitimately open at a page
  or segment boundary at or below the requested position, and refusing
  those extra bytes would turn a healthy stream into a crash loop — a
  worse way to lose WAL than the gap being guarded against.

  This is the safety net beneath the resume fixes above rather than a
  replacement for them; a net that only holds when the thing above it is
  already correct is not a net.

- **`wal stream` refuses to archive from a demoted node without saying
  so.** The streamer has no Patroni awareness — leader-following is
  delegated to libpq, which only works when `--pg-connection` is a
  multi-host DSN carrying `target_session_attrs=primary`. A single-host
  DSN has nothing to route, so after a failover the streamer reconnects
  to the node it always used, which is now a replica. PostgreSQL permits
  physical replication from a standby, so nothing failed: measured
  against a real cluster, the streamer was still running 90 seconds
  after its node was demoted, having reconnected and resumed, reporting
  nothing unusual. It archives second-hand WAL from a replica while
  every health signal says otherwise, and if that replica falls behind
  or is reinitialised, WAL the primary already recycled never reaches
  the archive.

  The refusal is retryable rather than fatal, since during a failover
  every node is briefly in recovery and a leader-aware DSN reaches the
  new primary within a few attempts. It is not part of the preflight, so
  `--skip-preflight` cannot waive it. `--allow-standby-source` keeps
  deliberate archiving from a replica available.

- **`wal push` refuses WAL from a different cluster than the deployment
  already holds.** `wal stream` has guarded this since the pg_upgrade
  work; the archive_command path did not. What made it look covered was
  the split-brain check, which compares system identifiers only when the
  *same* segment number is already archived — a duplicate check, not a
  continuity check. A foreign cluster whose segment numbers happened not
  to collide (the normal case after a pg_upgrade, which resumes at a
  higher LSN) archived into the deployment unopposed.

  The consequence reaches past a cluttered archive: the resume and gap
  computations read the archive frontier as the highest segment's end
  LSN, without regard to which cluster wrote it, so a foreign segment at
  a higher number drags the frontier forward and `wal stream` resumes
  past WAL the real cluster has not archived yet. `wal push` now takes
  the same `--allow-system-identifier-change` escape hatch as `wal
  stream`, and the refusal names both that flag and the better answer —
  a fresh deployment, which keeps the old lineage restorable.

- **`wal stream` now captures the timeline-history file a cross-failover
  PITR needs.** Nothing produced `<tli>.history` in a streaming-only
  deployment: the only writer ran under `agent` with a Patroni URL
  configured, and a `wal stream`-only HA setup runs neither that nor an
  `archive_command`. Because the default `recovery_target_timeline` is
  `latest`, PG does not fail when the file is absent — it follows the
  highest timeline it can resolve history *for*, so recovery silently
  proceeds along the pre-failover timeline and promotes a database
  missing everything written after the promotion. The capture is
  best-effort (refusing to stream would trade a PITR limitation for
  losing all subsequent WAL) but never silent: a failure emits
  `wal.timeline`/`history_not_captured` explaining the consequence.
  Timeline 1 has no parent and is skipped without comment.

- **`wal stream` no longer skips the old timeline's WAL after a
  promotion.** The resume point came from a lookup scoped to a single
  timeline. After a failover the new primary reports timeline N+1 and
  nothing is archived under it yet, so the lookup missed and the miss
  fell through to the fresh-deployment branch, which anchors at the
  slot's `restart_lsn` — the new leader's *current* position. Every
  byte between the old timeline's archived frontier and there was
  never requested, and nothing reported it: the slot reconciler ran
  with `lastConfirmedLSN=0` so no gap was computed, the fresh branch
  skipped the floor check, and the sink's contiguity guard resets on
  every reconnect. The stream reported success; the hole surfaced
  later as a PITR that could not cross the window.

  A miss on the current timeline now falls back to the frontier of the
  timeline the cluster branched from — a position the new primary can
  still serve, since the lineages share history up to the branch
  point. If it has already recycled past it, the run fails with
  `wal.start_before_slot_restart_lsn`, which carries the remediation
  for unrecoverable WAL. Loud and known beats silent and lost.

  A deployment running only `wal stream` — the documented
  streaming-only HA posture — had no other producer of this signal.

- **The agent measures the failover gap instead of reading it as a
  bootstrap.** The Patroni coordinator asked for the archive frontier
  using the *new* leader's timeline, so on the first reconcile after
  every promotion the lookup missed and returned zero — which the slot
  reconciler reads as "first-time bootstrap" and which short-circuits
  the gap calculation. On the one event the calculation exists for, it
  was guaranteed to measure nothing: no gap event, nothing recorded,
  and later no record with which to refuse an unsafe PITR. A real
  failover gap and a clean handover produced identical output.

- **`wal audit` detects WAL holes that straddle a timeline change.**
  Gap detection skipped every timeline transition outright, so it could
  only find holes *inside* one timeline. A failover is a timeline
  transition, which put the blind spot exactly where an HA deployment
  is most likely to lose WAL — and the nightly soak's "the WAL lineage
  must be gap-free" gate runs `wal audit`, so it inherited the same
  hole. Segment numbering is continuous across a promotion, so the
  ordinary arithmetic was already correct at the boundary; the skip was
  never needed. Overlap, where an old timeline holds segments past the
  branch point written by a primary that was later fenced, is still not
  reported — that is diverged history, not missing WAL. Gaps that
  straddle a change now carry `end_timeline` in the JSON (omitted
  otherwise, so the result shape is unchanged for existing consumers)
  and name the transition in text output.

- **`gameday run patroni_failover` measures the invariant it
  declares.** The slot-observation seam was never wired outside tests,
  so the shipped tier-L4 drill always took its unmeasured branch and
  returned a pass on the strength of the leader having moved — which is
  not evidence that the promotion kept the WAL. It also evaded the
  guard written for exactly this shape, which keys on evidence tagged
  `deferred` while this branch said `unmeasured`. The seam is now
  wired to the same reconciler path the agent uses; when it genuinely
  cannot be measured the run is deferred rather than passed; and the
  guard now works from a classified set of kinds, so the next synonym
  has to be declared rather than slipping through.

- **A repository can be append-only.** Manifests, integrity runs, DSA
  reports, threshold rosters and headers, insider scans, timeline
  histories, tombstones and pushed auxiliary files were all published
  by writing `<key>.tmp.<rand>` and renaming it into place — which on
  S3 is `HeadObject` + `CopyObject` + **`DeleteObject`**. A repository
  kept as an anti-ransomware copy of record therefore accrued a delete
  marker per WAL segment and per base backup ([#45]).

  Publishing now uses a single conditional `PUT` where the backend
  advertises `ConditionalPut`: atomic, so nothing partial is visible,
  and `If-None-Match: *` rejects a second writer — the two properties
  staging existed to provide, with no staged object and so no delete.
  Backends that cannot (SFTP without `hardlink@openssh.com`) stage
  exactly as before.

  Two paths that deliberately REPLACE an object — rebuilding a corrupt
  replica, and `repair manifest`'s overwrite — became a direct atomic
  `Put`. Both previously deleted the key first, leaving a window with
  no object at all.

- **Manifests commit on stores without a conditional COPY** ([#45]).
  S3-compatible stores commonly implement a conditional PUT and not a
  conditional COPY; the staging path needed the COPY, so on those
  stores no manifest could commit at all. Base backups failed with
  `NotImplemented`; `wal stream` did not fail visibly at all — see
  below.

- **`wal stream` stops instead of retrying an unwinnable stream**
  ([#45]). Only pre-stream *setup* errors were classified as permanent,
  so a failure once streaming had begun was retried forever. With a
  repository that could not commit, the reported symptom was the slot
  active, chunks accumulating, `wal list` empty, memory climbing, and
  the process OOM-killed and restarted from the same LSN — with nothing
  logged. The loop now stops on a recognised permanent condition, and
  on a backstop of five consecutive attempts that synced nothing, which
  covers permanent failures that carry no matchable error code.

- **`--output json` no longer suppresses warnings and errors** ([#45]).
  The suppression exists so a JSON consumer parses the final Result
  rather than a progress stream, but it applied to every severity — so
  the reconnect warnings above went nowhere under the renderer a
  Kubernetes deployment would obviously choose.

- **The Helm chart never mounted the keyring it documented** ([#46]).
  `helm-sidecar-chart.md` stated that `/etc/pg_hardstorage/keyring/`
  "mounts as part of the ConfigMap". No template provided it, and the
  StatefulSet had three fixed mounts with no way to add a fourth — so
  there was no way at all to persist a keyring for
  `kek_ref: local:default` on the chart.

  The keyring now mounts from a **Secret**, via `keyring.existingSecret`
  (bring your own — sealed-secrets, external-secrets, a CSI driver) or
  `keyring.files` (inline `filename` → base64, for small deployments).
  `extraVolumes` / `extraVolumeMounts` cover anything the chart does
  not model. Nothing is rendered when both keyring options are empty,
  so a cloud-KMS deployment mounts exactly what it did before.

  The page was wrong about the destination as well as the mechanism:
  key material in a ConfigMap is readable by anyone with
  `get configmap`, a lower bar than `get secret` wherever RBAC
  separates the two. It now describes the Secret.

- **`scp`: a successful read reported failure on Close.** `Close`
  returned `io.EOF` after a complete, correct read — the reader waits
  for the remote `cat` to finish, and closing an already-finished ssh
  session yields `io.EOF`, which was passed straight through.
  `defer rc.Close()` hides this, which is how it survived since
  v1.0.0. A caller that checks `Close` — the correct way to use an
  `io.ReadCloser` — discarded perfectly good bytes and reported a
  fault in the data.

- **`scp`: a failed remote read looked like an empty object**, and a
  key deleted concurrently surfaced as a transport failure rather than
  `ErrNotFound`. Both are read-side, on the path a restore takes.

- **Two game-day scenarios could not fail.** `agent_kill` and
  `patroni_failover` each appended evidence saying the runtime drive
  was deferred and then returned `pass: true`. `gameday run
  patroni_failover` — declared tier L4, the tier an auditor reads as
  "we tested catastrophic failover" — exited 0 having promoted nothing
  and measured nothing, and `gameday report` counted it a success,
  indistinguishable from a scenario that ran and held. Both now drive
  real faults (see Added); a scenario that declares an invariant
  without driving it reports `deferred: true`, `pass: false` and
  `notimpl.scenario` — not a failed invariant, but never a pass.

- **`gameday run <scenario>` misdiagnosed a missing `--repo`.** The
  unknown-deployment hint, which is right for `backup <deployment>`,
  fired on any `usage.missing_flag` mentioning `--repo` — telling
  operators that `patroni_split_brain` "is not in pg_hardstorage.yaml
  (configured: ...)" and pointing them at `deployment list` for a
  scenario name, moving the exit code from 2 (usage) to 6 (notfound).
  It is now scoped to commands whose positional really is a deployment.

- **Documentation that described a binary we do not ship.** A sweep of
  every operator-facing surface; each drift below is now held by a
  test:

  - `severity` was documented as an `int8` carrying "RFC 5424 numeric
    severity" in both the `Event` and `Error` tables. It is a
    **string** on the wire (`{"severity": "warning"}`, never `4`), so
    a consumer comparing `severity <= 4` never matches and never
    errors. The `component` and `op` examples named `wal`, `kms`,
    `backup.start` and `kms.unwrap`; none of those exist.
  - 19 documented `jq` expressions across 13 pages addressed
    `.result.body.<field>`. There is no `body` level, so all 19
    evaluated to `null`: the SLO gates in `slo-as-code.md` are `jq -e`
    and would fail forever, R2's recovery loop iterates `null`, and
    `--template` renders a missing key as empty **with exit 0**.
  - `storage.no_space` and `kms.key_missing` were documented with exit
    8, which the reference page defines as transient-retry. Neither
    code exists; the real conditions are `preflight.repo_full`
    (exit 4) and `restore.kek_resolve_failed` / `restore.kek_mismatch`
    (exit 1). An `if [ $? -eq 8 ]` retry loop was wrapped around a
    full disk.
  - `usage.no_pg_verifybackup` (exit 2) is `verify.missing_tool`
    (exit 9) — misuse and verification-failed are opposite ends of a
    cron policy.
  - The `splitbrain.*` namespace was undocumented entirely: three
    codes an operator can hit with nowhere to look them up.
    `wal.slot_create_failed` on the reference page is
    `wal.slot_ensure_failed`.
  - R6 described the WAL-gap signal as a `wal.slot_recreated` notice.
    That name does not exist; a non-zero gap raises
    `wal.follower.wal_gap_detected` at **critical**, and the notice is
    the no-gap case. `enable-policy.md` claimed an audit event on
    every startup that is never emitted, and `plugins/index.md` listed
    five plugin-lifecycle audit types that do not exist, linking a
    reference page that is not in this repository.
  - `doctor --fix`, `list --tenant` and `gameday run --scenario` do
    not exist. `rotate-kek.md`'s two console blocks were invented, and
    its resumability loop polled a `would_rewrite` field the output
    does not carry.

### Added

- `repo check` reports the repository's **commit mode**
  (`conditional_put` or `stage_and_rename`), so the difference is
  visible before it bites rather than after.
- The S3 backend's `conditional_put=native` parameter is documented.
  Behind an `endpoint=` override the plugin will not assume the store
  enforces `If-None-Match` on PUT — assuming wrongly would make every
  single-winner guarantee silently false — so an operator whose store
  does enforce it must say so to get the append-only commit path.

- **`gameday` scenarios drive real faults.**

  - `patroni_failover` reads the current leader, POSTs `/switchover`,
    waits for a different member to take the leader lock, and
    re-measures replication-slot continuity across the promotion. It
    fails if the leader never moves, if Patroni refuses (no healthy
    candidate), or if the slot had to be recreated past the last
    confirmed LSN. Needs `--deployment` with `patroni.url` set, or the
    new `--patroni-url`.
  - `patroni_split_brain` (new) drills the guarantee R7 depends on: a
    divergent writer must not archive over a segment we already hold.
    It archives a probe segment, re-archives it with different content
    from the same cluster and from a different system identifier
    (expecting `splitbrain.content_mismatch` and
    `splitbrain.system_identifier_mismatch`), then confirms an
    identical re-push still succeeds — refusing an `archive_command`
    retry would wedge WAL archiving for the whole deployment.
  - `agent_kill` drills what a killed agent actually leaves: an
    unrenewed backup lease. It asserts a second agent is excluded
    while the lease is live, and that exactly one of five racing
    agents reclaims it after expiry. It does not signal a process —
    there is no supervisor to re-exec one, and the `pg_backup_start`
    leak its old invariant named cannot happen here, because
    `BASE_BACKUP` runs over a replication connection PostgreSQL tears
    down on disconnect.

  The repository-scoped drills write under a probe deployment name and
  delete it afterwards.

- `patroni.Client.Switchover` — the only mutating Patroni call we
  make. A 412 refusal is its own error class: the cluster answered and
  said no, usually because no replica is healthy enough to promote,
  which is a finding about the cluster rather than a failure to reach
  it.

- `gameday run --patroni-url`, for drilling a cluster that has no
  deployment entry yet.

- The `gameday` result body carries `deferred` and `misconfigured`, so
  a consumer can tell a scenario that did not run from one that ran
  and failed, and a missing flag from a broken invariant.

### Internal

- **Seven docs-truthfulness guards.** The config-YAML surface already
  had one (issue #44's outcome); the rest did not. Repository-URL
  parameters and `PG_HARDSTORAGE_*` variables (both directions), CLI
  flags shown in prose, `.result` paths resolved against each
  command's own result body, error codes and exit codes, event names
  and severities, and — after [#46] — the Helm chart rendered with
  `helm template` and checked against the pages that describe it.

  Two were rewritten after they cried wolf on correct documentation.
  One existing guard turned out to be unable to fail:
  `TestExitCodes_NoUndocumentedRoutes` iterated hand-written lists
  while its comment claimed a new route would fail it. The routing
  table is now enumerable data read at run time, pinned by
  `mutation_exit_route_undocumented`.

- **Windows and macOS unit lanes.** We ship binaries for both and had
  never executed a test on either.

- **A container/volume leak gate** after the integration suite. A
  local sweep once left 699 dangling volumes, which fills the runner
  disk and surfaces as "no space left" in an unrelated job.

- **The Docker soaks moved behind build tags** (`chaos`, `repro34`).
  Making a soak unable to skip had made it run in the default suite,
  where a 3-node Patroni chaos soak hit the `-race` timeout.
  `TestSoaksDoNotSkipOnUnsetEnv` could not see the second one at all:
  its pattern was `PGHS_[A-Z_]+`, with no digits, so
  `PGHS_REPRO34_BIN` was unmatchable.

- **Capability-gated skips must name where the weak backend's
  behaviour is asserted**, and the storage "skips forbidden" lane now
  covers all six backends rather than four — azblob alone had ten
  docker-gated skips outside it.

- A randomised read-race soak across all five real backends, which is
  what found the `scp` Close bug above.

- The release preflight fails on a missing Homebrew tap credential
  instead of discovering it after the tag.


## [1.1.1] — 2026-08-04

### Changed — action may be required

- **A backup now refuses to start when the repository backend cannot
  enforce the backup lease.** The lease is built on an atomic
  create-if-absent; a backend that only emulates one (stat, then write)
  lets two runners pass the check together and both proceed, so the
  lease is written, looks correct in the repo and to `repo gc`, and
  excludes nothing.

  In practice this is **SFTP against a server that does not advertise
  `hardlink@openssh.com`** — every other backend (`file://`, S3, GCS,
  Azure, `scp://`) advertises a native or `link(2)`-based conditional
  create and is unaffected. Affected setups now fail at acquire with
  `backup: repository backend cannot enforce the backup lease`, naming
  the backend and the extension.

  Move to an SFTP server that offers the extension, or to another
  backend. `LeaseOptions.AllowUnenforceable` overrides it for the case
  where exactly one runner can possibly exist — a library option, not a
  flag, matching how unenforceable WORM is handled.

- **A backup refuses to deduplicate against a chunk its own data key
  cannot read.** Chunk keys are global to a repository but the shared
  DEK is per-`kek_ref`, so a deployment pointed at a new `kek_ref`
  without a rotation used to commit a manifest referencing chunks it
  could not decrypt — a backup that succeeded and then failed at
  restore. It now stops with `does not decrypt with this backup's data
  key` and points at `kms rotate`.

### Fixed

- **Two backups of one deployment could run concurrently.** Breaking a
  lapsed lease was a recheck, an overwrite and a timed read-back, with
  nothing atomic in it: a reclaimer that stalled longer than the settle
  window overwrote a winner that had already verified, and both
  reported the lease held. Breaking now requires winning an atomic
  claim keyed to the lease being broken, so a stalled reclaimer cannot
  write at all. Reachable on every backend, not only in theory.
- `gcs`: a Put whose body failed mid-stream committed the truncated
  object instead of aborting it.
- `wal stream --once` could block indefinitely instead of honouring a
  caller-supplied deadline: `cli.Run` discarded any context set by its
  caller rather than deriving its signal context from it.
- KMS provider configuration was not resolved in two remaining unwrap
  paths, so a cloud-KMS deployment could fail to restore or verify.

### Added

- `leases/<deployment>/breaks/<token>.json` — break claims, written
  only when a crashed holder's lease is reclaimed. They accumulate with
  crashes rather than with backups, are a few hundred bytes each, and
  are deliberately never deleted: removing one would let a reclaimer
  still holding that stale token overwrite a live lease. `repo gc`
  ignores them.

### Internal

- Substantial test additions across the lease (now exercised against
  every real backend, not only `file://`), the cross-KEK dedup guard,
  storage capability honesty, SSH credential precedence, config
  round-tripping, the agent's KMS plumbing and the CLI coverage gate;
  plus fixes to test infrastructure that was itself unsound — a shared
  container image tag that raced between packages, host keys pinned by
  port rather than by container, and several tests whose stop condition
  was a wall-clock sleep rather than the thing they were waiting for.

## [1.1.0] — 2026-08-02

A minor bump rather than a patch: this release **adds configuration
surface**. `kms.providers[]` and per-deployment `kek_ref` are new keys
in `pg_hardstorage.yaml`, and the `scp://` storage backend goes from
unusable to working. Existing configurations are unaffected — no
migration, and nothing changes posture on upgrade.

### Security

- **Three CVEs removed from the release binary.** A pre-tag scan of the
  built artifact found vulnerable symbols linked into it:
  `google.golang.org/grpc` 1.80.0 (GO-2026-6061, xDS RBAC + HTTP/2
  transport — the client-stream symbols are on the GCP KMS path),
  `golang.org/x/text` 0.37.0 (GO-2026-5970, infinite loop on invalid
  input in `norm`), and `crypto/tls` from the Go 1.26.3 standard
  library (GO-2026-5856, Encrypted Client Hello privacy leak). Bumped
  to grpc 1.82.1 and x/text 0.39.0, and the Go toolchain pin moves
  1.26.4 → 1.26.5 across every workflow. `go.mod` now carries a
  `toolchain go1.26.5` directive so a local build gets the same
  standard library CI does, rather than whatever the developer happens
  to have installed. The artifact scans clean.

- **The vulnerability gate had been failing open.** `make govulncheck`
  ran only govulncheck's source mode, which on Go 1.26 panics with
  `ForEachElement called on type containing *types.TypeParam` — a
  govulncheck/x-tools generics bug. A panicking gate reported nothing
  and looked green. The target now also runs binary mode against the
  built artifact, and *that* is the hard gate: it needs no SSA
  analysis, so it survives toolchain skew. It is what found all three
  CVEs above; source mode never got far enough to see them.

### Added

- **Cloud KMS is configurable in `pg_hardstorage.yaml`** ([#44]). The
  top-level `kms.providers[]` block and per-deployment `kek_ref` that
  every KMS how-to documented now exist in the config schema; following
  those pages previously failed the strict loader outright
  (`field kms not found in type config.Config`).
- `doctor` reports `config.kek_ref_unknown_scheme` when a deployment's
  `kek_ref` names a scheme no provider in the running build claims.

### Fixed

- **Agent-driven backups can use a cloud KEK** ([#44]). A cloud KEK was
  selectable only through `--kek` / `--kms-config` on an individual
  command, so the scheduler and the control-plane executor — neither of
  which has a command line — always fell back to the local `kek.bin`.
  Both now resolve the deployment's `kek_ref` through the same resolver
  `backup` uses (`runner.ResolveEncryption`), as do `wal push`,
  `wal stream`, `restore`, `verify`, `partial restore` / `partial dump`,
  and recovery drills. A declared `kek_ref` whose provider fails to open
  now fails the run instead of silently downgrading custody.
- **Recovery drills of a cloud-KMS deployment could never pass.** A drill
  builds its restore internally and takes no KMS flags, and its DEK
  resolver hardcoded a nil provider config — so any deployment whose
  provider needs an explicit region or credential failed every drill, and
  `doctor` reported its backups as unproven (CRITICAL).
- `helm-sidecar-chart.md` documented a third, non-existent config shape
  (`kms.<name>.type` / `key_id`); corrected to the real schema.
- **`azure-key-vault://` was never a valid KEKRef scheme.** The
  encryption tutorial and `kms --help` both advertised it; the provider
  registers `azure-kv`. Following either produced
  `kms: unknown KEKRef scheme` on the first encrypted backup.
- **Three more families of unloadable documented config**, found by the
  new schema meta-test and each the same defect as [#44] — the loader is
  strict, so these did not degrade, they refused the whole file:
  - `sinks[].filter` (7 sink how-tos + the operator guide). Sink plugins
    read `min_severity` from `config:`; the `components` allowlist was
    never implemented by any sink and has been removed from the docs.
  - `deployments[].worm` / `worm_retention` (`pci-dss.md`). WORM is a
    repository property set by `repo init --worm-mode/--worm-retention`,
    deliberately init-time only.
  - `deployments[].extras` (`repository-scp.md`, `repository-sftp.md`) —
    see the known issue below.

- **The `scp://` storage backend was unusable and now works.** It reads
  its credentials from a storage-plugin `extras` map, but nothing
  populates that map in production — `storage.Open` builds the config
  from the URL alone — and unlike `sftp://`, `scp://` had no
  environment fallback. Every operation failed at open with
  `scp: extras.known_hosts is required`, so the backend could not be
  used at all. It now reads `PG_HARDSTORAGE_SCP_KNOWN_HOSTS`,
  `…_IDENTITY_FILE`, `…_IDENTITY_PASSPHRASE`, and `…_PASSWORD`,
  matching the sftp plugin's precedence exactly.

  The defect survived a full contract suite because every storage
  suite constructs `StorageConfig` by hand *with* `Extras` populated,
  which the real caller never does. New container-backed tests
  (`internal/plugin/storage/wiring_e2e_test.go`) drive `storage.Open`
  — the production entry point — for `scp://`, `sftp://` and `s3://`,
  so a backend reachable only from a test harness now fails CI.

- **`RenameIfNotExists` disagreed across backends.** `fs://` created the
  destination's parent directory (`os.MkdirAll`) and `s3://` has no
  directories at all, but `scp://` and `sftp://` failed with a bare
  "No such file or directory" when the destination prefix did not exist
  yet. Same documented operation, four backends, two answers. Current
  callers rename within a single directory — a manifest's staging file
  sits beside its final key — so nothing broke in practice, but a caller
  that renamed across prefixes would have worked on a local repo and
  failed on an SSH one. Both SSH plugins now create the parent, matching
  the `fs` reference.

  The contract suite could not have caught this: every rename case used
  `ren/src` → `ren/dst`, one prefix, so the destination directory always
  already existed. A `RenameIfNotExists_AcrossPrefix` case now covers it
  for every backend.

- **The storage contract contradicted itself on `ContentSHA256`.**
  `PutOptions.ContentSHA256` documented an unconditional "the plugin
  MUST verify after writing and return `ErrChecksumMismatch`", while
  `Capabilities.VerifiesContentSHA256` — twenty lines above it in the
  same file — documented the verification as opt-in, advertised only by
  `fs`. S3, Azure, GCS, SFTP and SCP deliberately ignore the field and
  rely on transport-layer integrity, and `internal/repo.CAS` correctly
  gates on the capability (computing the hash unconditionally cost ~9%
  of wal-stream CPU). The behaviour was right; the contract text was
  not, and a caller who trusted it would set `ContentSHA256` against S3
  believing they had post-write verification while nothing checked
  anything. The MUST is now explicitly conditional on the capability.

  A `ContentSHA256_MatchesAdvertisedCapability` contract case now pins
  the two together in whichever direction a backend claims, so a plugin
  that advertises the capability without implementing it fails.

### Known issues

- **`scp://` and `sftp://` are configurable only through
  `PG_HARDSTORAGE_SCP_*` / `PG_HARDSTORAGE_SFTP_*` environment
  variables**, not through `pg_hardstorage.yaml`. The plugins read a
  storage-plugin `extras` map that nothing populates; wiring a config
  surface to it is follow-up work.

- **The LLM helper's bundled runbooks were stale.** The corpus the
  assistant serves mid-incident is a `go:embed` copy refreshed by
  `make sync-llm-docs`; it was never re-run after the CLI-example
  corrections, so R2 still told operators to use `audit append --type
  kms.shred --kek-ref`, flags that no longer parse. Re-synced, and now
  enforced by a test.

### Testing

- A meta-test validates every config snippet in `docs/` against the real
  `config.Config` schema, so a page can't advertise an invented key
  again. It records (and requires the removal of) three pre-existing
  drift families it found: `sinks[].filter`, `deployments[].extras`, and
  `deployments[].worm`/`worm_retention`.
- `TestBundledCorpusMatchesCanonicalDocs` fails whenever a bundled LLM
  doc drifts from its canonical source. The Makefile claimed CI checked
  this; it didn't.
- `TestDocsKEKRefSchemesAreRegistered` checks every KEKRef scheme the
  docs teach against `kms.DefaultRegistry` — the check that would have
  caught `azure-key-vault://`.

[#46]: https://github.com/cybertec-postgresql/pg_hardstorage/issues/46
[#45]: https://github.com/cybertec-postgresql/pg_hardstorage/issues/45
[#44]: https://github.com/cybertec-postgresql/pg_hardstorage/issues/44

## [1.0.17] — 2026-07-27

### Failure-class test harnesses

Five new test harnesses target the failure *classes* the corruption
audits kept finding, so the next bug of each shape is caught
structurally instead of by the next audit:

- **Repo model checker** (`TestModelCheck_*`): seeded random operation
  sequences (plant/delete/undelete/gc/rotate/hold/replicate) through
  the real CLI paths, with global invariants checked after every step
  — every live manifest restorable, every live incremental's chain
  live, the audit chain verifying, the replica never lying. Fixed
  seeds run in CI; a 2000-op randomized run joins the nightly
  chaos-soak workflow, logging its seed for exact replay.
- **Idempotency sweep** (`TestIdempotencySweep`): every maintenance
  command run twice; the second run must succeed and leave durable
  repo bytes unchanged. Already caught (and this change fixes) a
  wart in the shared-DEK rotation migration: re-runs rewrote the
  key slots with fresh nonces on every invocation.
- **Fault sweep** (`TestFaultSweep`): one injected storage failure at
  every call position of each maintenance command; a faulted run must
  fail loudly, and a clean re-run must converge to the fault-free
  reference state.
- **Golden repo** (`TestGoldenRepo_StillReadable`): a frozen
  miniature repo committed under testdata/ (manifests, encrypted
  chunks, shared-DEK object, audit chain) that every future build
  must open, verify, decrypt, and restore byte-exact — the
  format-drift class (verify-sandbox major, verify-anchor indexing)
  caught before release instead of in the field.
- **Encryption path parity**
  (`TestEncryptionResolutionParity_CLIvsAgent`): the CLI and agent
  must resolve backup encryption identically for every keyring state.

### Internal invariant assertions (fail-closed)

New `internal/invariant` package: `invariant.Assert` panics with a
greppable "invariant violation:" prefix when an internal assumption —
a condition that can only be false if the BINARY has a bug — is
violated. Deliberately fail-closed with no production off-switch:
for a backup tool, crashing one run is always cheaper than letting
corrupted internal state flow into a committed artifact; the agent's
schedule engine already converts task panics into task failures, so
one impossible state aborts that task without killing the fleet.
Environmental conditions (storage errors, hostile data, races) remain
ordinary error handling.

Assertions added where the corruption hunts showed invariant-shaped
failure modes: WAL sink hand-off (only exactly-full, segment-aligned
segments may commit), manifest commit (attestation must exist after
signing), lease renewal (must strictly extend expiry — fencing
monotonicity), CDC chunker (boundary within (0, max], ≥ min
mid-stream — a drifting boundary silently regresses dedup repo-wide),
and shared-DEK resolution (never the all-zero key). Additionally,
`Manifest.Validate` now refuses an inverted LSN range (stop before
start), which previously committed green and could never reach
consistency.

### Corruption hunt, round three: nine more fixes

Fresh audits of replication/heal/standby/timetravel and the audit
chain / control plane / config layers, plus the remaining round-two
backlog:

- **Audit chain: a stale head pointer could silently destroy a
  committed event.** The pointer update after an Append is
  best-effort; a crash left it stale-but-valid, the next Append
  recomputed the same sequence, and on a no-conditional-put backend
  its Put overwrote the committed event — with the replacement linking
  PrevHash correctly, so even `VerifyChain` stayed green. Append now
  probes the slot first and relinks instead of writing.
- **`audit verify-anchor` cried tamper on healthy repos.** It resolved
  the anchored event by list index == sequence, which breaks under
  mixed key layouts and WORM retention pruning. Resolution is now by
  parsed sequence.
- **Config drop-in overlays silently dropped retention, TDE,
  audit-anchor, SLO, residency, and classification** for any
  deployment defined in two files — the operator's `keep_monthly: 60`
  drop-in vanished and rotate pruned with the default policy.
  `mergeDeployment` now carries every field, with a reflection canary
  test that fails when a future field lacks a merge arm.
- **Replication committed manifests to the replica over missing or
  failed chunks** — a DR replica that lies about restorability,
  permanently invisible to `replicate verify` once the source copy is
  GC'd. Manifests (backup and WAL) are now withheld unless every
  referenced chunk landed.
- **Timetravel with an LSN target always picked the newest backup**,
  so every historical-LSN session failed at the restore reachability
  gate (PG cannot rewind) — the feature's primary use case was
  inoperative. The picker now selects the latest backup with
  `StopLSN <= target`.
- **A hold on an incremental wedged retention for the whole
  deployment**: the held child left the delete batch, its parent
  stayed in, and the chain guard refused the entire batch — every
  scheduled rotate deleted nothing for the hold's lifetime. The hold
  filter is now chain-aware (ancestors kept as `held_chain_anchor`,
  the rest of the sweep proceeds).
- **The pre-backup ENOSPC gate projected from the latest manifest
  regardless of type**: weekly fulls were projected at the daily
  incremental's size (gate false-passes, full dies mid-run on ENOSPC)
  and incrementals at the full's size (cheap scheduled backups falsely
  refused). Projection is now type-aware.
- **Restore resume trusted the checkpoint blindly**: after an OS
  crash the checkpoint can claim files the filesystem lost (parent
  dirs were never dir-fsynced), yielding a datadir with missing
  relation files — silent for TDE/pre-manifest sources, a wedged
  retry loop otherwise. Resume now stats each claimed file against
  its manifest size and re-materialises on mismatch.
- **Timeline-history capture on failover was one-shot**: a transient
  error during the unrepeatable promotion window skipped both the
  capture and the backfill, silently capping
  `recovery_target_timeline=latest` at the previous timeline in
  streaming-only HA. Capture now retries with backoff, escalates to
  CRITICAL on final failure, and no longer blocks the backfill.

Still documented for a future round: heal's plaintext re-verify
ordering on partial heals, control-plane job requeue after lost
claims, backup WAL-range coverage validation, timeline-history
archival in plain `wal stream`, `.deferred-*` staging reaper,
shared-DEK nonce budget.

### Corruption hunt, round two: eight more fixes

A second audit round (restore/rotate/tarsink, S3/init/manifest, plus
the backlog from round one) fixed eight more corruption and
backup-availability bugs, each with a regression test:

- **KEK rotation could permanently destroy backups.** The manifest
  rewrite was Put-tmp → DELETE original → rename, and a rename failure
  "cleaned up" by deleting the tmp — destroying the only copy at the
  primary key; the backup vanished from every listing AND from GC's
  reference walk, so the next sweep reaped its chunks. The rewrite is
  now a single atomic overwrite: a valid manifest body exists at the
  key at every instant.
- **KEK rotation bricked all future backups and made rotated backups
  unrestorable.** Rotation rewrapped manifests but left the
  authoritative shared-DEK object under the retired KEK (every
  subsequent backup and `wal stream` then hard-failed), and the
  rotated manifests' new `local:v2`-style KEKRef was rejected by every
  shipped resolver. Rotation now migrates the shared-DEK object (same
  DEK, new wrap) including the fixed `local:default` alias the
  CLI/agent stamp; `ResolveOrMint` falls through to the manifest scan
  when the object won't unwrap; and both resolvers route any `local:*`
  ref to the keyring.
- **`backup undelete` could resurrect an incremental whose parent
  chain stayed tombstoned** — a live-listing backup every restore
  refuses, hardening into permanent loss once GC grace expired. The
  chain is now walked and the first dead ancestor named.
- **`repo.Open`'s forward-format gate failed OPEN on transient read
  errors** of `_repo_version.json` (throttle, partition, IAM deny were
  treated like "marker absent = v1.0"), letting an old binary mutate a
  future-format repo whose manifests it skips as "malformed" — and GC
  would reap chunks those manifests reference. Now fail-closed; only a
  definitive not-found takes the legacy path.
- **`Manifest.Validate` accepted structurally unrestorable chain
  shapes**: an incremental with no (or a self-referential) parent
  committed green, skipped the parent-liveness and chain-protection
  guards, and failed only at restore. Validate now enforces
  type/parent/timeline invariants at the same gate that already
  refuses undecryptable encryption shapes.
- **The S3 plugin claimed `ConditionalPut: true` for every endpoint.**
  On S3-compatible endpoints the claim was a guess — and it disables
  the exact mitigations built for honest-false backends (audit-chain
  read-back, lease warning). Custom `?endpoint=` overrides now report
  false unless the operator vouches with `?conditional_put=native`
  (MinIO ≥ 2024, R2); AWS proper stays true.
- **`verify --full` fabricated "skipped" out of environment
  failures**: a sandbox that couldn't see the freshly-written
  `backup_manifest` (bad bind-mount, remote DOCKER_HOST, permissions)
  was classified as "manifest was not captured" and exited 0. When the
  caller captured a manifest, that stderr is now a real failure.
- **Backends with no enforceable durability (sftp/scp) were silent.**
  The backup runner now emits `backup`/`durability_unenforceable` and
  `wal stream` emits `wal.durability`/`unenforceable` when a backend
  has neither a real barrier nor inline-durable writes — a
  storage-host power loss there can tear chunks under a committed
  manifest or lose WAL the slot has advanced past.

Documented, not yet fixed (next round): timeline-history archival in
plain `wal stream`, backup WAL-range coverage validation, restore
resume re-validation after host crash, legal-hold chain-aware
retention filtering, type-aware capacity projection, `.deferred-*`
staging reaper, shared-DEK nonce budget.

### Corruption hunt: five fixes for silent data-corruption and backup-availability bugs

A three-way audit of the write path, the WAL pipeline, and the
encryption/agent layers found and fixed five bugs, each with a
regression test:

- **Agent-scheduled backups were silently unencrypted.** Neither the
  agent's schedule engine nor the control-plane executor ever consulted
  the keystore, so every scheduled backup wrote plaintext even in a repo
  initialised with `--encrypt` — and plaintext-hash dedup then welded
  plaintext and encrypted backups onto the same chunks (manifests
  claiming aes-256-gcm referencing cleartext chunks, breaking the
  crypto-shred guarantee; unencrypted manifests referencing GCM
  envelopes they can never decrypt). Both paths now resolve encryption
  exactly like the interactive CLI, and a corrupt KEK fails the backup
  loudly instead of silently falling back to plaintext.
- **One wedged task starved the agent's scheduler forever.** Tasks fire
  serially with no deadline, so a single hung Run (wedged docker daemon
  during a drill, D-state I/O during a backup) silently stopped every
  scheduled backup on the agent while the process looked healthy. Every
  task now runs under a wall-clock ceiling (per-task override, default
  2× its own cadence clamped to [1h, 48h]); at the ceiling its context
  is cancelled and — if it still won't return — the task is abandoned
  with a loud error so the other tasks keep firing.
- **`repo gc --apply` (and `repair chunks --orphans --apply`) could
  delete chunks an in-flight backup had deduplicated against.** The
  chunk-age floor only protects chunks a running backup *wrote*; chunks
  it *deduplicated against* are old by definition, so a sweep could
  reap them and a signed, committed backup would reference deleted
  chunks. Both sweeps now refuse while any unexpired backup lease
  exists (an unreadable lease refuses too — never "couldn't check,
  deleting anyway") and re-collect references immediately before
  deleting so backups committed since the first snapshot keep their
  chunks. Dry-runs are unaffected.
- **The WAL sink missed gaps that landed exactly on a segment
  boundary.** Right after a segment hand-off there is no current
  segment, so both per-segment guards went blind and a skip to a later
  segment's first byte would commit past an unrecorded hole — PG then
  recycles the missing WAL and the gap becomes permanent. The sink now
  enforces strict stream-level contiguity: every record must start
  exactly where the previous one ended.
- **The streamer reported the apply LSN as the RAM-buffered receive
  position.** Under `synchronous_commit=remote_apply` (reachable via
  `--skip-preflight` or a post-start GUC change) the primary would ACK
  commits whose WAL existed only in the streamer's volatile buffers —
  acknowledged transactions lost if the host died. The standby status
  update now reports apply = flush (the durably-synced position); the
  fast-shutdown drain (issue #101) is unaffected because it only needs
  the write field.

## [1.0.16] — 2026-07-24

### Integrity program: scheduled drills, contract enforcement, chaos soak

Three layers landed to keep "backup that won't restore" in the class of
bugs machines catch first (see the new
[Integrity testing](https://pghardstorage.org/operations/integrity-testing/)
page):

- **Scheduled recovery drills.** Deployments can now declare a
  `schedule.drill` alongside `backup` and `rotate`
  (`pg_hardstorage schedule db1 'daily_at 03:00' --task drill`); the
  agent restores the latest backup into a scratch dir and verifies it on
  that cadence, recording every verdict in the repo's drill history.
  `doctor` gained drill-freshness checks — `recovery.drill_never_run`
  (notice), `recovery.drill_failing` (critical), and
  `recovery.drill_stale` (critical, tunable via `--drill-max-age`,
  default 7d) — plus a `drills` report section for dashboards.
- **Storage-contract concurrency cases are now mandatory.** Every
  backend runs `ParallelPuts_SingleWinner` and
  `ParallelOverwrites_NoTornContent`; a backend claiming
  `ConditionalPut: true` that loses the race is red, while an honest
  `false` skips and its callers degrade loudly instead: the backup
  runner emits a `lease_unenforceable` warning event and the audit
  chain read-back-verifies every slot it wins. The scp backend is now
  contract-tested against a real `sshd`, which surfaced (and fixed) a
  session-open retry needed under `MaxSessions` backpressure. A
  dedicated CI job runs these with the `DEMAND` env vars so the fixtures
  can never silently skip.
- **Nightly chaos soak with a restore-proof gate.** A seeded random
  fault loop (Patroni switchovers, leader pauses, concurrent-backup
  bursts) over a real 3-node cluster with an encrypted repo and a
  continuous — never restarted — `wal stream`. Pass requires every
  committed backup to `verify --full` AND restore, a gap-free
  `wal audit`, and exactly one shared-DEK object; the seed is logged so
  any failure replays deterministically.

The very first soak run caught a real bug, now fixed: **`verify --full`
(and the agent's scheduled verify) ran the wrong-major sandbox for every
backup.** Manifests store the plain PostgreSQL major (`pg_version: 17`),
but the sandbox-major helper expected `server_version_num` form and
divided by 10000 — every backup fell back to the PG18 default sandbox,
whose `pg_verifybackup` rejects a PG17 `pg_control` with "CRC is
incorrect". Healthy, fully-restorable backups were reported as
corrupt. The helper now recognises plain majors; the failure path also
gained the actual pg_verifybackup output in its error message (it
previously pointed at a `tool_stdout` body field that error results
don't carry, and dropped stderr — where pg_verifybackup writes its
findings — entirely).

Also fixed while validating: agent-scheduled drills against an
encrypted repo failed instantly because the drill task did not wire the
keystore KEK resolver the way the `recovery drill` CLI does — it now
does.

## [1.0.15] — 2026-07-23

### Fix: Patroni switchover hang — the real cause (#34, supersedes 1.0.14)

1.0.14 shipped an INCOMPLETE fix for #34 based on a wrong root cause
(reconnect backoff after a server `CopyDone`). Reproducing the bug on a
real 3-node Patroni cluster proved that theory wrong — the old leader
still hung — and revealed the actual mechanism:

When the demoting primary shuts down, its physical walsender waits for
our client to FLUSH-confirm the shutdown-checkpoint LSN before it will
exit. But the checkpoint lands in a *partial* WAL segment, and the WAL
sink only advances its flush position (`SyncedLSN`) when a full 16 MiB
segment commits — so our reported flush never reaches the checkpoint.
PG then spins reply-requested keepalives forever (measured ~1.26M in
~2.5 min), the postmaster can't finish its fast-shutdown, and the
Patroni demote hangs until the streamer is restarted.

The streamer now detects that spin (a burst of caught-up keepalives
with no new WAL) and ends the stream so the walsender can exit; the
reconnect routes to the new primary and resumes gap-free from the real
flush position. The ineffective 1.0.14 reconnect-backoff change is
reverted. Verified end-to-end against a real 3-node Patroni switchover
(old leader now rejoins as a streaming replica in ~90 s; without the
fix it stays stuck at `stopping` indefinitely) plus a unit regression
for the spin detector.

## [1.0.14] — 2026-07-23

### Fix: Patroni switchover hang (#34)

`wal stream` prevented an old leader from restarting during a Patroni
switchover. When the demoting primary's walsender ended the COPY
(`CopyDone`), the stream reconnected on its 1-second floor — but during
`demote in progress` the old node is still a read-write primary, so
`target_session_attrs=primary` routed the reconnect straight back to it
and re-armed a walsender that blocked the very fast-shutdown in
progress. Server-initiated stream ends now reconnect with an escalating
grace delay (≥ 10 s), giving the node walsender-free windows to finish
the demote; the next reconnect then routes to the new primary.

### Fix: concurrency audit — ten bugs (three demonstrated under `-race`)

A three-way review (WAL pipeline, backup/CAS/storage, daemons/audit):

- **Backup lease mutual exclusion** was breakable: a stale-reclaim race
  let two backups hold the same deployment lease, and the runner only
  logged lease loss instead of aborting. Reclaim/renew rewritten to
  recheck → overwrite-in-place → settle-verify; lease loss now aborts
  the backup.
- **scp / sftp fake `IfNotExists`**: the `stat` + `mv -T` emulation let
  two writers both "win" (rename overwrites), silently forking the
  shared DEK (the #31 data-loss class) and destroying committed audit
  events on those backends. Commit is now atomic `ln -T` (link(2)
  EEXIST); sftp advertises `ConditionalPut` only with the hardlink
  extension; the shared-DEK mint reads back for defense in depth.
- **`wal stream` could hang forever** after a status-tick send failure
  on a quiet stream (the receive now unblocks on the per-call context).
- **System-identifier continuity** is rechecked on every reconnect, so
  a failover onto a different cluster can no longer interleave foreign
  WAL into the deployment's lineage.
- The **first Ctrl-C** no longer kills the graceful WAL stop before
  `pg_switch_wal` runs, and `clean_stop` is reported honestly.
- **WAL-gap records** are persisted via a detached context on shutdown
  and the CRITICAL escalation fires on every unpersisted exit path.
- The **agent registry** no longer shares a mutable slice with in-flight
  `/v1/agents` responses; the **syslog sink** no longer closes a
  connection out from under a concurrent emit.

### Fix: restore verification false failure

The post-restore `SELECT 1` probe rejected psql stderr diagnostics
(e.g. the collation-version `WARNING` when a cluster built against one
glibc starts on another) mixed into combined output; it now checks only
the final result row.

## [1.0.13] — 2026-07-22

### Fix: intermittently unrestorable encrypted backups under concurrent WAL streaming (#31)

With `wal stream` running, a concurrently-taken base `backup` could
commit a manifest that was silently **unrestorable** — `verify` reported
mass chunk-integrity failures and `restore` failed with
`encryption: unknown algorithm: 1`, even though `backup` exited 0.

Root cause was a check-then-act race in the shared-DEK coordination. The
CAS deduplicates chunks by plaintext hash, so every encrypted artifact
under one KEK must share one DEK. Resolution only scanned *committed*
manifests, so two writers that both started before either committed each
minted a **different** DEK. A PostgreSQL full-page image in WAL that
chunked to the same bytes as a base-backup file then deduped to one CAS
slot, stored under one writer's DEK while the other's manifest referenced
it under the other DEK — undecryptable.

The DEK is now minted through an **atomic single-winner PUT** on a
well-known shared-DEK object (`keys/shared-dek/<kekref-hash>.json`): the
first writer wins, every concurrent writer reads back and reuses the
winner's DEK, so streaming and base backups always converge on one DEK.
Existing repos are seeded transparently from their manifests on first
write. Covered by a 24-way concurrent regression test and validated
end-to-end (streaming + racing backups → all verify + restore cleanly;
exactly one shared-DEK object).

## [1.0.12] — 2026-07-16

### Docs: remove false-capability claims (managed DBaaS + unshipped features)

An audit for the "documents a capability that doesn't actually work"
class of bug, prompted by finding that several places claimed support
for fully-managed DBaaS.

- **Managed DBaaS**: the LLM-embedded README, SPEC, and the Kubernetes
  sidecar chart (Chart.yaml + README) stated or implied pg_hardstorage
  works against Amazon RDS/Aurora, GCP Cloud SQL, Azure Database, and
  similar — while the rest of the docs correctly explain it cannot:
  managed services do not expose `BASE_BACKUP` / physical replication
  to customers. All corrected to the accurate "self-managed PostgreSQL
  only" framing. The replication-protocol data plane removes the
  *host-access* barrier — not the `BASE_BACKUP` barrier.
- **Rekor**: a `TransparencyLog` code comment claimed a `rekor.Log`
  implementation ships; only the self-hosted `StorageBackedLog` exists.
  External Rekor is post-v1.0 roadmap (now stated as such).
- **PCI-DSS evidence bundle**: the QSA runbook instructed verifying an
  image-level SLSA attestation that isn't produced (container image
  unpublished; image SLSA is roadmap). Added the caveat and a working
  blob/tarball `slsa-verifier` alternative.
- **FIPS artifact**: build-flavours described an "official
  pg-hardstorage-fips distribution artifact… out of the box"; no such
  artifact ships (it's roadmap). Reworded to build-from-source + a
  planned-artifact note.
- **SPEC packaging**: Scoop and the `-fips`/`-pg-ext` container image
  variants were listed as shipped; marked planned/gated.

No behaviour change.

## [1.0.11] — 2026-07-16

Twelve operator-inconvenience fixes found by exercising the CLI surface,
each covered by a regression test.

### Fix: false alarms and silent wrong-target

- `repo scrub` reported 100% chunk corruption (exit 9) on every
  ENCRYPTED repository — the default posture after `init` — because it
  built a CAS with no decryptor. It now scrubs manifest-aware (the same
  per-manifest CAS `repair scrub` uses), so encrypted chunks decrypt
  and verify. Scheduled scrubs no longer page on every run.
- The global `-c`/`--config` flag was advertised everywhere but read
  nowhere; the tool always loaded the XDG/FHS default. It is now honored
  for both reads and write-back, so `-c staging.yaml` operates on that
  file.
- `lint` always returned `{"status":"valid"}` without reading anything.
  It now validates the resolved config with the real loader (strict
  KnownFields + validation) and fails, with the reason, on a broken one.

### Fix: dry-run / advisory tools no longer give false confidence

- `recovery windows` advertised a PITR range straight across a WAL
  archive hole; it now caps `latest_restore_lsn` at the first hole and
  records the gap.
- `restore --preview` reported "Pre-flight: ✓ ready" for a target past a
  WAL hole that the real restore warns will HALT recovery; preview now
  surfaces the same `wal_archive_hole` finding.
- `capacity report` extrapolated a seconds-long sampling window into
  absurd per-day growth labeled "medium confidence"; confidence now
  requires a real observation window (≥1 day for medium, ≥1 week for
  high) and a sub-day window carries an explicit caveat.
- `rotate` stamped legally-HELD backups `[del ]` in its per-backup
  listing while the summary said `held: N (excluded from delete)`; held
  backups now render `[held]`.

### Fix: wrong error class, hollow stubs, muscle memory

- `recovery readiness` printed the RTO throughput as a nonsensical
  duration (`46603h22m40s`) instead of a byte-rate (`160.0 MiB/s`).
- `--incremental-from` against a PostgreSQL < 17 server was reported as
  the generic `internal` (file-a-bug) code; it is now the structured
  `backup.incremental_unsupported` usage error with a hint.
- `repo init` accepts the repository URL via `--repo` (matching every
  other `repo` verb), not only as a bare positional.
- `explain <command>` now returns the command's real summary, usage, and
  description instead of echoing the argument back.
- `glossary <term>` now returns the term's definition (an unknown term
  is `notfound.term`) instead of dropping the description.

Also: the renderer integer-fidelity fix (YAML/CSV scientific-notation)
was extended to a shared `jsonshape` helper covering tap/junit/pdf/
template.

## [1.0.10] — 2026-07-15

### Fix: `recovery drill` failed every WAL-streaming backup (#26)

The verify sandbox that `recovery drill` and `verify --full` use ran
`pg_verifybackup` without `-n`/`--no-parse-wal`. pg_hardstorage stores
WAL in the repository rather than inside the base backup, so the
restored data directory legitimately has an empty `pg_wal/` — the
WAL-parse step therefore failed every structurally-valid WAL-streaming
backup with `could not find any WAL file`, and the drill reported
`verdict: fail` for backups that restore, recover, and serve data
correctly. The sandbox now verifies the manifest and file checksums
with `-n`, matching the restore path's `--verify` gate (the same
defect was fixed there in 1.0.8).

### Fix: `hold remove` reported success for holds that don't exist

Releasing a hold with a typo'd backup ID printed `✓ Hold released`
and exited 0 while the real hold silently kept blocking retention — a
false success on the legal-hold path. Removal of a nonexistent hold
now fails with `notfound.hold` (exit 6) and points at `hold list`;
releasing an existing hold is unchanged.

### Fix: JSON output shape papercuts

- `backup compare -o json` double-nested its payload under
  `.result.result.*`; the comparison fields now sit at `.result.*`
  like every other command.
- `list` on a deployment with no backups emitted `"backups": null`;
  it now emits `[]`, so `jq '.result.backups[]'` and every other
  iterator handle the empty case.

## [1.0.9] — 2026-07-13

Twenty operator-annoyance fixes, found by systematically exercising the
user-facing surface (first-run flows, error hints, exit codes, output
consistency) and each covered by a regression test.

### Fix: first-run experience

- `init` no longer busy-loops forever (flooding the terminal) when
  stdin is closed — a CI pipe or Ctrl-D now aborts with a structured
  error pointing at flags + `--yes`.
- `init --quick` defaults to a user-writable repository path for
  non-root users instead of failing on `/var/backups/pg_hardstorage`
  with a permission error.
- init's "Next steps" suggests the flagless `wal stream <deployment>`
  (the config it just wrote makes it work) instead of a literal
  `--pg-connection ...` placeholder that retried an unparseable DSN
  forever; operator-input (`usage.*`) errors now fail the stream
  setup fast instead of retrying.
- Ctrl-C / SIGTERM now cancel the command context so deferred cleanup
  runs — interrupting `demo` no longer leaks its throwaway PostgreSQL
  container.

### Fix: hints and error classification

- Every remediation hint is copy-pasteable: doctor's audit-anchor
  hints include `--repo <url>`; the checkpoint-mismatch suggestion
  gives the resume command (it previously steered operators — and
  automation reading its `command` field — toward `rm -rf` of the
  partially-restored target, and referenced a flag that doesn't
  exist); the GDPR erasure report and `jit` help no longer recommend
  the nonexistent `kms shred --tenant`; the plain-restore notice
  names the real `--to` flag.
- A typo'd subcommand under a group (`wal audi`, `repo bogus`) now
  fails with exit 2 and a "did you mean" instead of printing help and
  exiting 0 (a cron job with a typo stayed green forever); unknown
  top-level commands also exit 2.
- An empty backup-ID argument (unset shell variable) is a usage error
  (exit 2) — `verify` previously reported it as a manifest SIGNATURE
  failure (exit 9, the pager-worthy "corrupt/tampered" code).
- A typo'd deployment name yields `notfound.deployment` listing the
  configured names instead of demanding `--pg-connection`/`--repo`.

### Fix: consistency and safety

- `--version` works (CLI muscle memory); the help banner no longer
  claims "v0.2"; `changelog` reports the real binary version.
- `daily_at` schedules are documented as host-local time (they always
  were) and the schedule display shows the actual zone + UTC offset.
- `backup delete` — the most destructive verb — now requires `--yes`
  (or an approval), matching every other gated verb.
- Bare `status` / `rotate` / `audit anchor` resolve `--repo` from the
  config when every deployment shares one repository.
- `--verify` and `--verify-restore` accept each other's vocabulary
  (`skip`≡`off`, `require`≡`required`).
- Durations render as `N ms` everywhere (list/init/verify matched
  show/backup/restore); the `status` tombstone footnote no longer
  blows the table fifty columns wide.
- The generated `restore_command` runs `wal fetch` with `-o text -q`,
  so routine end-of-WAL probes log one line instead of ten-line JSON
  documents in the PostgreSQL server log.

## [1.0.8] — 2026-07-06

### Fix: post-restore verification failed on every base-only restore

The `restore --verify` gate ran `pg_verifybackup` without `-n`, so it
tried to parse WAL. A pg_hardstorage restore lays down the base backup
only — the WAL needed to reach consistency is fetched at recovery time
via the `restore_command` — so the restored data directory has no
`pg_wal` segments yet, and `pg_verifybackup` failed every normal restore
with `could not find any WAL file`, reporting `Verification: failed`. It
now passes `-n` (`--no-parse-wal`), verifying the manifest and file
checksums; a clean restore reports `Verification: passed`.

### Fix: the interactive `simple` helper accepted the wrong repo schemes

`pg_hardstorage_simple` validated `gs://` and `azure://` — schemes with
no registered backend — and rejected the real `gcs://` and `azblob://`.
It now accepts exactly the schemes the storage registry provides
(`file` / `s3` / `gcs` / `azblob` / `sftp` / `scp`).

### Documentation: full accuracy pass against the code

Validated the README and the entire documentation tree against the
shipped binary — capturing real command output where examples are shown
— and corrected everything that did not match: nonexistent commands and
flags, wrong error codes and config keys, stale "roadmap/v0.5" framing
for shipped features, an incorrect Tier-2 plugin-protocol description
(the shipped transport is stdio JSON-RPC), unpublished-artifact
references, and roughly thirty fabricated sample-output blocks. Link
integrity was verified (no dead links).

## [1.0.7] — 2026-07-02

A broad code-review pass fixed 79 correctness bugs across the codebase,
each with a regression test. The whole suite — unit, race, integration
(against real PostgreSQL), and the Patroni failover / data-integrity
lane — is green. Highlights, grouped by blast radius:

### Fix: data-integrity and durability

- Restore placed non-default tablespace contents under the data
  directory root instead of their real tablespace location (while
  `tablespace_map` pointed at an empty directory). Files now carry
  their owning tablespace and restore to the correct path.
- The local-filesystem barrier could, on a retried commit after an
  fsync error, drop already-staged chunks — leaving a committed
  manifest that referenced objects never published (an unrestorable
  backup). Retries now preserve every staged write.
- The Azure backend's rename deleted the source before its async copy
  completed, so a manifest commit could report success with the
  destination absent; it now waits for copy completion.
- Air-gap bundle import now verifies each chunk's SHA-256 against its
  content-addressed key, so a corrupt or tampered bundle can't plant a
  wrong-content chunk that later backups dedup against.
- A WAL slot that Patroni re-created at promotion, ahead of the agent's
  last archived byte, silently masked a real WAL hole; the gap is now
  detected and surfaced so restore pre-flight can refuse a PITR into
  the missing range.

### Fix: security and privacy

- The PKCS#11 KMS reference stamped into every manifest could carry an
  inline HSM PIN in cleartext; the PIN is now stripped from the
  persisted reference.
- `llm ask` / `llm explain` silently ignored a configured `strict` /
  `local-only` privacy mode, and the chat privacy gate ignored an
  endpoint set via environment — either could let a local-only session
  reach a public endpoint. Both now enforce the resolved endpoint.
- Chain-restore staging moved off a predictable, world-writable temp
  path to a private per-restore directory.

### Fix: retention, holds, and the control plane

- Concurrent retention sweeps could orphan a live backup chain or
  defeat a legal hold placed mid-sweep; both delete paths now re-check
  and roll back.
- Agents advertised only `backup`, so restore and verify jobs enqueued
  through the control plane sat queued forever; agents now claim every
  job kind they can execute, and job execution no longer blocks
  heartbeats.

### Fix: compatibility shims

- The Barman, WAL-G, and pgBackRest compatibility layers emitted
  command-line arguments and generated configuration the native CLI
  rejected; the affected `recover` / `check` / `backup-fetch` /
  recovery-target / config-translation paths now work.

### Fix: reporting

- `duration_ms` fields in backup, restore, gameday, and verification
  JSON emitted nanoseconds under a millisecond key (values inflated a
  million-fold); they now emit milliseconds. The JSON keys are
  unchanged.

Also fixed: numerous CLI verb correctness issues (`repo scrub` /
`repo gc` / `repo check` / `status` / `doctor` / `repair` / `audit` /
`list` / `logs`), storage-backend listing/temp-file hygiene, logical-
receiver shutdown and flush correctness, and post-restore verification
cleanup. See the commit history for the full itemised list.

## [1.0.6] — 2026-06-27

### Fix: backups with a non-default tablespace (#17)

A backup of a cluster that has any user tablespace failed to commit with
`backup.manifest_invalid: backup_label is empty (required for restore)`.
PG streams the base/default tablespace archive — the one carrying
`backup_label` and `tablespace_map` — *last* when user tablespaces exist,
but the tar sink only looked for those files in the first archive. It now
captures them from whichever archive holds them, so multi-tablespace
clusters back up (and restore) correctly.

### Fix: `pg_hardstorage demo` now actually runs (#15)

The `demo` command previously printed a one-line description and exited
without doing anything. It now runs the real end-to-end flow — start a
throwaway PostgreSQL in Docker, initialise a repo, back up, restore, and
verify, then clean up — driving your `docker` CLI so a non-default daemon
set via `DOCKER_HOST` (Lima, Colima, Podman) is honoured, and reporting a
clear error if Docker isn't reachable instead of silently succeeding.

## [1.0.5] — 2026-06-26

### Docs: refine product messaging and positioning

More precise product messaging and positioning across the documentation
and the project spec. Wording-only; no code, CLI/API, or on-disk schema
changes.

## [1.0.4] — 2026-06-24

### Fix: deployment-scoped commands now read the deployment config (#12)

`pg_hardstorage backup <deployment>` (and `restore`, `verify`, `list`,
`show`, `status`, `hold`, `rotate`, `recovery`, `repair`, `wal
preflight/stream/list/audit/prune/gaps`, `partial`, `kms verify/shred`,
…) used to demand `--pg-connection` / `--repo` even when the named
deployment already declared them in `pg_hardstorage.yaml`. They now
resolve those values from the deployment catalogue when the flags are
omitted (explicit flags still win); a deployment that isn't configured,
or a genuinely missing flag, still errors as before. Resolution happens
once, in a shared root pre-run hook, so every deployment-scoped command
behaves identically.

## [1.0.3] — 2026-06-24

### Documentation: correctness sweep + cloud-support accuracy

Audited the documentation against the codebase and corrected false or
stale claims. The big one: pg_hardstorage backs up self-managed
PostgreSQL over the physical replication protocol (`BASE_BACKUP` + a
physical slot); fully-managed DBaaS — Amazon RDS, Aurora, Cloud SQL,
Azure Database, Neon, Supabase — do **not** expose `BASE_BACKUP` and are
out of scope. Every "works on managed PG" claim was removed (web-verified
against each vendor's replication docs). Also fixed: feature counts (six
storage backends, one LLM provider), PG-version support (15–18; 15/16/17
CI-required, 18 allow-failure), nonexistent CLI flags in tutorials / ops
guides, broken in-repo file paths, stale version strings, and the
AES-256-GCM-SIV-vs-GCM and cosign-vs-Ed25519 descriptions. CNPG-I, Rekor
anchoring, skill signing, and the FIPS image are now clearly marked
roadmap. Download / verify examples use a `VERSION` variable so they no
longer go stale.

### Documentation: highlight encryption-key custody (#8)

The encryption tutorial and FAQ now state plainly where the local KEK
lives (`kek.bin` in the keyring directory), that losing it makes every
backup under it unrecoverable, that the keyring directory must be backed
up separately from the repository, and that `PG_HARDSTORAGE_KEYRING_DIR`
overrides its location (with `pg_hardstorage doctor` reporting the
resolved path). Also corrected a stale "GCP/Azure/Vault KMS slated for
v0.5+" note (those providers ship today).

### Packaging: wire container-image publishing (GHCR)

The release pipeline can now build and publish multi-arch (amd64/arm64)
distroless images to GHCR with keyless cosign image signatures. Publishing
is gated on the `PUBLISH_CONTAINERS` repo variable — set it once the org
enables Actions package-write on `ghcr.io`; until then the release ships
binaries / `.deb` / `.rpm` / Homebrew as before. Image-level SLSA
provenance remains roadmap. A `goreleaser check` step now validates the
release config in CI.

## [1.0.1] — 2026-06-23

### Packaging: remove the obsolete homebrew-formula.json manifest

Dropped `scripts/homebrew-formula.json`, a leftover hand-maintained tap
manifest that nothing consumes: the Homebrew artefact is generated and
pushed to the tap by goreleaser on release. Updated `scripts/README.md`
accordingly.

### Packaging: publish a Homebrew cask on release

goreleaser now generates and pushes a Homebrew cask to the org-wide tap
(cybertec-postgresql/homebrew-tap) on each release, so
`brew install cybertec-postgresql/tap/pg_hardstorage` works on macOS
(Apple Silicon) and Linux (amd64/arm64). A cask (not a formula) is used
because goreleaser deprecated the formula pipe in v2.16. The macOS path
strips the Gatekeeper quarantine xattr on install, since the binaries
are cosign-signed but not Apple-notarised. No hard PostgreSQL dependency:
the agent talks to PostgreSQL over the replication protocol, so the
optional psql client is surfaced as a caveat instead. The push uses a
dedicated HOMEBREW_TAP_TOKEN secret.

### Installer: fix and harden the curl|sh installer

The `scripts/install.sh` one-liner now works against real releases: it
builds the versioned goreleaser archive name, resolves `latest` via the
GitHub release redirect, and parses `--version`/`--bindir`/`--no-verify`
flags correctly (previously `latest` and the unversioned archive name
both 404'd, and `--version` was mis-read). The script is strict POSIX
`sh` so the canonical `curl | sh` works under dash/busybox without a
bash re-exec. Downloads are verified by SHA-256 against `checksums.txt`,
and by cosign signature when cosign is installed. Added a Cloudflare
Worker (`deploy/cloudflare/`) to serve the script at get.pghardstorage.org.

### Docs: brand the documentation site

The documentation site now matches the pghardstorage.org brand: the
website's navy + cyan palette (light and dark schemes), the wordmark in
the header and a light/dark home-page hero, favicon, typography tuning,
a branded footer with CYBERTEC links, and a right-hand mobile navigation
drawer. The home-page title was de-duplicated and made SEO-friendly, and
Open Graph + Twitter Card meta tags were added for social share previews.
All assets are repo-local (air-gapped posture); no new build dependencies.

### Docs: publish the documentation site to GitHub Pages

The docs CI built and validated the site but never published it. A
push-on-main-gated deploy job now publishes it to GitHub Pages at
docs.pghardstorage.org. PRs continue to only build + preview.

## [1.0.0] — 2026-06-18

### Added

- Initial public release.
