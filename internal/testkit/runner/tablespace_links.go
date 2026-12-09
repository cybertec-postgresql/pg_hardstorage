package runner

import (
	"os"
	"path/filepath"
)

// tablespaceLinkTargets returns the absolute targets of the symlinks in
// datadir/pg_tblspc that point outside the datadir.
func tablespaceLinkTargets(datadir string) []string {
	dir := filepath.Join(datadir, "pg_tblspc")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		dest, err := os.Readlink(filepath.Join(dir, e.Name()))
		if err != nil || !filepath.IsAbs(dest) {
			continue
		}
		if rel, err := filepath.Rel(datadir, dest); err == nil && filepath.IsLocal(rel) {
			continue
		}
		out = append(out, dest)
	}
	return out
}
