package cli_test

import (
	"context"
	stdjson "encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/cybertec-postgresql/pg_hardstorage/internal/backup"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/output"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/repo"
)

func commitTestManifest(t *testing.T, w *readWorld, id, parent string) {
	t.Helper()
	typ := backup.BackupTypeFull
	if parent != "" {
		typ = backup.BackupTypeIncremental
	}
	m := &backup.Manifest{
		Schema:           backup.Schema,
		BackupID:         id,
		Deployment:       "db1",
		Tenant:           "default",
		Type:             typ,
		ParentBackupID:   parent,
		PGVersion:        17,
		SystemIdentifier: "7000000000000000001",
		StartLSN:         "0/3000028",
		StopLSN:          "0/30001A0",
		Timeline:         1,
		StartedAt:        time.Date(2026, 4, 30, 12, 0, 0, 0, time.UTC),
		StoppedAt:        time.Date(2026, 4, 30, 12, 1, 0, 0, time.UTC),
		BackupLabel:      "START WAL LOCATION: 0/3000028\n",
		Tablespaces:      []backup.Tablespace{{OID: 1663, Location: "pg_default"}},
		Files: []backup.FileEntry{
			{Path: "PG_VERSION", Size: 3, Mode: 0o600,
				Chunks: []backup.ChunkRef{{Hash: repo.HashOf([]byte("17\n")), Offset: 0, Len: 3}}},
		},
	}
	if err := w.store.Commit(context.Background(), m, w.signer, backup.CommitOptions{}); err != nil {
		t.Fatalf("commit %s: %v", id, err)
	}
}

func liveIDs(t *testing.T, w *readWorld) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	for m, err := range w.store.ListHeaders(context.Background(), "db1", w.verifier) {
		if err != nil {
			t.Fatal(err)
		}
		out[m.BackupID] = true
	}
	return out
}

// Several IDs in one call are tombstoned together (#102).
func TestBackupDelete_ManyIDs(t *testing.T) {
	w := newReadWorld(t)
	for _, id := range []string{"db1.full.a", "db1.full.b", "db1.full.c"} {
		commitTestManifest(t, w, id, "")
	}

	// Confirmation is required, as for one ID.
	_, stderr, exit := runCLI(t, "backup", "delete", "db1", "db1.full.a", "db1.full.b",
		"--repo", w.repoURL, "-o", "json")
	if exit == int(output.ExitOK) || !strings.Contains(stderr, "aborted.confirmation_required") {
		t.Fatalf("multi-delete without --yes: exit=%d stderr=%s", exit, stderr)
	}

	stdout, stderr, exit := runCLI(t, "backup", "delete", "db1", "db1.full.a", "db1.full.b", "db1.full.a",
		"--yes", "--repo", w.repoURL, "-o", "json")
	if exit != int(output.ExitOK) {
		t.Fatalf("exit=%d stderr=%s", exit, stderr)
	}
	var doc struct {
		Result struct {
			Deleted []string `json:"deleted"`
		} `json:"result"`
	}
	if err := stdjson.Unmarshal([]byte(stdout), &doc); err != nil {
		t.Fatalf("parse %q: %v", stdout, err)
	}
	if len(doc.Result.Deleted) != 2 {
		t.Fatalf("deleted=%v, want the two distinct IDs", doc.Result.Deleted)
	}
	if got := liveIDs(t, w); len(got) != 1 || !got["db1.full.c"] {
		t.Fatalf("live after delete: %v", got)
	}

	// Re-deleting reports them as already tombstoned.
	stdout, stderr, exit = runCLI(t, "backup", "delete", "db1", "db1.full.a", "db1.full.b",
		"--yes", "--repo", w.repoURL, "-o", "json")
	if exit != int(output.ExitOK) || !strings.Contains(stdout, `"already_deleted"`) {
		t.Fatalf("idempotent re-delete: exit=%d stdout=%s stderr=%s", exit, stdout, stderr)
	}
}

// A missing ID fails the whole call before anything is tombstoned.
func TestBackupDelete_ManyIDs_UnknownIDDeletesNothing(t *testing.T) {
	w := newReadWorld(t)
	commitTestManifest(t, w, "db1.full.a", "")
	_, stderr, exit := runCLI(t, "backup", "delete", "db1", "db1.full.a", "db1.full.typo",
		"--yes", "--repo", w.repoURL, "-o", "json")
	if exit != int(output.ExitNotFound) || !strings.Contains(stderr, "notfound.backup") {
		t.Fatalf("exit=%d stderr=%s", exit, stderr)
	}
	if !liveIDs(t, w)["db1.full.a"] {
		t.Fatal("db1.full.a was deleted although the call failed")
	}
}

// Chain protection covers the set: a parent goes together with its
// child, but not alone.
func TestBackupDelete_ManyIDs_ChainProtection(t *testing.T) {
	w := newReadWorld(t)
	commitTestManifest(t, w, "db1.full.p", "")
	commitTestManifest(t, w, "db1.incremental_lsn.c", "db1.full.p")
	commitTestManifest(t, w, "db1.full.x", "")

	_, stderr, exit := runCLI(t, "backup", "delete", "db1", "db1.full.p", "db1.full.x",
		"--yes", "--repo", w.repoURL, "-o", "json")
	if exit != int(output.ExitConflict) || !strings.Contains(stderr, "conflict.chain_has_live_descendants") {
		t.Fatalf("parent without child: exit=%d stderr=%s", exit, stderr)
	}
	if got := liveIDs(t, w); len(got) != 3 {
		t.Fatalf("a refused batch deleted something: live=%v", got)
	}

	_, stderr, exit = runCLI(t, "backup", "delete", "db1", "db1.full.p", "db1.incremental_lsn.c",
		"--yes", "--repo", w.repoURL, "-o", "json")
	if exit != int(output.ExitOK) {
		t.Fatalf("parent with child: exit=%d stderr=%s", exit, stderr)
	}
	if got := liveIDs(t, w); len(got) != 1 || !got["db1.full.x"] {
		t.Fatalf("live after chain delete: %v", got)
	}
}

func TestBackupDelete_ManyIDs_RefusesSingleIDFlags(t *testing.T) {
	w := newReadWorld(t)
	for _, flag := range [][]string{{"--cascade"}, {"--require-approval", "x"}} {
		args := append([]string{"backup", "delete", "db1", "a", "b", "--yes", "--repo", w.repoURL, "-o", "json"}, flag...)
		_, stderr, exit := runCLI(t, args...)
		if exit != int(output.ExitMisuse) || !strings.Contains(stderr, "usage.conflicting_flags") {
			t.Errorf("%v: exit=%d stderr=%s", flag, exit, stderr)
		}
	}
}

// `repo gc --apply` removes a deleted backup's manifest once the
// deletion is past --deleted-manifest-retention and the tombstone
// grace; a dry run only reports it (#102).
func TestRepoGC_RemovesExpiredTombstonedManifests(t *testing.T) {
	w := newReadWorld(t)
	commitTestManifest(t, w, "db1.full.gone", "")
	commitTestManifest(t, w, "db1.full.kept", "")
	if _, stderr, exit := runCLI(t, "backup", "delete", "db1", "db1.full.gone",
		"--yes", "--repo", w.repoURL, "-o", "json"); exit != int(output.ExitOK) {
		t.Fatalf("delete: exit=%d stderr=%s", exit, stderr)
	}
	primary := backup.PrimaryPath("db1", "db1.full.gone")
	exists := func(key string) bool {
		_, err := w.sp.Stat(context.Background(), key)
		return err == nil
	}

	// Defaults (24h grace, 7d retention), and the retention alone at 0
	// (the grace still applies): a just-deleted backup stays.
	for _, extra := range [][]string{nil, {"--deleted-manifest-retention", "0"}, {"--tombstone-grace", "0", "--deleted-manifest-retention", "-1s"}} {
		args := append([]string{"repo", "gc", w.repoURL, "--apply", "-o", "json"}, extra...)
		stdout, stderr, exit := runCLI(t, args...)
		if exit != int(output.ExitOK) || !exists(primary) || strings.Contains(stdout, "deleted_manifests") {
			t.Fatalf("%v: exit=%d exists=%v stdout=%s stderr=%s", extra, exit, exists(primary), stdout, stderr)
		}
	}

	stdout, _, exit := runCLI(t, "repo", "gc", w.repoURL, "--tombstone-grace", "0", "--deleted-manifest-retention", "0", "-o", "json")
	if exit != int(output.ExitOK) || !exists(primary) || !strings.Contains(stdout, "db1/db1.full.gone") {
		t.Fatalf("dry run: exit=%d exists=%v stdout=%s", exit, exists(primary), stdout)
	}

	stdout, stderr, exit := runCLI(t, "repo", "gc", w.repoURL, "--tombstone-grace", "0", "--deleted-manifest-retention", "0", "--apply", "-o", "json")
	if exit != int(output.ExitOK) {
		t.Fatalf("apply: exit=%d stderr=%s", exit, stderr)
	}
	for _, key := range []string{primary, backup.TombstonePath("db1", "db1.full.gone"), backup.ReplicaPath("db1.full.gone")} {
		if exists(key) {
			t.Errorf("%s survived gc --apply; stdout=%s", key, stdout)
		}
	}
	if got := liveIDs(t, w); !got["db1.full.kept"] {
		t.Fatalf("live backup lost: %v", got)
	}

	// Undelete must not answer "already live" for a purged backup.
	for _, extra := range [][]string{nil, {"--force"}, {"--check-chunks"}} {
		args := append([]string{"backup", "undelete", "db1", "db1.full.gone", "--repo", w.repoURL, "-o", "json"}, extra...)
		_, stderr, exit := runCLI(t, args...)
		if exit != int(output.ExitNotFound) || !strings.Contains(stderr, "notfound.backup") {
			t.Errorf("undelete %v of a purged backup: exit=%d stderr=%s", extra, exit, stderr)
		}
	}
}
