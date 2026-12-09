//go:build !windows

package fs

import "os"

// renameReplace atomically replaces newpath with oldpath.
func renameReplace(oldpath, newpath string) error { return os.Rename(oldpath, newpath) }
