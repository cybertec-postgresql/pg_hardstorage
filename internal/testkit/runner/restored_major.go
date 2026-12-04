package runner

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// restoredMajor returns the major version recorded in datadir/PG_VERSION,
// or fallback when that file is missing or not a number.
func restoredMajor(datadir, fallback string) string {
	b, err := os.ReadFile(filepath.Join(datadir, "PG_VERSION"))
	if err != nil {
		return fallback
	}
	v := strings.TrimSpace(string(b))
	if _, err := strconv.Atoi(v); err != nil {
		return fallback
	}
	return v
}
