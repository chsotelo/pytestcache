package pytest

import (
	"encoding/json"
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
	"github.com/chsotelo/pytestcache/internal/fingerprint"
	"github.com/chsotelo/pytestcache/internal/pyimports"
	"github.com/chsotelo/pytestcache/internal/runlog"
)

type zygoteRecord struct {
	Modules           []string             `json:"modules"`
	Reads             []string             `json:"reads"`
	EnvReads          []string             `json:"envReads"`
	ExecutedFuncs     []pluginExecutedFunc `json:"executedFuncs,omitempty"`
	ProbeMode         bool                 `json:"probeMode,omitempty"`
	InstrumentedFiles []string             `json:"instrumentedFiles,omitempty"`
	Threads           int                  `json:"threads"`
	OpenSockets       int                  `json:"openSockets"`
	FellBack          bool                 `json:"fellBack"`
	FallbackReason    string               `json:"fallbackReason,omitempty"`
}

type pluginExecutedFunc struct {
	File        string `json:"file"`
	FirstLineno int    `json:"firstLineno"`
	Qualname    string `json:"qualname"`
}

type pluginTestLocation struct {
	Path   string `json:"path,omitempty"`
	Lineno int    `json:"lineno,omitempty"`
}

type pluginFileRecord struct {
	File                string                        `json:"file"`
	AbsFile             string                        `json:"absFile"`
	Tests               map[string]string             `json:"tests"`
	TestReasons         map[string]string             `json:"testReasons,omitempty"`
	TestLocations       map[string]pluginTestLocation `json:"testLocations,omitempty"`
	ExpectedNodeids     []string                      `json:"expectedNodeids"`
	Errors              []string                      `json:"errors"`
	Crashed             bool                          `json:"crashed"`
	DurationMs          int64                         `json:"durationMs"`
	Output              string                        `json:"output"`
	CollectionImports   []string                      `json:"collectionImports"`
	SubprocImports      []string                      `json:"subprocImports,omitempty"`
	ExecutedFuncs       []pluginExecutedFunc          `json:"executedFuncs"`
	InstrumentedFiles   []string                      `json:"instrumentedFiles,omitempty"`
	ProbeMode           bool                          `json:"probeMode,omitempty"`
	Reads               []string                      `json:"reads"`
	Outputs             []string                      `json:"outputs"`
	ClosedPorts         []string                      `json:"closedPorts"`
	UnresolvedHosts     []string                      `json:"unresolvedHosts"`
	EnvReads            []string                      `json:"envReads"`
	UncacheableReasons  []string                      `json:"uncacheableReasons"`
	UncacheableEvidence []cache.UncacheableEvidence   `json:"uncacheableEvidence,omitempty"`
	StaticOnly          bool                          `json:"staticOnly"`
	SharedProcess       bool                          `json:"sharedProcess"`
	CollectedCount      int                           `json:"collectedCount,omitempty"`
	CollectSkipped      bool                          `json:"collectSkipped,omitempty"`
	CollectError        bool                          `json:"collectError,omitempty"`
	Warnings            []pluginWarningRecord         `json:"warnings,omitempty"`
}

type pluginWarningRecord struct {
	Location    string `json:"location,omitempty"`
	Message     string `json:"message"`
	NodeID      string `json:"nodeid,omitempty"`
	Filename    string `json:"filename,omitempty"`
	Lineno      int    `json:"lineno,omitempty"`
	ChildConfig bool   `json:"childConfig,omitempty"`
}

type pluginWarningsRecord struct {
	TotalWarnings                int                   `json:"totalWarnings"`
	SessionWarnings              []cache.CachedWarning `json:"sessionWarnings,omitempty"`
	ParentPostforkConfigWarnings []cache.CachedWarning `json:"parentPostforkConfigWarnings,omitempty"`
}

type pluginSessionRecord struct {
	Session           bool                 `json:"session"`
	Modules           []string             `json:"modules"`
	Reads             []string             `json:"reads"`
	EnvReads          []string             `json:"envReads"`
	ExecutedFuncs     []pluginExecutedFunc `json:"executedFuncs,omitempty"`
	ProbeMode         bool                 `json:"probeMode,omitempty"`
	InstrumentedFiles []string             `json:"instrumentedFiles,omitempty"`
}

type persistRequest struct {
	env            *runEnv
	misses         []*targetState
	recDir         string
	wallMs         int64
	runCnt         int
	window         *runWindow
	sessionWarnKey string
	stdout         io.Writer
	stderr         io.Writer
}

type resultTally struct {
	passed   int
	failed   int
	skipped  int
	xfailed  int
	xpassed  int
	warnings int
	errors   int
}

type persistTaskKind uint8

const (
	taskSaveFailed persistTaskKind = iota
	taskSaveUncacheable
	taskSavePassed
)

const maxUncacheableEvidence = 10

type persistTask struct {
	kind     persistTaskKind
	req      persistTargetReq
	durMs    int64
	reason   string
	evidence []cache.UncacheableEvidence
}

func persistRunResults(req persistRequest) (resultTally, error) {
	var total resultTally
	zygote := loadZygoteRecord(req.recDir)
	fileRecs, sessRecs, err := loadPluginRecords(req.recDir)
	if err != nil {
		return total, err
	}

	// Build shared session deps from zygote.json and any shared-process session-*.json.
	// Functions executed before any test file exists (zygote, or <session> in
	// shared-process mode) join every file's key.
	var sessionDeps []string
	var sessionEnv []string
	var sessionFuncs []cache.ExecutedFunc
	var sessionInstrumented []string
	var sessionProbeMode bool
	if zygote != nil {
		sessionDeps = append(sessionDeps, zygote.Modules...)
		sessionDeps = append(sessionDeps, zygote.Reads...)
		sessionEnv = append(sessionEnv, zygote.EnvReads...)
		sessionFuncs = append(sessionFuncs, pluginFuncsToCache(zygote.ExecutedFuncs)...)
		if zygote.ProbeMode {
			sessionProbeMode = true
			sessionInstrumented = append(sessionInstrumented, zygote.InstrumentedFiles...)
		}
		noteZygoteFallback(req.env, zygote)
		if debugKeysEnabled() && req.env != nil {
			req.env.zygoteDebug = &debugZygoteInfo{
				Present:           true,
				Modules:           append([]string(nil), zygote.Modules...),
				Reads:             append([]string(nil), zygote.Reads...),
				EnvReads:          append([]string(nil), zygote.EnvReads...),
				ExecutedFuncs:     pluginFuncsToCache(zygote.ExecutedFuncs),
				ProbeMode:         zygote.ProbeMode,
				InstrumentedFiles: append([]string(nil), zygote.InstrumentedFiles...),
				Threads:           zygote.Threads,
				OpenSockets:       zygote.OpenSockets,
				FellBack:          zygote.FellBack,
				FallbackReason:    zygote.FallbackReason,
			}
		}
	}
	for _, sr := range sessRecs {
		sessionDeps = append(sessionDeps, sr.Modules...)
		sessionDeps = append(sessionDeps, sr.Reads...)
		sessionEnv = append(sessionEnv, sr.EnvReads...)
		sessionFuncs = append(sessionFuncs, pluginFuncsToCache(sr.ExecutedFuncs)...)
		if sr.ProbeMode {
			sessionProbeMode = true
			sessionInstrumented = append(sessionInstrumented, sr.InstrumentedFiles...)
		}
		if debugKeysEnabled() && req.env != nil {
			if req.env.zygoteDebug == nil {
				req.env.zygoteDebug = &debugZygoteInfo{}
			}
			req.env.zygoteDebug.SessionModules = append(req.env.zygoteDebug.SessionModules, sr.Modules...)
			req.env.zygoteDebug.SessionReads = append(req.env.zygoteDebug.SessionReads, sr.Reads...)
			req.env.zygoteDebug.SessionEnvReads = append(req.env.zygoteDebug.SessionEnvReads, sr.EnvReads...)
		}
	}

	shareMs := req.wallMs / int64(maxInt(req.runCnt, 1))
	sumDurMs := sumRecordedDurations(fileRecs)

	searchRoots := buildImportSearchRoots(req.env.proj)
	resolver := pyimports.NewResolver(pyimports.Options{
		RepoRoot:    req.env.proj.RepoRoot,
		SearchRoots: searchRoots,
	})
	noteKnownImports(resolver, req.env)
	postMemo := newHashMemo()

	// Tally all executed files (including excluded files, if any) and enqueue persistence tasks.
	missByReal := make(map[string]*targetState, len(req.misses))
	for _, st := range req.misses {
		missByReal[resolveRealPath(st.absPath)] = st
	}

	wRec := loadWarningsRecord(req.recDir)
	parentSFKeys := warningKeySet(wRec)

	tasks := make([]persistTask, 0, len(fileRecs))
	for absPath, grp := range fileRecs {
		if isUncollectedCandidate(grp) {
			continue
		}
		merged := mergeFileRecordsFiltered(grp, parentSFKeys)
		total.passed += merged.testsPassed
		total.failed += merged.testsFailed
		total.skipped += merged.testsSkipped
		total.xfailed += merged.testsXFailed
		total.xpassed += merged.testsXPassed
		total.errors += merged.testsErrors

		st, ok := missByReal[absPath]
		if !ok && len(grp) > 0 {
			for _, cand := range req.misses {
				if relSlashPath(req.env.proj.RepoRoot, cand.absPath) == grp[0].File {
					st = cand
					ok = true
					break
				}
			}
		}
		if !ok {
			continue
		}
		markRevalidatedOutput(req.stdout, st)

		if !merged.allPassed || merged.missingTests {
			if st.revalidating && st.hit != nil && st.hit.Passed && inputsUnchanged(req.env, st) {
				failed := failedNodeIDs(merged)
				if err := quarantineStaleTest(quarantineRequest{
					env: req.env, st: st, failedTests: failed, stderr: req.stderr,
				}); err != nil && req.stderr != nil {
					fmt.Fprintf(req.stderr, "ptc: warning: failed to record quarantine for %s: %v\n", st.relPath, err)
				}
			}
			tasks = append(tasks, persistTask{
				kind:   taskSaveFailed,
				req:    persistTargetReq{env: req.env, st: st},
				durMs:  merged.durationMs,
				reason: merged.uncacheableReason,
			})
			continue
		}
		if st.quarantined {
			// A quarantined file runs for real and is never stored, even when it passes.
			continue
		}

		// Record duration even if uncacheable so slowest-first ordering learns from it.
		if req.env.proj.Python.HasOrderRandomizer {
			reason := "order-randomizing plugin active: " + req.env.proj.Python.OrderRandomizerName
			tasks = append(tasks, persistTask{
				kind:     taskSaveUncacheable,
				req:      persistTargetReq{env: req.env, st: st},
				durMs:    merged.durationMs,
				reason:   reason,
				evidence: []cache.UncacheableEvidence{{Reason: reason, Detail: req.env.proj.Python.OrderRandomizerName}},
			})
			continue
		}
		if merged.uncacheableReason != "" {
			tasks = append(tasks, persistTask{
				kind:     taskSaveUncacheable,
				req:      persistTargetReq{env: req.env, st: st},
				durMs:    merged.durationMs,
				reason:   merged.uncacheableReason,
				evidence: merged.uncacheableEvidence,
			})
			continue
		}

		tasks = append(tasks, persistTask{
			kind: taskSavePassed,
			req: persistTargetReq{
				env:                 req.env,
				st:                  st,
				merged:              merged,
				sessionDeps:         sessionDeps,
				sessionEnv:          sessionEnv,
				sessionFuncs:        sessionFuncs,
				sessionProbeMode:    sessionProbeMode,
				sessionInstrumented: sessionInstrumented,
				resolver:            resolver,
				postMemo:            postMemo,
				shareMs:             shareMs,
				wallShare:           calcWallShare(req.wallMs, sumDurMs, shareMs, merged.durationMs),
				window:              req.window,
			},
		})
	}

	if err := runPersistTasks(tasks); err != nil {
		return total, err
	}
	if wRec != nil {
		total.warnings = wRec.TotalWarnings
		if req.sessionWarnKey != "" && req.env != nil && req.env.store != nil {
			_ = req.env.store.SaveSessionWarnings(cache.SessionWarningsRecord{
				Key:      req.sessionWarnKey,
				Warnings: wRec.SessionWarnings,
			})
		}
	}
	return total, nil
}

func runPersistTasks(tasks []persistTask) error {
	if len(tasks) == 0 {
		return nil
	}
	workers := minInt(maxInt(runtime.GOMAXPROCS(0), 1), 8)
	if workers > len(tasks) {
		workers = len(tasks)
	}
	if workers <= 1 {
		for _, t := range tasks {
			if err := execPersistTask(t); err != nil {
				return err
			}
		}
		return nil
	}

	ch := make(chan persistTask, len(tasks))
	for _, t := range tasks {
		ch <- t
	}
	close(ch)

	var (
		wg       sync.WaitGroup
		errMu    sync.Mutex
		firstErr error
	)
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			for t := range ch {
				if err := execPersistTask(t); err != nil {
					errMu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					errMu.Unlock()
				}
			}
		}()
	}
	wg.Wait()
	return firstErr
}

func execPersistTask(t persistTask) error {
	switch t.kind {
	case taskSaveFailed:
		_ = saveFailedMeta(t.req.env, t.req.st, t.durMs, t.reason)
		return nil
	case taskSaveUncacheable:
		_ = saveUncacheableMeta(t.req.env, t.req.st, t.durMs, t.reason, t.evidence)
		return nil
	case taskSavePassed:
		return persistPassedTarget(t.req)
	default:
		return nil
	}
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func isUncollectedCandidate(recs []pluginFileRecord) bool {
	if len(recs) == 0 {
		return false
	}
	for _, r := range recs {
		if r.Crashed || r.CollectError || r.CollectSkipped || r.CollectedCount > 0 || len(r.Tests) > 0 || len(r.Errors) > 0 {
			return false
		}
	}
	return true
}

type mergedFileResult struct {
	allPassed           bool
	missingTests        bool
	testsPassed         int
	testsFailed         int
	testsSkipped        int
	testsXFailed        int
	testsXPassed        int
	testsErrors         int
	testsTotal          int
	tests               []cache.CachedTest
	warnings            []cache.CachedWarning
	durationMs          int64
	output              string
	deps                []string
	subprocImports      []string
	envVars             []string
	executedFuncs       []cache.ExecutedFunc
	instrumentedFiles   []string
	probeMode           bool
	uncacheableReason   string
	uncacheableEvidence []cache.UncacheableEvidence
	staticOnly          bool
	sharedProcess       bool
}

type warningDedupKey struct {
	message  string
	filename string
	lineno   int
}

func warningKeySet(wRec *pluginWarningsRecord) map[warningDedupKey]struct{} {
	if wRec == nil || len(wRec.ParentPostforkConfigWarnings) == 0 {
		return nil
	}
	out := make(map[warningDedupKey]struct{}, len(wRec.ParentPostforkConfigWarnings))
	for _, w := range wRec.ParentPostforkConfigWarnings {
		out[warningDedupKey{message: w.Message, filename: w.Filename, lineno: w.Lineno}] = struct{}{}
	}
	return out
}

func filterPluginWarnings(raw []pluginWarningRecord, parentCfg map[warningDedupKey]struct{}) []cache.CachedWarning {
	if len(raw) == 0 {
		return nil
	}
	out := make([]cache.CachedWarning, 0, len(raw))
	for _, w := range raw {
		if w.ChildConfig && len(parentCfg) > 0 {
			if _, dup := parentCfg[warningDedupKey{message: w.Message, filename: w.Filename, lineno: w.Lineno}]; dup {
				continue
			}
		}
		out = append(out, cache.CachedWarning{
			Location: w.Location,
			Message:  w.Message,
			NodeID:   w.NodeID,
			Filename: w.Filename,
			Lineno:   w.Lineno,
		})
	}
	return out
}

func extractUncollectedWarnings(fileRecs map[string][]pluginFileRecord, wRec *pluginWarningsRecord) map[string][]cache.CachedWarning {
	if len(fileRecs) == 0 {
		return nil
	}
	parentSF := warningKeySet(wRec)
	out := make(map[string][]cache.CachedWarning)
	for absPath, grp := range fileRecs {
		if !isUncollectedCandidate(grp) {
			continue
		}
		var warns []cache.CachedWarning
		for _, r := range grp {
			warns = append(warns, filterPluginWarnings(r.Warnings, parentSF)...)
		}
		if len(warns) > 0 {
			out[absPath] = warns
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func mergeFileRecords(recs []pluginFileRecord) mergedFileResult {
	return mergeFileRecordsFiltered(recs, nil)
}

func mergeFileRecordsFiltered(recs []pluginFileRecord, parentSF map[warningDedupKey]struct{}) mergedFileResult {
	res := mergedFileResult{
		allPassed: true,
	}
	tests := make(map[string]string)
	reasons := make(map[string]string)
	locations := make(map[string]pluginTestLocation)
	var orderedExpected []string
	expectedSet := make(map[string]struct{})
	errorSet := make(map[string]struct{})
	depSet := make(map[string]struct{})
	subprocImportSet := make(map[string]struct{})
	outputSet := make(map[string]struct{})
	envSet := make(map[string]struct{})
	funcSet := make(map[string]cache.ExecutedFunc)
	var instSet map[string]struct{}
	instInit := false
	var reasonSet []string
	var rawEvidence []cache.UncacheableEvidence
	var outputsText []string
	crashed := false

	for _, r := range recs {
		if r.ProbeMode {
			res.probeMode = true
			curInst := make(map[string]struct{}, len(r.InstrumentedFiles))
			for _, f := range r.InstrumentedFiles {
				curInst[filepath.ToSlash(f)] = struct{}{}
			}
			if !instInit {
				instSet = curInst
				instInit = true
			} else {
				for f := range instSet {
					if _, ok := curInst[f]; !ok {
						delete(instSet, f)
					}
				}
			}
		}
		if r.Crashed {
			crashed = true
		}
		if r.DurationMs > res.durationMs {
			res.durationMs = r.DurationMs
		}
		if r.StaticOnly {
			res.staticOnly = true
		}
		if r.SharedProcess {
			res.sharedProcess = true
		}
		if r.Output != "" {
			outputsText = append(outputsText, r.Output)
		}
		for _, o := range r.Outputs {
			outputSet[o] = struct{}{}
		}
		for _, d := range r.CollectionImports {
			depSet[d] = struct{}{}
		}
		for _, d := range r.SubprocImports {
			slashed := filepath.ToSlash(d)
			depSet[slashed] = struct{}{}
			subprocImportSet[slashed] = struct{}{}
		}
		for _, d := range r.Reads {
			depSet[d] = struct{}{}
		}
		for _, d := range r.ClosedPorts {
			if _, ok := fingerprint.ParseClosedPort(d); ok {
				depSet[d] = struct{}{}
			}
		}
		for _, d := range r.UnresolvedHosts {
			if _, ok := fingerprint.ParseUnresolvedHost(d); ok {
				depSet[d] = struct{}{}
			}
		}
		for _, ef := range r.ExecutedFuncs {
			efFile := filepath.ToSlash(ef.File)
			depSet[efFile] = struct{}{}
			key := fmt.Sprintf("%s:%d:%s", efFile, ef.FirstLineno, ef.Qualname)
			funcSet[key] = cache.ExecutedFunc{
				File:        efFile,
				FirstLineno: ef.FirstLineno,
				Qualname:    ef.Qualname,
			}
		}
		for _, e := range r.EnvReads {
			envSet[e] = struct{}{}
		}
		for _, reason := range r.UncacheableReasons {
			reasonSet = append(reasonSet, reason)
		}
		if len(r.UncacheableEvidence) > 0 {
			rawEvidence = append(rawEvidence, r.UncacheableEvidence...)
		}
		for _, errKey := range r.Errors {
			errorSet[errKey] = struct{}{}
		}
		for _, nid := range r.ExpectedNodeids {
			if _, ok := expectedSet[nid]; !ok {
				expectedSet[nid] = struct{}{}
				orderedExpected = append(orderedExpected, nid)
			}
		}
		for nid, reason := range r.TestReasons {
			if reason != "" && reasons[nid] == "" {
				reasons[nid] = reason
			}
		}
		for nid, loc := range r.TestLocations {
			prevLoc := locations[nid]
			if prevLoc.Path == "" && loc.Path != "" {
				prevLoc.Path = loc.Path
			}
			if prevLoc.Lineno == 0 && loc.Lineno > 0 {
				prevLoc.Lineno = loc.Lineno
			}
			if prevLoc.Path != "" || prevLoc.Lineno > 0 {
				locations[nid] = prevLoc
			}
		}
		for nid, outcome := range r.Tests {
			prev := tests[nid]
			if outcome == "failed" || prev == "failed" {
				tests[nid] = "failed"
			} else if outcome == "xfailed" || prev == "xfailed" {
				tests[nid] = "xfailed"
			} else if outcome == "xpassed" || prev == "xpassed" {
				tests[nid] = "xpassed"
			} else if outcome == "skipped" || prev == "skipped" {
				tests[nid] = "skipped"
			} else {
				tests[nid] = outcome
			}
		}
		if len(r.Warnings) > 0 {
			res.warnings = append(res.warnings, filterPluginWarnings(r.Warnings, parentSF)...)
		}
	}

	// Outputs from any process for this file are excluded from reads unless also imported.
	for d := range outputSet {
		delete(depSet, d)
	}

	// Verify all expected tests in the file are present and none failed.
	for nid := range expectedSet {
		if _, ok := tests[nid]; !ok {
			res.missingTests = true
		}
	}
	for _, outcome := range tests {
		res.testsTotal++
		switch outcome {
		case "passed":
			res.testsPassed++
		case "skipped":
			res.testsSkipped++
		case "xfailed":
			res.testsXFailed++
		case "xpassed":
			res.testsXPassed++
		default:
			res.testsFailed++
			res.allPassed = false
		}
	}
	res.testsErrors = len(errorSet)
	if crashed && res.testsErrors == 0 {
		res.testsErrors = 1
	}
	if res.testsErrors > 0 || crashed {
		res.allPassed = false
	}
	if len(tests) == 0 && len(expectedSet) == 0 {
		// Collection error or empty test file: never cache as pass.
		res.allPassed = false
	}

	if len(reasonSet) > 0 {
		sort.Strings(reasonSet)
		res.uncacheableReason = strings.Join(dedupStrings(reasonSet), ", ")
	}
	res.uncacheableEvidence = dedupAndCapEvidence(rawEvidence, maxUncacheableEvidence)

	res.deps = mapKeysSorted(depSet)
	res.subprocImports = mapKeysSorted(subprocImportSet)
	res.instrumentedFiles = mapKeysSorted(instSet)
	res.envVars = mapKeysSorted(envSet)
	for _, k := range mapKeysSortedGeneric(funcSet) {
		res.executedFuncs = append(res.executedFuncs, funcSet[k])
	}
	res.tests = buildOrderedCachedTests(tests, reasons, locations, orderedExpected)
	res.output = formatMergedOutput(recs[0].File, tests, outputsText)
	return res
}

func buildOrderedCachedTests(tests, reasons map[string]string, locations map[string]pluginTestLocation, orderedExpected []string) []cache.CachedTest {
	if len(tests) == 0 {
		return nil
	}
	out := make([]cache.CachedTest, 0, len(tests))
	seen := make(map[string]struct{}, len(tests))
	for _, nid := range orderedExpected {
		if outcome, ok := tests[nid]; ok {
			seen[nid] = struct{}{}
			loc := locations[nid]
			out = append(out, cache.CachedTest{
				NodeID:   nid,
				Outcome:  outcome,
				Reason:   reasons[nid],
				SkipPath: loc.Path,
				Lineno:   loc.Lineno,
			})
		}
	}
	for _, nid := range mapKeysSortedGeneric(tests) {
		if _, ok := seen[nid]; ok {
			continue
		}
		loc := locations[nid]
		out = append(out, cache.CachedTest{
			NodeID:   nid,
			Outcome:  tests[nid],
			Reason:   reasons[nid],
			SkipPath: loc.Path,
			Lineno:   loc.Lineno,
		})
	}
	return out
}

func formatMergedOutput(relFile string, tests map[string]string, outputsText []string) string {
	if len(outputsText) == 1 {
		return outputsText[0]
	}
	var marks strings.Builder
	for _, nid := range mapKeysSortedGeneric(tests) {
		switch tests[nid] {
		case "passed":
			marks.WriteByte('.')
		case "skipped":
			marks.WriteByte('s')
		case "xfailed":
			marks.WriteByte('x')
		case "xpassed":
			marks.WriteByte('X')
		case "failed":
			marks.WriteByte('F')
		}
	}
	if marks.Len() == 0 {
		return relFile
	}
	return relFile + " " + marks.String()
}

type persistTargetReq struct {
	env                 *runEnv
	st                  *targetState
	merged              mergedFileResult
	sessionDeps         []string
	sessionEnv          []string
	sessionFuncs        []cache.ExecutedFunc
	sessionProbeMode    bool
	sessionInstrumented []string
	resolver            *pyimports.Resolver
	postMemo            *hashMemo
	shareMs             int64
	wallShare           int64
	window              *runWindow
}

func persistPassedTarget(in persistTargetReq) error {
	env := in.env
	st := in.st

	// Combine: static import closure + collection imports + zygote/session + reads + executed func files.
	seeds := append([]string{st.absPath}, st.conftestAbs...)
	staticDeps := in.resolver.ResolveClosure(seeds)

	relTest := relSlashPath(env.proj.RepoRoot, st.absPath)
	depSet := make(map[string]struct{})
	addDep := func(rel string) {
		rel = filepath.ToSlash(rel)
		if rel == "" || rel == "." || rel == relTest || strings.HasPrefix(rel, "..") {
			return
		}
		depSet[rel] = struct{}{}
	}
	for _, d := range staticDeps {
		addDep(d)
	}
	for _, d := range in.merged.deps {
		if _, ok := fingerprint.ParseClosedPort(d); ok {
			depSet[d] = struct{}{}
			continue
		}
		if _, ok := fingerprint.ParseUnresolvedHost(d); ok {
			depSet[d] = struct{}{}
			continue
		}
		addDep(d)
	}
	for _, d := range in.sessionDeps {
		addDep(d)
	}
	// A function that ran in the zygote or the <session> context lives in a
	// module this file may never have imported itself. It still joins the key,
	// so that module has to be a dep or HashVariantDeps never sees its body.
	executed := mergeExecuted(in.sessionFuncs, in.merged.executedFuncs)
	for _, ef := range executed {
		addDep(ef.File)
	}
	// On 3.12+ every conftest stays in the dep list so HashVariantDeps can
	// attach the bodies this file executed. The skeleton is already in
	// baseKey. [static] records (and <3.12 where conftestBaseHash hashed whole)
	// hash the whole file there and drop it here.
	if !in.merged.staticOnly && env.cfg.NormalizeHash && (env.proj.Python.PythonVersion == "" || pythonAtLeast(env.proj.Python.PythonVersion, 3, 12)) {
		for _, cf := range st.conftests {
			addDep(cf.Path)
		}
	} else {
		for _, cf := range st.conftests {
			delete(depSet, cf.Path)
		}
	}

	probeMode := in.merged.probeMode || in.sessionProbeMode
	var instrumentedFiles []string
	if probeMode {
		instMap := make(map[string]struct{}, len(in.merged.instrumentedFiles)+len(in.sessionInstrumented))
		for _, f := range in.merged.instrumentedFiles {
			instMap[filepath.ToSlash(f)] = struct{}{}
		}
		for _, f := range in.sessionInstrumented {
			instMap[filepath.ToSlash(f)] = struct{}{}
		}
		instrumentedFiles = mapKeysSorted(instMap)
	}
	var wholeFileDeps []string
	if len(in.merged.subprocImports) > 0 {
		wholeMap := make(map[string]struct{}, len(in.merged.subprocImports))
		for _, f := range in.merged.subprocImports {
			sl := filepath.ToSlash(f)
			if _, inDep := depSet[sl]; inDep {
				wholeMap[sl] = struct{}{}
			}
		}
		wholeFileDeps = mapKeysSorted(wholeMap)
	}

	allDeps := mapKeysSorted(depSet)
	wholeHashes, ok := env.hashDepPathsWithMemo(in.postMemo, allDeps)
	if !ok {
		return nil
	}

	// Change detection compares whole-file hashes: a body edit must still
	// be noticed as "changed during the run" even when this file did not
	// execute that function.
	if reason := in.window.rejectModule(env, st, wholeHashes, in.postMemo); reason != "" {
		return saveUncacheableMeta(env, st, in.merged.durationMs, reason, []cache.UncacheableEvidence{{Reason: reason}})
	}

	variant := cache.DepVariant{
		Deps:              allDeps,
		ExecutedFuncs:     executed,
		StaticOnly:        in.merged.staticOnly,
		ProbeMode:         probeMode,
		InstrumentedFiles: instrumentedFiles,
		WholeFileDeps:     wholeFileDeps,
	}
	depHashes, ok := env.hashVariantDeps(in.postMemo, variant)
	if !ok {
		return nil
	}

	envSet := make(map[string]struct{})
	for _, e := range in.merged.envVars {
		envSet[e] = struct{}{}
	}
	for _, e := range in.sessionEnv {
		envSet[e] = struct{}{}
	}
	allEnvs := mapKeysSorted(envSet)
	envPairs := fingerprint.LookupEnvPairsWithRuntime(allEnvs, env.runtimeDir())

	fullKey := fingerprint.ComputeFullKey(fingerprint.FullKeyInputs{
		BaseKey:    st.baseKey,
		Deps:       depHashes,
		Envs:       envPairs,
		StaticOnly: in.merged.staticOnly,
	})
	if debugKeysEnabled() {
		st.debugPersistFullKey = fullKey
		st.debugPersistFullInputs = buildDebugFullKeyInputs("persist", st.baseKey, variant, depHashes, envPairs, env.zygoteDebug)
		if st.fullKey == "" {
			st.fullKey = fullKey
		}
		if st.debugFullInputs == nil {
			st.debugFullInputs = st.debugPersistFullInputs
		}
	}

	skeleton, bodies := segmentRecordsWithOptions(env, relTest, st.fileHash, wholeHashes, executed, in.merged.staticOnly, probeMode, instrumentedFiles, wholeFileDeps)

	if err := env.store.SaveDeps(cache.DepRecord{
		BaseKey:           st.baseKey,
		TestFile:          relTest,
		Deps:              allDeps,
		EnvVars:           allEnvs,
		ExecutedFuncs:     executed,
		Skeleton:          skeleton,
		Bodies:            bodies,
		StaticOnly:        in.merged.staticOnly,
		ProbeMode:         probeMode,
		InstrumentedFiles: instrumentedFiles,
		WholeFileDeps:     wholeFileDeps,
		UpdatedAt:         time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		return err
	}

	dur := maxInt64(in.merged.durationMs, in.shareMs)
	if err := env.store.SaveEntry(cache.Entry{
		BaseKey:       st.baseKey,
		FullKey:       fullKey,
		Runner:        "pytest",
		TestFile:      st.relPath,
		Passed:        true,
		DurationMs:    dur,
		WallShareMs:   in.wallShare,
		TestsPassed:   in.merged.testsPassed,
		TestsFailed:   0,
		TestsSkipped:  in.merged.testsSkipped,
		TestsXFailed:  in.merged.testsXFailed,
		TestsXPassed:  in.merged.testsXPassed,
		TestsTotal:    in.merged.testsTotal,
		Tests:         in.merged.tests,
		Warnings:      in.merged.warnings,
		Output:        in.merged.output,
		StaticOnly:    in.merged.staticOnly,
		SharedProcess: in.merged.sharedProcess,
		Deps:          filterNegativeDeps(depHashes),
		CreatedAt:     time.Now().UTC(),
	}); err != nil {
		return err
	}

	meta := cache.TestFileMeta{
		TestFile:        relTest,
		BaseKey:         st.baseKey,
		FullKey:         fullKey,
		Passed:          true,
		LastDurationMs:  dur,
		UpdatedAt:       time.Now().UTC(),
		LastPassFullKey: fullKey,
		LastPassDeps:    depHashes,
		LastPassEnv:     envSnapshots(envPairs),
	}
	if err := env.store.SaveTestMeta(meta); err != nil {
		return err
	}
	// The index write is once, at the end of the run. This record is what
	// that write publishes: the variants just stored, and this fullKey.
	stored, err := env.store.LoadDeps(st.baseKey)
	if err != nil || stored == nil {
		env.noteIndexMiss()
		return nil
	}
	env.queueIndexUpdate(st.baseKey, cache.IndexPendingBase{
		TestFile: relTest,
		Variants: stored.Variants(),
		FullKeys: []string{fullKey},
		Meta:     &meta,
	})
	return nil
}

func filterNegativeDeps(deps []cache.DepHash) []cache.DepHash {
	var out []cache.DepHash
	for _, d := range deps {
		if _, ok := fingerprint.ParseClosedPort(d.Path); ok {
			out = append(out, d)
			continue
		}
		if _, ok := fingerprint.ParseUnresolvedHost(d.Path); ok {
			out = append(out, d)
		}
	}
	return out
}

func envSnapshots(pairs []fingerprint.EnvPair) []cache.EnvSnapshot {
	if len(pairs) == 0 {
		return nil
	}
	out := make([]cache.EnvSnapshot, len(pairs))
	for i, p := range pairs {
		out[i] = cache.EnvSnapshot{Key: p.Key, Value: p.Value, Set: p.Set}
	}
	return out
}

// mergeExecuted unions functions executed before any test file existed
// (zygote, or <session> in shared-process mode) with the functions this
// file executed. Both sets join the key through HashVariantDeps.
func mergeExecuted(session, file []cache.ExecutedFunc) []cache.ExecutedFunc {
	seen := make(map[string]struct{}, len(session)+len(file))
	out := make([]cache.ExecutedFunc, 0, len(session)+len(file))
	for _, ef := range append(append([]cache.ExecutedFunc{}, session...), file...) {
		key := filepath.ToSlash(ef.File) + "\x00" + ef.Qualname
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		ef.File = filepath.ToSlash(ef.File)
		out = append(out, ef)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].File != out[j].File {
			return out[i].File < out[j].File
		}
		return out[i].Qualname < out[j].Qualname
	})
	return out
}

func pluginFuncsToCache(in []pluginExecutedFunc) []cache.ExecutedFunc {
	if len(in) == 0 {
		return nil
	}
	out := make([]cache.ExecutedFunc, 0, len(in))
	for _, ef := range in {
		out = append(out, cache.ExecutedFunc{
			File:        filepath.ToSlash(ef.File),
			FirstLineno: ef.FirstLineno,
			Qualname:    ef.Qualname,
		})
	}
	return out
}

// segmentRecords fills the diagnostic skeleton and bodies maps stored in the
// dep record. The key itself is recomputed by HashVariantDeps; these maps
// must show the same rule so an inspection of the record matches the key.
//
// On 3.12+ every repo .py dep that segments cleanly stores its skeleton hash,
// including a module this file executed nothing in. Whole-file hashes stay
// for the test file, conftest.py, [static] records, a segment error
// (duplicate qualname included), and an executed qualname with no matching
// body. Body entries are only the functions that were executed.
func segmentRecords(env *runEnv, relTest, testHash string, whole []cache.DepHash, executed []cache.ExecutedFunc, staticOnly bool) (map[string]string, map[string]string) {
	return segmentRecordsWithOptions(env, relTest, testHash, whole, executed, staticOnly, false, nil, nil)
}

func segmentRecordsWithOptions(env *runEnv, relTest, testHash string, whole []cache.DepHash, executed []cache.ExecutedFunc, staticOnly, probeMode bool, instrumentedFiles, wholeFileDeps []string) (map[string]string, map[string]string) {
	wholeByPath := make(map[string]string, len(whole)+1)
	wholeByPath[relTest] = testHash
	skeleton := make(map[string]string, len(whole))
	paths := make([]string, 0, len(whole))
	for _, dh := range whole {
		wholeByPath[dh.Path] = dh.Hash
		if _, isClosed := fingerprint.ParseClosedPort(dh.Path); isClosed {
			continue
		}
		if _, unresolved := fingerprint.ParseUnresolvedHost(dh.Path); unresolved {
			continue
		}
		paths = append(paths, dh.Path)
		if fingerprint.IsNormalizableExt(dh.Path) {
			skeleton[dh.Path] = dh.Hash
		}
	}
	bodies := make(map[string]string, len(executed))
	bodyKey := func(file, qual string) string {
		if qual == "" {
			return file
		}
		return file + "\x00" + qual
	}
	if staticOnly || !env.cfg.NormalizeHash {
		for _, ef := range executed {
			if h, exists := wholeByPath[ef.File]; exists {
				bodies[bodyKey(ef.File, ef.Qualname)] = h
			}
		}
		return skeleton, bodies
	}

	var instSet map[string]bool
	if probeMode {
		instSet = make(map[string]bool, len(instrumentedFiles))
		for _, f := range instrumentedFiles {
			instSet[filepath.ToSlash(f)] = true
		}
	}
	var wholeSet map[string]bool
	if len(wholeFileDeps) > 0 {
		wholeSet = make(map[string]bool, len(wholeFileDeps))
		for _, f := range wholeFileDeps {
			wholeSet[filepath.ToSlash(f)] = true
		}
	}

	execByFile := make(map[string][]cache.ExecutedFunc)
	for _, ef := range executed {
		execByFile[ef.File] = append(execByFile[ef.File], ef)
	}
	for _, rel := range paths {
		if _, recorded := skeleton[rel]; !recorded {
			continue
		}
		wholeHash := wholeByPath[rel]
		funcs := execByFile[rel]
		if !fingerprint.IsNormalizableExt(rel) || fingerprint.IsTestFile(rel) ||
			(probeMode && !instSet[rel]) || (wholeSet != nil && wholeSet[rel]) {
			writeWholeBodies(bodies, bodyKey, rel, wholeHash, funcs)
			continue
		}
		// Facts noted while hashing this dep already hold the skeleton and
		// the bodies. Reading the file again, once per target, is the
		// persist cost. The 2s window does not apply: those facts were
		// computed from this run's read.
		if env.segments != nil {
			if facts, ok := env.segments.Facts(rel); ok && facts.SkeletonHash != "" && !facts.DuplicateQual {
				skeleton[rel] = facts.SkeletonHash
				unmatched := false
				byQual := map[string]string{}
				for _, b := range facts.Bodies {
					byQual[b.Qual] = b.Hash
				}
				for _, ef := range funcs {
					if fingerprint.IsNonBodyQual(ef.Qualname) {
						continue
					}
					h, found := byQual[ef.Qualname]
					if !found {
						unmatched = true
						break
					}
					bodies[bodyKey(rel, ef.Qualname)] = h
				}
				if !unmatched {
					continue
				}
			}
		}
		src, err := fingerprint.ReadRepoFile(env.proj.RepoRoot, rel, env.segments)
		if err != nil {
			writeWholeBodies(bodies, bodyKey, rel, wholeHash, funcs)
			continue
		}
		seg, err := env.segments.Segment(rel, src)
		if err != nil {
			writeWholeBodies(bodies, bodyKey, rel, wholeHash, funcs)
			continue
		}
		byQual := seg.BodyByQual()
		unmatched := false
		for _, ef := range funcs {
			if fingerprint.IsNonBodyQual(ef.Qualname) {
				continue
			}
			if _, found := byQual[ef.Qualname]; !found {
				unmatched = true
				break
			}
		}
		if unmatched {
			// An executed function with no body: the key falls back to the
			// whole-file hash, so the stored skeleton must too.
			writeWholeBodies(bodies, bodyKey, rel, wholeHash, funcs)
			continue
		}
		skeleton[rel] = seg.SkeletonHash
		for _, ef := range funcs {
			if fingerprint.IsNonBodyQual(ef.Qualname) {
				continue
			}
			bodies[bodyKey(rel, ef.Qualname)] = byQual[ef.Qualname].Hash
		}
	}
	return skeleton, bodies
}

func writeWholeBodies(bodies map[string]string, bodyKey func(file, qual string) string, rel, wholeHash string, funcs []cache.ExecutedFunc) {
	for _, ef := range funcs {
		if fingerprint.IsNonBodyQual(ef.Qualname) {
			continue
		}
		if wholeHash != "" {
			bodies[bodyKey(rel, ef.Qualname)] = wholeHash
		}
	}
}

func saveUncacheableMeta(env *runEnv, st *targetState, durMs int64, reason string, evidence []cache.UncacheableEvidence) error {
	relTest := relSlashPath(env.proj.RepoRoot, st.absPath)
	meta := cache.TestFileMeta{
		TestFile:            relTest,
		BaseKey:             st.baseKey,
		Passed:              true,
		LastDurationMs:      durMs,
		UncacheableReason:   reason,
		UncacheableEvidence: dedupAndCapEvidence(evidence, maxUncacheableEvidence),
		UpdatedAt:           time.Now().UTC(),
	}
	if err := env.store.SaveTestMeta(meta); err != nil {
		return err
	}
	env.queueIndexMeta(st.baseKey, relTest, &meta)
	return nil
}

type evidenceDedupKey struct {
	reason     string
	nodeid     string
	address    string
	hasLoop    bool
	loopback   bool
	hasLocal   bool
	local      bool
	hasSelf    bool
	selfBound  bool
	executable string
	args       string
	detail     string
}

func dedupAndCapEvidence(items []cache.UncacheableEvidence, limit int) []cache.UncacheableEvidence {
	if len(items) == 0 || limit <= 0 {
		return nil
	}
	seen := make(map[evidenceDedupKey]struct{}, len(items))
	out := make([]cache.UncacheableEvidence, 0, minInt(len(items), limit))
	for _, it := range items {
		if it.Reason == "" {
			continue
		}
		k := evidenceDedupKey{
			reason:     it.Reason,
			nodeid:     it.NodeID,
			address:    it.Address,
			executable: it.Executable,
			args:       strings.Join(it.Args, "\x00"),
			detail:     it.Detail,
		}
		if it.Loopback != nil {
			k.hasLoop = true
			k.loopback = *it.Loopback
		}
		if it.Local != nil {
			k.hasLocal = true
			k.local = *it.Local
		}
		if it.SelfBound != nil {
			k.hasSelf = true
			k.selfBound = *it.SelfBound
		}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		cp := it
		if it.Loopback != nil {
			v := *it.Loopback
			cp.Loopback = &v
		}
		if it.Local != nil {
			v := *it.Local
			cp.Local = &v
		}
		if it.SelfBound != nil {
			v := *it.SelfBound
			cp.SelfBound = &v
		}
		if len(it.Args) > 0 {
			cp.Args = append([]string(nil), it.Args...)
		}
		out = append(out, cp)
		if len(out) >= limit {
			break
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// inputsUnchanged reports whether the file's current fullKey is the one its cached
// pass was stored under. A revalidation failure with a different key is a real miss,
// not a stale entry.
func inputsUnchanged(env *runEnv, st *targetState) bool {
	if st == nil || st.hit == nil || st.fullKey == "" {
		return false
	}
	return st.fullKey == st.hit.FullKey
}

func failedNodeIDs(merged mergedFileResult) []string {
	var out []string
	for _, t := range merged.tests {
		if t.Outcome == "failed" {
			out = append(out, t.NodeID)
		}
	}
	return out
}

func saveFailedMeta(env *runEnv, st *targetState, durMs int64, reason string) error {
	relTest := relSlashPath(env.proj.RepoRoot, st.absPath)
	prev := env.store.LoadTestMeta(relTest)
	meta := cache.TestFileMeta{
		TestFile:          relTest,
		BaseKey:           st.baseKey,
		FullKey:           st.fullKey,
		Passed:            false,
		LastDurationMs:    durMs,
		UncacheableReason: reason,
		UpdatedAt:         time.Now().UTC(),
	}
	if prev != nil {
		meta.LastPassFullKey = prev.LastPassFullKey
		meta.LastPassDeps = prev.LastPassDeps
		meta.LastPassEnv = prev.LastPassEnv
		if meta.LastDurationMs == 0 {
			meta.LastDurationMs = prev.LastDurationMs
		}
	}
	if err := env.store.SaveTestMeta(meta); err != nil {
		return err
	}
	env.queueIndexMeta(st.baseKey, relTest, &meta)
	return nil
}

// noteZygoteFallback records the shared-process fallback on the run log.
// The plugin already printed the reason to stderr; the log keeps it too.
func noteZygoteFallback(env *runEnv, zygote *zygoteRecord) {
	if env == nil || env.trace == nil || zygote == nil || !zygote.FellBack {
		return
	}
	detail := zygote.FallbackReason
	if detail == "" {
		detail = fmt.Sprintf("threads=%d sockets=%d", zygote.Threads, zygote.OpenSockets)
	}
	env.trace.AddAnomaly(runlog.AnomalyZygoteFallback, detail)
}

func loadZygoteRecord(recDir string) *zygoteRecord {
	data, err := os.ReadFile(filepath.Join(recDir, "zygote.json"))
	if err != nil {
		return nil
	}
	var rec zygoteRecord
	if json.Unmarshal(data, &rec) != nil {
		return nil
	}
	return &rec
}

func loadWarningsRecord(recDir string) *pluginWarningsRecord {
	entries, err := os.ReadDir(recDir)
	if err != nil {
		return nil
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasPrefix(name, "warnings-") || !strings.HasSuffix(name, ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(recDir, name))
		if err != nil {
			continue
		}
		var rec pluginWarningsRecord
		if json.Unmarshal(data, &rec) == nil {
			return &rec
		}
	}
	return nil
}

func loadPluginRecords(recDir string) (map[string][]pluginFileRecord, []pluginSessionRecord, error) {
	entries, err := os.ReadDir(recDir)
	if err != nil {
		return nil, nil, fmt.Errorf("read records dir: %w", err)
	}
	files := make(map[string][]pluginFileRecord)
	var sessions []pluginSessionRecord
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".json") || name == "zygote.json" || strings.HasPrefix(name, "warnings-") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(recDir, name))
		if err != nil {
			continue
		}
		if strings.HasPrefix(name, "session-") {
			var sr pluginSessionRecord
			if json.Unmarshal(data, &sr) == nil && sr.Session {
				sessions = append(sessions, sr)
			}
			continue
		}
		var fr pluginFileRecord
		if json.Unmarshal(data, &fr) == nil && fr.File != "" {
			abs := resolveRealPath(fr.AbsFile)
			files[abs] = append(files[abs], fr)
		}
	}
	return files, sessions, nil
}

func buildImportSearchRoots(proj ProjectInfo) []string {
	var roots []string
	roots = append(roots, proj.ProjectRoot)
	roots = append(roots, proj.PytestCfg.PythonPath...)
	roots = append(roots, proj.Python.EditableSearchRoots...)
	roots = append(roots, proj.RepoRoot)
	return roots
}

func sumRecordedDurations(fileRecs map[string][]pluginFileRecord) int64 {
	var total int64
	for _, grp := range fileRecs {
		for _, r := range grp {
			total += r.DurationMs
		}
	}
	return total
}

func calcWallShare(wallMs, sumDurMs, shareMs, durMs int64) int64 {
	if sumDurMs <= 0 {
		return shareMs
	}
	return wallMs * durMs / sumDurMs
}

func dedupStrings(items []string) []string {
	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, it := range items {
		if _, ok := seen[it]; !ok {
			seen[it] = struct{}{}
			out = append(out, it)
		}
	}
	return out
}

func mapKeysSorted(m map[string]struct{}) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func mapKeysSortedGeneric[V any](m map[string]V) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
