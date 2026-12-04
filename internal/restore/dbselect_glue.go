package restore

// dbselect_glue.go — restore --db-include / --db-exclude: resolving the
// selection against a backup (from the manifest + CAS on the full path,
// from the merged datadir on disk on the chain path) and writing the
// data files of excluded databases as zero-filled sparse files.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/cybertec-postgresql/pg_hardstorage/internal/backup"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/output"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/repo"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/restore/dbselect"
)

// maxCatalogFileBytes caps a file read into memory for name
// resolution. pg_database is a handful of pages and a pg_xact segment
// is 256 KiB at the default block size; anything near this cap is not
// one of those.
const maxCatalogFileBytes = 64 << 20

// resolveDBSelectionFromManifest resolves sel against the backup
// described by m, reading global/pg_filenode.map, the pg_database
// heap and pg_xact through cas. One extra pass over the manifest.
func resolveDBSelectionFromManifest(ctx context.Context, cas *repo.CAS, m *backup.Manifest, sel dbselect.Selection) (*dbselect.Plan, error) {
	if sel.Empty() {
		return nil, nil
	}
	entries := map[string]backup.FileEntry{}
	present := map[uint32]bool{}
	err := m.EachFile(ctx, func(f *backup.FileEntry) error {
		if oid, ok := dbselect.DatabaseOID(f.Path, f.TablespaceOID); ok {
			present[oid] = true
			return nil
		}
		if f.TablespaceOID == 0 && (strings.HasPrefix(f.Path, "global/") || strings.HasPrefix(f.Path, "pg_xact/")) {
			fc := *f
			fc.Chunks = append([]backup.ChunkRef(nil), f.Chunks...)
			entries[f.Path] = fc
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("restore: scan manifest for databases: %w", err)
	}
	for _, d := range m.Dirs {
		if oid, ok := dbselect.DatabaseOID(d.Path+"/x", d.TablespaceOID); ok {
			present[oid] = true
		}
	}
	read := func(rel string) ([]byte, bool, error) {
		f, ok := entries[rel]
		if !ok {
			return nil, false, nil
		}
		b, err := readEntry(ctx, cas, &f)
		return b, err == nil, err
	}
	return resolveDBSelection(sel, read, setToSlice(present))
}

// resolveDBSelectionFromDir is resolveDBSelectionFromManifest for a
// datadir already on disk (the chain path's merged output).
func resolveDBSelectionFromDir(dir string, sel dbselect.Selection) (*dbselect.Plan, error) {
	if sel.Empty() {
		return nil, nil
	}
	read := func(rel string) ([]byte, bool, error) {
		b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
		if errors.Is(err, fs.ErrNotExist) {
			return nil, false, nil
		}
		return b, err == nil, err
	}
	present := map[uint32]bool{}
	for _, d := range databaseDirs(dir) {
		present[d.oid] = true
	}
	return resolveDBSelection(sel, read, setToSlice(present))
}

func resolveDBSelection(sel dbselect.Selection, read dbselect.ReadFunc, present []uint32) (*dbselect.Plan, error) {
	catalog, cerr := dbselect.LoadCatalog(read)
	if cerr != nil {
		// Names cannot be resolved; numeric OIDs still can. Resolve
		// with an empty catalog: an OID that has a directory resolves,
		// a name reports "not found" with the OID list.
		catalog = nil
	}
	plan, err := dbselect.Resolve(sel, catalog, present)
	if err != nil {
		msg := err.Error()
		if cerr != nil {
			msg += fmt.Sprintf(" (database names could not be read from the backup's pg_database catalog: %v; pass database OIDs instead)", cerr)
		}
		var ue *dbselect.UnknownDatabaseError
		code := "usage.bad_db_selection"
		if errors.As(err, &ue) {
			code = "usage.unknown_database"
		}
		return nil, output.NewError(code, "restore: "+msg).Wrap(output.ErrUsage)
	}
	return plan, nil
}

func setToSlice(s map[uint32]bool) []uint32 {
	out := make([]uint32, 0, len(s))
	for k := range s {
		out = append(out, k)
	}
	return out
}

// readEntry reads a (small) backed-up file fully into memory.
func readEntry(ctx context.Context, cas *repo.CAS, f *backup.FileEntry) ([]byte, error) {
	if f.Size > maxCatalogFileBytes {
		return nil, fmt.Errorf("%s: %d bytes exceeds the %d-byte limit for catalog reads", f.Path, f.Size, maxCatalogFileBytes)
	}
	buf := make([]byte, 0, f.Size)
	for _, c := range f.Chunks {
		body, err := cas.GetChunkBytes(ctx, c.Hash)
		if err != nil {
			return nil, fmt.Errorf("%s: fetch chunk %s: %w", f.Path, c.Hash, err)
		}
		if int64(len(body)) != c.Len {
			return nil, fmt.Errorf("%s: chunk %s len %d, manifest says %d", f.Path, c.Hash, len(body), c.Len)
		}
		buf = append(buf, body...)
	}
	if int64(len(buf)) != f.Size {
		return nil, fmt.Errorf("%s: chunks total %d bytes, manifest says %d", f.Path, len(buf), f.Size)
	}
	return buf, nil
}

// writeZeroFile creates f at destRoot as a sparse, zero-filled file of
// f.Size bytes — what an excluded database's data files become
// (the same treatment pgBackRest's --db-include gives them). Keeping
// the original size, rather than writing an empty file, means every
// block WAL replay may reference still exists, so recovery never logs
// an invalid-page reference for them; full-page images in the WAL
// overwrite the zero pages they touch.
func writeZeroFile(destRoot string, f *backup.FileEntry, durable bool) (err error) {
	full, err := safeJoinTarget(destRoot, f.Path)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return fmt.Errorf("mkdir parent: %w", err)
	}
	mode := fs.FileMode(f.Mode).Perm()
	if mode == 0 {
		mode = 0o600
	}
	dst, err := os.OpenFile(full, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return fmt.Errorf("open destination: %w", err)
	}
	defer func() {
		if cerr := dst.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("close destination: %w", cerr)
		}
	}()
	if err := dst.Truncate(f.Size); err != nil {
		return fmt.Errorf("extend to %d bytes: %w", f.Size, err)
	}
	if durable {
		if err := dst.Sync(); err != nil {
			return fmt.Errorf("fsync: %w", err)
		}
	}
	return nil
}

// dbDir is one database directory of a datadir on disk: rel is its
// PGDATA-relative path (base/<oid> or pg_tblspc/<ts>/<PG_ver>/<oid>).
type dbDir struct {
	oid uint32
	rel string
}

// databaseDirs lists every database directory under dir, following the
// pg_tblspc/<oid> links into tablespaces.
func databaseDirs(dir string) []dbDir {
	var out []dbDir
	add := func(parentRel string) {
		ents, err := os.ReadDir(filepath.Join(dir, filepath.FromSlash(parentRel)))
		if err != nil {
			return
		}
		for _, e := range ents {
			n, err := strconv.ParseUint(e.Name(), 10, 32)
			if err != nil || n == 0 {
				continue
			}
			rel := parentRel + "/" + e.Name()
			if st, err := os.Stat(filepath.Join(dir, filepath.FromSlash(rel))); err == nil && st.IsDir() {
				out = append(out, dbDir{oid: uint32(n), rel: rel})
			}
		}
	}
	add("base")
	tss, _ := os.ReadDir(filepath.Join(dir, "pg_tblspc"))
	for _, ts := range tss {
		vers, _ := os.ReadDir(filepath.Join(dir, "pg_tblspc", ts.Name()))
		for _, v := range vers {
			if strings.HasPrefix(v.Name(), "PG_") {
				add("pg_tblspc/" + ts.Name() + "/" + v.Name())
			}
		}
	}
	return out
}

// excludedDBDirs returns the PGDATA-relative directories of the
// databases plan excludes, as they exist under dir. pg_verifybackup
// is told to ignore them (-i): their relation files no longer match
// the checksums its backup_manifest records.
func excludedDBDirs(dir string, plan *dbselect.Plan) []string {
	if plan == nil {
		return nil
	}
	var out []string
	for _, d := range databaseDirs(dir) {
		if plan.Excludes(d.oid) {
			out = append(out, d.rel)
		}
	}
	return out
}

// zeroExcludedOnDisk rewrites, in place, every data file (all but PG_VERSION) of an
// excluded database under dir as a sparse zero-filled file of the same
// size. The chain path's equivalent of writeZeroFile: pg_combinebackup
// has already produced real files. Returns the number of files zeroed.
func zeroExcludedOnDisk(dir string, plan *dbselect.Plan, durable bool) (int, error) {
	n := 0
	for _, rel := range excludedDBDirs(dir, plan) {
		root := filepath.Join(dir, filepath.FromSlash(rel))
		ents, err := os.ReadDir(root)
		if err != nil {
			return n, err
		}
		for _, e := range ents {
			if !e.Type().IsRegular() || !dbselect.IsZeroedFile(e.Name()) {
				continue
			}
			p := filepath.Join(root, e.Name())
			st, err := os.Stat(p)
			if err != nil {
				return n, err
			}
			fh, err := os.OpenFile(p, os.O_WRONLY, 0)
			if err != nil {
				return n, err
			}
			// Truncate to 0 first so the filesystem releases the
			// blocks, then extend: the file reads back as zeroes and
			// occupies no space.
			err = fh.Truncate(0)
			if err == nil {
				err = fh.Truncate(st.Size())
			}
			if err == nil && durable {
				err = fh.Sync()
			}
			if cerr := fh.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				return n, fmt.Errorf("zero %s/%s: %w", rel, e.Name(), err)
			}
			n++
		}
	}
	return n, nil
}

// dbSelectionEventBody is the body of the restore/db_selection event
// and of the audit record's selection fields.
func dbSelectionEventBody(plan *dbselect.Plan) map[string]any {
	return map[string]any{
		"mode":               plan.Mode,
		"databases_restored": plan.Restored(),
		"databases_excluded": plan.Excluded,
		"note":               "data files of excluded databases are restored as zero-filled sparse files; those databases refuse connections and should be dropped (DROP DATABASE) once the cluster is up",
	}
}
