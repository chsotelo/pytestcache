package pytest

import (
	"context"
	"fmt"
	"io"
	"sort"
	"time"

	"github.com/chsotelo/pytestcache/internal/fingerprint"
	"github.com/chsotelo/pytestcache/internal/runlog"
)

// VerifyReport summarizes a cache verification run against a fresh uncached execution.
type VerifyReport struct {
	CheckedFiles    int
	AgreeingEntries int
	StaleFiles      []string
	NewFailures     []string
}

// Verify runs the selected files for real, ignoring the cache, and compares each
// outcome with what the cache would have replayed. A cached pass that now fails
// is a mismatch: the entry is deleted, the file is quarantined, and the exit
// code is nonzero.
func (r *Runner) Verify(ctx context.Context, opts RunOptions) (VerifyReport, int, error) {
	workDir := resolveRealPath(opts.WorkDir)
	repoRoot := fingerprint.FindRepoRoot(workDir)
	pyCfg := LoadPytestConfig(workDir, repoRoot)
	parsed := ParseArgs(pyCfg.AddOpts, opts.Args)
	if parsed.ChangedMissing {
		return VerifyReport{}, 2, ChangedError{msg: "--changed requires a base (commit, branch or ref)"}
	}
	if parsed.BypassCache {
		return VerifyReport{}, 2, fmt.Errorf("verify does not support passthrough flags")
	}

	env, err := prepareRunEnv(workDir, opts.Stderr)
	if err != nil {
		return VerifyReport{}, 1, err
	}
	defer func() { _ = env.fileCache.Save() }()
	env.attachTrace(opts.Trace)

	discStart := time.Now()
	disc, err := DiscoverTargets(ctx, env, workDir, parsed, opts.Stdout, opts.Stderr)
	env.trace.AddPhase(runlog.PhaseDiscover, time.Since(discStart))
	if err != nil {
		return VerifyReport{}, maxInt(disc.ExitCode, 1), err
	}
	if disc.Collected0 {
		if opts.Stdout != nil {
			fmt.Fprintln(opts.Stdout, "ptc: no matching test files")
		}
		return VerifyReport{}, 0, nil
	}
	if parsed.Changed {
		var chErr error
		disc, _, chErr = applyChangedSelection(ctx, env, parsed, disc)
		if chErr != nil {
			return VerifyReport{}, 2, chErr
		}
	}
	if len(disc.Cacheable) == 0 && len(disc.Excluded) == 0 {
		if opts.Stdout != nil {
			fmt.Fprintln(opts.Stdout, "ptc: no matching test files")
		}
		return VerifyReport{}, 0, nil
	}

	states, err := buildTargetStates(env, parsed, disc.Cacheable)
	if err != nil {
		return VerifyReport{}, 1, err
	}
	for _, st := range states {
		relRepo := relSlashPath(env.proj.RepoRoot, st.absPath)
		if _, quarantined := env.quarantine.lookupEntry(relRepo); quarantined {
			st.quarantined = true
			continue
		}
		if env.lookupCachedEntry(st) && st.hit != nil && st.hit.Passed {
			// Treat the fresh run like a revalidation: a failure with the same
			// fullKey quarantines the file and must not be stored as a new pass.
			st.revalidating = true
		}
	}

	toRun := append([]string(nil), disc.Cacheable...)
	toRun = append(toRun, disc.Excluded...)
	env.traceFileCounts(traceCounts{discovered: len(toRun), run: len(toRun), misses: states})

	runStart := time.Now()
	res, err := r.runMissed(ctx, env, parsed, nil, states, disc.Excluded, disc.UncollectedWarnings, opts.Stdout, opts.Stderr)
	env.trace.AddPhase(runlog.PhaseRun, time.Since(runStart))
	env.trace.SetPytestExit(res.exitCode)
	if err != nil {
		return VerifyReport{}, maxInt(res.exitCode, 1), err
	}

	rep := compareVerifyStates(env, states, opts.Stderr)
	// Quarantine queued by the fresh run lands in the same index write as
	// whatever else this command changed.
	env.finishLookupIndex()
	printVerifyReport(opts.Stdout, rep)
	if len(rep.StaleFiles) > 0 || len(rep.NewFailures) > 0 || res.exitCode != 0 {
		if res.exitCode != 0 {
			return rep, res.exitCode, nil
		}
		return rep, 1, nil
	}
	return rep, 0, nil
}

// compareVerifyStates matches each file's fresh outcome against the entry lookup
// recorded before the run. runMissed already quarantined a cached pass that failed
// with the same fullKey; this only classifies what happened.
func compareVerifyStates(env *runEnv, states []*targetState, stderr io.Writer) VerifyReport {
	var rep VerifyReport
	for _, st := range states {
		rep.CheckedFiles++
		relRepo := relSlashPath(env.proj.RepoRoot, st.absPath)
		_, nowQuarantined := env.quarantine.lookupEntry(relRepo)
		switch {
		case st.hit != nil && st.hit.Passed && nowQuarantined && !st.quarantined:
			rep.StaleFiles = append(rep.StaleFiles, st.relPath)
		case st.hit != nil && st.hit.Passed && !nowQuarantined:
			meta := env.store.LoadTestMeta(relRepo)
			if meta != nil && !meta.Passed {
				rep.StaleFiles = append(rep.StaleFiles, st.relPath)
				if err := quarantineStaleTest(quarantineRequest{env: env, st: st, stderr: stderr}); err != nil && stderr != nil {
					fmt.Fprintf(stderr, "ptc: warning: failed to record quarantine for %s: %v\n", st.relPath, err)
				}
			} else {
				rep.AgreeingEntries++
			}
		case st.hit == nil:
			meta := env.store.LoadTestMeta(relRepo)
			if meta != nil && !meta.Passed {
				rep.NewFailures = append(rep.NewFailures, st.relPath)
			}
		}
	}
	sort.Strings(rep.StaleFiles)
	sort.Strings(rep.NewFailures)
	return rep
}

func printVerifyReport(w io.Writer, rep VerifyReport) {
	if w == nil {
		return
	}
	fmt.Fprintf(w, "ptc verify: %d checked, %d cached agreeing, %d stale, %d new failures\n",
		rep.CheckedFiles, rep.AgreeingEntries, len(rep.StaleFiles), len(rep.NewFailures))
	for _, f := range rep.StaleFiles {
		fmt.Fprintf(w, "  stale (quarantined): %s\n", f)
	}
	for _, f := range rep.NewFailures {
		fmt.Fprintf(w, "  failed (no cache entry): %s\n", f)
	}
}
