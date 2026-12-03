package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/chsotelo/pytestcache/internal/cache"
	"github.com/chsotelo/pytestcache/internal/config"
	"github.com/chsotelo/pytestcache/internal/fingerprint"
	"github.com/chsotelo/pytestcache/internal/runlog"
	"github.com/chsotelo/pytestcache/internal/runner/pytest"
)

const errClearMissingFile = "--clear requires a file path or --all"

func runPytest(args []string, workDir string, stdout, stderr io.Writer) int {
	return executeLoggedRun(runInvocation{
		command: "pytest", label: programName, mode: runlog.ModeCache,
		args: args, workDir: workDir, stdout: stdout, stderr: stderr,
		execute: pytest.New().RunTests,
	})
}

func runExplain(args []string, workDir string, stdout, stderr io.Writer) int {
	jsonOut := false
	passArgs := make([]string, 0, len(args))
	afterDash := false
	for _, a := range args {
		if !afterDash {
			if a == "--help" || a == "-h" {
				fmt.Fprintln(stdout, "Usage: ptc explain [--json] [--changed <base>] [pytest args] [paths...]")
				return 0
			}
			if a == "--json" {
				jsonOut = true
				continue
			}
			if a == "--" {
				afterDash = true
			}
		}
		passArgs = append(passArgs, a)
	}
	report, err := pytest.New().ExplainDetailed(context.Background(), pytest.ExplainOptions{
		WorkDir: workDir,
		Args:    passArgs,
	})
	if err != nil {
		var changed pytest.ChangedError
		if errors.As(err, &changed) {
			fmt.Fprintln(stderr, changed.Error())
			return exitCodeUsage
		}
		fmt.Fprintf(stderr, "ptc explain: %v\n", err)
		return exitCodeFailure
	}
	if jsonOut {
		if report.Entries == nil {
			report.Entries = []pytest.ExplainEntry{}
		}
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(report); err != nil {
			fmt.Fprintf(stderr, "ptc explain: encode json: %v\n", err)
			return exitCodeFailure
		}
		return 0
	}
	entries := report.Entries
	if len(entries) == 0 {
		fmt.Fprintln(stdout, "ptc: no matching test files")
	} else {
		for _, e := range entries {
			switch {
			case e.Reason == "not affected":
				fmt.Fprintf(stdout, "%s: not affected\n", e.Path)
			case e.Via != "":
				status := "not cached"
				if e.Cached {
					status = "cached"
				}
				fmt.Fprintf(stdout, "%s: affected via %s (%s)\n", e.Path, e.Via, status)
			case e.Cached:
				fmt.Fprintf(stdout, "%s: cached\n", e.Path)
			default:
				fmt.Fprintf(stdout, "%s: not cached (%s)\n", e.Path, e.Reason)
			}
			if !e.Cached && e.Reason != "not affected" {
				for _, ev := range e.Evidence {
					fmt.Fprintf(stdout, "  %s\n", formatExplainEvidence(ev))
				}
			}
		}
	}
	if report.Invoker.Reason != "" {
		if report.Invoker.Equivalent {
			fmt.Fprintf(stdout, "invocations: pytest and python -m pytest share cache entries (%s)\n", report.Invoker.Reason)
		} else {
			fmt.Fprintf(stdout, "invocations: pytest and python -m pytest keep separate cache entries (%s)\n", report.Invoker.Reason)
		}
	}
	return 0
}

func formatExplainEvidence(ev cache.UncacheableEvidence) string {
	var b strings.Builder
	b.WriteString(ev.Reason)
	switch {
	case ev.Address != "" || ev.Loopback != nil || ev.Local != nil || ev.SelfBound != nil:
		if ev.Address != "" {
			b.WriteByte(' ')
			b.WriteString(ev.Address)
		}
		var flags []string
		if ev.Loopback != nil {
			if *ev.Loopback {
				flags = append(flags, "loopback")
			} else {
				flags = append(flags, "non-loopback")
				if ev.Local != nil && *ev.Local {
					flags = append(flags, "local")
				}
			}
		} else if ev.Local != nil && *ev.Local {
			flags = append(flags, "local")
		}
		if ev.SelfBound != nil {
			if *ev.SelfBound {
				flags = append(flags, "self-bound")
			} else {
				flags = append(flags, "not self-bound")
			}
		}
		if len(flags) > 0 {
			b.WriteString(" (")
			b.WriteString(strings.Join(flags, ", "))
			b.WriteByte(')')
		}
	case ev.Executable != "" || len(ev.Args) > 0:
		if ev.Executable != "" {
			b.WriteByte(' ')
			b.WriteString(quoteExplainArg(ev.Executable))
		}
		for _, a := range ev.Args {
			b.WriteByte(' ')
			b.WriteString(quoteExplainArg(a))
		}
		if ev.Detail != "" {
			b.WriteString(" (")
			b.WriteString(ev.Detail)
			b.WriteByte(')')
		}
	case ev.Detail != "":
		b.WriteByte(' ')
		b.WriteString(ev.Detail)
	}
	if ev.NodeID != "" {
		b.WriteString(" in ")
		b.WriteString(ev.NodeID)
	}
	return b.String()
}

func quoteExplainArg(s string) string {
	if s == "" || strings.ContainsAny(s, " \t\n\r\"'\\") {
		return strconv.Quote(s)
	}
	return s
}

func runVerify(args []string, workDir string, stdout, stderr io.Writer) int {
	for _, a := range args {
		if a == "--help" || a == "-h" {
			fmt.Fprintln(stdout, "Usage: ptc verify [pytest args] [paths...]")
			return 0
		}
	}
	return executeLoggedRun(runInvocation{
		command: "verify", label: programName + " verify", mode: runlog.ModeVerify,
		args: args, workDir: workDir, noCache: true, stdout: stdout, stderr: stderr,
		execute: func(ctx context.Context, opts pytest.RunOptions) (int, error) {
			_, code, err := pytest.New().Verify(ctx, opts)
			return code, err
		},
	})
}

func runQuarantine(args []string, workDir string, stdout, stderr io.Writer) int {
	clearTarget, clearAll, showHelp, errMsg := parseQuarantineArgs(args)
	if showHelp {
		fmt.Fprintln(stdout, "Usage: ptc quarantine [--clear <file>] [--clear --all]")
		return 0
	}
	if errMsg != "" {
		fmt.Fprintf(stderr, "ptc quarantine: %s\n", errMsg)
		return exitCodeUsage
	}
	r := pytest.New()
	if clearAll {
		cleared, err := r.ClearAllQuarantine(workDir)
		if err != nil {
			fmt.Fprintf(stderr, "ptc quarantine: %v\n", err)
			return exitCodeFailure
		}
		if !cleared {
			fmt.Fprintln(stdout, "ptc: no quarantined test files")
			return 0
		}
		fmt.Fprintln(stdout, "ptc: cleared all quarantined test files")
		return 0
	}
	if clearTarget != "" {
		cleared, ok, err := r.ClearQuarantine(workDir, clearTarget)
		if err != nil {
			fmt.Fprintf(stderr, "ptc quarantine: %v\n", err)
			return exitCodeFailure
		}
		if !ok {
			fmt.Fprintf(stderr, "ptc quarantine: %s is not quarantined\n", clearTarget)
			return exitCodeFailure
		}
		fmt.Fprintf(stdout, "ptc: cleared quarantine for %s\n", cleared)
		return 0
	}
	entries, err := r.ListQuarantine(workDir)
	if err != nil {
		fmt.Fprintf(stderr, "ptc quarantine: %v\n", err)
		return exitCodeFailure
	}
	if len(entries) == 0 {
		fmt.Fprintln(stdout, "ptc: no quarantined test files")
		return 0
	}
	for _, e := range entries {
		reason := e.Reason
		if reason == "" && len(e.FailedTests) > 0 {
			reason = strings.Join(e.FailedTests, ", ")
		}
		if reason != "" {
			fmt.Fprintf(stdout, "%s\t%s\t%s\n", e.TestFile, e.Date, reason)
		} else {
			fmt.Fprintf(stdout, "%s\t%s\n", e.TestFile, e.Date)
		}
	}
	return 0
}

func parseQuarantineArgs(args []string) (clearTarget string, clearAll, showHelp bool, errMsg string) {
	clearing := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--help" || arg == "-h" {
			return "", false, true, ""
		}
		if arg == "--clear" {
			clearing = true
			continue
		}
		if val, ok := strings.CutPrefix(arg, "--clear="); ok {
			if val == "" {
				return "", false, false, errClearMissingFile
			}
			clearTarget = val
			clearing = true
			continue
		}
		if arg == "--all" {
			if !clearing {
				return "", false, false, "--all requires --clear"
			}
			clearAll = true
			continue
		}
		if clearing && clearTarget == "" && !strings.HasPrefix(arg, "-") {
			clearTarget = arg
			continue
		}
		return "", false, false, fmt.Sprintf("unexpected argument %q", arg)
	}
	if clearing && clearTarget == "" && !clearAll {
		return "", false, false, errClearMissingFile
	}
	return clearTarget, clearAll, false, ""
}

func runGC(args []string, workDir string, stdout, stderr io.Writer) int {
	for _, a := range args {
		if a == "--help" || a == "-h" {
			fmt.Fprintln(stdout, "Usage: ptc gc")
			return 0
		}
		fmt.Fprintf(stderr, "ptc gc: unknown flag %q\n", a)
		return exitCodeUsage
	}
	store, err := openStoreForWorkDir(workDir)
	if err != nil {
		fmt.Fprintf(stderr, "ptc gc: %v\n", err)
		return exitCodeFailure
	}
	repoRoot := fingerprint.FindRepoRoot(resolveRealPath(workDir))
	cfg, _, err := config.Load(repoRoot, resolveRealPath(workDir))
	if err != nil {
		fmt.Fprintf(stderr, "ptc gc: %v\n", err)
		return exitCodeFailure
	}
	res, err := store.RunGC(cache.GCOptions{
		MaxBytes: cfg.MaxCacheBytes,
		MaxAge:   time.Duration(cfg.MaxAgeDays) * 24 * time.Hour,
		Blocking: true,
	})
	if err != nil {
		fmt.Fprintf(stderr, "ptc gc: %v\n", err)
		return exitCodeFailure
	}
	fmt.Fprintf(stdout, "ptc: gc removed %d files (%s), %d entries remaining (%s)\n",
		res.RemovedFiles, formatBytes(res.RemovedBytes), res.RemainingEntries, formatBytes(res.RemainingBytes))
	return 0
}
