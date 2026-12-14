package backup

import (
	"context"
	"errors"
	"io"
	"iter"
	"testing"

	"github.com/cybertec-postgresql/pg_hardstorage/internal/plugin/storage"
)

type purgeRaceStorage struct {
	storage.StoragePlugin
	afterManifestList func()
	beforeReplicaRead func()
	replicaKey        string
}

func (s purgeRaceStorage) List(ctx context.Context, prefix string) iter.Seq2[storage.ObjectInfo, error] {
	return func(yield func(storage.ObjectInfo, error) bool) {
		for item, err := range s.StoragePlugin.List(ctx, prefix) {
			if !yield(item, err) {
				return
			}
		}
		if prefix == "manifests/" && s.afterManifestList != nil {
			s.afterManifestList()
		}
	}
}

func (s purgeRaceStorage) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	if key == s.replicaKey && s.beforeReplicaRead != nil {
		s.beforeReplicaRead()
	}
	return s.StoragePlugin.Get(ctx, key)
}

func TestPurgePreservesConcurrentlyUndeletedBackup(t *testing.T) {
	ctx := context.Background()
	store, sp, signer, verifier := raceWorld(t)
	const dep, id = "db1", "db1.full.purge"
	commitRaceManifest(t, store, sp, signer, id, []byte("contents"))
	if err := store.SoftDelete(ctx, dep, id, "manual", "test"); err != nil {
		t.Fatal(err)
	}
	wrapped := purgeRaceStorage{StoragePlugin: sp, afterManifestList: func() {
		if restored, err := store.Undelete(ctx, dep, id); err != nil || !restored {
			t.Fatalf("undelete = %v, %v", restored, err)
		}
	}}
	result, err := NewManifestStore(wrapped).PurgeExpiredTombstones(ctx, PurgeTombstonedOptions{Grace: -1})
	if err != nil || len(result.Purged) != 0 || len(result.Failures) != 0 {
		t.Fatalf("purge = %+v, %v", result, err)
	}
	if _, err := store.Read(ctx, dep, id, verifier); err != nil {
		t.Fatalf("undeleted backup became unreadable: %v", err)
	}
}

func TestUndeleteRefusesWhileManifestPurgeHoldsLease(t *testing.T) {
	ctx := context.Background()
	store, sp, signer, _ := raceWorld(t)
	const dep, id = "db1", "db1.full.purge"
	commitRaceManifest(t, store, sp, signer, id, []byte("contents"))
	if err := store.SoftDelete(ctx, dep, id, "manual", "test"); err != nil {
		t.Fatal(err)
	}
	called := false
	wrapped := purgeRaceStorage{StoragePlugin: sp, replicaKey: ReplicaPath(id), beforeReplicaRead: func() {
		called = true
		for _, undelete := range []func(context.Context, string, string) (bool, error){store.Undelete, store.UndeleteForce} {
			if restored, err := undelete(ctx, dep, id); restored || !errors.Is(err, ErrBackupInProgress) {
				t.Errorf("undelete = %v, %v, want lease conflict", restored, err)
			}
		}
	}}
	result, err := NewManifestStore(wrapped).PurgeExpiredTombstones(ctx, PurgeTombstonedOptions{Grace: -1})
	if err != nil || !called || len(result.Purged) != 1 {
		t.Fatalf("purge = %+v, %v, probed=%v", result, err, called)
	}
}
