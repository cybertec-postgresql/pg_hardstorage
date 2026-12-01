package cli_test

import (
	"strings"
	"testing"

	"github.com/cybertec-postgresql/pg_hardstorage/internal/output"
)

// --db-include / --db-exclude shape errors are usage errors (exit 2),
// raised before any repository access.
func TestRestore_DBSelection_FlagRefusals(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"both", []string{"--db-include", "app", "--db-exclude", "scratch"}, "mutually exclusive"},
		{"blank", []string{"--db-include", ""}, "empty database name"},
		{"preview", []string{"--db-include", "app", "--preview"}, "--preview"},
		{"control-plane", []string{"--db-exclude", "scratch", "--control-plane", "http://127.0.0.1:1"}, "control-plane"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{"restore", "db1", "db1.full.20260101T000000Z", "--repo", "file:///nonexistent", "--target", t.TempDir() + "/r", "-o", "json"}, tc.args...)
			stdout, stderr, exit := runCLI(t, args...)
			if exit != int(output.ExitMisuse) {
				t.Fatalf("exit = %d, want %d\nstdout=%s\nstderr=%s", exit, output.ExitMisuse, stdout, stderr)
			}
			if !strings.Contains(stdout+stderr, "usage.bad_db_selection") || !strings.Contains(stdout+stderr, tc.want) {
				t.Errorf("output lacks %q / usage.bad_db_selection:\n%s%s", tc.want, stdout, stderr)
			}
		})
	}
}
