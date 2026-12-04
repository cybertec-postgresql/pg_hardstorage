// Package cli wires the cobra command tree for the pg_hardstorage binary.
//
// All output flows through internal/output. Subcommand bodies that aren't
// implemented yet return a typed *output.Error with a "notimpl.<name>"
// code, so JSON / NDJSON consumers see structured failure (with stable
// exit code 1) and the text renderer prints the same with a hint.
package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/cybertec-postgresql/pg_hardstorage/internal/fips"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/output"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/version"
)

// Execute parses os.Args, runs the matched command, renders any error
// through the dispatcher attached during PersistentPreRunE, and returns
// the process exit code per the v1 contract.
//
// main() should be `os.Exit(cli.Execute())`.
func Execute() int { return Run(NewRoot()) }

// parseRootFlagsEarly fills the root's persistent flags from args before
// any subcommand has resolved. Everything else in args belongs to a
// subcommand the root does not know, so unknown flags are skipped rather
// than fatal: a strict parse stopped at the first one, and every root
// flag after it was silently ignored — `repo gc --repo X --cpu-profile P`
// profiled nothing, while `--cpu-profile P repo gc --repo X` worked.
func parseRootFlagsEarly(root *cobra.Command, args []string) {
	prev := root.FParseErrWhitelist.UnknownFlags
	root.FParseErrWhitelist.UnknownFlags = true
	defer func() { root.FParseErrWhitelist.UnknownFlags = prev }()
	_ = root.ParseFlags(args)
}

// Run executes the given root command. Tests construct a root, set its
// args / writers, and call Run to observe the same behavior production
// gets from Execute().
func Run(root *cobra.Command) int {
	// Profiling — flags are persistent on the root, so we
	// can read them before any subcommand resolves.
	// startProfiling is a no-op when no flag is set.  We
	// parse args here without executing so the persistent
	// flags are populated even when ExecuteC bails early
	// (e.g. unknown subcommand).
	parseRootFlagsEarly(root, os.Args[1:])
	profH, profErr := startProfiling(root)
	if profErr != nil {
		fmt.Fprintln(root.ErrOrStderr(), "error:", profErr)
		return int(output.ExitCodeFor(profErr))
	}
	defer stopProfiling(profH)

	// Ctrl-C / SIGTERM cancel the command context instead of killing
	// the process outright, so RunE returns and deferred cleanup runs
	// (e.g. `demo` removing its throwaway PostgreSQL container — a
	// default-disposition SIGINT used to leak it forever). A second
	// signal falls back to the default disposition (hard kill), so a
	// wedged command can still be terminated.
	//
	// The signal context is DERIVED from any context the caller already
	// set on the root, rather than replacing it. In production nothing
	// sets one, so this is context.Background() and behaviour is
	// unchanged — but a caller that does set one now has it honoured.
	//
	// That difference matters to tests. `wal stream` blocks until its
	// segment commits, and a test that wrapped it in a deadline found
	// the deadline silently discarded here: cli.Run returned only when
	// the stream ended on its own. When a segment never landed, the run
	// never returned, consumed its whole package budget, and go test
	// killed the package — reporting one arbitrary test and hiding the
	// several hundred it took with it. Discarding a caller's context is
	// the kind of thing that looks harmless until something needs to
	// interrupt the command.
	base := root.Context()
	if base == nil {
		base = context.Background()
	}
	ctx, stop := signal.NotifyContext(base, os.Interrupt, syscall.SIGTERM)
	defer stop()
	root.SetContext(ctx)

	cmd, err := root.ExecuteC()
	// Close the dispatcher on the way out (after any error Result below
	// is rendered): sink delivery is asynchronous, and without a drain
	// the process exits with the last events — typically the failure
	// alert — still queued. Close is bounded, so a stuck sink cannot
	// hold the exit hostage.
	if cmd != nil && cmd.Context() != nil {
		if d, ok := cmd.Context().Value(dispatcherKey{}).(*output.Dispatcher); ok && d != nil {
			defer func() { _ = d.Close() }()
		}
	}
	if err == nil {
		return int(output.ExitOK)
	}
	// Cobra's "unknown command" error is a usage error (exit 2), not
	// the generic exit 1 — scripts distinguish "I called it wrong"
	// from "it ran and failed".
	if strings.HasPrefix(err.Error(), "unknown command ") {
		err = output.NewError("usage.unknown_command", err.Error()).Wrap(output.ErrUsage)
	}
	// Cobra's flag-group checks (MarkFlagsMutuallyExclusive, e.g.
	// --apply with --dry-run) are usage errors too, not "internal".
	if _, structured := output.AsOutputError(err); !structured && strings.HasPrefix(err.Error(), "if any flags in the group ") {
		err = output.NewError("usage.flag", err.Error()).Wrap(output.ErrUsage)
	}
	// Rewrite cobra's bare "accepts N arg(s), received M"
	// into a message that names the expected positionals
	// and shows a working example.  The original error's
	// exit code is preserved by wrapping output.ErrUsage.
	err = enrichArgsError(cmd, err)
	// Translate cobra's required-flag failure (from MarkFlagRequired)
	// into the structured usage.missing_flag error + ExitMisuse, so the
	// declarative path matches the older hand-written "X is required"
	// checks (same code, same exit).
	err = enrichRequiredFlagError(cmd, err)
	// A missing --pg-connection/--repo on a command whose positional
	// names an UNKNOWN deployment is really a typo'd deployment name —
	// say so instead of demanding flags the operator never uses.
	err = enrichUnknownDeploymentError(cmd, err)
	// Audit #3 — `--on-error-llm` auto-launch.  If the
	// global flag (or env var) is set AND the failure carries a
	// structured error code AND a loaded skill declares
	// `auto_on_error: [<code>]`, drop into the matching skill
	// before exiting.  The original failure's exit code is
	// preserved — auto-launch is a side car, not a substitute
	// for surfacing the error.
	if cmd != nil && shouldAutoLaunchLLM(cmd, err) {
		// Best-effort.  A failure here doesn't change the exit
		// code; we still return what the original command would.
		_ = launchAutoLLM(cmd, err)
	}
	// Best-effort: render the error through the active dispatcher if
	// PersistentPreRunE got far enough to install one.
	if cmd != nil {
		if d, ok := cmd.Context().Value(dispatcherKey{}).(*output.Dispatcher); ok && d != nil {
			_ = d.Result(output.NewResult(cmd.CommandPath()).WithError(output.ToError(err)))
			return int(output.ExitCodeFor(err))
		}
	}
	// Pre-dispatcher failure. Flag and argument parsing fail BEFORE the
	// persistent pre-run installs the dispatcher, so every usage error —
	// an unknown flag, a missing argument, the commonest failures there
	// are — used to land here as a plain text line even under `-o json`.
	// docs/reference/error-codes.md promises that every error a command
	// can surface is a structured error; scripts parsing the envelope
	// got nothing to parse. Honour the requested format here too.
	if format := requestedOutputFormat(cmd, root); format != "" && format != "text" {
		if r, rerr := resolveRenderer(format, root.OutOrStdout(), true, ""); rerr == nil {
			path := root.CommandPath()
			if cmd != nil {
				path = cmd.CommandPath()
			}
			d := output.NewDispatcher(r, root.OutOrStdout(), root.ErrOrStderr())
			_ = d.Result(output.NewResult(path).WithError(output.ToError(err)))
			return int(output.ExitCodeFor(err))
		}
	}
	// Text mode: a plain stderr line.  When the error is a structured
	// *output.Error we print only its Message — the
	// operator doesn't want to read "usage.bad_args:" in
	// front of every typo'd command line.  JSON / NDJSON
	// consumers still get the structured code via the
	// dispatcher path above.
	if structured, ok := output.AsOutputError(err); ok && structured.Message != "" {
		fmt.Fprintln(root.ErrOrStderr(), "error:", structured.Message)
	} else {
		fmt.Fprintln(root.ErrOrStderr(), "error:", err)
	}
	return int(output.ExitCodeFor(err))
}

// NewRoot returns the top-level cobra command. Exposed mainly for tests
// that want to invoke commands without going through Execute().
func NewRoot() *cobra.Command {
	root := &cobra.Command{
		Use:   "pg_hardstorage",
		Short: "PostgreSQL backup, done right.",
		Long: `pg_hardstorage is an enterprise-grade PostgreSQL backup tool.

Resilience, compliance, simplicity, and scale-spanning (10 GB to 100+ TB)
are the design north stars. WAL streaming over the replication protocol is
the central data plane. Apache 2.0.

Every command is a real implementation (no scaffolding stubs).
The advanced surfaces — gRPC, OIDC + RBAC, advise+execute LLM mode,
sandbox-PG runtime — extend per docs/SPEC.md.`,
		// `--version` is CLI muscle memory; make it print the same
		// one-liner as the `version` subcommand's text renderer.
		Version: fmt.Sprintf("%s%s (%s, built %s)",
			version.Version, fipsVersionSuffix(), version.Commit, version.Date),
		// We render errors ourselves through the dispatcher.
		SilenceErrors: true,
		// Don't auto-print usage on every RunE error (only on argument errors).
		SilenceUsage: true,
		// Two-stage gate: refuse euid 0 first (the agent must run
		// as a non-root system user; see refuse_root.go for the
		// allow-list and rationale), then build the dispatcher.
		// Order matters — running the dispatcher as root would
		// open the keyring + state dirs with root-owned files that
		// a later legitimate run as `pgbackup` couldn't read.
		PersistentPreRunE: chainPreRunE(refuseRoot, captureConfigFlag, warnDeprecatedFlags, installDispatcher, resolveDeploymentDefaultsPreRun),
	}

	// Flag-parse failures (unknown flag, bad flag value) are usage
	// errors. cobra's default FlagErrorFunc returns a bare error that
	// ExitCodeFor can't classify, so it leaked out as the generic
	// exit 1 — while a missing positional arg (handled by our own
	// Args validators) correctly exits 2. exitcode.go's contract
	// explicitly lists "unknown flag" as an ErrUsage case; wrap flag
	// errors so they map to ExitMisuse uniformly. Inherited by every
	// subcommand that doesn't set its own FlagErrorFunc.
	root.SetFlagErrorFunc(func(_ *cobra.Command, ferr error) error {
		return output.NewError("usage.flag", ferr.Error()).Wrap(output.ErrUsage)
	})

	root.PersistentFlags().StringP("config", "c", "", "path to config file (default: XDG/FHS lookup)")
	root.PersistentFlags().StringP("output", "o", "", "output format: text|json|ndjson|yaml|template|csv|markdown|html|tap|junit|pdf (default: text on TTY, json off-TTY)")
	root.PersistentFlags().String("template", "", "Go text/template applied when --output template (or implied if --template is set without --output)")
	root.PersistentFlags().BoolP("quiet", "q", false, "print only warnings, errors and the result: progress and informational events are not shown (sinks and the audit log still get them)")
	root.PersistentFlags().Bool("no-color", false, "disable ANSI color in text output")
	root.PersistentFlags().String("otel-endpoint", "",
		"OpenTelemetry OTLP/HTTP endpoint (e.g. http://otel-collector:4318); empty disables tracing")
	root.PersistentFlags().Bool("otel-stdout", false,
		"also export OpenTelemetry traces to stderr (useful for dev)")
	root.PersistentFlags().Bool("on-error-llm", false,
		"on a structured-error failure, drop into the matching LLM helper skill (auto_on_error trigger). Also enabled by PG_HARDSTORAGE_ON_ERROR_LLM=1.")
	root.PersistentFlags().Bool("airgapped", false,
		"refuse outbound endpoints (LLM providers, sinks, OTLP collectors) outside loopback / RFC1918 / explicit airgap.allowlist. Also enabled by PG_HARDSTORAGE_AIRGAPPED=1 or `airgapped: strict` in the config file.")

	// Profiling — wired here as persistent flags so the
	// long-running commands (wal stream, backup runner) can
	// be profiled without a separate build.  Off by default;
	// no overhead when unset.  See profile.go for the
	// start/stop hooks the Run wrapper invokes.
	root.PersistentFlags().String("cpu-profile", "",
		"write a pprof CPU profile to this path for the duration of the command (`go tool pprof <path>` to analyse). Off when empty.")
	root.PersistentFlags().String("mem-profile", "",
		"write a pprof heap profile to this path at command exit. Off when empty.")
	root.PersistentFlags().Int("profile-port", 0,
		"if non-zero, expose net/http/pprof on 127.0.0.1:<port> for live profiling of long-running commands (e.g. `go tool pprof http://127.0.0.1:6060/debug/pprof/profile?seconds=30`). Off when zero.")

	// Developer and support tools: they work on every command but are
	// left out of --help, where they would add four lines of noise to
	// each of 200+ commands. Documented in docs/operations/monitoring.md.
	for _, name := range []string{"cpu-profile", "mem-profile", "profile-port", "otel-stdout"} {
		_ = root.PersistentFlags().MarkHidden(name)
	}

	// Match the `version` subcommand's text one-liner exactly.
	root.SetVersionTemplate("pg_hardstorage {{.Version}}\n")

	root.AddCommand(
		newKeyringCmd(),
		newVersionCmd(),
		newInitCmd(),
		newRealBackupCmd(),
		newRealRestoreCmd(),
		newRealStatusCmd(),
		newRealListCmd(),
		newRealShowCmd(),
		newManifestCmd(),
		newLogsCmd(),
		newRealDoctorCmd(),
		newVerifyCmd(),
		newDemoCmd(),
		newLintCmd(),
		newExplainCmd(),
		newChangelogCmd(),
		newGlossaryCmd(),
		newDeploymentCmd(),
		newScheduleCmd(),
		newTimetableCmd(),
		newPatroniCmd(),
		newNotifyCmd(),
		newRotateCmd(),
		newRealRepoCmd(),
		newRepairCmd(),
		newGameDayCmd(),
		newRunbookCmd(),
		newWalCmd(),
		newLogicalCmd(),
		newTimeTravelCmd(),
		newStandbyCmd(),
		newPartialCmd(),
		newHoldCmd(),
		newClassifyCmd(),
		newResidencyCmd(),
		newSloCmd(),
		newCostCmd(),
		newCapacityCmd(),
		newKmsCmd(),
		newAnomalyCmd(),
		newAuditCmd(),
		newApprovalCmd(),
		newComplianceCmd(),
		newForecastCmd(),
		newRecoveryCmd(),
		newJitCmd(),
		newThresholdCmd(),
		newIntegrityCmd(),
		newInsiderCmd(),
		newDsaCmd(),
		newFleetCmd(),
		newServerCmd(),
		newAgentCmd(),
		newLlmCmd(),
		newDbCmd(),
		newRedactCmd(),
		newCompatCmd(),
		newPluginCmd(),
		newCompletionCmd(root),
		newDumpCmdTreeCmd(),
	)
	hardenGroupCommands(root)
	return root
}

// versionBody is the typed payload for `pg_hardstorage version`.
// It implements text.TextWriter so the text renderer prints the same
// one-liner the binary did before, while JSON consumers get fields.
type versionBody struct {
	Version string `json:"version"`
	Commit  string `json:"commit"`
	Date    string `json:"date"`
	Variant string `json:"variant"` // "default" | "fips"
	FIPS    bool   `json:"fips"`
}

// WriteText satisfies the text.TextWriter contract. We don't import the
// text-renderer package here to avoid a cycle; the interface is a
// duck-typed io.Writer-taker.
func (v versionBody) WriteText(w io.Writer) error {
	suffix := ""
	if v.FIPS {
		suffix = " [FIPS]"
	}
	_, err := fmt.Fprintf(w, "pg_hardstorage %s%s (%s, built %s)", v.Version, suffix, v.Commit, v.Date)
	return err
}

// hardenGroupCommands walks the command tree and gives every pure group
// command (has subcommands, no Run of its own) a RunE that FAILS on an
// unknown subcommand instead of printing help and exiting 0.
//
// Without this, `pg_hardstorage wal audi` (a typo of the "cron-friendly"
// `wal audit`), `repo bogus`, `kms nonsense`, ... all printed the group
// help to stdout and exited 0 — a cron/CI script with a typo'd
// subcommand stays green forever while the real job never runs. Bare
// group invocations (`pg_hardstorage wal`) still print help with exit 0,
// which is the conventional discovery path.
func hardenGroupCommands(cmd *cobra.Command) {
	if cmd.HasSubCommands() && cmd.Run == nil && cmd.RunE == nil {
		// Mark the synthetic handler so introspection (cmdtree, the
		// LLM command validator) still treats this as a pure group —
		// its RunE exists only to reject typos, not to accept args.
		if cmd.Annotations == nil {
			cmd.Annotations = map[string]string{}
		}
		cmd.Annotations[groupGuardAnnotation] = "1"
		cmd.RunE = func(c *cobra.Command, args []string) error {
			if len(args) == 0 {
				return c.Help()
			}
			msg := fmt.Sprintf("unknown subcommand %q for %q", args[0], c.CommandPath())
			if sugg := c.SuggestionsFor(args[0]); len(sugg) > 0 {
				msg += fmt.Sprintf(" — did you mean %q?", sugg[0])
			}
			return output.NewError("usage.unknown_subcommand", msg).Wrap(output.ErrUsage)
		}
	}
	for _, sub := range cmd.Commands() {
		hardenGroupCommands(sub)
	}
}

// groupGuardAnnotation marks a command whose RunE was synthesised by
// hardenGroupCommands purely to reject unknown subcommands. Introspection
// (cmdtree / the LLM command validator) treats such commands as
// NON-runnable groups.
const groupGuardAnnotation = "pg_hardstorage.group_guard"

// fipsVersionSuffix mirrors versionBody.WriteText's " [FIPS]" marker for
// the root --version flag.
func fipsVersionSuffix() string {
	if fips.Enabled() {
		return " [FIPS]"
	}
	return ""
}

func newVersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print version information",
		RunE: func(cmd *cobra.Command, _ []string) error {
			d := DispatcherFrom(cmd)
			return d.Result(output.NewResult(cmd.CommandPath()).WithBody(versionBody{
				Version: version.Version,
				Commit:  version.Commit,
				Date:    version.Date,
				Variant: fips.Variant(),
				FIPS:    fips.Enabled(),
			}))
		},
	}
}

// stub returns a cobra command whose body emits a structured *output.Error
// with code "notimpl.<command>" so consumers can detect the scaffold state
// uniformly. Exit code: ExitError (1). Persistent flags (e.g. --output)
// remain parsed so users can request JSON form even from a stub.
func stub(use, short, long string) *cobra.Command {
	c := &cobra.Command{
		Use:          use,
		Short:        short,
		Long:         long,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return output.NewError(
				"notimpl."+cmd.Name(),
				fmt.Sprintf("`%s` is not yet implemented; this is a scaffold tracking the design plan", cmd.CommandPath()),
			).WithSuggestion(&output.Suggestion{
				Human:  "see the design specification for what this command will do",
				DocURL: "docs/SPEC.md",
			})
		},
	}
	// Accept any positional args so stubs don't choke on planned args.
	c.Args = cobra.ArbitraryArgs
	// Allow unknown flags to pass through silently (the planned flags
	// don't exist yet); cobra otherwise rejects them.
	c.FParseErrWhitelist.UnknownFlags = true
	return c
}

// newLogsCmd is implemented in logs.go.

// newVerifyCmd is implemented in verify.go.

func newGameDayCmd() *cobra.Command {
	return newRealGameDayCmd()
}

// newRunbookCmd is implemented in runbook.go.

func newLogicalCmd() *cobra.Command {
	return newRealLogicalCmd()
}

func newTimeTravelCmd() *cobra.Command {
	return newRealTimeTravelCmd()
}

func newStandbyCmd() *cobra.Command {
	return newRealStandbyCmd()
}

func newPartialCmd() *cobra.Command {
	return newRealPartialCmd()
}

// newHoldCmd is implemented in hold.go.

// newClassifyCmd is implemented in classify.go.

// newSloCmd is implemented in slo.go.

func newCostCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "cost <report>",
		Short: "Per-deployment / per-tenant repository cost",
	}
	c.AddCommand(newRealCostCmd())
	return c
}

func newCapacityCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "capacity <report|preflight>",
		Short: "Projected repository size, WAL volume, and pre-flight free-space checks",
	}
	c.AddCommand(newRealCapacityCmd())
	c.AddCommand(newCapacityPreflightCmd())
	return c
}

// newKmsCmd is implemented in kms.go.

// newAuditCmd is implemented in audit.go.

func newFleetCmd() *cobra.Command {
	return newRealFleetCmd()
}

func newServerCmd() *cobra.Command {
	return newRealServerCmd()
}

func newLlmCmd() *cobra.Command {
	return newRealLlmCmd()
}

func newCompletionCmd(root *cobra.Command) *cobra.Command {
	return &cobra.Command{
		Use:                   "completion <bash|zsh|fish|powershell>",
		Short:                 "Generate shell completion scripts",
		ValidArgs:             []string{"bash", "zsh", "fish", "powershell"},
		Args:                  cobra.MatchAll(cobra.ExactArgs(1), cobra.OnlyValidArgs),
		DisableFlagsInUseLine: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			out := cmd.OutOrStdout()
			switch args[0] {
			case "bash":
				return root.GenBashCompletionV2(out, true)
			case "zsh":
				return root.GenZshCompletion(out)
			case "fish":
				return root.GenFishCompletion(out, true)
			case "powershell":
				return root.GenPowerShellCompletionWithDesc(out)
			default:
				return output.NewError("usage.unknown_shell", fmt.Sprintf("unknown shell %q", args[0])).Wrap(output.ErrUsage)
			}
		},
	}
}

func newLintCmd() *cobra.Command      { return newLintCmdImpl() }
func newDemoCmd() *cobra.Command      { return newDemoCmdImpl() }
func newExplainCmd() *cobra.Command   { return newExplainCmdImpl() }
func newChangelogCmd() *cobra.Command { return newChangelogCmdImpl() }
func newGlossaryCmd() *cobra.Command  { return newGlossaryCmdImpl() }

// requestedOutputFormat works out the output format the operator asked
// for when the command failed before its flags were fully parsed. In
// order: the --output flag if parsing reached it; otherwise a lenient
// scan of the raw arguments for -o/--output; otherwise the
// PG_HARDSTORAGE_OUTPUT environment variable. "" means none requested.
func requestedOutputFormat(cmd, root *cobra.Command) string {
	for _, c := range []*cobra.Command{cmd, root} {
		if c == nil {
			continue
		}
		if f := c.Flags().Lookup("output"); f != nil && f.Changed {
			return f.Value.String()
		}
	}
	args := os.Args[1:]
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--":
			i = len(args)
		case (a == "-o" || a == "--output") && i+1 < len(args):
			return args[i+1]
		case strings.HasPrefix(a, "--output="):
			return strings.TrimPrefix(a, "--output=")
		case strings.HasPrefix(a, "-o") && len(a) > 2 && !strings.HasPrefix(a, "--"):
			return strings.TrimPrefix(strings.TrimPrefix(a, "-o"), "=")
		}
	}
	return strings.TrimSpace(os.Getenv("PG_HARDSTORAGE_OUTPUT"))
}
