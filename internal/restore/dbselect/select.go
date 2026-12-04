package dbselect

import (
	"fmt"
	"path"
	"sort"
	"strconv"
	"strings"
)

// Selection is the operator's --db-include / --db-exclude request.
// Values are database names or numeric OIDs. At most one of the two
// lists may be non-empty.
type Selection struct {
	Include []string
	Exclude []string
}

// Empty reports whether no selection was requested.
func (s Selection) Empty() bool { return len(s.Include) == 0 && len(s.Exclude) == 0 }

// Validate checks the request's shape without looking at a backup.
func (s Selection) Validate() error {
	if len(s.Include) > 0 && len(s.Exclude) > 0 {
		return fmt.Errorf("--db-include and --db-exclude are mutually exclusive")
	}
	for _, v := range append(append([]string(nil), s.Include...), s.Exclude...) {
		if strings.TrimSpace(v) == "" {
			return fmt.Errorf("empty database name in --db-include / --db-exclude")
		}
	}
	return nil
}

// UnknownDatabaseError names values that match no database of the
// backup, with the list of valid ones.
type UnknownDatabaseError struct {
	Unknown   []string
	Available []Database
}

func (e *UnknownDatabaseError) Error() string {
	avail := FormatDatabases(e.Available)
	if len(e.Available) == 0 {
		avail = "none could be read"
	}
	return fmt.Sprintf("database(s) %s not found in the backup; databases in the backup: %s",
		quoteList(e.Unknown), avail)
}

// SystemDatabaseError is returned for --db-exclude of a database that
// is always restored.
type SystemDatabaseError struct {
	Database Database
}

func (e *SystemDatabaseError) Error() string {
	return fmt.Sprintf("database %q (oid %d) is a system database and is always restored; it cannot be excluded",
		e.Database.Name, e.Database.OID)
}

// AmbiguousDatabaseError: one name matched several OIDs (only possible
// when catalog visibility could not be settled). Use the OID instead.
type AmbiguousDatabaseError struct {
	Name string
	OIDs []uint32
}

func (e *AmbiguousDatabaseError) Error() string {
	return fmt.Sprintf("database name %q matches several OIDs %v in the backup's catalog; pass the OID instead", e.Name, e.OIDs)
}

// FormatDatabases renders "name (oid), ..." sorted by name.
func FormatDatabases(dbs []Database) string {
	if len(dbs) == 0 {
		return "none"
	}
	s := append([]Database(nil), dbs...)
	sort.Slice(s, func(i, j int) bool {
		if s[i].Name != s[j].Name {
			return s[i].Name < s[j].Name
		}
		return s[i].OID < s[j].OID
	})
	parts := make([]string, len(s))
	for i, d := range s {
		name := d.Name
		if name == "" {
			name = "?"
		}
		parts[i] = fmt.Sprintf("%s (%d)", name, d.OID)
	}
	return strings.Join(parts, ", ")
}

func quoteList(v []string) string {
	q := make([]string, len(v))
	for i, s := range v {
		q[i] = strconv.Quote(s)
	}
	return strings.Join(q, ", ")
}

// Plan is a resolved selection: which database OIDs keep their data.
type Plan struct {
	// Mode is "include" or "exclude".
	Mode string
	// Databases is every database known for the backup: catalog rows
	// plus OID-only entries for database directories with no catalog
	// row (Name "").
	Databases []Database
	// Excluded lists the databases whose data files are zeroed, sorted
	// by OID. In include mode this is computed from Databases; a
	// database directory found later that is in neither list is
	// handled by Excludes.
	Excluded []Database

	include map[uint32]bool   // include mode: kept user databases
	exclude map[uint32]bool   // exclude mode: excluded databases
	names   map[uint32]string // catalog name per OID, for IsSystem
}

// Resolve matches the selection against the backup's databases.
// catalog is what ParsePGDatabase returned; presentOIDs are the
// database OIDs that have a directory (default or tablespace) in the
// backup. A value matches a catalog name exactly first, then a numeric
// OID (catalog or present directory).
func Resolve(sel Selection, catalog []Database, presentOIDs []uint32) (*Plan, error) {
	if err := sel.Validate(); err != nil {
		return nil, err
	}
	if sel.Empty() {
		return nil, nil
	}
	byName := map[string][]uint32{}
	known := map[uint32]Database{}
	for _, d := range catalog {
		if !containsOID(byName[d.Name], d.OID) {
			byName[d.Name] = append(byName[d.Name], d.OID)
		}
		if _, ok := known[d.OID]; !ok {
			known[d.OID] = d
		}
	}
	for _, oid := range presentOIDs {
		if _, ok := known[oid]; !ok {
			known[oid] = Database{OID: oid}
		}
	}
	all := make([]Database, 0, len(known))
	for _, d := range known {
		all = append(all, d)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].OID < all[j].OID })

	values, mode := sel.Include, "include"
	if len(sel.Exclude) > 0 {
		values, mode = sel.Exclude, "exclude"
	}
	chosen := map[uint32]bool{}
	var unknown []string
	for _, raw := range values {
		v := strings.TrimSpace(raw)
		if oids := byName[v]; len(oids) > 0 {
			if len(oids) > 1 {
				return nil, &AmbiguousDatabaseError{Name: v, OIDs: oids}
			}
			chosen[oids[0]] = true
			continue
		}
		if n, err := strconv.ParseUint(v, 10, 32); err == nil {
			if _, ok := known[uint32(n)]; ok {
				chosen[uint32(n)] = true
				continue
			}
		}
		unknown = append(unknown, v)
	}
	if len(unknown) > 0 {
		return nil, &UnknownDatabaseError{Unknown: unknown, Available: all}
	}
	p := &Plan{Mode: mode, Databases: all, names: map[uint32]string{}}
	for _, d := range all {
		p.names[d.OID] = d.Name
	}
	if mode == "exclude" {
		p.exclude = chosen
		for oid := range chosen {
			if d := known[oid]; IsSystem(oid, d.Name) {
				return nil, &SystemDatabaseError{Database: d}
			}
		}
	} else {
		p.include = chosen
	}
	for _, d := range all {
		if p.Excludes(d.OID) {
			p.Excluded = append(p.Excluded, d)
		}
	}
	return p, nil
}

func containsOID(s []uint32, v uint32) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

// Excludes reports whether database oid's data files are to be zeroed.
// A nil Plan excludes nothing. System databases are never excluded.
func (p *Plan) Excludes(oid uint32) bool {
	if p == nil {
		return false
	}
	if p.exclude != nil {
		return p.exclude[oid]
	}
	if p.include[oid] {
		return false
	}
	return !IsSystem(oid, p.names[oid])
}

// ExcludedOIDs returns the OIDs of p.Excluded.
func (p *Plan) ExcludedOIDs() []uint32 {
	if p == nil {
		return nil
	}
	out := make([]uint32, len(p.Excluded))
	for i, d := range p.Excluded {
		out[i] = d.OID
	}
	return out
}

// ExcludedNames returns the catalog names of the excluded databases
// (those without a known name are omitted).
func (p *Plan) ExcludedNames() []string {
	if p == nil {
		return nil
	}
	var out []string
	for _, d := range p.Excluded {
		if d.Name != "" {
			out = append(out, d.Name)
		}
	}
	return out
}

// Restored returns the databases that keep their data.
func (p *Plan) Restored() []Database {
	if p == nil {
		return nil
	}
	var out []Database
	for _, d := range p.Databases {
		if !p.Excludes(d.OID) {
			out = append(out, d)
		}
	}
	return out
}

// DatabaseOID returns the OID of the database a data file belongs to:
// base/<oid>/... in the default tablespace, or <PG_version_catver>/<oid>/...
// relative to a non-default tablespace's root (tablespaceOID != 0).
// ok is false for any other file (global/, pg_xact/, ...).
func DatabaseOID(relPath string, tablespaceOID uint32) (uint32, bool) {
	p := strings.TrimPrefix(path.Clean(strings.ReplaceAll(relPath, "\\", "/")), "./")
	parts := strings.Split(p, "/")
	switch {
	case len(parts) >= 3 && parts[0] == "base":
		return parseOID(parts[1])
	case len(parts) >= 5 && parts[0] == "pg_tblspc" && strings.HasPrefix(parts[2], "PG_"):
		return parseOID(parts[3])
	case tablespaceOID != 0 && len(parts) >= 3 && strings.HasPrefix(parts[0], "PG_"):
		return parseOID(parts[1])
	}
	return 0, false
}

func parseOID(s string) (uint32, bool) {
	n, err := strconv.ParseUint(s, 10, 32)
	if err != nil || n == 0 {
		return 0, false
	}
	return uint32(n), true
}

// IsZeroedFile reports whether a file of an excluded database's
// directory is written as zeroes: everything except PG_VERSION, i.e.
// the relation files (16385, 16385.1, 16385_fsm, _vm, _init) AND the
// database's pg_filenode.map.
//
// Zeroing pg_filenode.map is what makes the excluded database fail
// safely: a connection attempt dies with FATAL "relation mapping file
// ... contains invalid data" before touching any catalog. With a
// valid map the backend gets as far as opening the (zeroed) catalog
// indexes and PANICs ("could not open critical system index"), which
// restarts the whole cluster. PG_VERSION stays real so the directory
// remains a well-formed database directory.
func IsZeroedFile(relPath string) bool {
	base := path.Base(strings.ReplaceAll(relPath, "\\", "/"))
	return base != "" && base != "." && base != "/" && base != "PG_VERSION"
}

// ZeroFile reports whether the file at relPath (tablespace-relative when
// tablespaceOID != 0) must be written as a zero-filled sparse file under
// plan p.
func (p *Plan) ZeroFile(relPath string, tablespaceOID uint32) bool {
	if p == nil {
		return false
	}
	oid, ok := DatabaseOID(relPath, tablespaceOID)
	return ok && p.Excludes(oid) && IsZeroedFile(relPath)
}
