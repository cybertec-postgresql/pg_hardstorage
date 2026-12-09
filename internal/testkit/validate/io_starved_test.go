package validate_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cybertec-postgresql/pg_hardstorage/internal/testkit/validate"
)

// ioStarvedCell fails its first N backups with the agent's
// backup.io_starved envelope (the JSON the runtime carries in the
// captured exec output), then succeeds.
type ioStarvedCell struct {
	*validate.FakeCellRuntime
	fails *atomic.Int32
}

func (c *ioStarvedCell) TakeBackup(ctx context.Context) (string, error) {
	if c.fails.Load() > 0 {
		c.fails.Add(-1)
		return "", errors.New("backup c0: exit status 1 (output: {\n  \"error\": {\n    \"code\": \"backup.io_starved\",\n    \"message\": \"backup.io_starved: no progress for 5m20s (StallTimeout=5m0s) — likely host disk saturation\"\n  }\n})")
	}
	return c.FakeCellRuntime.TakeBackup(ctx)
}

// ioStarved is the product's host-saturation signal, not a defect: one
// must not abort the cell (attempt 1 did — 21 cells, 21 io_starved,
// 8h run dead at 49 min). The cell keeps running, the backup retries
// at the next dispatch, and the run passes once a backup gets through.
func TestRun_IOStarvedBackupIsTransientNotFatal(t *testing.T) {
	validate.ResetForTesting()
	cell := &ioStarvedCell{
		FakeCellRuntime: &validate.FakeCellRuntime{NameStr: "c0"},
		fails:           &atomic.Int32{},
	}
	cell.fails.Store(3) // three consecutive io_starved backups

	rep, evs := runOne(t, cell, 400*time.Millisecond, validate.LoopOptions{
		BackupEvery: 1, VerifyEvery: 100,
	})
	if !rep.OverallPass {
		t.Fatalf("io_starved backups must not fail the run: %+v", rep.Failures)
	}
	if len(rep.Failures) != 0 {
		t.Fatalf("no failures expected, got %+v", rep.Failures)
	}
	// The cell must have kept going past the starved backups and
	// completed at least one.
	if n := countOp(evs, "backup_completed"); n < 1 {
		t.Fatalf("expected at least one completed backup after the retries; events=%v", evs)
	}
	// And the transient must be visible in the event stream, distinct
	// from a plain backup_failed (which a triage scan treats as
	// fatal).
	if n := countOp(evs, "backup_io_starved"); n < 3 {
		t.Fatalf("expected 3 backup_io_starved events, got %d; events=%v", n, evs)
	}
	if n := countOp(evs, "backup_failed"); n != 0 {
		t.Fatalf("io_starved must not be scored as backup_failed, got %d", n)
	}
}

// The floor still works: a cell whose backups io_starve for the whole
// MaxBackupGap window (never a single success) fails as cell_down —
// the same way a cell a fault killed for good fails. io_starved is
// transient; a cell that never produces a backup is not.
func TestRun_IOStarvedForMaxGapStillFails(t *testing.T) {
	validate.ResetForTesting()
	cell := &ioStarvedCell{
		FakeCellRuntime: &validate.FakeCellRuntime{NameStr: "c0"},
		fails:           &atomic.Int32{},
	}
	cell.fails.Store(1 << 30) // every backup starves

	rep, _ := runOne(t, cell, 300*time.Millisecond, validate.LoopOptions{
		BackupEvery:  1,
		VerifyEvery:  100,
		MaxBackupGap: 50 * time.Millisecond,
	})
	if rep.OverallPass {
		t.Fatal("a cell with no backup for MaxBackupGap must fail, even when the reason is io_starved")
	}
	found := false
	for _, k := range failureKinds(rep) {
		if k == "cell_down" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected a cell_down failure, got %+v", failureKinds(rep))
	}
}
