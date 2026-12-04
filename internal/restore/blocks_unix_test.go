//go:build !windows

package restore_test

import "syscall"

// allocatedBlocks reports the disk blocks a file occupies.
func allocatedBlocks(path string) (int64, bool) {
	var st syscall.Stat_t
	if err := syscall.Stat(path, &st); err != nil {
		return 0, false
	}
	return int64(st.Blocks), true
}
