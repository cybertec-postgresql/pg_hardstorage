// orchestrator.go — soak orchestrator: drives fault/recovery loops across compose cells.
package validate

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/cybertec-postgresql/pg_hardstorage/internal/testkit/config"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/testkit/inject"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/testkit/report"
)

// RunOptions wires the orchestrator to its inputs.
type RunOptions struct {
	Project  string
	Seed     int64
	Duration time.Duration
	Loop     LoopOptions
	Faults   *config.Faults
	Cells    []CellRuntime

	// SetupConcurrency caps the number of cells that may run
	// Setup() (initdb + waitForPG) simultaneously.  Once a
	// cell finishes setup it releases its slot for the next
	// cell.  Default 8 — fast enough to parallelise on a
	// generous host, slow enough that a parallel-soak run
	// (multiple slots × 30 cells) doesn't stampede 240
	// initdbs at once and starve every PG of CPU during its
	// own bring-up window.  Iteration bodies AFTER setup
	// run with no concurrency cap; only the bring-up storm
	// is bounded.
	//
	// 0 means "use the default"; pass a negative value to
	// disable throttling entirely (e.g. for tests where
	// every cell is a stub that doesn't really initdb).
	SetupConcurrency int

	// OnEvent receives every Event the loop produces.  Used
	// by the CLI to stream NDJSON to stdout while the soak
	// runs; tests collect into a slice.  Optional — nil
	// disables emission.
	OnEvent func(Event)
}

// recoveryTimeout bounds one fault revert. Generous — a revert may
// restart a container and wait for PostgreSQL — but finite, so a wedged
// revert fails as recovery_failed instead of holding the run past its
// deadline. A var so tests can shrink it.
var recoveryTimeout = 10 * time.Minute

// backupOpTimeout bounds a single backup dispatch. The soak previously bound a
// backup only by the run-wide deadline and the agent's progress-based
// --stall-timeout, so a backup wedged outside progress tracking — a
// slow-trickle hang — held the cell's goroutine (and, via the retention
// gate, the whole fleet) for the rest of the run. A hard per-op bound fails
// it fast as a transient; the next dispatch retries, and a persistently
// wedged cell still trips the MaxBackupGap cell_down floor.
var backupOpTimeout = 30 * time.Minute

// defaultSetupConcurrency is the fallback applied when
// RunOptions.SetupConcurrency == 0.  Picked to keep a
// reasonable host responsive during the bring-up storm of
// a 30-cell parallel-soak slot; operators on bigger boxes
// can raise it via the flag.
const defaultSetupConcurrency = 8

// Event is one observable step of the soak.  Carries enough
// detail for the operator to reconstruct what's happening
// without staring at log files.
type Event struct {
	At        time.Time `json:"at"`
	Cell      string    `json:"cell"`
	Iteration int       `json:"iteration,omitempty"`
	Op        string    `json:"op"` // setup_started | drive | backup_started | ...
	Detail    string    `json:"detail,omitempty"`
	Err       string    `json:"err,omitempty"`
}

// Run kicks off the soak.  Each cell runs in its own goroutine.
// Returns when every cell finishes (duration elapsed, fatal
// failure on the cell, or context cancelled by the caller).
func Run(ctx context.Context, opts RunOptions) (*report.Report, error) {
	if len(opts.Cells) == 0 {
		return nil, fmt.Errorf("validate: no cells")
	}
	opts.Loop.defaults()
	if opts.Project == "" {
		opts.Project = "pgvalidate"
	}
	startedAt := time.Now().UTC()
	rep := report.New(opts.Project, opts.Seed, startedAt)

	// Run-wide deadline ctx.  Each cell sees the same.
	runCtx, cancel := context.WithTimeout(ctx, opts.Duration)
	defer cancel()

	var (
		wg          sync.WaitGroup
		mu          sync.Mutex
		emit        = opts.OnEvent
		cellsByName = map[string]CellRuntime{}
	)
	for _, c := range opts.Cells {
		cellsByName[c.Name()] = c
	}
	if emit == nil {
		emit = func(Event) {}
	}

	emitEvent := func(ev Event) {
		ev.At = time.Now().UTC()
		mu.Lock()
		emit(ev)
		mu.Unlock()
	}

	// Setup-concurrency semaphore.  Bounds the bring-up
	// storm — each cell acquires a slot before Setup() and
	// releases it as soon as Setup() returns (the rest of
	// the iteration body runs unthrottled).  See
	// RunOptions.SetupConcurrency for the rationale.
	setupCap := opts.SetupConcurrency
	if setupCap == 0 {
		setupCap = defaultSetupConcurrency
	}
	var setupSem chan struct{}
	if setupCap > 0 {
		setupSem = make(chan struct{}, setupCap)
	}

	gate := newRetentionGate()
	var appliers []RetentionApplier
	for _, c := range opts.Cells {
		if ra, ok := c.(RetentionApplier); ok {
			appliers = append(appliers, ra)
		}
	}
	retCtx, retCancel := context.WithCancel(runCtx)
	retDone := make(chan struct{})
	if len(appliers) > 0 && opts.Loop.RetentionInterval > 0 {
		go func() {
			defer close(retDone)
			runRetentionWindows(retCtx, opts.Cells, gate, opts.Loop, emitEvent)
		}()
	} else {
		close(retDone)
	}

	for i, cell := range opts.Cells {
		wg.Add(1)
		go func(idx int, cell CellRuntime) {
			defer wg.Done()
			cr := report.CellReport{
				Name: cell.Name(), Pass: true,
			}
			runCellLoop(runCtx, cell, &cr, opts, emitEvent, setupSem, gate)
			mu.Lock()
			rep.Cells = append(rep.Cells, cr)
			mu.Unlock()
		}(i, cell)
	}
	wg.Wait()
	retCancel()
	<-retDone

	// Aggregate fault stats across cells.  We didn't track
	// per-prefix counts inside the cell loop (kept it simple);
	// the soak driver's caller can wire that in by intercepting
	// emit.  For v1 we expose totals only.
	for _, c := range rep.Cells {
		rep.FaultStats.TotalApplied += c.FaultsApplied
		// RecoveryFails was rendered by the report ("- Recovery
		// failures: %d") and incremented by nothing, so every soak
		// reported zero unrevertable faults regardless of how many
		// recovery_failed events fired.
		rep.FaultStats.RecoveryFails += c.RecoveryFails
		rep.FaultStats.ApplyFails += c.FaultApplyFails
	}
	// Move any cell-attributed failures into rep.Failures so
	// AddFailure semantics match — but the loop already
	// populates rep.Failures via emitEvent? No — we collect
	// failures cell-side and copy them into rep here.
	mu.Lock()
	failures := pendingFailures
	pendingFailures = nil
	mu.Unlock()
	for _, f := range failures {
		rep.AddFailure(f)
	}

	// Sort cells alphabetically for deterministic report
	// output across runs.
	sort.Slice(rep.Cells, func(i, j int) bool {
		return rep.Cells[i].Name < rep.Cells[j].Name
	})

	rep.Finalize(time.Now().UTC())
	return rep, nil
}

// pendingFailures is a process-global slice the cell loop
// appends to via reportFailure.  We splice it onto the report
// after wg.Wait() so the failures arrive in the report in the
// order they happened; tests reset it via ResetForTesting.
var (
	pendingFailures []report.Failure
	pendingMu       sync.Mutex
)

// ResetForTesting clears any cross-test state.  Tests call this
// in t.Cleanup or at the top of TestMain — exposed so the
// orchestrator's tiny global doesn't leak between cases.
func ResetForTesting() {
	pendingMu.Lock()
	pendingFailures = nil
	pendingMu.Unlock()
}

// recordFailure is the one way a failure enters the report: it
// announces it on the event stream as cell_failed (so live consumers —
// the Pushgateway pass gauge — reach the same verdict the report does)
// and stores it. Returns reportFailure's "first failure for this cell".
func recordFailure(emit func(Event), f report.Failure) bool {
	emit(Event{Cell: f.Cell, Iteration: f.Iteration, Op: "cell_failed",
		Detail: f.Kind, Err: f.Message})
	return reportFailure(f)
}

// reportFailure stores a failure for the orchestrator to splice
// into the final report.  Returns true if this is the cell's
// first failure (so the caller knows to abort the iteration).
func reportFailure(f report.Failure) bool {
	pendingMu.Lock()
	defer pendingMu.Unlock()
	first := true
	for _, existing := range pendingFailures {
		if existing.Cell == f.Cell {
			first = false
			break
		}
	}
	pendingFailures = append(pendingFailures, f)
	return first
}

// runCellLoop is the per-cell goroutine body.  setupSem,
// when non-nil, is the bounded channel that throttles
// concurrent Setup() calls — see RunOptions.SetupConcurrency
// for why.  We acquire BEFORE emitting setup_started so the
// "started" event reflects when the cell actually begins
// initdb, not when it joined the queue.  Released as soon
// as Setup() returns (success or failure) so the next
// queued cell can begin.
func runCellLoop(
	ctx context.Context,
	cell CellRuntime,
	cr *report.CellReport,
	opts RunOptions,
	emit func(Event),
	setupSem chan struct{},
	gate *retentionGate,
) {
	rng := rand.New(rand.NewSource(opts.Seed ^ hashName(cell.Name())))
	// Each cell verifies at its own phase of the VerifyEvery cycle. A
	// restore-verify materialises the whole cluster in a sandbox (12 GB
	// per enterprise_heavy cell), and cells that start together stay in
	// step: every cell verifying at the same iteration stacked 4x12 GB of
	// sandboxes at once and walked the host towards the disk guard.
	verifyPhase := int(uint64(hashName(cell.Name())) % uint64(opts.Loop.VerifyEvery))
	cr.UpFor = 0
	startedAt := time.Now()

	if setupSem != nil {
		// Block until a slot is available or the run is
		// cancelled.  Cancellation aborts the wait without
		// emitting setup_started, so a cancelled queue
		// doesn't fill the report with phantom failures.
		select {
		case setupSem <- struct{}{}:
			// Held until Setup() returns; release happens
			// AFTER the Setup() call below so the next
			// queued cell can begin initdb without waiting
			// for this cell's entire iteration loop to end.
			// Using defer would hold the slot for the cell's
			// full lifetime, defeating the throttle.
		case <-ctx.Done():
			cr.Pass = false
			cr.FirstFailureMsg = "cancelled before setup: " + ctx.Err().Error()
			emit(Event{Cell: cr.Name, Op: "cell_failed", Detail: "cancelled", Err: cr.FirstFailureMsg})
			return
		}
	}

	releaseSetupSlot := func() {
		if setupSem == nil {
			return
		}
		select {
		case <-setupSem:
		default:
		}
	}

	emit(Event{Cell: cr.Name, Op: "setup_started"})
	if err := cell.Setup(ctx); err != nil {
		releaseSetupSlot()
		cr.Pass = false
		cr.FirstFailureMsg = "setup failed: " + err.Error()
		emit(Event{Cell: cr.Name, Op: "setup_failed", Err: err.Error()})
		recordFailure(emit, report.Failure{
			At: time.Now().UTC(), Cell: cr.Name, Iteration: 0,
			Kind: "setup", Message: err.Error(),
		})
		return
	}
	releaseSetupSlot()
	emit(Event{Cell: cr.Name, Op: "setup_ok"})
	defer func() {
		_ = cell.Teardown(context.Background())
		cr.UpFor = time.Since(startedAt)
	}()

	// Optional bulk seed.  The cell honours its own
	// Profile.SeedTargetGB; passing 0 leaves seeding fully
	// driven by the runtime's profile.  Failure here is fatal
	// for the cell — without the seeded data the iteration
	// loop's assertions wouldn't be meaningful.
	emit(Event{Cell: cr.Name, Op: "seed_started"})
	if err := cell.Seed(ctx, 0); err != nil {
		cr.Pass = false
		cr.FirstFailureMsg = "seed failed: " + err.Error()
		emit(Event{Cell: cr.Name, Op: "seed_failed", Err: err.Error()})
		recordFailure(emit, report.Failure{
			At: time.Now().UTC(), Cell: cr.Name, Iteration: 0,
			Kind: "seed", Message: err.Error(),
		})
		return
	}
	emit(Event{Cell: cr.Name, Op: "seed_ok"})

	// Sidecars: an UPDATE-heavy background writer + a
	// continuous WAL streamer.  Both are no-ops when the
	// profile doesn't enable them; their lifecycle is
	// bracketed by the deferred Stop calls so they wind down
	// cleanly even on a fatal failure inside the iteration
	// loop.  Order matters on stop: WAL stream first, so the
	// final WAL-lag sample is taken while the writer is
	// still pushing transactions through.
	if err := cell.StartSustainedLoad(ctx); err != nil {
		cr.Pass = false
		cr.FirstFailureMsg = "sustained load failed to start: " + err.Error()
		emit(Event{Cell: cr.Name, Op: "sustained_load_failed", Err: err.Error()})
		recordFailure(emit, report.Failure{
			At: time.Now().UTC(), Cell: cr.Name, Iteration: 0,
			Kind: "sustained_load", Message: err.Error(),
		})
		return
	}
	// Only claim the writer started if one actually did.
	//
	// StartSustainedLoad is a documented no-op when the profile
	// leaves SustainedClients at 0 — which the default profile
	// (oltp_smoke) does — and it signals that by returning nil,
	// indistinguishable here from a writer that really launched.
	// Emitting "started" either way put 21 sustained_load_started
	// events in an 8 h run that had no sustained writer at all,
	// while the report's own Writer column correctly read "—".
	//
	// An event stream that overstates what ran is the specific
	// failure this soak already shipped once: in v1.4 the
	// WAL-stream sidecar was dead for most of a run and the
	// report looked healthy. Say "skipped" when it is skipped.
	if cell.SustainedWriterActive() {
		emit(Event{Cell: cr.Name, Op: "sustained_load_started"})
	} else {
		emit(Event{Cell: cr.Name, Op: "sustained_load_skipped",
			Detail: "profile sets no sustained_clients"})
	}
	if err := cell.StartWALStream(ctx); err != nil {
		cr.Pass = false
		cr.FirstFailureMsg = "wal stream failed to start: " + err.Error()
		emit(Event{Cell: cr.Name, Op: "wal_stream_failed", Err: err.Error()})
		recordFailure(emit, report.Failure{
			At: time.Now().UTC(), Cell: cr.Name, Iteration: 0,
			Kind: "wal_stream", Message: err.Error(),
		})
		return
	}
	emit(Event{Cell: cr.Name, Op: "wal_stream_started"})
	defer func() {
		// Use a fresh context so an already-cancelled soak ctx
		// doesn't bypass the stop sequence.  Both helpers
		// merge their stats into cr.LoadStats so the report
		// gets a single composed picture.
		stopCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if s, _ := cell.StopWALStream(stopCtx); s != nil {
			mergeLoadStats(cr, s)
		}
		if s, _ := cell.StopSustainedLoad(stopCtx); s != nil {
			mergeLoadStats(cr, s)
		}
	}()

	var lastBackupID string

	// Repo-corruption faults (manifest_targeted_corruption,
	// truncated/missing_wal_segment) damage this cell's own backups —
	// DockerCellRuntime scopes them to its deployment. A restore of a
	// backup that existed when such a fault landed may then rightly be
	// refused: that is the product DETECTING the damage, the success
	// signal. lastBackupAt / corruptedAt tell those restores from a
	// genuine failure: only a backup completed BEFORE the latest
	// corruption can carry it.
	var lastBackupAt, corruptedAt time.Time

	// Proof of life. A cell a fault killed for good skips every later
	// backup and verify as *_skipped_cell_down, and skips are rightly not
	// failures — so without a floor such a cell PASSED having measured
	// nothing. A backup that completed, or that PostgreSQL refused over
	// injected source corruption, proves the cell and the product ran;
	// going MaxBackupGap without one fails the cell (checked on every
	// skipped backup), and so does a run in which the cell's backups were
	// dispatched and none ever got that far (checked at the end).
	lastAlive := time.Now()
	backupsDispatched, backupsAlive := 0, 0
	cellDown := func(iter int, msg string) bool {
		if recordFailure(emit, report.Failure{
			At: time.Now().UTC(), Cell: cr.Name, Iteration: iter,
			Kind: "cell_down", Message: msg,
		}) {
			cr.Pass = false
			cr.FirstFailureMsg = msg
			return true
		}
		return false
	}
	defer func() {
		if cr.Pass && backupsDispatched > 0 && backupsAlive == 0 {
			cellDown(cr.LastIteration, fmt.Sprintf(
				"none of the cell's %d dispatched backups got to run: the cell was down for the whole run",
				backupsDispatched))
		}
	}()
	for iter := 1; ; iter++ {
		// Check ctx.Done before each iteration; the loop
		// exits cleanly when the soak duration elapses.
		select {
		case <-ctx.Done():
			cr.LastIteration = iter - 1
			emit(Event{Cell: cr.Name, Op: "duration_elapsed",
				Iteration: iter - 1})
			return
		default:
		}

		emit(Event{Cell: cr.Name, Op: "iter_start", Iteration: iter})
		cr.IterationsRun = iter
		cr.LastIteration = iter

		// 1. Drive load.
		if _, err := cell.DriveLoad(ctx); err != nil {
			emit(Event{Cell: cr.Name, Op: "drive_failed",
				Iteration: iter, Err: err.Error()})
			// Non-fatal: continue.  The fault catalogue may
			// be the root cause and the next backup will
			// surface it.
		}

		// Faults, backups and verifies run inside the retention gate: a
		// retention window holds them and waits for in-flight ones to
		// drain, so gc sees a repository with no backup in flight — and
		// no injected fault lands on the window's own rotate or gc (the
		// first gated soak lost a rotate to signal(target=agent_random),
		// which picked the rotate as its random pg_hardstorage process).
		stop := func() bool {
			if !gate.enter(ctx) {
				return false // run ended while a window was open
			}
			defer gate.leave()
			// settleFault scores one fault application and, if it landed,
			// waits the heal window and reverts it. Returns true to stop
			// the cell.
			settleFault := func(fault config.Fault, recovery inject.Recovery, err error) bool {
				switch {
				case err != nil && errors.Is(err, inject.ErrTargetNotRunning):
					// A fault that fires on a cell a PRIOR fault already
					// downed (kill/OOM/SIGTERM) can't be applied — you
					// can't fill the disk of a stopped container or pause
					// a dead PG's archiver. That's a benign race, not a
					// fault-injection failure (signal/cgroup_squeeze
					// already swallow it internally; disk_full /
					// pause_archive surface the typed sentinel). Record it
					// as a skip, mirroring backup_skipped_cell_down /
					// verify_skipped_cell_down, so it doesn't pollute the
					// fault_apply_failed signal the soak triages on.
					emit(Event{Cell: cr.Name, Op: "fault_skipped_cell_down",
						Iteration: iter, Detail: fault.Action})
				case err != nil && errors.Is(err, inject.ErrLimitUnreachable):
					// cgroup_squeeze asked for a memory.max the kernel
					// could not honour (unreclaimable RSS already above
					// the cap, swap disabled). The injector behaved
					// correctly; counting it as fault_apply_failed makes
					// every soak with a 0.7% timing race look like a
					// product failure. Same skip class as cell-down.
					emit(Event{Cell: cr.Name, Op: "fault_skipped_limit_unreachable",
						Iteration: iter, Detail: fault.Action})
				case err != nil && errors.Is(err, inject.ErrNotApplicable):
					// The fault cannot produce its effect here (disk_full
					// whose capped spill cannot fill a large filesystem,
					// pause_archive with no archiver running). Not applied
					// and not a failure — but never counted as a fault the
					// product survived, which is what these used to be.
					emit(Event{Cell: cr.Name, Op: "fault_skipped_not_applicable",
						Iteration: iter, Detail: fault.Action, Err: err.Error()})
				case err != nil:
					cr.FaultApplyFails++
					emit(Event{Cell: cr.Name, Op: "fault_apply_failed",
						Iteration: iter, Detail: fault.Action, Err: err.Error()})
					// Not a failure by itself: some catalogues expect an
					// injector to refuse honestly (inode_exhaustion on an
					// inode-rich host). A refused fault that nonetheless
					// left the cell broken is caught by the backup-gap
					// floor below, not here.
				default:
					cr.FaultsApplied++
					if inject.DefaultRegistry.CorruptsRepo(fault.Action) {
						corruptedAt = time.Now()
					}
					select {
					case <-ctx.Done():
					case <-time.After(opts.Loop.HealWindow):
					}
					recovered := true
					if recovery != nil {
						// The revert gets a context of its own. At the run
						// deadline ctx is already cancelled, and reverting
						// with it failed every docker call at once — the
						// fault then stayed applied through teardown and
						// was reported only as "aborted at deadline".
						// Bounded, so a wedged revert cannot hold the run.
						rctx, rcancel := context.WithTimeout(context.WithoutCancel(ctx), recoveryTimeout)
						rerr := recovery(rctx)
						rcancel()
						if rerr != nil {
							recovered = false
							cr.RecoveryFails++
							emit(Event{Cell: cr.Name,
								Op:        "recovery_failed",
								Iteration: iter, Detail: fault.Action, Err: rerr.Error()})
							// A fault that could not be reverted leaves the
							// cell in the state the fault created for the
							// rest of the run — nothing measured on it
							// afterwards means anything, and a cell a fault
							// killed for good would otherwise skip every
							// later backup as cell-down and PASS. It fails
							// the run as a "recovery" failure: the testbed's,
							// not the product's.
							msg := fmt.Sprintf("fault %s could not be reverted: %v", fault.Action, rerr)
							if recordFailure(emit, report.Failure{
								At: time.Now().UTC(), Cell: cr.Name, Iteration: iter,
								Kind: "recovery", Message: msg,
							}) {
								cr.Pass = false
								cr.FirstFailureMsg = msg
								return true
							}
						}
					}
					// Only claim recovery when the revert actually
					// succeeded. This emit used to be unconditional, so a
					// fault that could NOT be undone emitted
					// recovery_failed and then fault_recovered right
					// behind it -- and fault_recovered is one of the three
					// ops the watch TUI paints as healthy (tui.go), so it
					// being LAST made a poisoned cell read green for the
					// rest of the run.
					if recovered {
						emit(Event{Cell: cr.Name, Op: "fault_recovered",
							Iteration: iter, Detail: fault.Action})
					}
				}
				return false
			}

			// 2. Maybe inject a fault.
			var midBackup *config.Fault
			if rng.Float64() < opts.Loop.FaultProbability && opts.Faults != nil &&
				len(opts.Faults.Faults) > 0 {
				fault := pickWeighted(opts.Faults.Faults, rng)
				if isMidBackupFault(fault.Action) {
					// A *_mid_backup fault exists to race a backup: applied
					// here, before the backup step, it never overlapped one
					// (drop_relation_mid_backup was never mid-backup). It is
					// applied during this iteration's backup instead.
					midBackup = &fault
				} else {
					emit(Event{Cell: cr.Name, Op: "fault_apply",
						Iteration: iter, Detail: fault.Action})
					recovery, err := cell.ApplyFault(ctx, fault.Action)
					if settleFault(fault, recovery, err) {
						return true
					}
				}
			}

			// 3. Backup every N iterations — and whenever a mid-backup
			// fault is waiting for one.
			if iter%opts.Loop.BackupEvery == 0 || midBackup != nil {
				emit(Event{Cell: cr.Name, Op: "backup_started", Iteration: iter})
				cr.BackupsTaken++
				var midRes <-chan midBackupResult
				backupDone := make(chan struct{})
				if midBackup != nil {
					midRes = applyDuringBackup(ctx, cell, *midBackup, backupDone,
						func() { emit(Event{Cell: cr.Name, Op: "fault_apply", Iteration: iter, Detail: midBackup.Action}) })
				}
				backupCtx := ctx
				backupCancel := func() {}
				if backupOpTimeout > 0 {
					backupCtx, backupCancel = context.WithTimeout(ctx, backupOpTimeout)
				}
				id, err := cell.TakeBackup(backupCtx)
				backupCancel()
				close(backupDone)
				if midRes != nil {
					// Settle the fault before scoring the backup, so every
					// exit below leaves it reverted.
					r := <-midRes
					if r.missed {
						emit(Event{Cell: cr.Name, Op: "fault_skipped_backup_finished",
							Iteration: iter, Detail: midBackup.Action})
					} else if settleFault(*midBackup, r.recovery, r.err) {
						return true
					}
				}
				switch {
				case err != nil && ctx.Err() != nil:
					// Run-wide deadline elapsed mid-backup; the
					// orchestrator is shutting down and any
					// SIGKILL'd in-flight backup is a runner
					// artefact, not a system failure.  Roll back
					// the optimistic BackupsTaken increment so
					// the report doesn't double-count an attempt
					// that never had a fair chance to complete.
					cr.BackupsTaken--
					cr.LastIteration = iter - 1
					emit(Event{Cell: cr.Name, Op: "backup_aborted_at_deadline",
						Iteration: iter, Err: err.Error()})
					return true
				case errors.Is(err, ErrCellNotReady):
					// A fault knocked the cell offline and
					// recovery hasn't completed; skip this
					// dispatch rather than counting it as a
					// failure.  The next iteration retries —
					// within MaxBackupGap.
					cr.BackupsTaken--
					backupsDispatched++
					emit(Event{Cell: cr.Name, Op: "backup_skipped_cell_down",
						Iteration: iter})
					if gap := time.Since(lastAlive); opts.Loop.MaxBackupGap > 0 && gap > opts.Loop.MaxBackupGap {
						if cellDown(iter, fmt.Sprintf(
							"no backup for %s (bound %s): the cell stayed down — last: %v",
							gap.Round(time.Second), opts.Loop.MaxBackupGap, err)) {
							return true
						}
					}
				case err != nil && backupCtx.Err() == context.DeadlineExceeded:
					// A single backup dispatch outlived backupOpTimeout while
					// the run itself is still alive — a wedged backup, not a
					// run-shutdown artifact (that is the ctx.Err() case above).
					// Score it as a transient and retry at the next dispatch,
					// mirroring the backup_io_starved posture: a persistently
					// wedged cell still trips the MaxBackupGap cell_down floor.
					cr.BackupsFailed++
					backupsDispatched++
					emit(Event{Cell: cr.Name, Op: "backup_op_timeout",
						Iteration: iter, Err: err.Error()})
				case isIOStarvedFailure(err):
					// A backup that made no progress for --stall-timeout
					// because the HOST'S disk is saturated is the
					// product's own sizing signal, not a defect: the
					// agent's documented suggestion is "reduce
					// concurrent backup load". On a saturated 21-cell
					// host EVERY cell's backup hit it in the first
					// 49 minutes and, scored as a cell-failure, each
					// cell aborted on its first one — killing the
					// whole 8h run before a single retention window
					// had even opened. Record it as a transient and
					// retry at the next dispatch (the failed attempt's
					// backup lease expires within its TTL), mirroring
					// the backup_skipped_cell_down posture. A cell
					// whose backups io_starve for MaxBackupGap in a
					// row still fails via the cell_down floor below.
					cr.BackupsFailed++
					backupsDispatched++
					emit(Event{Cell: cr.Name, Op: "backup_io_starved",
						Iteration: iter, Err: err.Error()})
				case isSourceCorruptionFailure(err):
					// PostgreSQL refused the backup because the SOURCE
					// data is damaged — a page that failed its checksum,
					// a broken index. The soak injects exactly that
					// (torn_page), and detection is the success signal,
					// not a failure.
					//
					// It only started arriving here on PostgreSQL 18,
					// which verifies page checksums during BASE_BACKUP;
					// PG 15-17 copy the torn page and the damage surfaces
					// later, at restore or verify, where the catalogue
					// already expects it. So a criterion of "0
					// backup_failed" was unsatisfiable for any fleet
					// containing PG 18 + torn_page: every such cell
					// aborted on the first hit and burned the rest of its
					// window. All five failing cells in the 2h soak were
					// exactly this, and the one PG18 cell that passed had
					// only been lucky — churn happened to rewrite the
					// corrupted page before the next backup read it.
					//
					// Record it as a detection so the cell keeps running
					// and the rest of its window still measures something.
					cr.CorruptionDetected++
					backupsDispatched++
					backupsAlive++
					lastAlive = time.Now()
					emit(Event{Cell: cr.Name, Op: "backup_refused_source_corruption",
						Iteration: iter, Err: err.Error()})
				case err != nil:
					backupsDispatched++
					cr.BackupsFailed++
					emit(Event{Cell: cr.Name, Op: "backup_failed",
						Iteration: iter, Err: err.Error()})
					if recordFailure(emit, report.Failure{
						At: time.Now().UTC(), Cell: cr.Name, Iteration: iter,
						Kind: "backup", Message: err.Error(),
					}) {
						cr.Pass = false
						cr.FirstFailureMsg = "backup failed: " + err.Error()
						return true
					}
				default:
					backupsDispatched++
					backupsAlive++
					lastAlive = time.Now()
					lastBackupID = id
					lastBackupAt = time.Now()
					emit(Event{Cell: cr.Name, Op: "backup_completed",
						Iteration: iter, Detail: id})
				}
			}

			// 4. Restore-verify every M iterations (only if we
			// have a backup to verify).
			if (iter+verifyPhase)%opts.Loop.VerifyEvery == 0 && lastBackupID != "" {
				emit(Event{Cell: cr.Name, Op: "verify_started",
					Iteration: iter, Detail: lastBackupID})
				cr.RestoresAttempted++
				err := cell.VerifyRestore(ctx, lastBackupID)
				switch {
				case err != nil && ctx.Err() != nil:
					// Run-wide deadline elapsed mid-verify; the
					// orchestrator is shutting down and any
					// SIGKILL'd in-flight restore is a runner
					// artefact, not a system failure.  Mirrors
					// the backup_aborted_at_deadline path above
					// — without this, a 10-min soak that fires
					// verifies near the end racks up bogus
					// verify_failed entries (signal: killed,
					// empty output) once the wall-clock timer
					// cancels the docker exec subprocess.  Roll
					// back the optimistic RestoresAttempted
					// increment so the report doesn't count an
					// attempt that never had a fair chance to
					// complete.
					cr.RestoresAttempted--
					cr.LastIteration = iter - 1
					emit(Event{Cell: cr.Name, Op: "verify_aborted_at_deadline",
						Iteration: iter, Err: err.Error()})
					return true
				case errors.Is(err, ErrCellNotReady):
					// A fault knocked the cell offline and recovery
					// hasn't completed; skip this verify rather than
					// counting it as a failure — mirrors the
					// backup_skipped_cell_down path above.  The next
					// verify-eligible iteration retries.
					cr.RestoresAttempted--
					emit(Event{Cell: cr.Name, Op: "verify_skipped_cell_down",
						Iteration: iter})
				case err != nil && !corruptedAt.IsZero() && lastBackupAt.Before(corruptedAt):
					// The backup predates a corruption fault this cell
					// injected into its own repository files; refusing
					// to restore it is detection, not failure.
					cr.CorruptionDetected++
					emit(Event{Cell: cr.Name, Op: "verify_refused_injected_corruption",
						Iteration: iter, Detail: lastBackupID, Err: err.Error()})
				case err != nil:
					cr.RestoresFailed++
					emit(Event{Cell: cr.Name, Op: "verify_failed",
						Iteration: iter, Err: err.Error()})
					if recordFailure(emit, report.Failure{
						At: time.Now().UTC(), Cell: cr.Name, Iteration: iter,
						Kind: "verify", Message: err.Error(),
					}) {
						cr.Pass = false
						cr.FirstFailureMsg = "verify failed: " + err.Error()
						return true
					}
				default:
					emit(Event{Cell: cr.Name, Op: "verify_ok",
						Iteration: iter, Detail: lastBackupID})
				}
			}

			return false
		}()
		if stop {
			return
		}

		// 5. Optional sleep between iterations.
		if opts.Loop.IterationInterval > 0 {
			select {
			case <-ctx.Done():
			case <-time.After(opts.Loop.IterationInterval):
			}
		}
	}
}

// midBackupDelay is how long after a backup starts a mid-backup fault is
// applied: long enough for the backup to be under way, short enough to
// land well inside a real one. A var so tests can shrink it.
var midBackupDelay = 2 * time.Second

// isMidBackupFault reports whether action names a fault meant to race a
// backup (drop_relation_mid_backup, ...).
func isMidBackupFault(action string) bool {
	pa, err := inject.ParseAction(action)
	return err == nil && strings.HasSuffix(pa.Prefix, "_mid_backup")
}

// midBackupResult is a mid-backup fault's outcome; missed means the
// backup ended (or the run did) before the fault was applied, so it was
// not.
type midBackupResult struct {
	recovery inject.Recovery
	err      error
	missed   bool
}

// applyDuringBackup applies fault midBackupDelay after the backup
// starts, unless backupDone closes first. announce runs just before the
// fault is applied.
func applyDuringBackup(ctx context.Context, cell CellRuntime, fault config.Fault, backupDone <-chan struct{}, announce func()) <-chan midBackupResult {
	res := make(chan midBackupResult, 1)
	go func() {
		select {
		case <-time.After(midBackupDelay):
		case <-backupDone:
			res <- midBackupResult{missed: true}
			return
		case <-ctx.Done():
			res <- midBackupResult{missed: true}
			return
		}
		announce()
		recovery, err := cell.ApplyFault(ctx, fault.Action)
		res <- midBackupResult{recovery: recovery, err: err}
	}()
	return res
}

// pickWeighted picks a fault using the catalogue's Weight as
// a probability mass.  All-zero weights treat every fault
// uniformly.
func pickWeighted(faults []config.Fault, rng *rand.Rand) config.Fault {
	total := 0
	for _, f := range faults {
		if f.Weight > 0 {
			total += f.Weight
		}
	}
	if total == 0 {
		return faults[rng.Intn(len(faults))]
	}
	pick := rng.Intn(total)
	for _, f := range faults {
		if f.Weight <= 0 {
			continue
		}
		if pick < f.Weight {
			return f
		}
		pick -= f.Weight
	}
	return faults[len(faults)-1] // unreachable
}

// mergeLoadStats folds Stop{SustainedLoad,WALStream} output
// into the cell report.  We merge rather than overwrite
// because the two sidecars contribute disjoint fields
// (sustained writer → TPS / latency / WAL bytes; WAL streamer
// → lag), and either may be enabled independently.
func mergeLoadStats(cr *report.CellReport, src *report.LoadStats) {
	if src == nil {
		return
	}
	if cr.LoadStats == nil {
		cr.LoadStats = &report.LoadStats{}
	}
	dst := cr.LoadStats
	if src.TPSAvg != 0 {
		dst.TPSAvg = src.TPSAvg
	}
	if src.SustainedWriterRestarts != 0 {
		dst.SustainedWriterRestarts = src.SustainedWriterRestarts
	}
	if src.SustainedWriterUptimePct != 0 {
		dst.SustainedWriterUptimePct = src.SustainedWriterUptimePct
	}
	if src.LatencyP95Ms != 0 {
		dst.LatencyP95Ms = src.LatencyP95Ms
	}
	if src.WALBytesWritten != 0 {
		dst.WALBytesWritten = src.WALBytesWritten
	}
	if src.WALStreamLagBytes != 0 {
		dst.WALStreamLagBytes = src.WALStreamLagBytes
	}
	if src.WALRepoLagBytes != 0 {
		dst.WALRepoLagBytes = src.WALRepoLagBytes
	}
	if src.WALSegmentsCommitted != 0 {
		dst.WALSegmentsCommitted = src.WALSegmentsCommitted
	}
	if src.SustainedWriterRan {
		dst.SustainedWriterRan = true
	}
	if src.WALStreamRan {
		dst.WALStreamRan = true
	}
	if src.WALStreamRestarts != 0 {
		dst.WALStreamRestarts = src.WALStreamRestarts
	}
	if src.WALStreamUpAtStop {
		dst.WALStreamUpAtStop = true
	}
	if src.WALStreamDownFor != "" {
		dst.WALStreamDownFor = src.WALStreamDownFor
	}
}

// hashName produces a stable per-cell uint64 used to mix into
// the shared seed so different cells take different fault
// trajectories.
func hashName(s string) int64 {
	h := uint64(1469598103934665603)
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= 1099511628211
	}
	return int64(h)
}

// sourceCorruptionCodes are the structured error codes the backup
// runner emits when PostgreSQL itself refuses to hand over the data
// because that data is damaged (see
// internal/backup/runner/sourceerror.go).
//
// The soak injects source corruption on purpose (torn_page), so this
// is a DETECTION, not a product failure — the same posture the fault
// catalogue already takes for corruption that surfaces at restore or
// verify time.
var sourceCorruptionCodes = []string{
	"source_corruption.data_checksum",
	"source_corruption.index",
}

// isSourceCorruptionFailure reports whether a backup error is
// PostgreSQL refusing to read damaged source data.
//
// The cell runtime shells out to the agent binary and returns the
// captured output, so the typed error does not survive as a Go error
// value — match on the code string the JSON envelope carries. The
// legacy XX001/XX002 SQLSTATE text is matched too, so a run driven
// against an older agent binary classifies the same way.
func isSourceCorruptionFailure(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	for _, code := range sourceCorruptionCodes {
		if strings.Contains(msg, code) {
			return true
		}
	}
	return strings.Contains(msg, "XX001") || strings.Contains(msg, "XX002")
}

// isIOStarvedFailure reports whether a backup error is the agent's
// own "no progress for --stall-timeout" sizing signal — the host's
// disk (or the backup's network sink) was saturated and the backup
// could not advance. It is transient host pressure, not a product
// defect, so the cell loop retries it at the next dispatch instead of
// aborting the cell (see the case in runCellLoop). The runtime shells
// out and carries the code in the captured JSON, so match the string.
func isIOStarvedFailure(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "backup.io_starved")
}
