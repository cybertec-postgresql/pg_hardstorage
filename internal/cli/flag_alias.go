package cli

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// deprecatedFlagAlias registers oldName as a deprecated alias of the
// already-registered newName: both names set the same value, oldName is
// hidden from --help, and using it prints a deprecation notice on
// stderr ("Flag --old has been deprecated, use --new instead"). Renamed
// flags keep their old spelling working this way, so existing scripts,
// cron lines and operator configs do not break on upgrade.
func deprecatedFlagAlias(fs *pflag.FlagSet, newName, oldName string) {
	f := fs.Lookup(newName)
	if f == nil {
		panic(fmt.Sprintf("deprecatedFlagAlias: --%s is not registered", newName))
	}
	fs.AddFlag(&pflag.Flag{
		Name:        oldName,
		Usage:       f.Usage,
		Value:       f.Value,
		DefValue:    f.DefValue,
		NoOptDefVal: f.NoOptDefVal, // keeps a bare boolean --old working
	})
	markFlagDeprecated(fs, oldName, "use --"+newName+" instead")
}

// hiddenFlagAlias registers alias as a second, hidden spelling of the
// already-registered name (same value, no deprecation notice). It is for
// spellings that are natural on one command because a sibling command
// uses them, not for renamed flags (see deprecatedFlagAlias).
func hiddenFlagAlias(fs *pflag.FlagSet, name, alias string) {
	f := fs.Lookup(name)
	if f == nil {
		panic(fmt.Sprintf("hiddenFlagAlias: --%s is not registered", name))
	}
	fs.AddFlag(&pflag.Flag{
		Name:        alias,
		Usage:       f.Usage,
		Value:       f.Value,
		DefValue:    f.DefValue,
		NoOptDefVal: f.NoOptDefVal,
		Hidden:      true,
	})
}

// annotDeprecated carries a deprecated flag's notice; see
// markFlagDeprecated and warnDeprecatedFlags.
const annotDeprecated = "pg_hardstorage/deprecated"

// markFlagDeprecated hides --name from --help and makes using it print
// "Flag --name has been deprecated, <msg>" on stderr.
//
// pflag's own MarkDeprecated is not used: cobra prints its notice with
// cmd.Print, i.e. on the command's stdout once SetOut was called (the
// compat shims and the tests do), where it corrupts JSON output.
// warnDeprecatedFlags always writes to stderr.
func markFlagDeprecated(fs *pflag.FlagSet, name, msg string) {
	f := fs.Lookup(name)
	if f == nil {
		panic(fmt.Sprintf("markFlagDeprecated: --%s is not registered", name))
	}
	f.Hidden = true
	if err := fs.SetAnnotation(name, annotDeprecated, []string{msg}); err != nil {
		panic(fmt.Sprintf("markFlagDeprecated: %v", err))
	}
}

// warnDeprecatedFlags is a PersistentPreRunE step: for every deprecated
// flag the operator used it prints the notice on stderr. It never fails.
func warnDeprecatedFlags(cmd *cobra.Command, _ []string) error {
	cmd.Flags().Visit(func(f *pflag.Flag) {
		if msg := f.Annotations[annotDeprecated]; len(msg) > 0 {
			fmt.Fprintf(cmd.ErrOrStderr(), "Flag --%s has been deprecated, %s\n", f.Name, msg[0])
		}
	})
	return nil
}

// annotImpliesOutput marks a flag whose value can pick the renderer
// (the global -o/--output). Its values are "flagvalue=renderer" pairs;
// see impliedOutput.
const annotImpliesOutput = "pg_hardstorage/implies-output"

// setImpliedOutput records that, when fs's --name is given with one of
// the listed values ("value=renderer" pairs) and -o/--output is not,
// the command renders with that renderer. An explicit -o always wins.
func setImpliedOutput(fs *pflag.FlagSet, name string, pairs ...string) {
	if err := fs.SetAnnotation(name, annotImpliesOutput, pairs); err != nil {
		panic(fmt.Sprintf("setImpliedOutput: %v", err))
	}
}

// deprecatedReportFormatFlag registers the old per-command
// --format json|markdown of the report commands as a hidden,
// deprecated flag. -o/--output is the one way to pick an output
// format now: -o markdown gives the full Markdown report, -o text the
// compact summary, -o json the JSON body. The old flag keeps working:
// --format markdown alone means -o markdown, and with an explicit -o
// text it still switches the text view to the Markdown report.
// --format json was the default and changes nothing.
func deprecatedReportFormatFlag(fs *pflag.FlagSet, p *string) {
	fs.StringVar(p, "format", "json",
		"deprecated: use -o markdown for the Markdown report, -o text for the summary, -o json for JSON")
	markFlagDeprecated(fs, "format", "use -o/--output instead (-o markdown for the Markdown report)")
	setImpliedOutput(fs, "format", "markdown=markdown")
}

// impliedOutput returns the renderer a command-local flag implies (see
// setImpliedOutput), or "" when none does.
func impliedOutput(fs *pflag.FlagSet) string {
	var out string
	fs.VisitAll(func(f *pflag.Flag) {
		if !f.Changed || out != "" {
			return
		}
		for _, kv := range f.Annotations[annotImpliesOutput] {
			k, v, _ := strings.Cut(kv, "=")
			if strings.EqualFold(k, strings.TrimSpace(f.Value.String())) {
				out = v
				return
			}
		}
	})
	return out
}

// secondsTargetValue is a duration flag (30m, 1h, 7d, 2w; 0 = none)
// stored as whole seconds: the RPO / RTO targets of `slo set`,
// `recovery readiness` and `recovery drill`. Storing seconds lets it
// share its target with the integer --*-seconds flag it replaced.
type secondsTargetValue struct{ p *int64 }

func (v secondsTargetValue) String() string {
	if v.p == nil || *v.p == 0 {
		return "0"
	}
	return (time.Duration(*v.p) * time.Second).String()
}

func (v secondsTargetValue) Set(s string) error {
	d, err := ParseDurationDays(s)
	if err != nil {
		return fmt.Errorf("%w (a duration such as 30m, 1h or 7d; 0 = no target)", err)
	}
	if d < 0 {
		return fmt.Errorf("negative duration %q", s)
	}
	*v.p = int64(d / time.Second)
	return nil
}

func (v secondsTargetValue) Type() string { return "duration" }

// legacySecondsValue is the old integer-seconds spelling of a
// secondsTargetValue flag.
type legacySecondsValue struct{ p *int64 }

func (v legacySecondsValue) String() string { return strconv.FormatInt(*v.p, 10) }

func (v legacySecondsValue) Set(s string) error {
	n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil {
		return err
	}
	if n < 0 {
		return fmt.Errorf("negative value; must be >= 0")
	}
	*v.p = n
	return nil
}

func (v legacySecondsValue) Type() string { return "int" }

// secondsTargetFlag registers --name as a duration target stored in p
// (whole seconds) and --name-seconds, the old integer spelling, as a
// hidden deprecated alias writing the same value. It matches the
// duration form `slo set --rpo/--rto` takes.
func secondsTargetFlag(fs *pflag.FlagSet, p *int64, name, usage string) {
	fs.Var(secondsTargetValue{p}, name, usage)
	old := name + "-seconds"
	fs.Var(legacySecondsValue{p}, old, usage)
	markFlagDeprecated(fs, old, "use --"+name+" with a duration (e.g. --"+name+" 15m) instead")
}

// targetFlagChanged reports whether --name or its old --name-seconds
// spelling was given.
func targetFlagChanged(fs *pflag.FlagSet, name string) bool {
	return fs.Changed(name) || fs.Changed(name+"-seconds")
}

// explicitDryRunFlag adds --dry-run to a command whose destructive step
// needs --apply (a preview is its default). --dry-run changes nothing
// on such a command -- it only states the default -- but it lets
// scripts use the same spelling as on the --dry-run + --yes commands.
// Giving it together with --apply is a usage error.
//
// The CLI's confirmation styles, which this does not merge:
//
//   - --apply: the command previews by default and acts only with
//     --apply (repo gc, repo compact, rotate, wal prune, kms rotate,
//     repair chunks --orphans, timetable emit).
//   - --yes: the command acts by default but refuses without --yes;
//     --dry-run previews (approval/hold purge-expired, wal gap-purge,
//     kms shred, backup delete, hold remove, repo wipe, ...).
//
// The flag is hidden: in --help, --dry-run keeps meaning "this command
// acts by default", so `repo gc --help` does not suggest that a bare
// `repo gc` deletes anything.
func explicitDryRunFlag(c *cobra.Command) {
	c.Flags().Bool("dry-run", false,
		"preview only; this is already the default without --apply (accepted so scripts can say it explicitly)")
	_ = c.Flags().MarkHidden("dry-run")
	c.MarkFlagsMutuallyExclusive("apply", "dry-run")
}
