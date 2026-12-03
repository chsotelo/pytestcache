package pytest

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/chsotelo/pytestcache/internal/cache"
	"github.com/chsotelo/pytestcache/internal/config"
	"github.com/chsotelo/pytestcache/internal/fingerprint"
	"github.com/chsotelo/pytestcache/internal/integrate"
	"github.com/chsotelo/pytestcache/internal/lock"
	"github.com/chsotelo/pytestcache/internal/runlog"
)

// ChangedError is a --changed failure (missing value, or git). The message is
// already what the user should see; the CLI prints it and exits 2.
type ChangedError struct{ msg string }

func (e ChangedError) Error() string { return e.msg }

// Runner implements pytest test execution with per-file content-addressed caching.
type Runner struct{}

// New returns a pytest Runner.
func New() *Runner {
	return &Runner{}
}

// RunOptions configures one `ptc pytest` invocation.
type RunOptions struct {
	WorkDir      string
	Args         []string
	NoCache      bool
	NoRevalidate bool
	// SkipCompatCheck bypasses startup compatibility/canary checks (used by tests and the canary itself).
	SkipCompatCheck bool
	// InCanary marks an internal canary verification run (never recurses, ignores PTC_DISABLE and user config).
	InCanary bool
	// CacheBaseDirOverride overrides config.CacheBaseDir() when non-empty.
	CacheBaseDirOverride string
	// PythonOverride overrides Python environment discovery when non-nil.
	PythonOverride *PythonEnv
	// RandFloat64, when set, replaces the per-run sampler. Tests use it to force a rate.
	RandFloat64 func() float64
	Stdout      io.Writer
	Stderr      io.Writer
	// Trace, when set, collects what the run did for the run log.
	Trace *runlog.Trace
}

type targetState struct {
	absPath                string
	relPath                string
	fileHash               string
	conftests              []cache.DepHash
	conftestAbs            []string
	baseInputs             fingerprint.BaseKeyInputs
	baseKey                string
	fullKey                string
	revalidating           bool
	quarantined            bool
	negativeReason         string
	hit                    *cache.Entry
	debugHit               bool
	debugReason            string
	debugFullInputs        *debugFullKeyInputs
	debugPersistFullKey    string
	debugPersistFullInputs *debugFullKeyInputs
}

type runEnv struct {
	store      *cache.Store
	fileCache  *cache.FileHashCache
	hasher     *fingerprint.Hasher
	preMemo    *hashMemo
	segments   *fingerprint.SegmentCache
	cfg        config.Config
	cfgHash    string
	proj       ProjectInfo
	envPairs   []fingerprint.EnvPair
	verbose    bool
	quarantine *quarantineIndex
	trace      *runlog.Trace
	ports      *fingerprint.ClosedPortProber
	hosts      *fingerprint.HostResolver
	// lookupIdx is the compact index. nil means this run answers from JSON.
	// indexMiss is set when a record was absent or failed its own checks, so
	// the run rebuilds the index after persist instead of trusting a hole.
	lookupIdx *cache.LookupIndex
	indexMiss bool
	// indexPending and indexQuarantine accumulate this run's index edits.
	// finishLookupIndex writes them once: one lock, one re-read, one
	// fsync+rename. indexDirty is set by either map.
	indexPending      map[string]cache.IndexPendingBase
	indexQuarantine   map[string]bool
	indexDirty        bool
	indexMu           sync.Mutex
	discoveryFellBack bool
	inCanary          bool
	invokedForm       string
	invokerEq         InvokerEquivalence
	canaryDebug       *debugCanaryInfo
	discKeyDebug      string
	discInputsDebug   *debugDiscoveryInputs
	zygoteDebug       *debugZygoteInfo
}

// resolveRunConfigAndArgs resolves workDir, repoRoot, pytest config, and parsed CLI/addopts args.
// Shared by RunTests and ExplainDetailed so both interpret configuration and flags identically.
func resolveRunConfigAndArgs(rawWorkDir string, args []string, inCanary bool) (workDir string, parsed ParsedArgs) {
	workDir = resolveRealPath(rawWorkDir)
	repoRoot := fingerprint.FindRepoRoot(workDir)
	pyCfg := LoadPytestConfig(workDir, repoRoot)
	envAddopts := ""
	if !inCanary {
		envAddopts = os.Getenv("PYTEST_ADDOPTS")
	}
	parsed = ParseArgsWithEnv(pyCfg.AddOpts, envAddopts, args)
	return workDir, parsed
}

// RunTests executes or replays pytest tests with caching.
func (r *Runner) RunTests(ctx context.Context, opts RunOptions) (int, error) {
	runStart := time.Now()
	if !opts.InCanary {
		if opts.Trace != nil && config.IsDisabled() {
			opts.Trace.SetMode(runlog.ModeDisabled)
		}
		if config.IsDisabled() {
			if opts.Trace != nil {
				opts.Trace.SetPassthroughReason(passthroughReason(opts.WorkDir, opts.Args))
			}
			return finishPassthrough(ctx, opts)
		}
	}

	workDir, parsed := resolveRunConfigAndArgs(opts.WorkDir, opts.Args, opts.InCanary)
	if parsed.ChangedMissing {
		return 2, ChangedError{msg: "--changed requires a base (commit, branch or ref)"}
	}
	if parsed.BypassCache {
		if opts.Trace != nil {
			opts.Trace.SetMode(runlog.ModePassthrough)
			opts.Trace.SetPassthroughReason(passthroughReason(opts.WorkDir, opts.Args))
		}
		return finishPassthrough(ctx, opts)
	}

	env, err := prepareRunEnvWithOptions(workDir, opts.Stderr, opts.CacheBaseDirOverride, opts.PythonOverride, opts.InCanary)
	if err != nil {
		return 1, err
	}
	defer func() { _ = env.fileCache.Save() }()
	env.inCanary = opts.InCanary
	env.attachTrace(opts.Trace)

	if !opts.InCanary {
		if opt, src := findMissingPluginOption(env, opts.Args); opt != "" {
			if opts.Trace != nil {
				opts.Trace.SetMode(runlog.ModePassthrough)
				opts.Trace.SetPassthroughReason(fmt.Sprintf("option %q from %s requires %s (not installed)", opt, src, missingPluginFor(opt)))
			}
			return finishPassthrough(ctx, opts)
		}
	}

	if !opts.SkipCompatCheck && !opts.InCanary {
		if reason := checkCompatibility(ctx, env); reason != "" {
			if debugKeysEnabled() {
				appendDebugKeyLines([]debugKeyLine{{
					Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
					Command:   "pytest",
					Hit:       false,
					Reason:    "incompatible: " + reason,
					RunPath:   "passthrough (compat)",
					Canary:    inspectCanaryForDebug(env),
				}})
			}
			if opts.Stderr != nil && runlog.ReadInvoker() != runlog.InvokerHook {
				fmt.Fprintf(opts.Stderr, "ptc: warning: %s; running plain pytest uncached\n", reason)
			}
			env.trace.SetMode(runlog.ModeFallback)
			env.trace.SetPassthroughReason("environment incompatible (" + reason + ")")
			return finishPassthrough(ctx, opts)
		}
	}

	if canUseFusedDiscoverAndRun(env, parsed) {
		candidates, candErr := discoverCandidateFiles(env.proj.ProjectRoot, workDir, parsed.Positionals)
		if candErr != nil {
			return 1, candErr
		}
		discKey := computeDiscoveryKey(env, parsed, candidates, true)
		if disc, handled, discErr := tryFastOrIncrementalDiscovery(ctx, env, workDir, parsed, candidates, discKey, opts.Stdout, opts.Stderr); handled {
			env.trace.AddPhase(runlog.PhaseDiscover, time.Since(runStart))
			if discErr != nil {
				return maxInt(disc.ExitCode, 1), discErr
			}
			return r.finishAfterDiscovery(ctx, env, parsed, disc, opts, runStart)
		}
		if code, used, fusedErr := r.tryFusedDiscoverAndRun(ctx, env, workDir, parsed, candidates, discKey, opts, runStart); used {
			return code, fusedErr
		}
	}

	discStart := time.Now()
	disc, err := DiscoverTargets(ctx, env, workDir, parsed, opts.Stdout, opts.Stderr)
	env.trace.AddPhase(runlog.PhaseDiscover, time.Since(discStart))
	if err != nil {
		return maxInt(disc.ExitCode, 1), err
	}
	return r.finishAfterDiscovery(ctx, env, parsed, disc, opts, runStart)
}

func (r *Runner) finishAfterDiscovery(ctx context.Context, env *runEnv, parsed ParsedArgs, disc DiscoveryResult, opts RunOptions, runStart time.Time) (int, error) {
	if disc.Collected0 {
		if len(disc.UncollectedWarnings) > 0 {
			replayWarningsSummary(opts.Stdout, opts.WorkDir, disc.UncollectedWarnings)
			printSummaryLine(opts.Stdout, resultTally{}, resultTally{warnings: len(disc.UncollectedWarnings)}, 0, 0, 0, time.Since(runStart))
		}
		return 5, nil
	}
	if disc.ExitCode != 0 {
		// A collection error already printed pytest's report. The summary
		// is the same line a collection error during the run prints
		// ("1 error in ..."), and the exit code is pytest's 2.
		if disc.ExitCode == 2 {
			n := disc.CollectionErrors
			if n < 1 {
				n = 1
			}
			printSummaryLine(opts.Stdout, resultTally{}, resultTally{errors: n, warnings: disc.WarningCount}, 0, 0, 0, time.Since(runStart))
		}
		return disc.ExitCode, nil
	}

	notAffected := 0
	if parsed.Changed {
		var chErr error
		disc, notAffected, chErr = applyChangedSelection(ctx, env, parsed, disc)
		if chErr != nil {
			return 2, chErr
		}
	}

	if len(disc.Cacheable) == 0 && len(disc.Excluded) == 0 {
		if parsed.Changed {
			// Nothing is affected. pytest exits 5 when a selection collects no tests.
			printSummaryLine(opts.Stdout, resultTally{}, resultTally{}, 0, 0, notAffected, time.Since(runStart))
			env.traceFileCounts(traceCounts{
				discovered:  notAffected,
				cached:      0,
				run:         0,
				notAffected: notAffected,
			})
			return 5, nil
		}
		env.trace.SetMode(runlog.ModePassthrough)
		env.trace.SetPassthroughReason("no cacheable files collected")
		return finishPassthrough(ctx, opts)
	}

	hashStart := time.Now()
	states, err := buildTargetStates(env, parsed, disc.Cacheable)
	env.trace.AddPhase(runlog.PhaseHashing, time.Since(hashStart))
	if err != nil {
		return 1, err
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
			return 1, err
		}
	}

	toRunCount := len(misses) + len(disc.Excluded)
	var warmWarnings []cache.CachedWarning
	if toRunCount == 0 {
		sessWarns := env.store.LoadSessionWarnings(computeSessionWarningsKey(env, parsed, hits, misses))
		if sessWarns == nil {
			// Session warnings for this config/env/args have not been observed
			// yet; fail closed to plain pytest so session-level warnings are
			// never silently dropped.
			releaseAll(guards)
			guards = nil
			env.trace.SetMode(runlog.ModePassthrough)
			env.trace.SetPassthroughReason("session warnings not yet observed")
			return finishPassthrough(ctx, opts)
		}
		warmWarnings = append(warmWarnings, sessWarns.Warnings...)
		warmWarnings = append(warmWarnings, disc.UncollectedWarnings...)
		warmWarnings = append(warmWarnings, collectHitWarnings(hits)...)
	}
	// --junit-xml must list every test, including ones replayed from the
	// cache. A full hit starts no Python today, so the reporting path runs
	// once and the junitxml plugin records the cached reports itself.
	reportOnly := toRunCount == 0 && parsed.JUnitXML != "" && len(hits) > 0
	env.traceFileCounts(traceCounts{
		discovered:  len(disc.Cacheable) + len(disc.Excluded) + notAffected,
		cached:      len(hits),
		run:         toRunCount,
		notAffected: notAffected,
		misses:      misses,
	})
	exitCode := 0
	var ranTally resultTally
	runPath := "cached"
	if toRunCount > 0 || reportOnly {
		runStartPhase := time.Now()
		res, runErr := r.runMissed(ctx, env, parsed, hits, misses, disc.Excluded, disc.UncollectedWarnings, opts.Stdout, opts.Stderr)
		env.trace.AddPhase(runlog.PhaseRun, time.Since(runStartPhase))
		env.trace.SetPytestExit(res.exitCode)
		if runErr != nil {
			return maxInt(res.exitCode, 1), runErr
		}
		if res.usedZygote {
			if env.zygoteDebug != nil && env.zygoteDebug.FellBack {
				runPath = "shared (zygote-fallback)"
			} else {
				runPath = "zygote"
			}
		} else {
			runPath = "shared"
		}
		if res.junitIncomplete {
			// The cached path could not find pytest's LogXML, so the XML it
			// wrote is missing the cached tests. Rerun the selection with
			// plain pytest. That run owns the file.
			env.trace.SetMode(runlog.ModePassthrough)
			env.trace.SetPassthroughReason("junitxml plugin instance was not found")
			code, passErr := finishPassthrough(ctx, opts)
			if passErr != nil {
				return maxInt(code, 1), passErr
			}
			return code, nil
		}
		exitCode = res.exitCode
		if !reportOnly {
			ranTally = res.tally
		}
		// If pytest returned 5 (no tests) for missed subset while cached hits exist, overall exit is 0.
		// A report-only run collects nothing of its own: the cached tests are
		// the result, and their outcomes were already a pass.
		if exitCode == 5 && len(hits) > 0 {
			exitCode = 0
		}
	}
	releaseAll(guards)
	guards = nil

	// Replay prints the cached files. A full hit that only exists to write
	// --junit-xml has already done that, and its pytest output is empty, so
	// the replay is what the user sees. It runs after the XML is written.
	savedMs, cachedTally := replayHits(opts.Stdout, hits)
	if toRunCount == 0 {
		replayWarningsSummary(opts.Stdout, opts.WorkDir, warmWarnings)
		replayShortSummary(opts.Stdout, hits, parsed.ReportChars)
		ranTally.warnings = len(warmWarnings)
	}
	printSummaryLine(opts.Stdout, cachedTally, ranTally, len(hits), toRunCount, notAffected, time.Since(runStart))
	env.trace.SetSavedMs(savedMs)

	gcStart := time.Now()
	if !opts.NoCache {
		for _, st := range hits {
			env.store.TouchHit(st.baseKey, st.fullKey)
		}
		env.finishLookupIndex()
		if toRunCount > 0 {
			_, _ = env.store.MaybeRunOpportunisticGC(env.cfg.MaxCacheBytes, env.cfg.MaxAgeDays)
		}
	}
	env.trace.AddPhase(runlog.PhaseGC, time.Since(gcStart))
	_ = env.store.RecordStats(int64(len(hits)), int64(toRunCount), savedMs)

	if debugKeysEnabled() && !env.inCanary {
		emitDebugKeysForTargets("pytest", runPath, env, states, hits)
	}

	return exitCode, nil
}

func prepareRunEnv(workDir string, stderr io.Writer) (*runEnv, error) {
	return prepareRunEnvWithOptions(workDir, stderr, "", nil, false)
}

func prepareRunEnvWithOptions(workDir string, stderr io.Writer, baseCacheOverride string, pyOverride *PythonEnv, skipUserConfig bool) (*runEnv, error) {
	baseCacheDir := baseCacheOverride
	if baseCacheDir == "" {
		var err error
		baseCacheDir, err = config.CacheBaseDir()
		if err != nil {
			return nil, err
		}
	}
	var proj ProjectInfo
	if pyOverride != nil {
		workAbs := resolveRealPath(workDir)
		repoRoot := fingerprint.FindRepoRoot(workAbs)
		pyCfg := LoadPytestConfig(workAbs, repoRoot)
		proj = ProjectInfo{
			ProjectRoot: resolveRealPath(pyCfg.RootDir),
			RepoRoot:    repoRoot,
			PytestCfg:   pyCfg,
			Python:      *pyOverride,
		}
	} else {
		var err error
		proj, err = InspectProject(workDir, baseCacheDir)
		if err != nil {
			return nil, err
		}
	}
	store := cache.NewStore(baseCacheDir, proj.RepoRoot)
	fileCache, err := cache.LoadFileHashCache(filepath.Join(store.RepoDir, "filehashes.json"))
	if err != nil {
		return nil, err
	}
	gitState := fingerprint.LoadGitState(proj.RepoRoot)
	hasher := fingerprint.NewHasher(proj.RepoRoot, gitState, fileCache)

	var (
		cfg     config.Config
		cfgHash string
	)
	if skipUserConfig {
		cfg, cfgHash, err = config.LoadWithoutUserConfig(proj.RepoRoot, proj.ProjectRoot)
	} else {
		cfg, cfgHash, err = config.Load(proj.RepoRoot, proj.ProjectRoot)
	}
	if err != nil {
		return nil, err
	}
	verbose := isVerboseEnv()
	var logFn func(string, ...any)
	if verbose && stderr != nil {
		logFn = func(format string, args ...any) {
			fmt.Fprintf(stderr, "ptc: [verbose] "+format+"\n", args...)
		}
	}
	hasher.Configure(fingerprint.HasherOptions{
		NormalizeHash: cfg.NormalizeHash,
		VerboseLog:    logFn,
	})
	segs := fingerprint.NewSegmentCache()
	segs.SetRepoRoot(proj.RepoRoot)
	hasher.SetSourceCache(segs)

	projFiles, err := collectProjectFiles(proj, hasher)
	if err != nil {
		return nil, err
	}
	proj.ProjectFiles = projFiles

	envPairs := fingerprint.CollectAllowlistedEnv(cfg.Env, store.RuntimeDir())
	invokedForm := effectiveInvokerForm()
	if skipUserConfig {
		invokedForm = integrate.HookFormModule
	}
	invokerEq := AssessInvokerEquivalence(workDir, proj.PytestCfg, proj.Python, store.RuntimeDir())

	env := &runEnv{
		store:       store,
		fileCache:   fileCache,
		hasher:      hasher,
		preMemo:     newHashMemo(),
		segments:    segs,
		cfg:         cfg,
		cfgHash:     cfgHash,
		proj:        proj,
		envPairs:    envPairs,
		verbose:     verbose,
		quarantine:  loadQuarantineIndex(store),
		ports:       fingerprint.NewClosedPortProber(),
		hosts:       fingerprint.NewHostResolver(),
		invokedForm: invokedForm,
		invokerEq:   invokerEq,
	}
	if idx, ok := store.LoadLookupIndex(); ok {
		env.lookupIdx = idx
	} else {
		// Missing or invalid. Lookup uses JSON. The run rebuilds at the end.
		env.noteIndexMiss()
	}
	return env, nil
}

func buildTargetStates(env *runEnv, parsed ParsedArgs, files []string) ([]*targetState, error) {
	out := make([]*targetState, len(files))
	var firstErr error
	var errOnce sync.Once
	parallelDo(len(files), func(i int) {
		abs := files[i]
		fileHash, err := env.preMemo.hashDependency(env.hasher, abs)
		if err != nil {
			errOnce.Do(func() { firstErr = fmt.Errorf("hash test file %s: %w", abs, err) })
			return
		}
		conftests, conftestAbs, err := collectFileConftests(env, abs)
		if err != nil {
			errOnce.Do(func() { firstErr = fmt.Errorf("hash conftest for %s: %w", abs, err) })
			return
		}
		baseInputs := buildTargetBaseKeyInputs(env, parsed, abs, fileHash, conftests)
		baseKey := fingerprint.ComputeBaseKey(baseInputs)
		out[i] = &targetState{
			absPath:     abs,
			relPath:     relSlashPath(env.proj.ProjectRoot, abs),
			fileHash:    fileHash,
			conftests:   conftests,
			conftestAbs: conftestAbs,
			baseInputs:  baseInputs,
			baseKey:     baseKey,
		}
	})
	if firstErr != nil {
		return nil, firstErr
	}
	return out, nil
}

// parallelDo runs fn(i) for i in 0..n-1 on a bounded pool. Results land in
// the caller's slice at index i, so the output order does not depend on
// which worker finished first.
func parallelDo(n int, fn func(i int)) {
	if n <= 0 {
		return
	}
	workers := runtimeWorkers(n)
	if workers == 1 {
		for i := 0; i < n; i++ {
			fn(i)
		}
		return
	}
	jobs := make(chan int)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				fn(i)
			}
		}()
	}
	for i := 0; i < n; i++ {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
}

func runtimeWorkers(n int) int {
	workers := runtime.NumCPU()
	if workers < 1 {
		workers = 1
	}
	// Stat and hash of a warm cache is I/O bound past a handful of cores,
	// but a 426-file lookup with ~500 shared modules misses the 100 ms
	// budget at 8. Cap at the machine's CPU count: the hash memo makes the
	// extra workers wait on the same path instead of hashing it twice, so
	// the result does not depend on which worker finished first.
	if workers > n {
		workers = n
	}
	return workers
}

type partitionOptions struct {
	noCache      bool
	noRevalidate bool
	randFn       func() float64
}

func partitionHits(env *runEnv, states []*targetState, opts partitionOptions) (hits, misses []*targetState) {
	// Lookup is independent per file. The verdicts are applied in input
	// order so a hit list does not depend on which worker finished first.
	kind := make([]byte, len(states))
	const (
		kindMiss byte = iota
		kindCandidate
	)
	parallelDo(len(states), func(i int) {
		st := states[i]
		relRepo := relSlashPath(env.proj.RepoRoot, st.absPath)
		if _, quarantined := env.quarantine.lookupEntry(relRepo); quarantined {
			st.quarantined = true
			kind[i] = kindMiss
			return
		}
		if !opts.noCache && env.lookupCachedEntry(st) {
			kind[i] = kindCandidate
			return
		}
		kind[i] = kindMiss
	})
	candidates := make([]*targetState, 0, len(states))
	for i, st := range states {
		if kind[i] == kindCandidate && !opts.noRevalidate && shouldRevalidate(env.cfg.RevalidateRate, opts.randFn) {
			st.revalidating = true
			misses = append(misses, st)
			continue
		}
		switch kind[i] {
		case kindCandidate:
			candidates = append(candidates, st)
		default:
			misses = append(misses, st)
		}
	}
	// A hit whose deps include a closed loopback port is replayed only while
	// that port is still refused. Probes for the whole run share one dial
	// per address.
	kept, dropped := dropInvalidNegativeHits(env, candidates)
	hits = append(hits, kept...)
	misses = append(misses, dropped...)
	return hits, misses
}

func dropInvalidNegativeHits(env *runEnv, states []*targetState) (kept, dropped []*targetState) {
	if len(states) == 0 {
		return nil, nil
	}
	type verdict struct {
		st  *targetState
		err error
	}
	out := make([]verdict, len(states))
	var wg sync.WaitGroup
	for i, st := range states {
		out[i].st = st
		deps := negativeInputDeps(st)
		if len(deps) == 0 {
			continue
		}
		wg.Add(1)
		go func(i int, deps []string) {
			defer wg.Done()
			if err := fingerprint.ProbeClosedPorts(env.ports, deps); err != nil {
				out[i].err = err
				return
			}
			out[i].err = fingerprint.ProbeUnresolvedHosts(env.hosts, deps)
		}(i, deps)
	}
	wg.Wait()
	for _, v := range out {
		if v.err != nil {
			v.st.hit = nil
			v.st.negativeReason = v.err.Error()
			dropped = append(dropped, v.st)
			continue
		}
		kept = append(kept, v.st)
	}
	return kept, dropped
}

func closedPortsStillClosed(env *runEnv, st *targetState) bool {
	deps := negativeInputDeps(st)
	if fingerprint.ProbeClosedPorts(env.ports, deps) != nil {
		return false
	}
	return fingerprint.ProbeUnresolvedHosts(env.hosts, deps) == nil
}

func negativeInputDeps(st *targetState) []string {
	if st == nil || st.hit == nil {
		return nil
	}
	var paths []string
	for _, d := range st.hit.Deps {
		if _, ok := fingerprint.ParseClosedPort(d.Path); ok {
			paths = append(paths, d.Path)
			continue
		}
		if _, ok := fingerprint.ParseUnresolvedHost(d.Path); ok {
			paths = append(paths, d.Path)
		}
	}
	return paths
}

func closedPortDeps(st *targetState) []string {
	return negativeInputDeps(st)
}

func lockAndRecheck(env *runEnv, hits, misses []*targetState, stderr io.Writer) ([]*lock.Guard, []*targetState, []*targetState, error) {
	sorted := append([]*targetState(nil), misses...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].baseKey < sorted[j].baseKey })

	var guards []*lock.Guard
	var stillMissed []*targetState
	for _, st := range sorted {
		lockPath := filepath.Join(env.store.LocksDir(), "key-"+st.baseKey+".lock")
		g, err := lock.Acquire(lockPath, func() {
			if stderr != nil {
				fmt.Fprintf(stderr, "ptc: queued waiting for in-progress run of %s\n", st.relPath)
			}
		})
		if err != nil {
			releaseAll(guards)
			return nil, nil, nil, fmt.Errorf("acquire key lock for %s: %w", st.relPath, err)
		}
		if !st.revalidating && !st.quarantined && env.lookupCachedEntry(st) && closedPortsStillClosed(env, st) {
			_ = g.Release()
			hits = append(hits, st)
			continue
		}
		if st.hit != nil && !closedPortsStillClosed(env, st) {
			st.hit = nil
		}
		guards = append(guards, g)
		stillMissed = append(stillMissed, st)
	}
	return guards, stillMissed, hits, nil
}

func releaseAll(guards []*lock.Guard) {
	for _, g := range guards {
		if g != nil {
			_ = g.Release()
		}
	}
}

func isVerboseEnv() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("PTC_VERBOSE")))
	return v == "1" || v == "true" || v == "yes"
}
