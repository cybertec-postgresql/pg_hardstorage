// duration_days.go — duration flags that accept the day and week units
// their own help text advertises.
package cli

import (
	"fmt"
	"strings"
	"time"

	"github.com/spf13/pflag"

	"github.com/cybertec-postgresql/pg_hardstorage/internal/durationx"
)

// ParseDurationDays parses a Go duration extended with `d` (days) and
// `w` (weeks).
//
// The implementation moved to internal/durationx so the YAML loader and
// internal/schedule can share it — issue #54: the docs advertise
// `keep_for: 30d` but the agent parsed that field with the stdlib and
// rejected every config it had told operators to write. This alias
// stays so the ~20 DurationDaysVar flag registrations keep reading
// naturally at their call sites.
func ParseDurationDays(s string) (time.Duration, error) {
	return durationx.Parse(s)
}

// daysDurationValue adapts ParseDurationDays to pflag so `--help` still
// renders the flag as a duration.
type daysDurationValue struct{ target *time.Duration }

func (v daysDurationValue) String() string {
	if v.target == nil {
		return "0s"
	}
	return v.target.String()
}
func (v daysDurationValue) Set(s string) error {
	d, err := ParseDurationDays(s)
	if err != nil {
		return err
	}
	*v.target = d
	return nil
}
func (daysDurationValue) Type() string { return "duration" }

// DurationDaysVar registers a duration flag that accepts d/w units.
// Drop-in for pflag's DurationVar.
func DurationDaysVar(f *pflag.FlagSet, target *time.Duration, name string, value time.Duration, usage string) {
	*target = value
	f.Var(daysDurationValue{target: target}, name, usage)
}

// offDurationValue is a duration flag that also takes "off" (or
// "none" / "disabled"), stored as a negative duration — the tri-state
// convention of streaming.Reader: > 0 exact, 0 default, < 0 disabled.
type offDurationValue struct{ target *time.Duration }

func (v offDurationValue) String() string {
	if v.target == nil {
		return "0s"
	}
	if *v.target < 0 {
		return "off"
	}
	return v.target.String()
}
func (v offDurationValue) Set(s string) error {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "off", "none", "disabled":
		*v.target = -1
		return nil
	}
	d, err := ParseDurationDays(s)
	if err != nil {
		return fmt.Errorf("%w (or \"off\")", err)
	}
	if d < 0 {
		return fmt.Errorf("negative duration %q: use \"off\" to disable", s)
	}
	*v.target = d
	return nil
}
func (offDurationValue) Type() string { return "duration|off" }

// OffDurationVar registers a duration flag that also accepts "off",
// which sets *target to -1.
func OffDurationVar(f *pflag.FlagSet, target *time.Duration, name string, value time.Duration, usage string) {
	*target = value
	f.Var(offDurationValue{target: target}, name, usage)
}
