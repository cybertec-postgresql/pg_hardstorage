package backup_test

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/cybertec-postgresql/pg_hardstorage/internal/backup"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/plugin/storage"
)

func keyExists(t *testing.T, sp storage.StoragePlugin, key string) bool {
	t.Helper()
	_, err := sp.Stat(context.Background(), key)
	if err == nil {
		return true
	}
	if errors.Is(err, storage.ErrNotFound) {
		return false
	}
	t.Fatalf("stat %s: %v", key, err)
	return false
}

func commitIDs(t *testing.T, store *backup.ManifestStore, signer *backup.Signer, ids ...string) {
	t.Helper()
	for _, id := range ids {
		m := sampleManifest()
		m.BackupID = id
		if err := store.Commit(context.Background(), m, signer, backup.CommitOptions{}); err != nil {
			t.Fatalf("commit %s: %v", id, err)
		}
	}
}

// An expired tombstone takes the manifest, its replica and the marker
// with it; a live backup and a young tombstone are untouched (#102).
func TestPurgeExpiredTombstones_RemovesOnlyExpired(t *testing.T) {
	ctx := context.Background()
	store, sp, signer, verifier := newStore(t)
	commitIDs(t, store, signer, "db1.full.a", "db1.full.b", "db1.full.c")
	for _, id := range []string{"db1.full.a", "db1.full.b"} {
		if err := store.SoftDelete(ctx, "db1", id, "manual", "test"); err != nil {
			t.Fatal(err)
		}
	}

	// Grace not yet passed: nothing goes.
	res, err := store.PurgeExpiredTombstones(ctx, backup.PurgeTombstonedOptions{Grace: 24 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Purged) != 0 {
		t.Fatalf("young tombstones purged: %+v", res.Purged)
	}

	// Dry run past the grace: reported, nothing deleted.
	later := time.Now().Add(48 * time.Hour)
	res, err = store.PurgeExpiredTombstones(ctx, backup.PurgeTombstonedOptions{Grace: 24 * time.Hour, Now: later, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Purged) != 2 {
		t.Fatalf("dry run: want 2 purgeable, got %+v", res.Purged)
	}
	if !keyExists(t, sp, backup.PrimaryPath("db1", "db1.full.a")) {
		t.Fatal("dry run deleted a manifest")
	}

	res, err = store.PurgeExpiredTombstones(ctx, backup.PurgeTombstonedOptions{Grace: 24 * time.Hour, Now: later})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Purged) != 2 || len(res.Failures) != 0 {
		t.Fatalf("want 2 purged and no failures, got %+v", res)
	}
	for _, id := range []string{"db1.full.a", "db1.full.b"} {
		for _, key := range []string{backup.PrimaryPath("db1", id), backup.TombstonePath("db1", id), backup.ReplicaPath(id)} {
			if keyExists(t, sp, key) {
				t.Errorf("%s survived the purge", key)
			}
		}
	}
	if _, err := store.Read(ctx, "db1", "db1.full.c", verifier); err != nil {
		t.Fatalf("live backup damaged: %v", err)
	}
	if !keyExists(t, sp, backup.ReplicaPath("db1.full.c")) {
		t.Fatal("live backup's replica removed")
	}
	if _, err := store.Read(ctx, "db1", "db1.full.a", verifier); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("purged backup still readable: %v", err)
	}
}

// A held backup and a tombstoned ancestor of a live incremental keep
// their manifests.
func TestPurgeExpiredTombstones_SkipsHeldAndChained(t *testing.T) {
	ctx := context.Background()
	store, sp, signer, _ := newStore(t)
	commitChain(t, store, signer, "db1", []chainLink{
		{id: "A", btype: backup.BackupTypeFull},
		{id: "B", parent: "A", btype: backup.BackupTypeIncremental},
		{id: "H", btype: backup.BackupTypeFull},
	})
	// A tombstoned anchor with a live child cannot be produced through
	// SoftDelete (chain protection); write the marker directly, as an
	// older release or a manual edit could have left it.
	if _, err := sp.Put(ctx, backup.TombstonePath("db1", "A"), bytes.NewReader([]byte(`{"schema":"`+backup.TombstoneSchema+`","backup_id":"A","deployment":"db1"}`)), storage.PutOptions{}); err != nil {
		t.Fatal(err)
	}
	// Neither order is possible through the API (a held backup refuses
	// deletion, a tombstoned one refuses a hold), but a race between the
	// two can leave both markers: the hold wins.
	if err := store.PutHold(ctx, "db1", "H", "legal", "case 1"); err != nil {
		t.Fatal(err)
	}
	if _, err := sp.Put(ctx, backup.TombstonePath("db1", "H"), bytes.NewReader([]byte(`{}`)), storage.PutOptions{}); err != nil {
		t.Fatal(err)
	}

	res, err := store.PurgeExpiredTombstones(ctx, backup.PurgeTombstonedOptions{Grace: -1})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Purged) != 0 || res.SkippedHeld != 1 || res.SkippedChain != 1 {
		t.Fatalf("want nothing purged, 1 held, 1 chained; got %+v", res)
	}
	for _, key := range []string{backup.PrimaryPath("db1", "A"), backup.PrimaryPath("db1", "H"), backup.HoldPath("db1", "H")} {
		if !keyExists(t, sp, key) {
			t.Errorf("%s removed", key)
		}
	}
}

// A purge interrupted after the manifest went but before the marker did
// leaves a lone tombstone, which the next pass removes.
func TestPurgeExpiredTombstones_FinishesHalfPurged(t *testing.T) {
	ctx := context.Background()
	store, sp, signer, _ := newStore(t)
	commitIDs(t, store, signer, "db1.full.a")
	if err := store.SoftDelete(ctx, "db1", "db1.full.a", "manual", "test"); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{backup.ReplicaPath("db1.full.a"), backup.PrimaryPath("db1", "db1.full.a")} {
		if err := sp.Delete(ctx, key); err != nil {
			t.Fatal(err)
		}
	}
	res, err := store.PurgeExpiredTombstones(ctx, backup.PurgeTombstonedOptions{Grace: -1})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Purged) != 1 {
		t.Fatalf("want the leftover tombstone purged, got %+v", res)
	}
	if keyExists(t, sp, backup.TombstonePath("db1", "db1.full.a")) {
		t.Fatal("tombstone survived")
	}
}

// A replica is keyed by backup ID only; one whose header names another
// deployment is not deleted along with this deployment's backup.
func TestPurgeExpiredTombstones_KeepsForeignReplica(t *testing.T) {
	ctx := context.Background()
	store, sp, signer, _ := newStore(t)
	m := sampleManifest()
	m.BackupID = "shared.id"
	m.Deployment = "db2"
	if err := store.Commit(ctx, m, signer, backup.CommitOptions{}); err != nil {
		t.Fatal(err)
	}
	// db1 has a tombstone for the same ID and nothing else.
	if _, err := sp.Put(ctx, backup.TombstonePath("db1", "shared.id"), bytes.NewReader([]byte(`{}`)), storage.PutOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PurgeExpiredTombstones(ctx, backup.PurgeTombstonedOptions{Grace: -1}); err != nil {
		t.Fatal(err)
	}
	if !keyExists(t, sp, backup.ReplicaPath("shared.id")) {
		t.Fatal("db2's replica deleted while purging db1")
	}
}
