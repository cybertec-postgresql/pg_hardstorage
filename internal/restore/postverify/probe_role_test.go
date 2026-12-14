package postverify

import (
	"context"
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestProbeRestoreRole(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake psql uses a Unix shell")
	}
	cases := []struct{ name, supplied, expected string }{
		{name: "explicit role", supplied: "backup owner", expected: "backup owner"},
	}
	if current, err := user.Current(); err == nil && current.Username != "postgres" {
		cases = append(cases, struct{ name, supplied, expected string }{
			name: "OS user fallback", expected: current.Username,
		})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PGHS_TEST_PROBE_ROLE", "user="+url.QueryEscape(tc.expected))
			dir := t.TempDir()
			psql := filepath.Join(dir, "psql")
			script := "#!/bin/sh\ncase \"$*\" in *\"$PGHS_TEST_PROBE_ROLE\"*) echo 1;; *) exit 1;; esac\n"
			if err := os.WriteFile(psql, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			dsn, _, err := probeRestoreRole(context.Background(), psql, dir, 5432, tc.supplied)
			if err != nil || !strings.Contains(dsn, "user="+url.QueryEscape(tc.expected)) {
				t.Fatalf("probe result: %q, %v", dsn, err)
			}
		})
	}
}
