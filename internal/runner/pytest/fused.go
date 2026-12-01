package pytest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/chsotelo/pytestcache/internal/cache"
	"github.com/chsotelo/pytestcache/internal/lock"
	"github.com/chsotelo/pytestcache/internal/runlog"
)

type fusedWalkMsg struct {
	OK    bool     `json:"ok"`
	Error string   `json:"error"`
	Paths []string `json:"paths"`
}

type fusedReplyMsg struct {
	Action            string   `json:"action"`
	Code              int      `json:"code,omitempty"`
	Files             []string `json:"files,omitempty"`
	CachedReportsFile string   `json:"cachedReportsFile,omitempty"`
}

// gatedWriter buffers writes until Release(dst) is called, or drops them on Discard().
type gatedWriter struct {
	mu       sync.Mutex
	buf      bytes.Buffer
	released bool
	discard  bool
	dst      io.Writer
	mirror   *bytes.Buffer
}

func newGatedWriter(mirror *bytes.Buffer) *gatedWriter {
	return &gatedWriter{mirror: mirror}
}

func (g *gatedWriter) Write(p []byte) (int, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.mirror != nil {
		_, _ = g.mirror.Write(p)
	}
	if g.discard {
		return len(p), nil
	}
	if !g.released {
		return g.buf.Write(p)
	}
	if g.dst == nil {
		return len(p), nil
	}
	return g.dst.Write(p)
}

func (g *gatedWriter) Release(dst io.Writer) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.discard || g.released {
		return
	}
	g.released = true
	g.dst = dst
	if g.buf.Len() > 0 && dst != nil {
		_, _ = dst.Write(g.buf.Bytes())
	}
	g.buf.Reset()
}

func (g *gatedWriter) Discard() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.discard = true
	g.buf.Reset()
}

func canUseFusedDiscoverAndRun(env *runEnv, parsed ParsedArgs) bool {
	if env == nil || parsed.Changed || (!env.inCanary && os.Getenv("PTC_FUSED_DISABLE") == "1") {
		return false
	}
	return parallelCollectBlocked(env) == ""
}

// discoveryNeedsFullCollect checks whether discovery has a usable cache hit or
// incremental partial-collect candidate list, returning (disc, true, nil) when
// handled without full discovery. When needFull is true, caller should run
// full discovery (fused or two-step).
func tryFastOrIncrementalDiscovery(ctx context.Context, env *runEnv, workDir string, parsed ParsedArgs, candidates []candidateFile, discKey string, stdout, stderr io.Writer) (disc DiscoveryResult, handled bool, err error) {
	if rec := env.store.LoadDiscovery(discKey); usableDiscovery(rec, true) {
		res, reuseErr := reuseDiscovery(env, rec, candidates, discKey, true, true)
		if reuseErr == nil {
			return res, true, nil
		}
		if reuseErr != errDiscoveryStale {
			return res, true, reuseErr
		}
	}
	if rec := env.store.LoadDiscovery(discKey); rec != nil && len(rec.Candidates) > 0 {
		if _, stale, ok := splitChangedCandidates(env, rec, candidates); ok && len(stale) < len(candidates) {
			guard, lockErr := lock.Acquire(filepath.Join(env.store.LocksDir(), "discover-"+discKey+".lock"), nil)
			if lockErr != nil {
				return DiscoveryResult{ExitCode: 1}, true, fmt.Errorf("acquire discovery lock: %w", lockErr)
			}
			defer guard.Release()
			res, colErr := collectChangedCandidates(ctx, env, workDir, parsed, candidates, rec, discKey, stdout, stderr)
			return res, true, colErr
		}
	}
	return DiscoveryResult{}, false, nil
}

// tryFusedDiscoverAndRun runs discovery walk + zygote execution in a single Python
// process so pytest, plugins, and root conftests are imported only once.
// If the walk or fork safety check cannot proceed, used=false is returned so the
// caller falls back cleanly to the two-step path.
func (r *Runner) tryFusedDiscoverAndRun(ctx context.Context, env *runEnv, workDir string, parsed ParsedArgs, candidates []candidateFile, discKey string, opts RunOptions, runStart time.Time) (exitCode int, used bool, err error) {
	discStart := time.Now()
	discGuard, err := lock.Acquire(filepath.Join(env.store.LocksDir(), "discover-"+discKey+".lock"), nil)
	if err != nil {
		return 1, true, fmt.Errorf("acquire discovery lock: %w", err)
	}
	discLocked := true
	releaseDiscLock := func() {
		if discLocked {
			_ = discGuard.Release()
			discLocked = false
		}
	}
	defer releaseDiscLock()

	// Re-check discovery cache under lock in case another process populated it.
	if rec := env.store.LoadDiscovery(discKey); usableDiscovery(rec, true) {
		res, reuseErr := reuseDiscovery(env, rec, candidates, discKey, true, true)
		if reuseErr == nil {
			releaseDiscLock()
			env.trace.AddPhase(runlog.PhaseDiscover, time.Since(discStart))
			code, runErr := r.finishAfterDiscovery(ctx, env, parsed, res, opts, runStart)
			return code, true, runErr
		}
		if reuseErr != errDiscoveryStale {
			return maxInt(res.ExitCode, 1), true, reuseErr
		}
	}

	if err := materializePlugin(env.store.RuntimeDir()); err != nil {
		return 1, true, err
	}
	semGuard, err := lock.AcquireSlot(env.store.LocksDir(), "pytest-"+env.store.CheckoutID, env.cfg.MaxConcurrentRuns, func() {
		if opts.Stderr != nil {
			fmt.Fprintf(opts.Stderr, "ptc: queued (another pytest run is active for this repo)\n")
		}
	})
	if err != nil {
		return 1, true, fmt.Errorf("acquire pytest semaphore: %w", err)
	}
	semLocked := true
	releaseSem := func() {
		if semLocked {
			_ = semGuard.Release()
			semLocked = false
		}
	}
	defer releaseSem()

	runDir, recDir, err := createRunTempDirs(env.store.RuntimeDir())
	if err != nil {
		return 1, true, err
	}
	defer os.RemoveAll(runDir)

	toPyR, toPyW, err := os.Pipe()
	if err != nil {
		return 0, false, nil
	}
	fromPyR, fromPyW, err := os.Pipe()
	if err != nil {
		_ = toPyR.Close()
		_ = toPyW.Close()
		return 0, false, nil
	}

	args := append(pytestEntryPrefix(env), "-o", "addopts=", "-p", "ptc_plugin")
	args = append(args, parsed.ZygoteFlags...)
	args = append(args, parsed.Positionals...)
	if !env.inCanary {
		noteCollectInvocation(nil)
	}

	var captured bytes.Buffer
	gateOut := newGatedWriter(&captured)
	gateErr := newGatedWriter(&captured)

	cmd := exec.Command(env.proj.Python.PythonBin, args...)
	cmd.Dir = workDir
	cmd.Stdout = gateOut
	cmd.Stderr = gateErr
	cmd.Stdin = os.Stdin
	cmd.ExtraFiles = []*os.File{toPyR, fromPyW}

	childEnv := buildCleanChildEnv()
	if env.inCanary {
		childEnv = buildCanaryChildEnv()
	}
	pyPath := prependPythonPath(env.store.RuntimeDir(), cleanPythonPath())
	pyPath = prependPythonPath(filepath.Join(env.store.RuntimeDir(), "subproc_boot"), pyPath)
	childEnv = setEnvVar(childEnv, "PYTHONPATH", pyPath)
	childEnv = append(childEnv,
		"PTC_MODE=fused",
		"PTC_FUSED_IN_FD=3",
		"PTC_FUSED_OUT_FD=4",
		"PTC_DISCOVER_PATHS_OUT="+filepath.Join(runDir, "walk_paths.json"),
		"PTC_RECORD_DIR="+recDir,
		"PTC_REPO_ROOT="+env.proj.RepoRoot,
		"PTC_PROJECT_ROOT="+env.proj.ProjectRoot,
		"PTC_RUNTIME_DIR="+env.store.RuntimeDir(),
		"PTC_JOBS="+strconv.Itoa(maxInt(parsed.Workers, 1)),
	)
	if parsed.JUnitXML != "" {
		childEnv = append(childEnv, "PTC_JUNIT_XML=1")
	}
	if runtime.GOOS == "darwin" {
		childEnv = setEnvVar(childEnv, "OBJC_DISABLE_INITIALIZE_FORK_SAFETY", "YES")
	}
	cmd.Env = childEnv

	waitFn, startErr := startInProcessGroup(ctx, cmd)
	_ = toPyR.Close()
	_ = fromPyW.Close()
	if startErr != nil {
		_ = toPyW.Close()
		_ = fromPyR.Close()
		return 1, true, fmt.Errorf("start fused pytest: %w", startErr)
	}

	walkRaw, readErr := io.ReadAll(fromPyR)
	_ = fromPyR.Close()

	var walkMsg fusedWalkMsg
	if readErr != nil || len(bytes.TrimSpace(walkRaw)) == 0 || json.Unmarshal(walkRaw, &walkMsg) != nil || !walkMsg.OK {
		_ = toPyW.Close()
		_ = waitFn()
		gateOut.Discard()
		gateErr.Discard()
		releaseSem()
		releaseDiscLock()
		reason := walkMsg.Error
		if reason == "" {
			if readErr != nil {
				reason = readErr.Error()
			} else {
				reason = "fused walk aborted"
			}
		}
		noteDiscoveryFallback(env, opts.Stderr, reason)
		return 0, false, nil
	}
	env.trace.AddPhase(runlog.PhaseDiscover, time.Since(discStart))

	disc := partitionDiscovered(env, walkMsg.Paths, false)
	if len(disc.Cacheable) == 0 && len(disc.Excluded) == 0 {
		_ = writeFusedReplyAndClose(toPyW, fusedReplyMsg{Action: "exit", Code: 0})
		_ = waitFn()
		gateOut.Discard()
		gateErr.Discard()
		if os.Getenv("PTC_DISCOVERY_VERIFY") == "1" {
			if code, verr := verifyFusedAgainstSerial(ctx, env, workDir, parsed, nil, 5, opts.Stdout, opts.Stderr); verr != nil {
				return code, true, verr
			}
		}
		saveCollected(env, discKey, candidates, nil, 5)
		return 5, true, nil
	}

	hashStart := time.Now()
	states, err := buildTargetStates(env, parsed, disc.Cacheable)
	env.trace.AddPhase(runlog.PhaseHashing, time.Since(hashStart))
	if err != nil {
		_ = writeFusedReplyAndClose(toPyW, fusedReplyMsg{Action: "exit", Code: 1})
		_ = waitFn()
		gateOut.Discard()
		gateErr.Discard()
		return 1, true, err
	}

	lookupStart := time.Now()
	noRevalidate := opts.NoRevalidate || parsed.NoRevalidate
	randFn := opts.RandFloat64
	if randFn == nil && !noRevalidate {
		randFn = newRevalidateSampler()
	}
	hits, misses := partitionHits(env, states, partitionOptions{
		noCache:      opts.NoCache,
		noRevalidate: noRevalidate,
		randFn:       randFn,
	})
	env.trace.AddPhase(runlog.PhaseLookup, time.Since(lookupStart))

	var guards []*lock.Guard
	defer releaseAll(guards)
	if !opts.NoCache && len(misses) > 0 {
		guards, misses, hits, err = lockAndRecheck(env, hits, misses, opts.Stderr)
		if err != nil {
			_ = writeFusedReplyAndClose(toPyW, fusedReplyMsg{Action: "exit", Code: 1})
			_ = waitFn()
			gateOut.Discard()
			gateErr.Discard()
			return 1, true, err
		}
	}

	orderedMisses := sortMissesSlowestFirst(env, misses)
	orderedPaths := make([]string, 0, len(orderedMisses)+len(disc.Excluded))
	for _, st := range orderedMisses {
		orderedPaths = append(orderedPaths, st.absPath)
	}
	orderedPaths = append(orderedPaths, disc.Excluded...)

	toRunCount := len(orderedMisses) + len(disc.Excluded)
	reportOnly := toRunCount == 0 && parsed.JUnitXML != "" && len(hits) > 0
	actualRunCount := toRunCount
	if reportOnly {
		actualRunCount = 0
	}
	env.trace.SetFiles(runlog.FileCounts{
		Discovered: len(hits) + actualRunCount,
		Cached:     len(hits),
		Run:        actualRunCount,
	})

	cachedReportsFile, err := writeCachedReportsFile(runDir, hits, nil)
	if err != nil {
		_ = writeFusedReplyAndClose(toPyW, fusedReplyMsg{Action: "exit", Code: 1})
		_ = waitFn()
		gateOut.Discard()
		gateErr.Discard()
		return 1, true, err
	}

	sessionWarnKey := computeSessionWarningsKey(env, parsed, hits, misses)

	window := openRunWindow(env, orderedMisses)
	runPhaseStart := time.Now()
	var ranTally resultTally
	var uncollectedWarns []cache.CachedWarning
	var wallMs int64
	junitIncomplete := false
	code := 0

	if toRunCount == 0 && !reportOnly {
		_ = writeFusedReplyAndClose(toPyW, fusedReplyMsg{Action: "exit", Code: 0})
		_ = waitFn()
		gateOut.Discard()
		gateErr.Discard()
		selectedFiles, anyCollectErr, allAccounted := computeFusedDiscoveryOutcome(walkMsg.Paths, hits, nil, nil)
		if !env.inCanary && os.Getenv("PTC_DISCOVERY_VERIFY") == "1" && allAccounted {
			wantCode := 0
			if anyCollectErr {
				wantCode = 2
			} else if len(selectedFiles) == 0 {
				wantCode = 5
			}
			if vcode, verr := verifyFusedAgainstSerial(ctx, env, workDir, parsed, selectedFiles, wantCode, opts.Stdout, opts.Stderr); verr != nil {
				return vcode, true, verr
			}
		}
		if allAccounted && !anyCollectErr {
			discCode := 0
			if len(selectedFiles) == 0 {
				discCode = 5
			}
			saveCollected(env, discKey, candidates, selectedFiles, discCode)
		}
	} else {
		var reply fusedReplyMsg
		if reportOnly {
			gateOut.Discard()
			gateErr.Release(opts.Stderr)
			reply = fusedReplyMsg{Action: "report_only", CachedReportsFile: cachedReportsFile}
		} else {
			gateOut.Release(opts.Stdout)
			gateErr.Release(opts.Stderr)
			reply = fusedReplyMsg{Action: "run", Files: orderedPaths, CachedReportsFile: cachedReportsFile}
		}
		if werr := writeFusedReplyAndClose(toPyW, reply); werr != nil {
			_ = waitFn()
			return 1, true, fmt.Errorf("send fused run list: %w", werr)
		}
		runErr := waitFn()
		wallMs = time.Since(runPhaseStart).Milliseconds()
		env.trace.AddPhase(runlog.PhaseRun, time.Since(runPhaseStart))
		pyCode, codeErr := readExitCode(runErr)
		if codeErr != nil {
			return pyCode, true, fmt.Errorf("execute fused pytest: %w", codeErr)
		}
		if ctx.Err() != nil {
			return exitCodeInterrupted, true, errRunInterrupted
		}
		env.trace.SetPytestExit(pyCode)
		code = pyCode
		junitIncomplete = parsed.JUnitXML != "" && bytes.Contains(captured.Bytes(), []byte("junitxml plugin instance was not found"))

		if junitIncomplete {
			releaseAll(guards)
			guards = nil
			releaseSem()
			releaseDiscLock()
			env.trace.SetMode(runlog.ModePassthrough)
			passCode, passErr := runPytestPassthrough(ctx, opts.WorkDir, stripPTCFlags(opts.Args), opts.Stdout, opts.Stderr)
			env.trace.SetPytestExit(passCode)
			if passErr != nil {
				return maxInt(passCode, 1), true, passErr
			}
			return passCode, true, nil
		}

		fileRecs, _, recErr := loadPluginRecords(recDir)
		wRec := loadWarningsRecord(recDir)
		uncollectedByFile := extractUncollectedWarnings(fileRecs, wRec)
		executedMisses := orderedMisses
		if reportOnly {
			actualRunCount = 0
			executedMisses = nil
		} else if recErr == nil && (len(fileRecs) > 0 || code == 0 || code == 5) {
			actualRunCount, executedMisses = countFusedRunFiles(env, orderedMisses, disc.Excluded, fileRecs)
		}
		env.traceFileCounts(traceCounts{
			discovered: len(hits) + actualRunCount,
			cached:     len(hits),
			run:        actualRunCount,
			misses:     executedMisses,
		})
		if recErr == nil {
			selectedFiles, anyCollectErr, allAccounted := computeFusedDiscoveryOutcome(walkMsg.Paths, hits, orderedPaths, fileRecs)
			if !env.inCanary && os.Getenv("PTC_DISCOVERY_VERIFY") == "1" && allAccounted {
				wantCode := 0
				compareFiles := selectedFiles
				if anyCollectErr {
					wantCode = 2
					compareFiles = nil
				} else if len(selectedFiles) == 0 {
					wantCode = 5
				}
				if vcode, verr := verifyFusedAgainstSerial(ctx, env, workDir, parsed, compareFiles, wantCode, opts.Stdout, opts.Stderr); verr != nil {
					return vcode, true, verr
				}
			}
			if allAccounted && !anyCollectErr {
				discCode := 0
				if len(selectedFiles) == 0 {
					discCode = 5
				}
				uncollectedWarns = saveCollectedWithWarnings(env, discKey, candidates, selectedFiles, discCode, uncollectedByFile)
			}
		}

		tally, persistErr := persistRunResults(persistRequest{
			env:            env,
			misses:         orderedMisses,
			recDir:         recDir,
			wallMs:         wallMs,
			runCnt:         actualRunCount,
			window:         window,
			sessionWarnKey: sessionWarnKey,
			stdout:         opts.Stdout,
			stderr:         opts.Stderr,
		})
		if persistErr != nil && opts.Stderr != nil {
			fmt.Fprintf(opts.Stderr, "ptc: warning: failed to save cache entries: %v\n", persistErr)
		}
		if code != 0 && code != 5 && tally.failed == 0 && tally.errors == 0 {
			tally.errors = 1
		}
		if tally.errors > 0 && code == 0 {
			code = 2
		}
		if !reportOnly {
			ranTally = tally
		}
		if code == 5 && len(hits) > 0 {
			code = 0
		}
	}

	releaseAll(guards)
	guards = nil
	releaseSem()
	releaseDiscLock()

	if code == 5 && len(hits) == 0 && ranTally.errors == 0 && ranTally.failed == 0 && ranTally.passed == 0 && ranTally.skipped == 0 && ranTally.xfailed == 0 && ranTally.xpassed == 0 {
		return 5, true, nil
	}

	savedMs, cachedTally := replayHits(opts.Stdout, hits)
	if actualRunCount == 0 {
		var sessionWarnings []cache.CachedWarning
		if wRec := loadWarningsRecord(recDir); wRec != nil {
			sessionWarnings = wRec.SessionWarnings
			if !opts.NoCache && env.store != nil {
				_ = env.store.SaveSessionWarnings(cache.SessionWarningsRecord{
					Key:      sessionWarnKey,
					Warnings: sessionWarnings,
				})
			}
		}
		allWarnings := append(append([]cache.CachedWarning(nil), sessionWarnings...), uncollectedWarns...)
		allWarnings = append(allWarnings, collectHitWarnings(hits)...)
		replayWarningsSummary(opts.Stdout, workDir, allWarnings)
		replayShortSummary(opts.Stdout, hits, parsed.ReportChars)
		ranTally.warnings = len(allWarnings)
	}
	printSummaryLine(opts.Stdout, cachedTally, ranTally, len(hits), actualRunCount, 0, time.Since(runStart))
	env.trace.SetSavedMs(savedMs)

	gcStart := time.Now()
	if !opts.NoCache {
		for _, st := range hits {
			env.store.TouchHit(st.baseKey, st.fullKey)
		}
		env.finishLookupIndex()
		if actualRunCount > 0 {
			_, _ = env.store.MaybeRunOpportunisticGC(env.cfg.MaxCacheBytes, env.cfg.MaxAgeDays)
		}
	}
	env.trace.AddPhase(runlog.PhaseGC, time.Since(gcStart))
	_ = env.store.RecordStats(int64(len(hits)), int64(actualRunCount), savedMs)

	if debugKeysEnabled() && !env.inCanary {
		runPath := "fused"
		if toRunCount == 0 && !reportOnly {
			runPath = "fused (all-hit)"
		} else if reportOnly {
			runPath = "fused (report-only)"
		} else if env.zygoteDebug != nil && env.zygoteDebug.FellBack {
			runPath = "fused (shared-fallback)"
		}
		emitDebugKeysForTargets("pytest", runPath, env, states, hits)
	}

	return code, true, nil
}

// countFusedRunFiles counts executed files (both misses and excluded) that had at
// least one selected item, a module-level collection skip, or a collection/run error,
// matching what the two-step path reports after discovery.
func countFusedRunFiles(env *runEnv, orderedMisses []*targetState, excluded []string, fileRecs map[string][]pluginFileRecord) (runCount int, executedMisses []*targetState) {
	repoRoot := ""
	if env != nil {
		repoRoot = env.proj.RepoRoot
	}
	findRecs := func(absPath string) []pluginFileRecord {
		rp := resolveRealPath(absPath)
		if grp := fileRecs[rp]; len(grp) > 0 {
			return grp
		}
		if repoRoot != "" {
			rel := relSlashPath(repoRoot, absPath)
			for _, grp := range fileRecs {
				if len(grp) > 0 && grp[0].File == rel {
					return grp
				}
			}
		}
		return nil
	}
	for _, st := range orderedMisses {
		grp := findRecs(st.absPath)
		if len(grp) > 0 && !isUncollectedCandidate(grp) {
			runCount++
			executedMisses = append(executedMisses, st)
		}
	}
	for _, abs := range excluded {
		grp := findRecs(abs)
		if len(grp) > 0 && !isUncollectedCandidate(grp) {
			runCount++
		}
	}
	return runCount, executedMisses
}

func writeFusedReplyAndClose(w *os.File, reply fusedReplyMsg) error {
	data, err := json.Marshal(reply)
	if err != nil {
		_ = w.Close()
		return err
	}
	_, writeErr := w.Write(data)
	closeErr := w.Close()
	if writeErr != nil {
		return writeErr
	}
	return closeErr
}

func computeFusedDiscoveryOutcome(walkPaths []string, hits []*targetState, orderedPaths []string, fileRecs map[string][]pluginFileRecord) (selected []string, anyCollectErr, allAccounted bool) {
	hitSet := make(map[string]struct{}, len(hits))
	for _, st := range hits {
		hitSet[resolveRealPath(st.absPath)] = struct{}{}
	}
	ranSet := make(map[string]struct{}, len(orderedPaths))
	for _, p := range orderedPaths {
		ranSet[resolveRealPath(p)] = struct{}{}
	}

	allAccounted = true
	for p := range ranSet {
		grp := fileRecs[p]
		if len(grp) == 0 {
			allAccounted = false
			continue
		}
		for _, r := range grp {
			if r.CollectError {
				anyCollectErr = true
			}
			if r.Crashed {
				allAccounted = false
			}
		}
	}

	seen := make(map[string]struct{}, len(walkPaths))
	for _, p := range walkPaths {
		rp := resolveRealPath(p)
		if _, dup := seen[rp]; dup {
			continue
		}
		seen[rp] = struct{}{}
		if _, isHit := hitSet[rp]; isHit {
			selected = append(selected, rp)
			continue
		}
		grp := fileRecs[rp]
		for _, r := range grp {
			if r.CollectedCount > 0 || r.CollectSkipped || len(r.Tests) > 0 {
				selected = append(selected, rp)
				break
			}
		}
	}
	sort.Strings(selected)
	return selected, anyCollectErr, allAccounted
}

func verifyFusedAgainstSerial(ctx context.Context, env *runEnv, workDir string, parsed ParsedArgs, pFiles []string, pCode int, stdout, stderr io.Writer) (int, error) {
	sFiles, sCode, _, sErr, sErrGo := queryPytestCollectSerial(ctx, env, workDir, parsed, nil)
	if sErrGo != nil {
		return 1, sErrGo
	}
	if pCode != sCode || !discoverSetsEqual(pFiles, sFiles) {
		diff := formatDiscoverDiff(pFiles, sFiles)
		msg := fmt.Sprintf("ptc: discovery verify: mismatch (fused exit %d, serial exit %d)\n%s", pCode, sCode, diff)
		if stderr != nil {
			_, _ = stderr.Write(sErr)
			_, _ = stderr.Write([]byte(msg))
		}
		return 3, errDiscoveryMismatch
	}
	return 0, nil
}
