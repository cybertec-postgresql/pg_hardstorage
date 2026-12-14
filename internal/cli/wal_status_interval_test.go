package cli_test

import (
	"strings"
	"testing"
)

func TestWalStreamRejectsNegativeStatusInterval(t *testing.T) {
	_, stderr, exit := runCLI(t, "wal", "stream", "db1", "--repo", "file:///unused", "--pg-connection", "host=/unused", "--status-interval=-1s", "-o", "json")
	if exit != 2 || !strings.Contains(stderr, "usage.bad_flag") || !strings.Contains(stderr, "--status-interval") {
		t.Fatalf("exit=%d, stderr=%s", exit, stderr)
	}
}
