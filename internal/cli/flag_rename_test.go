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
