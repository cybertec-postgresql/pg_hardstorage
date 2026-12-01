package restore_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	mathrand "math/rand"
	"net/url"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/cybertec-postgresql/pg_hardstorage/internal/backup"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/output"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/plugin/storage"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/plugin/storage/fs"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/repo"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/restore"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/restore/dbselect"
)

// newDBSelectFixture commits a backup whose global/ and pg_xact/ are a
// real PG 16 cluster's (dbselect/testdata/pg16: databases template1=1,
// template0=4, postgres=5, app=16384, scratch=16385, newname=16386,
// "Mixed Case"=16388) plus synthetic relation files per database, and a
// PG backup_manifest with SHA256 checksums of every file so the
// in-process verifybackup gate runs.
func newDBSelectFixture(t *testing.T) *fixture {
	t.Helper()
	root := t.TempDir()
	repoURL := "file://" + root
	if _, err := repo.Init(context.Background(), repo.InitOptions{URL: repoURL}); err != nil {
		t.Fatal(err)
	}
	sp := &fs.Plugin{}
	if err := sp.Open(context.Background(), storage.StorageConfig{URL: &url.URL{Scheme: "file", Path: root}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sp.Close() })
	cas := repo.NewCAS(sp)

	read := func(p string) []byte {
		b, err := os.ReadFile(filepath.Join("dbselect", "testdata", "pg16", p))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	r := mathrand.New(mathrand.NewSource(101))
	files := map[string][]byte{
		"PG_VERSION":                 []byte("16\n"),
		"global/pg_filenode.map":     read("global/pg_filenode.map"),
		"global/1262":                read("global/1262"),
		"pg_xact/0000":               read("pg_xact/0000"),
		"base/1/1259":                randomBytes(r, 16384),
		"base/5/1259":                randomBytes(r, 16384),
		"base/16384/PG_VERSION":      []byte("16\n"),
		"base/16384/16400":           randomBytes(r, 24576),
		"base/16384/16400_fsm":       randomBytes(r, 8192),
		"base/16385/PG_VERSION":      []byte("16\n"),
		"base/16385/16401":           randomBytes(r, 40960),
		"base/16385/16401.1":         randomBytes(r, 8192),
		"base/16385/pg_filenode.map": randomBytes(r, 524),
		"base/16386/16402":           randomBytes(r, 8192),
	}
	type pgFile struct {
		Path         string `json:"Path"`
		Size         int64  `json:"Size"`
		LastModified string `json:"Last-Modified"`
		Algo         string `json:"Checksum-Algorithm"`
		Checksum     string `json:"Checksum"`
	}
	var pgFiles []pgFile
	var entries []backup.FileEntry
	for p, body := range files {
		e := backup.FileEntry{Path: p, Size: int64(len(body)), Mode: 0o600}
		info, err := cas.PutChunk(context.Background(), body)
		if err != nil {
			t.Fatal(err)
		}
		e.Chunks = []backup.ChunkRef{{Hash: info.Hash, Len: info.Size}}
		entries = append(entries, e)
		sum := sha256.Sum256(body)
		pgFiles = append(pgFiles, pgFile{p, int64(len(body)), "2026-12-01 00:00:00 GMT", "SHA256", hex.EncodeToString(sum[:])})
	}
	pgManifest, _ := json.Marshal(struct {
		Version int      `json:"PostgreSQL-Backup-Manifest-Version"`
		Files   []pgFile `json:"Files"`
	}{1, pgFiles})

	priv, pub, _ := backup.GenerateKeypair(rand.Reader)
	signer, _ := backup.LoadSigner(priv)
	verifier, _ := backup.LoadVerifier(pub)
	m := &backup.Manifest{
		Schema: backup.Schema, BackupID: "db1.full.20261201T120000Z.0001", Deployment: "db1",
		Tenant: "default", Type: backup.BackupTypeFull, PGVersion: 16,
		SystemIdentifier: "7000000000000000101", StartLSN: "0/3000028", StopLSN: "0/30001A0",
		Timeline: 1, StartedAt: time.Now().UTC(), StoppedAt: time.Now().UTC(),
		Tablespaces:      []backup.Tablespace{{OID: 1663, Location: "pg_default"}},
		Files:            entries,
		Dirs:             []backup.DirEntry{{Path: "pg_wal", Mode: 0o700}, {Path: "base/16388", Mode: 0o700}},
		BackupLabel:      "START WAL LOCATION: 0/3000028 (file 000000010000000000000003)\n",
		PGBackupManifest: pgManifest,
	}
	plantArchivedWAL(t, sp, m.Deployment, m.Timeline)
	if err := backup.NewManifestStore(sp).Commit(context.Background(), m, signer, backup.CommitOptions{}); err != nil {
		t.Fatal(err)
	}
	return &fixture{repoURL: repoURL, verifier: verifier, files: files}
}

func restoreSel(t *testing.T, fx *fixture, sel dbselect.Selection) (*restore.Result, string, error) {
	t.Helper()
	target := filepath.Join(t.TempDir(), "restored")
	res, err := restore.Restore(context.Background(), restore.Options{
		RepoURL: fx.repoURL, Deployment: "db1", BackupID: "db1.full.20261201T120000Z.0001",
		TargetDir: target, Verifier: fx.verifier, Databases: sel,
	})
	return res, target, err
}

// assertZeroed checks a restored file has its original size, reads back
// as zeroes, and (where the filesystem reports it) occupies no blocks.
func assertZeroed(t *testing.T, target, rel string, size int) {
	t.Helper()
	p := filepath.Join(target, rel)
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("%s: %v", rel, err)
	}
	if len(b) != size || !bytes.Equal(b, make([]byte, size)) {
		t.Errorf("%s: %d bytes, zeroed=%v; want %d zero bytes", rel, len(b), bytes.Equal(b, make([]byte, len(b))), size)
	}
	var st syscall.Stat_t
	if err := syscall.Stat(p, &st); err == nil && st.Blocks != 0 {
		t.Errorf("%s: %d blocks allocated, want a sparse file", rel, st.Blocks)
	}
}

func assertIntact(t *testing.T, fx *fixture, target, rel string) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(target, rel))
	if err != nil {
		t.Fatalf("%s: %v", rel, err)
	}
	if !bytes.Equal(b, fx.files[rel]) {
		t.Errorf("%s: content differs from the backup", rel)
	}
}

func TestRestore_DBExclude(t *testing.T) {
	fx := newDBSelectFixture(t)
	res, target, err := restoreSel(t, fx, dbselect.Selection{Exclude: []string{"scratch"}})
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	for _, rel := range []string{"base/16385/16401", "base/16385/16401.1", "base/16385/pg_filenode.map"} {
		assertZeroed(t, target, rel, len(fx.files[rel]))
	}
	for _, rel := range []string{
		"base/16385/PG_VERSION", // kept: the dir stays a well-formed database dir
		"base/16384/16400", "base/16384/16400_fsm", "base/16386/16402",
		"base/1/1259", "base/5/1259", "global/1262", "pg_xact/0000", "PG_VERSION",
	} {
		assertIntact(t, fx, target, rel)
	}
	sel := res.DatabaseSelection
	if sel == nil || sel.Mode != "exclude" || sel.ZeroedFiles != 3 ||
		len(sel.Excluded) != 1 || sel.Excluded[0] != (dbselect.Database{OID: 16385, Name: "scratch"}) {
		t.Fatalf("DatabaseSelection = %+v", sel)
	}
	if b, _ := json.Marshal(res); !bytes.Contains(b, []byte(`"databases_excluded":[{"oid":16385,"name":"scratch"}]`)) {
		t.Errorf("result JSON lacks the excluded database: %s", b)
	}
}

func TestRestore_DBInclude(t *testing.T) {
	fx := newDBSelectFixture(t)
	res, target, err := restoreSel(t, fx, dbselect.Selection{Include: []string{"app"}})
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	assertIntact(t, fx, target, "base/16384/16400")
	assertIntact(t, fx, target, "base/1/1259")
	assertIntact(t, fx, target, "base/5/1259")
	assertZeroed(t, target, "base/16385/16401", 40960)
	assertZeroed(t, target, "base/16386/16402", 8192)
	var got []uint32
	for _, d := range res.DatabaseSelection.Excluded {
		got = append(got, d.OID)
	}
	// 16388 ("Mixed Case") has only an (empty) directory: excluded, nothing to zero.
	if want := []uint32{16385, 16386, 16388}; !equalU32(got, want) {
		t.Errorf("excluded OIDs = %v, want %v", got, want)
	}
	if _, err := os.Stat(filepath.Join(target, "base/16388")); err != nil {
		t.Errorf("empty database dir not recreated: %v", err)
	}
}

func equalU32(a, b []uint32) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestRestore_DBSelection_Refusals(t *testing.T) {
	fx := newDBSelectFixture(t)
	for _, tc := range []struct {
		name string
		sel  dbselect.Selection
		code string
	}{
		{"unknown", dbselect.Selection{Include: []string{"app", "nosuchdb"}}, "usage.unknown_database"},
		{"system", dbselect.Selection{Exclude: []string{"postgres"}}, "usage.bad_db_selection"},
		{"both", dbselect.Selection{Include: []string{"app"}, Exclude: []string{"scratch"}}, "usage.bad_db_selection"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, target, err := restoreSel(t, fx, tc.sel)
			oe, ok := output.AsOutputError(err)
			if !ok || oe.Code != tc.code || !errors.Is(err, output.ErrUsage) {
				t.Fatalf("err = %v, want %s", err, tc.code)
			}
			if _, serr := os.Stat(target); !errors.Is(serr, os.ErrNotExist) {
				t.Errorf("target written despite the refusal (%v)", serr)
			}
		})
	}
	_, _, err := restoreSel(t, fx, dbselect.Selection{Include: []string{"nosuchdb"}})
	if err == nil || !bytes.Contains([]byte(err.Error()), []byte("scratch (16385)")) {
		t.Errorf("unknown-name error does not list the valid databases: %v", err)
	}
}
