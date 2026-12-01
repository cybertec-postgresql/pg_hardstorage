//go:build integration

package restore_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/cybertec-postgresql/pg_hardstorage/internal/backup"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/backup/runner"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/repo"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/restore"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/restore/dbselect"
)

// TestIntegration_DBInclude_PITR (issue #101): restore --db-include of
// one database from a multi-database cluster, with point-in-time
// recovery to a named restore point taken AFTER the backup, on real
// PostgreSQL (local binaries).
//
// Proves: the restored cluster starts and replays WAL past the backup
// through the zeroed files of the excluded database; the included
// database has exactly the rows committed before the restore point;
// global objects (a role) survive; the excluded database is refused on
// connect but can be dropped; pg_verifybackup passes with the excluded
// directory ignored.
func TestIntegration_DBInclude_PITR(t *testing.T) {
	runDBSelectionIntegration(t, false)
}

// TestIntegration_DBExclude_ChainRestore: the same on the incremental
// chain (pg_combinebackup) path, with --db-exclude. PG 17+ binaries.
func TestIntegration_DBExclude_ChainRestore(t *testing.T) {
	combineBin := localBin(t, "pg_combinebackup")
	if out, err := exec.Command(combineBin, "--version").CombinedOutput(); err != nil ||
		!strings.Contains(string(out), " 1") {
		t.Skipf("pg_combinebackup unusable: %v %s", err, out)
	}
	// Incremental backups need summarize_wal: the server on PATH must be
	// 17+ too (a PG 16 server next to a newer pg_combinebackup is common).
	if out, err := exec.Command(localBin(t, "postgres"), "--version").CombinedOutput(); err != nil ||
		regexp.MustCompile(`\) 1[0-6]\.`).Match(out) {
		t.Skipf("postgres on PATH is older than 17: %s", out)
	}
	runDBSelectionIntegration(t, true)
}

func runDBSelectionIntegration(t *testing.T, incremental bool) {
	arch := filepath.Join(t.TempDir(), "archive")
	if err := os.MkdirAll(arch, 0o700); err != nil {
		t.Fatal(err)
	}
	conf := []string{
		"archive_mode = on",
		"archive_command = 'cp %p " + arch + "/%f'",
	}
	if incremental {
		conf = append(conf, "summarize_wal = on")
	}
	src := startLocalSource(t, conf...)
	sqlIn := func(db, sql string) string {
		t.Helper()
		out, err := exec.Command(src.psqlBin, "-X", "-At", "-v", "ON_ERROR_STOP=1",
			"-h", src.Sock, "-p", "5432", "-U", "postgres", "-d", db, "-c", sql).CombinedOutput()
		if err != nil {
			t.Fatalf("psql %s %q: %v\n%s", db, sql, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	src.SQL(t, "CREATE ROLE app_owner LOGIN")
	src.SQL(t, "CREATE DATABASE app OWNER app_owner")
	src.SQL(t, "CREATE DATABASE scratch")
	sqlIn("app", "CREATE TABLE t (id int primary key, v text)")
	sqlIn("app", "INSERT INTO t SELECT g, 'base-' || g FROM generate_series(1, 5000) g")
	sqlIn("app", "CREATE INDEX ON t (v)")
	sqlIn("scratch", "CREATE TABLE junk AS SELECT g, repeat('x', 200) AS pad FROM generate_series(1, 20000) g")
	sqlIn("scratch", "CREATE UNLOGGED TABLE ul (i int)")
	src.SQL(t, "CHECKPOINT")
	scratchOID := src.SQL(t, "SELECT oid FROM pg_database WHERE datname = 'scratch'")
	appOID := src.SQL(t, "SELECT oid FROM pg_database WHERE datname = 'app'")

	repoURL, signer, verifier := testRepo(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	take := func(inc *runner.IncrementalConfig) string {
		t.Helper()
		res, err := runner.Take(ctx, runner.TakeOptions{
			PGConnString: src.DSN, RepoURL: repoURL, Deployment: "db1",
			Signer: signer, Verifier: verifier, Fast: true, IncludeWAL: true, IncludeManifest: true,
			Incremental: inc,
		})
		if err != nil {
			t.Fatalf("backup: %v", err)
		}
		return res.BackupID
	}
	backupID := take(nil)
	if incremental {
		_, sp, err := repo.Open(ctx, repoURL)
		if err != nil {
			t.Fatal(err)
		}
		fullM, err := backup.NewManifestStore(sp).Read(ctx, "db1", backupID, verifier)
		_ = sp.Close()
		if err != nil {
			t.Fatal(err)
		}
		sqlIn("app", "INSERT INTO t SELECT g, 'inc-' || g FROM generate_series(5001, 6000) g")
		sqlIn("scratch", "INSERT INTO junk SELECT g, 'y' FROM generate_series(1, 1000) g")
		src.SQL(t, "CHECKPOINT")
		src.SQL(t, "SELECT pg_switch_wal()")
		src.SQL(t, "CHECKPOINT")
		backupID = take(&runner.IncrementalConfig{ParentBackupID: backupID, ParentPGManifest: fullM.PGBackupManifest})
	}

	// After the backup: changes that only WAL replay can bring back,
	// touching BOTH databases (replay must get through the zeroed
	// files of the excluded one), then the PITR target, then rows that
	// must NOT be restored.
	sqlIn("app", "INSERT INTO t SELECT g, 'wal-' || g FROM generate_series(10001, 10500) g")
	sqlIn("app", "UPDATE t SET v = 'updated' WHERE id <= 100")
	sqlIn("scratch", "INSERT INTO junk SELECT g, 'z' FROM generate_series(1, 5000) g")
	sqlIn("scratch", "DELETE FROM junk WHERE g < 500")
	wantRows := sqlIn("app", "SELECT count(*) FROM t")
	src.SQL(t, "SELECT pg_create_restore_point('rp101')")
	sqlIn("app", "INSERT INTO t SELECT g, 'too-late' FROM generate_series(20001, 20100) g")
	seg := src.SQL(t, "SELECT pg_walfile_name(pg_switch_wal())")
	deadline := time.Now().Add(60 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(arch, seg)); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("WAL segment %s never archived", seg)
		}
		time.Sleep(200 * time.Millisecond)
	}

	sel := dbselect.Selection{Include: []string{"app"}}
	if incremental {
		sel = dbselect.Selection{Exclude: []string{"scratch"}}
	}
	verifyMode := restore.VerifySkip
	if _, err := exec.LookPath("pg_verifybackup"); err == nil {
		verifyMode = restore.VerifyRequire
	}
	target := filepath.Join(t.TempDir(), "restored")
	res, err := restore.Restore(ctx, restore.Options{
		RepoURL: repoURL, Deployment: "db1", BackupID: backupID,
		TargetDir: target, Verifier: verifier, Databases: sel,
		ChainStagingRoot: filepath.Join(t.TempDir(), "staging"),
		PGVerifyBackup:   verifyMode,
		Recovery: &restore.Recovery{
			Enable: true, TargetName: "rp101", Action: "promote", Timeline: "latest", Inclusive: true,
			RestoreCommand: "cp " + arch + "/%f %p",
		},
	})
	if err != nil {
		t.Fatalf("selective restore: %v", err)
	}
	if verifyMode == restore.VerifyRequire && (res.Verify == nil || res.Verify.Status != "passed") {
		t.Fatalf("pg_verifybackup: %+v", res.Verify)
	}
	ds := res.DatabaseSelection
	if ds == nil || len(ds.Excluded) != 1 || ds.Excluded[0].Name != "scratch" || ds.ZeroedFiles == 0 {
		t.Fatalf("DatabaseSelection = %+v", ds)
	}
	t.Logf("selection: mode=%s restored=%v excluded=%v zeroed_files=%d bytes_written=%d",
		ds.Mode, ds.Restored, ds.Excluded, ds.ZeroedFiles, res.BytesWritten)
	if res.Verify != nil {
		t.Logf("pg_verifybackup: %s", res.Verify.Status)
	}

	// The excluded database's relation files: original size, all zero.
	ents, err := os.ReadDir(filepath.Join(target, "base", scratchOID))
	if err != nil {
		t.Fatal(err)
	}
	var sawData bool
	for _, e := range ents {
		if !dbselect.IsZeroedFile(e.Name()) {
			continue
		}
		b, err := os.ReadFile(filepath.Join(target, "base", scratchOID, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range b {
			if c != 0 {
				t.Fatalf("base/%s/%s of the excluded database has non-zero bytes", scratchOID, e.Name())
			}
		}
		sawData = sawData || len(b) > 0
	}
	if !sawData {
		t.Fatal("no non-empty relation file in the excluded database: the test checks nothing")
	}
	if _, err := os.Stat(filepath.Join(target, "base", appOID, "PG_VERSION")); err != nil {
		t.Fatalf("included database dir: %v", err)
	}

	// Boot it: PITR replay through the zeroed files, then promote.
	pgCtl := localBin(t, "pg_ctl")
	sock, err := os.MkdirTemp("/tmp", "pghs-sel-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(sock)
	logf := filepath.Join(t.TempDir(), "restored.log")
	if out, err := exec.Command(pgCtl, "-D", target, "-l", logf, "-w", "-t", "120",
		"-o", "-p 5432 -c listen_addresses='' -c unix_socket_directories="+sock+" -c archive_mode=off", "start").CombinedOutput(); err != nil {
		log, _ := os.ReadFile(logf)
		t.Fatalf("start restored cluster: %v\n%s\n%s", err, out, log)
	}
	defer exec.Command(pgCtl, "-D", target, "-m", "immediate", "-w", "stop").Run()
	// The restored postgresql.conf may enable the logging collector:
	// read its files too.
	serverLog := func() string {
		b, _ := os.ReadFile(logf)
		more, _ := filepath.Glob(filepath.Join(target, "log", "*"))
		for _, f := range more {
			c, _ := os.ReadFile(f)
			b = append(b, c...)
		}
		return string(b)
	}
	psql := func(db, sql string) (string, error) {
		out, err := exec.Command(src.psqlBin, "-X", "-At", "-v", "ON_ERROR_STOP=1",
			"-h", sock, "-p", "5432", "-U", "postgres", "-d", db, "-c", sql).CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	deadline = time.Now().Add(90 * time.Second)
	for {
		out, err := psql("postgres", "SELECT pg_is_in_recovery()")
		if err == nil && out == "f" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("restored cluster never promoted (last: %q %v)\n%s", out, err, serverLog())
		}
		time.Sleep(300 * time.Millisecond)
	}
	must := func(db, sql string) string {
		t.Helper()
		out, err := psql(db, sql)
		if err != nil {
			t.Fatalf("restored %s %q: %v\n%s\n--- server log ---\n%s", db, sql, err, out, serverLog())
		}
		return out
	}
	if got := must("app", "SELECT count(*) FROM t"); got != wantRows {
		t.Errorf("app rows = %s, want %s (rows committed before the restore point)", got, wantRows)
	}
	if got := must("app", "SELECT count(*) FROM t WHERE v = 'too-late'"); got != "0" {
		t.Errorf("rows after the restore point restored: %s", got)
	}
	if got := must("app", "SELECT count(*) FROM t WHERE v = 'updated'"); got != "100" {
		t.Errorf("post-backup UPDATE: %s rows, want 100", got)
	}
	// Index scan over the replayed index agrees with the heap.
	idx := must("app", "SET enable_seqscan = off; SELECT count(*) FROM t WHERE v >= ''")
	if got := idx[strings.LastIndex(idx, "\n")+1:]; got != wantRows {
		t.Errorf("index scan count = %s, want %s", got, wantRows)
	}
	if got := must("postgres", "SELECT pg_get_userbyid(datdba) FROM pg_database WHERE datname = 'app'"); got != "app_owner" {
		t.Errorf("global object (role) lost: owner = %q", got)
	}
	// Connecting to the excluded database fails cleanly (FATAL on its
	// zeroed relation map), without taking the cluster down.
	if out, err := psql("scratch", "SELECT count(*) FROM junk"); err == nil {
		t.Errorf("querying the excluded database succeeded: %s", out)
	} else if !strings.Contains(out, "relation mapping file") {
		t.Errorf("excluded database: unexpected failure: %s", out)
	} else {
		t.Logf("excluded database refuses connections, as expected: %s", out)
	}
	must("postgres", "DROP DATABASE scratch")
	if got := must("postgres", "SELECT count(*) FROM pg_database WHERE datname = 'scratch'"); got != "0" {
		t.Errorf("scratch still listed after DROP DATABASE")
	}
	if _, err := os.Stat(filepath.Join(target, "base", scratchOID)); !os.IsNotExist(err) {
		t.Errorf("base/%s still on disk after DROP DATABASE: %v", scratchOID, err)
	}
	// The cluster is healthy afterwards: a checkpoint and new work in app.
	must("postgres", "CHECKPOINT")
	must("app", "INSERT INTO t VALUES (999999, 'after')")
	if log := serverLog(); strings.Contains(log, "PANIC") || strings.Contains(log, "invalid page") ||
		strings.Contains(log, "terminated by signal") {
		t.Errorf("server log reports trouble:\n%s", log)
	}
}
