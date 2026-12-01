package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/chsotelo/pytestcache/internal/cache"
	"github.com/chsotelo/pytestcache/internal/fingerprint"
	"github.com/chsotelo/pytestcache/internal/runlog"
	"github.com/chsotelo/pytestcache/internal/runner/pytest"
)

const (
	// stopDeadline bounds how long ptc lingers after SIGINT/SIGTERM. The runner needs about one
	// second to stop the pytest process group; a pytest that ignores SIGTERM must not hang ptc.
	stopDeadline        = 2 * time.Second
	exitCodeInterrupted = 130
)

type runOutcome struct {
	code int
	err  error
}

// runInvocation is one `ptc pytest` or `ptc verify` call: what to run and how to log it.
type runInvocation struct {
	command        string
	label          string
	mode           runlog.Mode
	args           []string
	workDir        string
	noCache        bool
	stdout, stderr io.Writer
	execute        func(ctx context.Context, opts pytest.RunOptions) (int, error)
}

// executeLoggedRun runs the invocation and appends exactly one line to the run log.
// The exit code is always the test run's. A logging failure is printed and dropped.
func executeLoggedRun(inv runInvocation) int {
	started := time.Now()
	trace := openRunTrace(inv, started)
	ctx, stop := notifyStopSignals()
	defer stop()

	out := runGuarded(ctx, inv, trace)
	code := reportRunOutcome(inv.stderr, inv.label, out)
	finishRunLog(runFinish{
		inv: inv, trace: trace, started: started, code: code, err: out.err, interrupted: ctx.Err() != nil,
	})
	return code
}

// notifyStopSignals returns a context cancelled by SIGINT or SIGTERM, so a stopped ptc takes
// the pytest process group down with it instead of leaving it orphaned.
func notifyStopSignals() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

// awaitRunOrStop waits for run to return. Once ctx is cancelled it waits stopDeadline more and
// then gives up, so a pytest that ignores SIGTERM, or a ptc blocked on a lock, still exits.
func awaitRunOrStop(ctx context.Context, run func() runOutcome) runOutcome {
	done := make(chan runOutcome, 1)
	go func() { done <- run() }()
	select {
	case out := <-done:
		return out
	case <-ctx.Done():
	}
	deadline := time.NewTimer(stopDeadline)
	defer deadline.Stop()
	select {
	case out := <-done:
		return out
	case <-deadline.C:
		return runOutcome{code: exitCodeInterrupted, err: errors.New("interrupted")}
	}
}

// runGuarded runs the invocation and turns a panic into an outcome instead of a crash.
func runGuarded(ctx context.Context, inv runInvocation, trace *runlog.Trace) runOutcome {
	return awaitRunOrStop(ctx, func() (out runOutcome) {
		defer func() {
			if r := recover(); r != nil {
				out = runOutcome{code: exitCodeFailure, err: fmt.Errorf("internal error: %v", r)}
			}
		}()
		code, err := inv.execute(ctx, pytest.RunOptions{
			WorkDir: inv.workDir,
			Args:    inv.args,
			NoCache: inv.noCache,
			Stdout:  inv.stdout,
			Stderr:  inv.stderr,
			Trace:   trace,
		})
		return runOutcome{code: code, err: err}
	})
}

func reportRunOutcome(stderr io.Writer, label string, out runOutcome) int {
	if out.err != nil {
		var changed pytest.ChangedError
		if errors.As(out.err, &changed) {
			fmt.Fprintln(stderr, changed.Error())
			if out.code == 0 {
				return exitCodeUsage
			}
			return out.code
		}
		fmt.Fprintf(stderr, "%s: %v\n", label, out.err)
		if out.code == 0 {
			return exitCodeFailure
		}
	}
	return out.code
}

func openRunTrace(inv runInvocation, started time.Time) *runlog.Trace {
	trace := runlog.NewTrace(runlog.Record{
		Time:       started.UTC().Format(time.RFC3339),
		PTCVersion: version,
		Command:    inv.command,
		Mode:       inv.mode,
		InvokedBy:  runlog.ReadInvoker(),
		Cwd:        inv.workDir,
		Argv:       append([]string{programName, inv.command}, inv.args...),
	})
	repoRoot := fingerprint.FindRepoRoot(resolveRealPath(inv.workDir))
	trace.SetRepo(repoRoot, cache.ComputeRepoID(cache.ResolveRepoIdentity(repoRoot)))
	return trace
}

func resolveRealPath(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return real
	}
	return abs
}
