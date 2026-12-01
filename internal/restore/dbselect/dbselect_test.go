package dbselect

import (
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// dirReader serves a testdata directory as a backed-up PGDATA.
func dirReader(root string) ReadFunc {
	return func(rel string) ([]byte, bool, error) {
		b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return b, err == nil, err
	}
}

func names(dbs []Database) []string {
	var out []string
	for _, d := range dbs {
		out = append(out, d.Name)
	}
	return out
}

// The fixtures are pg_database heaps, relmaps and pg_xact segments
// copied from real clusters (PG 16 and PG 18) after:
//
//	CREATE DATABASE app; CREATE DATABASE scratch; CREATE DATABASE oldname;
//	ALTER DATABASE oldname RENAME TO newname;
//	CREATE DATABASE gone; DROP DATABASE gone;
//	CREATE DATABASE "Mixed Case";
//
// pg16vf additionally ran VACUUM FULL pg_database (new relfilenode,
// found only through the relmap) and CREATE DATABASE after_vf.
func TestLoadCatalog_RealClusters(t *testing.T) {
	base := []string{"template1", "template0", "postgres", "app", "scratch", "newname", "Mixed Case"}
	for _, tc := range []struct {
		dir  string
		want []string
	}{
		{"pg16", base},
		{"pg18", base},
		{"pg16vf", append(append([]string(nil), base...), "after_vf")},
	} {
		t.Run(tc.dir, func(t *testing.T) {
			dbs, err := LoadCatalog(dirReader(filepath.Join("testdata", tc.dir)))
			if err != nil {
				t.Fatal(err)
			}
			if got := names(dbs); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("databases = %q, want %q", got, tc.want)
			}
			if dbs[0].OID != 1 || dbs[1].OID != 4 || dbs[2].OID != 5 {
				t.Errorf("system OIDs = %v", dbs[:3])
			}
			for _, d := range dbs[:3] {
				if !d.System() {
					t.Errorf("%v not classified as system", d)
				}
			}
			for _, d := range dbs[3:] {
				if d.System() || d.OID < FirstNormalObjectID {
					t.Errorf("%v classified as system", d)
				}
			}
		})
	}
}

func TestLoadCatalog_MissingHeap(t *testing.T) {
	_, err := LoadCatalog(func(string) ([]byte, bool, error) { return nil, false, nil })
	if err == nil || !strings.Contains(err.Error(), "global/1262") {
		t.Fatalf("err = %v", err)
	}
}

func TestParseRelMap(t *testing.T) {
	b, err := os.ReadFile("testdata/pg16vf/global/pg_filenode.map")
	if err != nil {
		t.Fatal(err)
	}
	m, err := ParseRelMap(b)
	if err != nil {
		t.Fatal(err)
	}
	if m[PGDatabaseOID] != 24576 {
		t.Errorf("pg_database relfilenode = %d, want 24576", m[PGDatabaseOID])
	}
	if _, err := ParseRelMap(make([]byte, 512)); err == nil {
		t.Error("zero relmap accepted")
	}
	if _, err := ParseRelMap([]byte{1, 2}); err == nil {
		t.Error("short relmap accepted")
	}
}

// --- synthetic heap pages for the visibility rules ---

type tup struct {
	xmin, xmax uint32
	infomask   uint16
	oid        uint32
	name       string
}

func buildPage(tups []tup) []byte {
	const bs = 8192
	pg := make([]byte, bs)
	binary.LittleEndian.PutUint16(pg[18:], bs|4)
	upper := bs
	lower := pageHeaderSize
	for _, tp := range tups {
		const hoff = 24
		length := hoff + 4 + namedataLen + 8
		upper -= (length + 7) &^ 7
		t := pg[upper : upper+length]
		binary.LittleEndian.PutUint32(t[0:], tp.xmin)
		binary.LittleEndian.PutUint32(t[4:], tp.xmax)
		binary.LittleEndian.PutUint16(t[20:], tp.infomask)
		t[22] = hoff
		binary.LittleEndian.PutUint32(t[hoff:], tp.oid)
		copy(t[hoff+4:], tp.name)
		binary.LittleEndian.PutUint32(pg[lower:], uint32(upper)|lpNormal<<15|uint32(length)<<17)
		lower += 4
	}
	binary.LittleEndian.PutUint16(pg[12:], uint16(lower))
	binary.LittleEndian.PutUint16(pg[14:], uint16(upper))
	binary.LittleEndian.PutUint16(pg[16:], bs)
	return pg
}

func clogWith(status map[uint32]XactStatus) *Clog {
	seg := make([]byte, 8192)
	for xid, st := range status {
		seg[xid/4] |= byte(st) << ((xid % 4) * 2)
	}
	return &Clog{Read: func(name string) ([]byte, bool, error) {
		if name == "0000" {
			return seg, true, nil
		}
		return nil, false, nil
	}}
}

func TestParsePGDatabase_Visibility(t *testing.T) {
	page := buildPage([]tup{
		{xmin: 2, infomask: heapXminCommitted | heapXminInvalid | heapXmaxInvalid, oid: 1, name: "frozen"},
		{xmin: 100, infomask: heapXmaxInvalid, oid: 16384, name: "clog_committed"},
		{xmin: 101, infomask: heapXmaxInvalid, oid: 16385, name: "clog_aborted"},
		{xmin: 102, infomask: heapXmaxInvalid, oid: 16386, name: "in_progress"},
		{xmin: 100, infomask: heapXminInvalid, oid: 16387, name: "hint_aborted"},
		{xmin: 100, xmax: 103, infomask: heapXminCommitted, oid: 16388, name: "deleted_clog"},
		{xmin: 100, xmax: 101, infomask: heapXminCommitted, oid: 16389, name: "delete_aborted"},
		{xmin: 100, xmax: 104, infomask: heapXminCommitted | heapXmaxCommitted, oid: 16390, name: "deleted_hint"},
		{xmin: 100, xmax: 104, infomask: heapXminCommitted | heapXmaxLockOnly, oid: 16391, name: "locked"},
		{xmin: 100, xmax: 102, infomask: heapXminCommitted, oid: 16392, name: "delete_running"},
	})
	clog := clogWith(map[uint32]XactStatus{100: XactCommitted, 101: XactAborted, 103: XactCommitted, 104: XactCommitted})
	dbs, bs, err := ParsePGDatabase(page, clog)
	if err != nil {
		t.Fatal(err)
	}
	if bs != 8192 {
		t.Errorf("block size = %d", bs)
	}
	want := []string{"frozen", "clog_committed", "delete_aborted", "locked", "delete_running"}
	if got := names(dbs); !reflect.DeepEqual(got, want) {
		t.Fatalf("visible = %q, want %q", got, want)
	}
}

func TestParsePGDatabase_ZeroAndGarbagePages(t *testing.T) {
	good := buildPage([]tup{{xmin: 2, infomask: heapXminCommitted | heapXmaxInvalid, oid: 16384, name: "a"}})
	heap := append(make([]byte, 8192), good...) // a new (zero) page first
	dbs, _, err := ParsePGDatabase(heap, nil)
	if err != nil || len(dbs) != 1 || dbs[0].Name != "a" {
		t.Fatalf("dbs=%v err=%v", dbs, err)
	}
	if dbs, _, err := ParsePGDatabase(make([]byte, 16384), nil); err != nil || dbs != nil {
		t.Fatalf("all-zero heap: dbs=%v err=%v", dbs, err)
	}
	if _, _, err := ParsePGDatabase(append(good, 1, 2, 3), nil); err == nil {
		t.Fatal("ragged heap accepted")
	}
}

func TestClogStatus(t *testing.T) {
	c := clogWith(map[uint32]XactStatus{5: XactCommitted, 6: XactAborted, 7: XactSubCommitted})
	for xid, want := range map[uint32]XactStatus{1: XactCommitted, 2: XactCommitted, 5: XactCommitted, 6: XactAborted, 7: XactSubCommitted, 8: XactInProgress, 0: XactUnknown, 2_000_000: XactUnknown} {
		if got, err := c.Status(xid); err != nil || got != want {
			t.Errorf("Status(%d) = %v, %v; want %v", xid, got, err, want)
		}
	}
}

// --- selection ---

var catalog = []Database{
	{1, "template1"}, {4, "template0"}, {5, "postgres"},
	{16384, "app"}, {16385, "scratch"}, {16386, "reporting"},
}

func TestResolve_Include(t *testing.T) {
	p, err := Resolve(Selection{Include: []string{"app"}}, catalog, []uint32{1, 4, 5, 16384, 16385, 16386, 16400})
	if err != nil {
		t.Fatal(err)
	}
	if got := p.ExcludedOIDs(); !reflect.DeepEqual(got, []uint32{16385, 16386, 16400}) {
		t.Errorf("excluded = %v", got)
	}
	for oid, want := range map[uint32]bool{1: false, 4: false, 5: false, 16384: false, 16385: true, 16400: true, 99999: true} {
		if p.Excludes(oid) != want {
			t.Errorf("Excludes(%d) = %v, want %v", oid, !want, want)
		}
	}
	if got := names(p.Restored()); !reflect.DeepEqual(got, []string{"template1", "template0", "postgres", "app"}) {
		t.Errorf("restored = %q", got)
	}
}

func TestResolve_IncludeSystemIsNoop(t *testing.T) {
	p, err := Resolve(Selection{Include: []string{"postgres", "16385"}}, catalog, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := p.ExcludedNames(); !reflect.DeepEqual(got, []string{"app", "reporting"}) {
		t.Errorf("excluded = %q", got)
	}
}

func TestResolve_ExcludeByNameAndOID(t *testing.T) {
	p, err := Resolve(Selection{Exclude: []string{"scratch", "16386"}}, catalog, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := p.ExcludedNames(); !reflect.DeepEqual(got, []string{"scratch", "reporting"}) {
		t.Errorf("excluded = %q", got)
	}
	if p.Excludes(16384) || p.Excludes(16400) {
		t.Error("exclude mode excluded an unnamed database")
	}
}

func TestResolve_Errors(t *testing.T) {
	_, err := Resolve(Selection{Include: []string{"app", "nope", "424242"}}, catalog, nil)
	var ue *UnknownDatabaseError
	if !errors.As(err, &ue) || !reflect.DeepEqual(ue.Unknown, []string{"nope", "424242"}) {
		t.Fatalf("err = %v", err)
	}
	if msg := err.Error(); !strings.Contains(msg, "app (16384)") || !strings.Contains(msg, "template0 (4)") {
		t.Errorf("message lacks the valid databases: %s", msg)
	}
	var se *SystemDatabaseError
	if _, err := Resolve(Selection{Exclude: []string{"template1"}}, catalog, nil); !errors.As(err, &se) {
		t.Errorf("excluding template1: err = %v", err)
	}
	if _, err := Resolve(Selection{Exclude: []string{"5"}}, catalog, nil); !errors.As(err, &se) {
		t.Errorf("excluding postgres by OID: err = %v", err)
	}
	if _, err := Resolve(Selection{Include: []string{"a"}, Exclude: []string{"b"}}, catalog, nil); err == nil || !strings.Contains(err.Error(), "mutually exclusive") {
		t.Errorf("include+exclude: err = %v", err)
	}
	if _, err := Resolve(Selection{Include: []string{" "}}, catalog, nil); err == nil {
		t.Error("blank name accepted")
	}
	var ae *AmbiguousDatabaseError
	dup := append(append([]Database(nil), catalog...), Database{16500, "app"})
	if _, err := Resolve(Selection{Include: []string{"app"}}, dup, nil); !errors.As(err, &ae) {
		t.Errorf("ambiguous: err = %v", err)
	}
	if p, err := Resolve(Selection{}, catalog, nil); p != nil || err != nil {
		t.Errorf("empty selection: %v %v", p, err)
	}
}

// A database whose name is all digits matches by name before OID.
func TestResolve_NumericName(t *testing.T) {
	cat := append(append([]Database(nil), catalog...), Database{16390, "16384"})
	p, err := Resolve(Selection{Exclude: []string{"16384"}}, cat, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !p.Excludes(16390) || p.Excludes(16384) {
		t.Errorf("excluded = %v", p.ExcludedOIDs())
	}
}

func TestDatabaseOIDAndZeroFile(t *testing.T) {
	for _, tc := range []struct {
		path string
		ts   uint32
		oid  uint32
		ok   bool
	}{
		{"base/16384/16385", 0, 16384, true},
		{"base/16384/PG_VERSION", 0, 16384, true},
		{"base/1/1259_fsm", 0, 1, true},
		{"global/1262", 0, 0, false},
		{"base/pgsql_tmp/x", 0, 0, false},
		{"PG_16_202307071/16384/16390.1", 16500, 16384, true},
		{"PG_16_202307071/16384/16390", 0, 0, false},
		{"pg_tblspc/16500/PG_16_202307071/16384/16390", 0, 16384, true},
		{"pg_xact/0000", 0, 0, false},
	} {
		oid, ok := DatabaseOID(tc.path, tc.ts)
		if oid != tc.oid || ok != tc.ok {
			t.Errorf("DatabaseOID(%q, %d) = %d, %v; want %d, %v", tc.path, tc.ts, oid, ok, tc.oid, tc.ok)
		}
	}
	p, err := Resolve(Selection{Exclude: []string{"app"}}, catalog, nil)
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]bool{
		"base/16384/16390":           true,
		"base/16384/16390.3":         true,
		"base/16384/16390_vm":        true,
		"base/16384/16390_init":      true,
		"base/16384/PG_VERSION":      false,
		"base/16384/pg_filenode.map": true,
		"base/16385/16390":           false,
		"global/16390":               false,
	} {
		if got := p.ZeroFile(path, 0); got != want {
			t.Errorf("ZeroFile(%q) = %v, want %v", path, got, want)
		}
	}
	if !p.ZeroFile("PG_18_202406281/16384/16390", 16500) {
		t.Error("tablespace file of an excluded database not zeroed")
	}
	var nilPlan *Plan
	if nilPlan.ZeroFile("base/16384/16390", 0) || nilPlan.Excludes(16384) {
		t.Error("nil plan excludes")
	}
}
