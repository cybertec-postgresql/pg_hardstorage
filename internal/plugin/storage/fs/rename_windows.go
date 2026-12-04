//go:build windows

package fs

import (
	"errors"
	"os"
	"syscall"
	"time"
)

// errSharingViolation is ERROR_SHARING_VIOLATION, which package syscall
// does not name.
const errSharingViolation = syscall.Errno(32)

// renameReplace atomically replaces newpath with oldpath.
//
// Windows refuses to replace a file that another handle has open without
// FILE_SHARE_DELETE, which is how os.Open opens it. A concurrent reader
// of an overwritten key (the gc run checkpoint, for one) holds it only
// briefly, so wait it out for a bounded time.
func renameReplace(oldpath, newpath string) error {
	deadline := time.Now().Add(2 * time.Second)
	for delay := time.Millisecond; ; delay = min(2*delay, 50*time.Millisecond) {
		err := os.Rename(oldpath, newpath)
		if err == nil || time.Now().After(deadline) ||
			!(errors.Is(err, syscall.ERROR_ACCESS_DENIED) || errors.Is(err, errSharingViolation)) {
			return err
		}
		time.Sleep(delay)
	}
}
