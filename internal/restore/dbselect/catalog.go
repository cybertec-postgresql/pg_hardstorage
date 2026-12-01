// Package dbselect implements restore --db-include / --db-exclude:
// resolving database names to OIDs from a backup's own pg_database
// catalog, and deciding which data files of a restore belong to a
// database that is NOT being restored.
//
// A pg_hardstorage manifest records file paths only (base/<dboid>/...),
// never database names. Rather than add names to the manifest (an
// on-disk format change), the names are read from the backup itself:
// global/pg_filenode.map gives pg_database's relfilenode, the heap
// pages of that file carry one tuple per database (oid, datname, ...),
// and pg_xact settles tuple visibility where hint bits are not set.
// Every input is a few KB, so reading them costs a handful of chunk
// fetches.
//
// Supported layouts: PostgreSQL 15-18 (the versions pg_hardstorage
// supports). In all of them pg_database's first two columns are
// `oid oid` and `datname name`, both NOT NULL and fixed-width, so they
// sit at fixed offsets from the tuple's t_hoff regardless of the
// columns that follow.
package dbselect

import (
	"encoding/binary"
	"errors"
	"fmt"
	"sort"
)

// PGDatabaseOID is pg_database's (fixed) catalog OID. The heap's
// relfilenode is looked up in global/pg_filenode.map: it starts out
// equal to the OID but VACUUM FULL pg_database changes it.
const PGDatabaseOID = 1262

// FirstNormalObjectID is PostgreSQL's FirstNormalObjectId: every OID
// below it was assigned by initdb.
const FirstNormalObjectID = 16384

// relmapMagic is RELMAPPER_FILEMAGIC.
const relmapMagic = 0x592717

// ParseRelMap decodes a pg_filenode.map file into catalog OID ->
// relfilenode. The layout (magic, num_mappings, then num_mappings
// {oid, relfilenumber} pairs) is the same in every supported major;
// only the file's total size (512 vs 524 bytes) differs, and that is
// not relied on.
func ParseRelMap(b []byte) (map[uint32]uint32, error) {
	if len(b) < 8 {
		return nil, fmt.Errorf("relation map global/pg_filenode.map: %d bytes, too short", len(b))
	}
	if magic := binary.LittleEndian.Uint32(b[0:4]); magic != relmapMagic {
		return nil, fmt.Errorf("relation map global/pg_filenode.map: bad magic %#x (want %#x; big-endian or not a relmap file?)", magic, relmapMagic)
	}
	n := binary.LittleEndian.Uint32(b[4:8])
	if n > 1024 || 8+int(n)*8 > len(b) {
		return nil, fmt.Errorf("relation map global/pg_filenode.map: num_mappings=%d does not fit in %d bytes", n, len(b))
	}
	out := make(map[uint32]uint32, n)
	for i := 0; i < int(n); i++ {
		off := 8 + i*8
		out[binary.LittleEndian.Uint32(b[off:])] = binary.LittleEndian.Uint32(b[off+4:])
	}
	return out, nil
}

// XactStatus is a transaction's state in pg_xact (CLOG).
type XactStatus int

const (
	XactInProgress XactStatus = iota
	XactCommitted
	XactAborted
	XactSubCommitted
	// XactUnknown: the status could not be read (segment missing).
	XactUnknown
)

// Clog reads transaction status from pg_xact segment files. Read
// returns the content of pg_xact/<name>, or (nil, false) when the
// segment does not exist.
type Clog struct {
	BlockSize int
	Read      func(name string) ([]byte, bool, error)

	cache map[string][]byte
}

// Status returns xid's CLOG state. The special XIDs (bootstrap,
// frozen) are committed by definition.
func (c *Clog) Status(xid uint32) (XactStatus, error) {
	if xid == 1 || xid == 2 { // BootstrapTransactionId, FrozenTransactionId
		return XactCommitted, nil
	}
	if xid == 0 || c == nil || c.Read == nil {
		return XactUnknown, nil
	}
	bs := c.BlockSize
	if bs <= 0 {
		bs = 8192
	}
	perPage := uint32(bs * 4) // CLOG_XACTS_PER_BYTE = 4
	perSeg := perPage * 32    // SLRU_PAGES_PER_SEGMENT = 32
	seg := xid / perSeg
	// pg_xact keeps 4-hex-digit segment names in every supported major
	// (PG 17's long SLRU names are opt-in per SLRU and not used for
	// pg_xact); try the long form too rather than guess wrong.
	names := []string{fmt.Sprintf("%04X", seg), fmt.Sprintf("%015X", seg)}
	if c.cache == nil {
		c.cache = map[string][]byte{}
	}
	var data []byte
	found := false
	for _, name := range names {
		if d, ok := c.cache[name]; ok {
			data, found = d, d != nil
			break
		}
		d, ok, err := c.Read(name)
		if err != nil {
			return XactUnknown, err
		}
		if ok {
			c.cache[name] = d
			data, found = d, true
			break
		}
		c.cache[name] = nil
	}
	if !found {
		return XactUnknown, nil
	}
	inSeg := xid % perSeg
	byteOff := inSeg / 4
	if int(byteOff) >= len(data) {
		return XactUnknown, nil
	}
	shift := (inSeg % 4) * 2
	return XactStatus((data[byteOff] >> shift) & 0x03), nil
}

// Database is one row of pg_database as recovered from the heap.
type Database struct {
	OID  uint32 `json:"oid"`
	Name string `json:"name"`
}

// System reports whether the database is one restore always keeps:
// the initdb-created template0 / template1 / postgres (by name, so a
// re-created "postgres" counts) and anything else with an initdb OID.
func (d Database) System() bool {
	return IsSystem(d.OID, d.Name)
}

// IsSystem is Database.System for an (oid, name) pair; name may be ""
// when only the OID is known.
func IsSystem(oid uint32, name string) bool {
	switch name {
	case "template0", "template1", "postgres":
		return true
	}
	return oid < FirstNormalObjectID
}

// Heap tuple infomask bits (htup_details.h).
const (
	heapXmaxKeyshrLock = 0x0010
	heapXmaxExclLock   = 0x0040
	heapXmaxLockOnly   = 0x0080
	heapXminCommitted  = 0x0100
	heapXminInvalid    = 0x0200
	heapXmaxCommitted  = 0x0400
	heapXmaxInvalid    = 0x0800
	heapXmaxIsMulti    = 0x1000
	heapLockMask       = heapXmaxExclLock | heapXmaxKeyshrLock
)

const (
	pageHeaderSize = 24
	lpNormal       = 1
	namedataLen    = 64
)

// ErrNotHeap is returned when the input is not a plausible heap file.
var ErrNotHeap = errors.New("not a PostgreSQL heap file")

// ParsePGDatabase decodes every visible tuple of a pg_database heap
// file. Visibility is judged as of the backup: a tuple counts when its
// inserting transaction committed (hint bit or pg_xact) and its
// deleting transaction, if any, did not. A transaction still running
// when the file was copied counts as not-yet-happened, which is what
// the backup's consistency point will show too. clog may be nil (hint
// bits only; unhinted tuples are then judged as in-progress).
//
// The page size is taken from the first page header, so non-default
// BLCKSZ builds work. Pages that fail basic sanity checks (all-zero
// pages, a torn copy that WAL replay will repair) are skipped.
func ParsePGDatabase(heap []byte, clog *Clog) ([]Database, int, error) {
	if len(heap) == 0 {
		return nil, 0, nil
	}
	if len(heap) < pageHeaderSize {
		return nil, 0, ErrNotHeap
	}
	bs := pageSize(heap)
	if bs == 0 {
		// First page may be new/zero; scan for a usable header.
		for off := 8192; off+pageHeaderSize <= len(heap) && bs == 0; off += 8192 {
			bs = pageSize(heap[off:])
		}
		if bs == 0 {
			return nil, 0, nil // nothing initialised yet
		}
	}
	if len(heap)%bs != 0 {
		return nil, 0, fmt.Errorf("%w: size %d is not a multiple of the page size %d", ErrNotHeap, len(heap), bs)
	}
	if clog != nil && clog.BlockSize == 0 {
		clog.BlockSize = bs
	}
	var out []Database
	for p := 0; p < len(heap); p += bs {
		dbs, err := parsePage(heap[p:p+bs], clog)
		if err != nil {
			return nil, bs, fmt.Errorf("page %d: %w", p/bs, err)
		}
		out = append(out, dbs...)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].OID != out[j].OID {
			return out[i].OID < out[j].OID
		}
		return out[i].Name < out[j].Name
	})
	return out, bs, nil
}

// pageSize returns the page size recorded in pd_pagesize_version, or 0
// when the header does not look like an initialised heap page.
func pageSize(pg []byte) int {
	v := binary.LittleEndian.Uint16(pg[18:20])
	size := int(v & 0xFF00)
	ver := v & 0x00FF
	switch size {
	case 1024, 2048, 4096, 8192, 16384, 32768:
	default:
		return 0
	}
	if ver != 4 { // PG_PAGE_LAYOUT_VERSION since 8.3
		return 0
	}
	return size
}

func parsePage(pg []byte, clog *Clog) ([]Database, error) {
	if pageSize(pg) != len(pg) {
		return nil, nil // new (all-zero) or torn page: WAL replay owns it
	}
	lower := int(binary.LittleEndian.Uint16(pg[12:14]))
	upper := int(binary.LittleEndian.Uint16(pg[14:16]))
	special := int(binary.LittleEndian.Uint16(pg[16:18]))
	if lower < pageHeaderSize || lower > upper || upper > special || special > len(pg) {
		return nil, nil
	}
	var out []Database
	for lp := pageHeaderSize; lp+4 <= lower; lp += 4 {
		item := binary.LittleEndian.Uint32(pg[lp : lp+4])
		off := int(item & 0x7FFF)
		flags := (item >> 15) & 0x03
		length := int(item >> 17)
		if flags != lpNormal || length == 0 {
			continue
		}
		if off < upper || off+length > special || length < 23 {
			continue // implausible line pointer; skip rather than trust it
		}
		tup := pg[off : off+length]
		db, ok, err := parseTuple(tup, clog)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, db)
		}
	}
	return out, nil
}

func parseTuple(tup []byte, clog *Clog) (Database, bool, error) {
	xmin := binary.LittleEndian.Uint32(tup[0:4])
	xmax := binary.LittleEndian.Uint32(tup[4:8])
	infomask := binary.LittleEndian.Uint16(tup[20:22])
	hoff := int(tup[22])
	if hoff < 23 || hoff+4+namedataLen > len(tup) {
		return Database{}, false, nil
	}
	visible, err := tupleVisible(xmin, xmax, infomask, clog)
	if err != nil || !visible {
		return Database{}, false, err
	}
	data := tup[hoff:]
	oid := binary.LittleEndian.Uint32(data[0:4])
	raw := data[4 : 4+namedataLen]
	n := 0
	for n < len(raw) && raw[n] != 0 {
		n++
	}
	if oid == 0 || n == 0 {
		return Database{}, false, nil
	}
	return Database{OID: oid, Name: string(raw[:n])}, true, nil
}

// tupleVisible applies the as-of-the-backup visibility rule described
// on ParsePGDatabase.
func tupleVisible(xmin, xmax uint32, infomask uint16, clog *Clog) (bool, error) {
	switch {
	case infomask&heapXminCommitted != 0: // includes HEAP_XMIN_FROZEN
	case infomask&heapXminInvalid != 0:
		return false, nil
	default:
		st, err := clog.Status(xmin)
		if err != nil {
			return false, err
		}
		if st != XactCommitted {
			// Aborted, still running, or unknowable: the row does not
			// exist at the backup's consistency point.
			return false, nil
		}
	}
	if xmax == 0 || infomask&heapXmaxInvalid != 0 {
		return true, nil
	}
	if infomask&heapXmaxLockOnly != 0 ||
		(infomask&(heapXmaxIsMulti|heapLockMask)) == heapXmaxExclLock {
		return true, nil // row lock only, not a delete/update
	}
	if infomask&heapXmaxIsMulti != 0 {
		// An updating MultiXact: resolving it needs pg_multixact. Rows
		// of pg_database are not updated under MultiXacts in practice;
		// keep the row so a name never silently disappears.
		return true, nil
	}
	if infomask&heapXmaxCommitted != 0 {
		return false, nil
	}
	st, err := clog.Status(xmax)
	if err != nil {
		return false, err
	}
	return st != XactCommitted, nil
}

// ReadFunc returns the content of a file of the backed-up data
// directory by its PGDATA-relative path, or ok=false when the backup
// has no such file.
type ReadFunc func(relPath string) (data []byte, ok bool, err error)

// LoadCatalog reads the databases of a backup through read: the
// relmap, the pg_database heap it points at, and pg_xact for
// visibility.
func LoadCatalog(read ReadFunc) ([]Database, error) {
	rfn := uint32(PGDatabaseOID)
	mapData, ok, err := read("global/pg_filenode.map")
	if err != nil {
		return nil, fmt.Errorf("read global/pg_filenode.map: %w", err)
	}
	if ok {
		m, err := ParseRelMap(mapData)
		if err != nil {
			return nil, err
		}
		if v, found := m[PGDatabaseOID]; found && v != 0 {
			rfn = v
		}
	}
	heapPath := fmt.Sprintf("global/%d", rfn)
	heap, ok, err := read(heapPath)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", heapPath, err)
	}
	if !ok {
		return nil, fmt.Errorf("pg_database heap %s is not in the backup", heapPath)
	}
	clog := &Clog{Read: func(name string) ([]byte, bool, error) {
		return read("pg_xact/" + name)
	}}
	dbs, _, err := ParsePGDatabase(heap, clog)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", heapPath, err)
	}
	return dbs, nil
}
