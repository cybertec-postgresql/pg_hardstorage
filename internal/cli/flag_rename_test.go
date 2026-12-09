package cli

import (
	"strings"
	"testing"
	"time"
)

// Renamed flags keep their old spelling as a deprecated alias: it sets
// the same value as the new name, and --help shows only the new name.
func TestRenamedFlags_OldSpellingStillWorks(t *testing.T) {
	for _, tc := range []struct {
		cmd           []string
		oldArg, value string // value "" = boolean flag
		newName       string
	}{
		{[]string{"partial", "restore"}, "--backup", "b1", "backup-id"},
		{[]string{"partial", "inspect"}, "--backup", "b1", "backup-id"},
		{[]string{"partial", "dump"}, "--backup", "b1", "backup-id"},
		{[]string{"standby", "create"}, "--backup", "b1", "backup-id"},
		{[]string{"backup", "graph"}, "--include-tombstoned", "", "include-deleted"},
		{[]string{"integrity", "run"}, "--percent", "7", "sample-percent"},
		{[]string{"integrity", "run"}, "--count", "9", "sample-count"},
		{[]string{"verify"}, "--sample", "3", "sample-count"},
		{[]string{"repair", "scrub"}, "--limit", "11", "sample-count"},
		{[]string{"dsa", "locate"}, "--window-from", "2024-01-01", "since"},
		{[]string{"dsa", "locate"}, "--window-to", "2024-02-01", "until"},
		{[]string{"restore"}, "--verify-restore", "off", "start-check"},
		{[]string{"timetravel", "cleanup"}, "--remove-targets", "", "remove-target"},
		{[]string{"compat", "translate"}, "--out-file", "/tmp/x.yaml", "out"},
		{[]string{"deployment", "add"}, "--skip-probe", "", "skip-preflight"},
		{[]string{"deployment", "edit"}, "--skip-probe", "", "skip-preflight"},
		{[]string{"recovery", "readiness"}, "--rpo-seconds", "900", "rpo"},
		{[]string{"recovery", "readiness"}, "--rto-seconds", "3600", "rto"},
		{[]string{"recovery", "drill"}, "--rto-seconds", "90", "rto"},
	} {
		name := strings.Join(tc.cmd, " ") + " " + tc.oldArg
		t.Run(name, func(t *testing.T) {
			c, _, err := NewRoot().Find(tc.cmd)
			if err != nil {
				t.Fatal(err)
			}
			args := []string{tc.oldArg}
			want := "true"
			if tc.value != "" {
				args, want = append(args, tc.value), tc.value
			}
			if err := c.ParseFlags(args); err != nil {
				t.Fatalf("old spelling rejected: %v", err)
			}
			f := c.Flags().Lookup(tc.newName)
			if f == nil {
				t.Fatalf("--%s is not registered", tc.newName)
			}
			if want := map[string]string{"900": "15m0s", "3600": "1h0m0s", "90": "1m30s"}[want]; want != "" && f.Value.Type() == "duration" {
				if f.Value.String() != want {
					t.Fatalf("--%s = %q after %s %s, want %q", tc.newName, f.Value.String(), tc.oldArg, tc.value, want)
				}
				return
			}
			if f.Value.String() != want {
				t.Fatalf("--%s = %q after %s %s, want %q", tc.newName, f.Value.String(), tc.oldArg, tc.value, want)
			}
			if usage := c.Flags().FlagUsages(); strings.Contains(usage, tc.oldArg+" ") {
				t.Errorf("--help still lists %s:\n%s", tc.oldArg, usage)
			}
		})
	}
}

func TestInactivityTimeoutOff(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want time.Duration
	}{
		{nil, 0},
		{[]string{"--inactivity-timeout", "90s"}, 90 * time.Second},
		{[]string{"--inactivity-timeout", "off"}, -1},
		{[]string{"--no-inactivity-timeout"}, -1},                                        // deprecated spelling
		{[]string{"--no-inactivity-timeout", "--inactivity-timeout", "1m"}, time.Minute}, // explicit duration wins
	} {
		c, _, err := NewRoot().Find([]string{"wal", "stream"})
		if err != nil {
			t.Fatal(err)
		}
		if err := c.ParseFlags(tc.args); err != nil {
			t.Fatalf("%v: %v", tc.args, err)
		}
		var opts walStreamOptions
		opts.inactivityTimeout, _ = durationFlag(t, c.Flags().Lookup("inactivity-timeout").Value.String())
		opts.noInactivityTimeout = c.Flags().Lookup("no-inactivity-timeout").Value.String() == "true"
		if got := resolveInactivityTimeout(opts); got != tc.want {
			t.Errorf("%v: timeout %v, want %v", tc.args, got, tc.want)
		}
	}
	c, _, _ := NewRoot().Find([]string{"wal", "stream"})
	if err := c.ParseFlags([]string{"--inactivity-timeout", "-5m"}); err == nil {
		t.Error("a negative --inactivity-timeout was accepted")
	}
}

// durationFlag reads an offDurationValue's String() back.
func durationFlag(t *testing.T, s string) (time.Duration, error) {
	t.Helper()
	if s == "off" {
		return -1, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		t.Fatal(err)
	}
	return d, nil
}

// Profiling and trace-to-stderr flags work but stay out of --help.
func TestDeveloperFlagsHiddenButAccepted(t *testing.T) {
	root := NewRoot()
	help := root.PersistentFlags().FlagUsages()
	for _, name := range []string{"cpu-profile", "mem-profile", "profile-port", "otel-stdout"} {
		if strings.Contains(help, "--"+name) {
			t.Errorf("--%s is listed in --help", name)
		}
	}
	c, _, _ := root.Find([]string{"version"})
	if err := c.ParseFlags([]string{"--cpu-profile", "/tmp/x", "--profile-port", "0", "--otel-stdout"}); err != nil {
		t.Fatalf("hidden flags rejected: %v", err)
	}
}

func TestParseSinceUntil_Date(t *testing.T) {
	got, err := parseSinceUntil("2024-01-01")
	if err != nil {
		t.Fatal(err)
	}
	if want := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

// The report commands' --format is a deprecated spelling of -o, and
// backup graph's --layout picks the text renderer: impliedOutput maps
// a given flag value to the renderer, and only when the flag was set.
func TestImpliedOutput(t *testing.T) {
	for _, tc := range []struct {
		cmd  []string
		args []string
		want string
	}{
		{[]string{"compliance", "report"}, nil, ""},
		{[]string{"compliance", "report"}, []string{"--format", "markdown"}, "markdown"},
		{[]string{"compliance", "report"}, []string{"--format", "json"}, ""},
		{[]string{"recovery", "readiness"}, []string{"--format", "markdown"}, "markdown"},
		{[]string{"backup", "graph"}, []string{"--layout", "dot"}, "text"},
		{[]string{"backup", "graph"}, []string{"--format", "markdown"}, "markdown"},
		{[]string{"audit", "verify-bundle"}, []string{"--format", "text"}, "text"},
		{[]string{"audit", "verify-bundle"}, []string{"--format", "json"}, "json"},
	} {
		c, _, err := NewRoot().Find(tc.cmd)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.ParseFlags(tc.args); err != nil {
			t.Fatalf("%v %v: %v", tc.cmd, tc.args, err)
		}
		if got := impliedOutput(c.Flags()); got != tc.want {
			t.Errorf("%v %v: implied output %q, want %q", tc.cmd, tc.args, got, tc.want)
		}
		if f := c.Flags().Lookup("format"); f != nil && !f.Hidden {
			t.Errorf("%v: --format is still shown in --help", tc.cmd)
		}
	}
}

// The --apply commands accept --dry-run (their default) but refuse it
// together with --apply.
func TestApplyCommandsAcceptDryRun(t *testing.T) {
	for _, cmd := range [][]string{
		{"repo", "gc"}, {"repo", "compact"}, {"rotate"}, {"wal", "prune"},
		{"kms", "rotate"}, {"repair", "chunks"}, {"timetable", "emit"},
	} {
		c, _, err := NewRoot().Find(cmd)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.ParseFlags([]string{"--dry-run"}); err != nil {
			t.Fatalf("%v --dry-run rejected: %v", cmd, err)
		}
		if err := c.ValidateFlagGroups(); err != nil {
			t.Errorf("%v --dry-run alone: %v", cmd, err)
		}
		c, _, _ = NewRoot().Find(cmd)
		if err := c.ParseFlags([]string{"--dry-run", "--apply"}); err != nil {
			t.Fatal(err)
		}
		if err := c.ValidateFlagGroups(); err == nil {
			t.Errorf("%v accepted --dry-run --apply", cmd)
		}
	}
}
