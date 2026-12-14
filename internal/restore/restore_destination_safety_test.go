//go:build !windows

package restore_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/cybertec-postgresql/pg_hardstorage/internal/restore"
)

func TestRestoreChainPreservesUnrelatedSibling(t *testing.T) {
	fx := newChainFixture(t)
	dir := t.TempDir()
	target := filepath.Join(dir, "restored")
	sibling := target + ".pgcombine-staging"
	if err := os.Mkdir(sibling, 0700); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(sibling, "keep")
	if err := os.WriteFile(sentinel, []byte("existing data"), 0600); err != nil {
		t.Fatal(err)
	}
	fakeCombine(t, dir, fx.inc.PGVersion, "")
	_, err := restore.Restore(context.Background(), restore.Options{RepoURL: fx.repoURL, Deployment: "db1", BackupID: fx.inc.BackupID, TargetDir: target, Verifier: fx.verifier, ChainStagingRoot: filepath.Join(dir, "scratch")})
	if err != nil {
		t.Fatal(err)
	}
	if _, statErr := os.Stat(sentinel); statErr != nil {
		t.Fatalf("existing sibling data removed: %v", statErr)
	}
}

func TestRestoreChainPreservesUnrelatedFilesInExplicitStagingRoot(t *testing.T) {
	fx := newChainFixture(t)
	dir := t.TempDir()
	staging := t.TempDir()
	if err := os.Chmod(staging, 0700); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(staging, "keep")
	if err := os.WriteFile(sentinel, []byte("existing data"), 0600); err != nil {
		t.Fatal(err)
	}
	fakeCombine(t, dir, fx.inc.PGVersion, "")
	_, err := restore.Restore(context.Background(), restore.Options{RepoURL: fx.repoURL, Deployment: "db1", BackupID: fx.inc.BackupID, TargetDir: filepath.Join(dir, "restored"), Verifier: fx.verifier, ChainStagingRoot: staging})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("existing staging root data removed: %v", err)
	}
}

func TestRestoreForceDoesNotEmptyUnusedMappingTarget(t *testing.T) {
	fx := newDBSelectFixture(t)
	dest := t.TempDir()
	sentinel := filepath.Join(dest, "keep")
	if err := os.WriteFile(sentinel, []byte("existing data"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err := restore.Restore(context.Background(), restore.Options{RepoURL: fx.repoURL, Deployment: "db1", BackupID: "db1.full.20261201T120000Z.0001", TargetDir: filepath.Join(t.TempDir(), "restored"), Verifier: fx.verifier, AllowOverwrite: true, TablespaceRemap: restore.TablespaceRemap{{Old: "/not-in-backup", New: dest}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("unused remap target was emptied: %v", err)
	}
}
