//go:build !windows

package recovery_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/cybertec-postgresql/pg_hardstorage/internal/recovery"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/restore"
)

func TestDrillPreservesOccupiedTablespace(t *testing.T) {
	w := setupDrillWorld(t)
	w.commitDrillBackupWithTablespaces(t, "db1", time.Now().UTC().Add(-time.Hour), 100, "/srv/original")
	dest := t.TempDir()
	sentinel := filepath.Join(dest, "keep")
	if err := os.WriteFile(sentinel, []byte("existing data"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err := recovery.Drill(context.Background(), w.repoURL, "db1", recovery.DrillOptions{
		Verifier: w.verifier, SkipVerifyEntirely: true,
		TablespaceRemap: restore.TablespaceRemap{{Old: "/srv/original", New: dest}},
	})
	if err == nil {
		t.Fatal("drill accepted an occupied destination")
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("existing data removed: %v", err)
	}
}
