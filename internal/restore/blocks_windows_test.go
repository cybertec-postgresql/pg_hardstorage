//go:build windows

package restore_test

// allocatedBlocks is not available from the standard library on Windows;
// the callers still check the file's size and content.
func allocatedBlocks(string) (int64, bool) { return 0, false }
