package backup_test

import (
	"context"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cybertec-postgresql/pg_hardstorage/internal/backup"
)

// ListHeadersVisit reads every manifest once, hands each one's entries
// to its own visitor, and yields in key order whatever the worker count
// (#103).
func TestListHeadersVisit_OnePassInKeyOrder(t *testing.T) {
	ctx := context.Background()
	store, _, signer, verifier := newStore(t)
	var ids []string
	for i := 0; i < 23; i++ {
		ids = append(ids, fmt.Sprintf("db1.full.%03d", i))
	}
	commitIDs(t, store, signer, ids...)
	if err := store.SoftDelete(ctx, "db1", ids[5], "manual", "t"); err != nil {
		t.Fatal(err)
	}

	for _, workers := range []int{1, 4, 64} {
		for _, withDeleted := range []bool{false, true} {
			var mu sync.Mutex
			files := map[string]int{}
			var done atomic.Int32
			visit := func(key string) (func(*backup.FileEntry) error, func()) {
				return func(*backup.FileEntry) error {
						mu.Lock()
						files[key]++
						mu.Unlock()
						return nil
					}, func() {
						done.Add(1)
					}
			}
			var got []string
			for e, err := range store.ListHeadersVisit(ctx, "db1", verifier, withDeleted, workers, visit) {
				if err != nil {
					t.Fatalf("workers=%d: %v", workers, err)
				}
				if e.Key != backup.PrimaryPath("db1", e.Manifest.BackupID) {
					t.Fatalf("Key %q for %s", e.Key, e.Manifest.BackupID)
				}
				if e.Tombstoned != (e.Manifest.BackupID == ids[5]) {
					t.Fatalf("%s: Tombstoned=%v", e.Manifest.BackupID, e.Tombstoned)
				}
				mu.Lock()
				visited := files[e.Key]
				mu.Unlock()
				if e.Manifest.NumFiles() != 1 || visited != 1 {
					t.Fatalf("%s: NumFiles=%d, visited %d entries", e.Manifest.BackupID, e.Manifest.NumFiles(), visited)
				}
				got = append(got, e.Manifest.BackupID)
			}
			want := len(ids)
			if !withDeleted {
				want--
			}
			if len(got) != want || int(done.Load()) != want {
				t.Fatalf("workers=%d withDeleted=%v: got %d entries, %d done calls; want %d", workers, withDeleted, len(got), done.Load(), want)
			}
			for i := 1; i < len(got); i++ {
				if got[i-1] >= got[i] {
					t.Fatalf("out of order: %s before %s", got[i-1], got[i])
				}
			}
		}
	}
}

// Stopping the range early must not leave reader goroutines behind.
func TestListHeadersVisit_EarlyStopLeavesNoWorkers(t *testing.T) {
	ctx := context.Background()
	store, _, signer, verifier := newStore(t)
	for i := 0; i < 40; i++ {
		commitIDs(t, store, signer, fmt.Sprintf("db1.full.%03d", i))
	}
	before := runtime.NumGoroutine()
	n := 0
	for _, err := range store.ListHeadersVisit(ctx, "db1", verifier, false, 8, nil) {
		if err != nil {
			t.Fatal(err)
		}
		n++
		if n == 3 {
			break
		}
	}
	deadline := time.Now().Add(2 * time.Second)
	for runtime.NumGoroutine() > before && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if g := runtime.NumGoroutine(); g > before {
		t.Fatalf("goroutines: %d before, %d after an early stop", before, g)
	}
}
