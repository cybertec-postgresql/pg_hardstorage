package validate_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cybertec-postgresql/pg_hardstorage/internal/testkit/config"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/testkit/report"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/testkit/validate"
)

// noBackupCell models a cell through the two states the v1.5 keystore
// gives it: before its first committed backup, rotate cannot work —
// v1.5's rotate is read-only (keystore.Load) and fails with
// notfound.signing_key (exit 6) until a backup mints the keypair —
// while gc does not touch the keystore at all. committed flips on the
// first successful backup, exactly where DockerCellRuntime sets it.
type noBackupCell struct {
	*validate.FakeCellRuntime
	committed   *atomic.Bool
	seedDelay   time.Duration
	firstBackup time.Duration
	rotates     atomic.Int32
	gcs         atomic.Int32
}

func (c *noBackupCell) Seed(ctx context.Context, sizeGB int) error {
	if c.seedDelay > 0 {
		time.Sleep(c.seedDelay)
	}
	return c.FakeCellRuntime.Seed(ctx, sizeGB)
}

func (c *noBackupCell) TakeBackup(ctx context.Context) (string, error) {
	if c.firstBackup > 0 {
		time.Sleep(c.firstBackup)
		c.firstBackup = 0
	}
	id, err := c.FakeCellRuntime.TakeBackup(ctx)
	if err == nil {
		c.committed.Store(true)
	}
	return id, err
}

func (c *noBackupCell) RepoKey() string { return "" }

func (c *noBackupCell) BackupCommitted() bool { return c.committed.Load() }

// Rotate is the tripwire: if the window ever calls it before the
// first backup commits, it returns the v1.5 exit-6 envelope and the
// run fails with retention_rotate_failed, exactly as the unpatched
// harness did in the first heavy soak.
func (c *noBackupCell) Rotate(context.Context) error {
	c.rotates.Add(1)
	if !c.committed.Load() {
		return errors.New("rotate c0: exit status 6 (output: " +
			`{"command": "pg_hardstorage rotate", "error": {"code": "notfound.signing_key",` +
			` "message": "rotate: no signing keypair in keyring"}})`)
	}
	return nil
}

func (c *noBackupCell) GC(context.Context) error {
	c.gcs.Add(1)
	return nil
}

func runNoBackup(t *testing.T, cell *noBackupCell, interval, duration time.Duration) (*report.Report, []validate.Event) {
	t.Helper()
	validate.ResetForTesting()
	emit, events, mu := collectEvents(t)
	rep, err := validate.Run(context.Background(), validate.RunOptions{
		Seed:     7,
		Duration: duration,
		Loop: validate.LoopOptions{
			BackupEvery:             1,
			VerifyEvery:             1000,
			RetentionInterval:       interval,
			RetentionQuiesceTimeout: 300 * time.Millisecond,
		},
		Faults:  &config.Faults{},
		Cells:   []validate.CellRuntime{cell},
		OnEvent: emit,
	})
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	return rep, append([]validate.Event(nil), (*events)...)
}

// The 15-minute ticker has no readiness gate: in the first heavy soak
// the window fired 15 s after the seed finished and the first backup
// had committed, and all four cells failed their rotate with
// notfound.signing_key. The window must skip such a cell's rotate —
// there is nothing to rotate yet — while still gc'ing its repository
// (gc never touches the keystore), and must not count it as deferred.
func TestRun_RetentionSkipsRotateBeforeFirstBackup(t *testing.T) {
	cell := &noBackupCell{
		FakeCellRuntime: &validate.FakeCellRuntime{NameStr: "c0"},
		committed:       &atomic.Bool{},
		seedDelay:       180 * time.Millisecond,
		firstBackup:     50 * time.Millisecond,
	}
	// Timeline: seed 180 ms; first backup in flight ~185–235 ms
	// (the loop starts after the seed); windows at 120/180/240 ms.
	// 120 ms: seeding (cell_not_ready, rotate skipped).
	// 180 ms: backup in flight → quiesce defers; on retry the window
	//         rotates the pre-backup cell → SKIP, gc still runs.
	// 240 ms: backup committed → rotate runs.
	rep, evs := runNoBackup(t, cell, 120*time.Millisecond, 330*time.Millisecond)
	if !rep.OverallPass {
		t.Fatalf("pre-backup windows must not fail the run: %+v", rep.Failures)
	}
	if len(rep.Failures) != 0 {
		t.Fatalf("no failures expected, got %+v", rep.Failures)
	}
	if n := countOp(evs, "retention_rotate_skipped_no_backup"); n < 1 {
		t.Fatalf("expected a rotate skip for the pre-backup window, got %d; events=%v", n, evs)
	}
	if n := countOp(evs, "retention_rotate_failed"); n != 0 {
		t.Fatalf("no rotate may be attempted before the first backup, got %d failures; events=%v", n, evs)
	}
	if got := cell.rotates.Load(); got < 1 {
		t.Fatalf("the post-backup window must rotate the cell, rotated %d times", got)
	}
	if got := cell.gcs.Load(); got < 2 {
		t.Fatalf("gc must run in every window that reaches it, ran %d times", got)
	}
	if n := countOp(evs, "retention_ok"); n < 2 {
		t.Fatalf("expected 2 completed retention windows, got %d; events=%v", n, evs)
	}
}

// And a cell whose backup is in flight at window time defers (the
// documented quiesce path), never gets its rotate attempted before
// the first backup commits, and recovers in the next window — the
// F1 chain (skip + defer, no failure) on a realistic timeline.
func TestRun_RetentionDefersForInFlightBackupThenRotates(t *testing.T) {
	cell := &noBackupCell{
		FakeCellRuntime: &validate.FakeCellRuntime{NameStr: "c0"},
		committed:       &atomic.Bool{},
		seedDelay:       180 * time.Millisecond,
		firstBackup:     90 * time.Millisecond, // 185 ms in flight → 275 ms done
	}
	// Windows at 120/180/240/300 ms:
	// 120: seeding → skip (not ready).
	// 180: in flight → quiesce times out at 300 ms? No — the backup
	//      drains at 275 ms; quiesce waits, window opens post-drain,
	//      rotate sees committed → runs. (Or defers if 275 ms >
	//      deadline; either way no failure.)
	// 240/300: committed → rotate runs.
	rep, evs := runNoBackup(t, cell, 120*time.Millisecond, 380*time.Millisecond)
	if !rep.OverallPass {
		t.Fatalf("an in-flight first backup must not fail the run: %+v", rep.Failures)
	}
	if n := countOp(evs, "retention_rotate_failed"); n != 0 {
		t.Fatalf("no rotate may fail; got %d; events=%v", n, evs)
	}
	if got := cell.rotates.Load(); got < 1 {
		t.Fatalf("a post-commit window must rotate the cell, rotated %d times", got)
	}
	if n := countOp(evs, "backup_completed"); n < 1 {
		t.Fatalf("the cell's first backup must complete, got %d; events=%v", n, evs)
	}
}
