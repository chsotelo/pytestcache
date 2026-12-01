package pytest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/chsotelo/pytestcache/internal/cache"
	"github.com/chsotelo/pytestcache/internal/config"
	"github.com/chsotelo/pytestcache/internal/fingerprint"
	"github.com/chsotelo/pytestcache/internal/integrate"
	"github.com/chsotelo/pytestcache/internal/lock"
)

type candidateFile struct {
	absPath   string
	relPath   string
	size      int64
	mtimeNano int64
}

// DiscoveryResult contains discovered test files and any passthrough exit code if collection failed.
type DiscoveryResult struct {
	Cacheable  []string
	Excluded   []string
	FromCache  bool
	ExitCode   int
	Collected0 bool
	// CollectionErrors is how many files a collect with ExitCode 2 refused.
	// The run prints pytest's report and then the same "N error in" summary
	// a collection error during the real run produces.
	CollectionErrors    int
	WarningCount        int
	UncollectedWarnings []cache.CachedWarning
}

// DiscoverTargets resolves the test files pytest would collect for the given args,
// caching the resolved list under discovery/<key>.json.
func DiscoverTargets(ctx context.Context, env *runEnv, workDir string, parsed ParsedArgs, stdout, stderr io.Writer) (DiscoveryResult, error) {
	return discoverTargets(ctx, env, workDir, parsed, stdout, stderr, true)
}

// discoverTargets is DiscoverTargets with write control. write=false reuses a
// cached list and does not refresh its timestamp; a miss still collects and
// stores the list, the same record `ptc pytest` would store.
func discoverTargets(ctx context.Context, env *runEnv, workDir string, parsed ParsedArgs, stdout, stderr io.Writer, write bool) (DiscoveryResult, error) {
	candidates, err := discoverCandidateFiles(env.proj.ProjectRoot, workDir, parsed.Positionals)
	if err != nil {
		return DiscoveryResult{ExitCode: 1}, err
	}

	// Collection hooks do not force a full re-collect. A zygote child already
	// runs every collection hook over its own file's items only, and a
	// partial --collect-only over the changed paths runs the same hooks for
	// those paths. A full re-collect happens when the discovery key changes.
	incremental := true
	discKey := computeDiscoveryKey(env, parsed, candidates, incremental)
	if rec := env.store.LoadDiscovery(discKey); usableDiscovery(rec, incremental) {
		res, err := reuseDiscovery(env, rec, candidates, discKey, write, incremental)
		if err == nil {
			return res, nil
		}
		if err != errDiscoveryStale {
			return res, err
		}
	}

	guard, err := lock.Acquire(filepath.Join(env.store.LocksDir(), "discover-"+discKey+".lock"), nil)
	if err != nil {
		return DiscoveryResult{ExitCode: 1}, fmt.Errorf("acquire discovery lock: %w", err)
	}
	defer guard.Release()

	if rec := env.store.LoadDiscovery(discKey); usableDiscovery(rec, incremental) {
		res, err := reuseDiscovery(env, rec, candidates, discKey, false, incremental)
		if err == nil {
			return res, nil
		}
		if err != errDiscoveryStale {
			return res, err
		}
	}

	// A record without per-candidate hashes was stored before incremental
	// discovery. It is not merged: the whole selection is collected once.
	if incremental {
		if rec := env.store.LoadDiscovery(discKey); rec != nil && len(rec.Candidates) > 0 {
			return collectChangedCandidates(ctx, env, workDir, parsed, candidates, rec, discKey, stdout, stderr)
		}
	}

	files, uncollected, exitCode, outBytes, errBytes, err := queryPytestCollectWithWarnings(ctx, env, workDir, parsed, nil, stderr)
	if err != nil && !isCollectionError(err) {
		if exitCode == 3 {
			writeCollectOutput(stdout, stderr, outBytes, errBytes)
			return DiscoveryResult{ExitCode: 3}, nil
		}
		return DiscoveryResult{ExitCode: 1}, err
	}
	res, ferr := finishFullCollectWithWarnings(env, workDir, parsed, discKey, candidates, files, uncollected, exitCode, outBytes, errBytes, collectionErrorCountOf(err), stdout, stderr)
	if ferr == nil && res.ExitCode == 2 && res.WarningCount == 0 {
		res.WarningCount = collectionWarningCountOf(err)
	}
	return res, ferr
}

// usableDiscovery is a stored list this run can trust without collecting.
// Incremental records also cover a selection that collected nothing: a later
// edit of a candidate is what brings items back, and that edit changes the
// stored content hash.
func usableDiscovery(rec *cache.DiscoveryRecord, incremental bool) bool {
	if rec == nil || !allFilesExist(rec.Files) {
		return false
	}
	if !incremental {
		return true
	}
	return len(rec.Candidates) > 0
}

func collectUncollectedCandidateWarnings(cands []cache.DiscoveryCandidate) []cache.CachedWarning {
	if len(cands) == 0 {
		return nil
	}
	sorted := append([]cache.DiscoveryCandidate(nil), cands...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Path < sorted[j].Path })
	var out []cache.CachedWarning
	for _, c := range sorted {
		if c.Collected || len(c.Warnings) == 0 {
			continue
		}
		out = append(out, c.Warnings...)
	}
	return out
}

func collectUncollectedStoredWarnings(kept []storedCandidate) []cache.CachedWarning {
	if len(kept) == 0 {
		return nil
	}
	sorted := append([]storedCandidate(nil), kept...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].relPath < sorted[j].relPath })
	var out []cache.CachedWarning
	for _, c := range sorted {
		if c.prev.Collected || len(c.prev.Warnings) == 0 {
			continue
		}
		out = append(out, c.prev.Warnings...)
	}
	return out
}

func reuseDiscovery(env *runEnv, rec *cache.DiscoveryRecord, candidates []candidateFile, discKey string, write, incremental bool) (DiscoveryResult, error) {
	files := rec.Files
	var uncollectedWarns []cache.CachedWarning
	if incremental {
		kept, stale, ok := splitChangedCandidates(env, rec, candidates)
		if !ok {
			return DiscoveryResult{}, errDiscoveryStale
		}
		// A removed candidate is a stale set: the stored record still names
		// it. splitChangedCandidates only sees the current candidates, so a
		// shorter list is handled here.
		if len(kept)+len(stale) != len(rec.Candidates) || len(stale) > 0 {
			return DiscoveryResult{}, errDiscoveryStale
		}
		files = collectedFromStored(env, kept)
		uncollectedWarns = collectUncollectedStoredWarnings(kept)
	} else {
		uncollectedWarns = collectUncollectedCandidateWarnings(rec.Candidates)
	}
	if write {
		env.store.TouchDiscovery(discKey)
	}
	if env != nil && env.discInputsDebug != nil {
		env.discInputsDebug.FromCache = true
	}
	if rec.ExitCode == 5 || len(files) == 0 {
		return DiscoveryResult{FromCache: true, ExitCode: 5, Collected0: true, UncollectedWarnings: uncollectedWarns}, nil
	}
	res := partitionDiscovered(env, files, true)
	res.UncollectedWarnings = uncollectedWarns
	return res, nil
}

// errDiscoveryStale means the stored candidate hashes cannot be applied as-is.
// The caller falls through to a collect. It is internal: discoverTargets
// never returns it.
var errDiscoveryStale = fmt.Errorf("discovery candidate set changed")

func collectChangedCandidates(ctx context.Context, env *runEnv, workDir string, parsed ParsedArgs, candidates []candidateFile, rec *cache.DiscoveryRecord, discKey string, stdout, stderr io.Writer) (DiscoveryResult, error) {
	kept, stale, ok := splitChangedCandidates(env, rec, candidates)
	if !ok {
		files, uncollected, exitCode, outBytes, errBytes, err := queryPytestCollectWithWarnings(ctx, env, workDir, parsed, nil, stderr)
		if err != nil && !isCollectionError(err) {
			if exitCode == 3 {
				writeCollectOutput(stdout, stderr, outBytes, errBytes)
				return DiscoveryResult{ExitCode: 3}, nil
			}
			return DiscoveryResult{ExitCode: 1}, err
		}
		res, ferr := finishFullCollectWithWarnings(env, workDir, parsed, discKey, candidates, files, uncollected, exitCode, outBytes, errBytes, collectionErrorCountOf(err), stdout, stderr)
		if ferr == nil && res.ExitCode == 2 && res.WarningCount == 0 {
			res.WarningCount = collectionWarningCountOf(err)
		}
		return res, ferr
	}
	if len(stale) == 0 {
		files := collectedFromStored(env, kept)
		uncollectedWarns := collectUncollectedStoredWarnings(kept)
		if len(files) == 0 {
			return DiscoveryResult{FromCache: true, ExitCode: 5, Collected0: true, UncollectedWarnings: uncollectedWarns}, nil
		}
		res := partitionDiscovered(env, files, true)
		res.UncollectedWarnings = uncollectedWarns
		return res, nil
	}

	paths := make([]string, len(stale))
	for i, c := range stale {
		paths[i] = c.relPath
	}
	files, uncollected, exitCode, outBytes, errBytes, err := queryPytestCollectWithWarnings(ctx, env, workDir, parsed, paths, stderr)
	if isCollectionError(err) {
		// The partial collect refused a file. That is the same failure a
		// full collect reports: pytest's report, exit 2, "N error in".
		res, ferr := finishFullCollectWithWarnings(env, workDir, parsed, discKey, candidates, nil, nil, exitCode, outBytes, errBytes, collectionErrorCountOf(err), stdout, stderr)
		if ferr == nil && res.ExitCode == 2 && res.WarningCount == 0 {
			res.WarningCount = collectionWarningCountOf(err)
		}
		return res, ferr
	}
	if err != nil {
		if exitCode == 3 {
			writeCollectOutput(stdout, stderr, outBytes, errBytes)
			return DiscoveryResult{ExitCode: 3}, nil
		}
		return DiscoveryResult{ExitCode: 1}, err
	}
	// --collect-only -q exits 5 when the named paths collect nothing (no
	// tests, or every item deselected). That is a successful partial collect:
	// those candidates leave the list. A crash or a pytest rejection cannot
	// be merged and falls back to collecting everything.
	if exitCode == 5 {
		exitCode = 0
		files = nil
	}
	if exitCode != 0 {
		writeCollectOutput(stdout, stderr, outBytes, errBytes)
		if collectCrashed(exitCode, outBytes, errBytes, candidates) {
			fallback := filterCandidatesByPositionals(workDir, parsed.Positionals, candidates)
			if len(fallback) > 0 {
				return partitionDiscovered(env, fallback, false), nil
			}
		}
		full, fullUncol, fullCode, fullOut, fullErr, fullErrGo := queryPytestCollectWithWarnings(ctx, env, workDir, parsed, nil, stderr)
		if fullErrGo != nil && !isCollectionError(fullErrGo) {
			if fullCode == 3 {
				writeCollectOutput(stdout, stderr, fullOut, fullErr)
				return DiscoveryResult{ExitCode: 3}, nil
			}
			return DiscoveryResult{ExitCode: 1}, fullErrGo
		}
		return finishFullCollectWithWarnings(env, workDir, parsed, discKey, candidates, full, fullUncol, fullCode, fullOut, fullErr, collectionErrorCountOf(fullErrGo), stdout, stderr)
	}
	fresh := map[string]struct{}{}
	for _, f := range files {
		fresh[f] = struct{}{}
	}
	merged := make([]cache.DiscoveryCandidate, 0, len(kept)+len(stale))
	for _, c := range kept {
		cand := cache.DiscoveryCandidate{
			Path:      c.relPath,
			Hash:      c.prev.Hash,
			Collected: c.prev.Collected,
		}
		if !c.prev.Collected && len(c.prev.Warnings) > 0 {
			cand.Warnings = c.prev.Warnings
		}
		merged = append(merged, cand)
	}
	for _, c := range stale {
		hash, hashErr := hashCandidateContent(env, c.candidateFile)
		if hashErr != nil || hash == "" {
			// Without a hash the next run could not tell an edit from a hit.
			// The partial collect already ran; do not start another one.
			return DiscoveryResult{ExitCode: 1}, fmt.Errorf("hash discovery candidate %s: %w", c.relPath, hashErr)
		}
		_, collected := fresh[c.absPath]
		cand := cache.DiscoveryCandidate{Path: c.relPath, Hash: hash, Collected: collected}
		if !collected && len(uncollected) > 0 {
			cand.Warnings = uncollected[c.absPath]
		}
		merged = append(merged, cand)
	}
	sort.Slice(merged, func(i, j int) bool { return merged[i].Path < merged[j].Path })
	var collected []string
	for _, c := range merged {
		if !c.Collected {
			continue
		}
		abs := filepath.Join(env.proj.ProjectRoot, filepath.FromSlash(c.Path))
		collected = append(collected, resolveRealPath(abs))
	}
	sort.Strings(collected)
	code := 0
	if len(collected) == 0 {
		code = 5
	}
	saveDiscoveryCandidates(env, discKey, merged, code)
	uncollectedWarns := collectUncollectedCandidateWarnings(merged)
	if code == 5 {
		return DiscoveryResult{ExitCode: 5, Collected0: true, UncollectedWarnings: uncollectedWarns}, nil
	}
	res := partitionDiscovered(env, collected, false)
	res.UncollectedWarnings = uncollectedWarns
	return res, nil
}

func finishFullCollect(env *runEnv, workDir string, parsed ParsedArgs, discKey string, candidates []candidateFile, files []string, exitCode int, outBytes, errBytes []byte, knownErrors int, stdout, stderr io.Writer) (DiscoveryResult, error) {
	return finishFullCollectWithWarnings(env, workDir, parsed, discKey, candidates, files, nil, exitCode, outBytes, errBytes, knownErrors, stdout, stderr)
}

func finishFullCollectWithWarnings(env *runEnv, workDir string, parsed ParsedArgs, discKey string, candidates []candidateFile, files []string, uncollected map[string][]cache.CachedWarning, exitCode int, outBytes, errBytes []byte, knownErrors int, stdout, stderr io.Writer) (DiscoveryResult, error) {
	// collectCrashed is a pytest that died before printing a report. A
	// finished parallel collect (exit 0 or 5, verdict in result.json) is
	// not that: its capture is empty because the children os._exit. Treating
	// it as a crash skips the candidate hashes and, on an empty selection,
	// runs the files instead of exiting 5.
	if collectCrashed(exitCode, outBytes, errBytes, candidates) {
		fallback := filterCandidatesByPositionals(workDir, parsed.Positionals, candidates)
		if len(fallback) > 0 {
			return partitionDiscovered(env, fallback, false), nil
		}
	}
	if exitCode == 5 {
		// "no tests collected". The record keeps every candidate hash so a
		// later edit of one file is a partial collect, not a full one.
		uncollectedWarns := saveCollectedWithWarnings(env, discKey, candidates, nil, 5, uncollected)
		writeCollectOutput(stdout, stderr, outBytes, errBytes)
		return DiscoveryResult{ExitCode: 5, Collected0: true, UncollectedWarnings: uncollectedWarns}, nil
	}
	if exitCode != 0 {
		// A collection error is a failed collect, not a selection. The
		// caller prints pytest's report and ptc's "N error in" summary.
		// Storing the file list would turn the next run into a hit of a
		// file pytest refused to collect.
		writeCollectOutput(stdout, stderr, outBytes, errBytes)
		n := knownErrors
		if n < 1 {
			n = countCollectionErrors(append(append([]byte(nil), outBytes...), errBytes...))
		}
		warnCount := 0
		if counts, ok := parseSummaryCounts(string(outBytes), false); ok {
			warnCount = counts["warning"] + counts["warnings"]
		}
		return DiscoveryResult{ExitCode: exitCode, CollectionErrors: n, WarningCount: warnCount}, nil
	}
	uncollectedWarns := saveCollectedWithWarnings(env, discKey, candidates, files, 0, uncollected)
	res := partitionDiscovered(env, files, false)
	res.UncollectedWarnings = uncollectedWarns
	return res, nil
}

// countCollectionErrors is how many files this collect refused. The parallel
// result carries the count on the error; a serial report says
// "N errors during collection". A report that names the failure without
// that sentence is still one error: pytest exits 2 for it, and the summary
// the user sees is "1 error in".
func countCollectionErrors(errBytes []byte) int {
	text := string(errBytes)
	if n := collectionErrorCount(text); n > 0 {
		return n
	}
	return 1
}

func collectionErrorCount(text string) int {
	// "2 errors during collection" / "1 error during collection".
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if !strings.Contains(line, "during collection") {
			continue
		}
		fields := strings.Fields(line)
		for i, f := range fields {
			if f != "error" && f != "errors" {
				continue
			}
			if i == 0 {
				continue
			}
			n, err := strconv.Atoi(strings.Trim(fields[i-1], "!"))
			if err == nil && n > 0 {
				return n
			}
		}
	}
	return 0
}

func writeCollectOutput(stdout, stderr io.Writer, outBytes, errBytes []byte) {
	if len(outBytes) > 0 && stdout != nil {
		_, _ = stdout.Write(outBytes)
	}
	if len(errBytes) > 0 && stderr != nil {
		_, _ = stderr.Write(errBytes)
	}
}

func partitionDiscovered(env *runEnv, files []string, fromCache bool) DiscoveryResult {
	res := DiscoveryResult{FromCache: fromCache}
	for _, f := range files {
		rel := relSlashPath(env.proj.ProjectRoot, f)
		if config.IsExcluded(env.cfg.Exclude, rel) {
			res.Excluded = append(res.Excluded, f)
		} else {
			res.Cacheable = append(res.Cacheable, f)
		}
	}
	return res
}

func discoverCandidateFiles(projRoot, workDir string, positionals []string) ([]candidateFile, error) {
	skipDirs := map[string]bool{
		".git": true, ".venv": true, "venv": true, "__pycache__": true,
		".pytest_cache": true, "node_modules": true, ".tox": true,
		".mypy_cache": true, ".ruff_cache": true, "dist": true, "build": true, ".eggs": true,
	}
	seen := make(map[string]struct{})
	var out []candidateFile

	addCandidate := func(p string, info fs.FileInfo) {
		rp := resolveRealPath(p)
		if _, ok := seen[rp]; ok {
			return
		}
		seen[rp] = struct{}{}
		if info == nil {
			var err error
			info, err = os.Stat(rp)
			if err != nil || info.IsDir() {
				return
			}
		}
		out = append(out, candidateFile{
			absPath:   rp,
			relPath:   relSlashPath(projRoot, rp),
			size:      info.Size(),
			mtimeNano: info.ModTime().UnixNano(),
		})
	}

	err := filepath.WalkDir(projRoot, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if skipDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		name := d.Name()
		if (strings.HasPrefix(name, "test_") && (strings.HasSuffix(name, ".py") || strings.HasSuffix(name, ".txt"))) ||
			strings.HasSuffix(name, "_test.py") {
			info, _ := d.Info()
			addCandidate(p, info)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("discover candidate files in %s: %w", projRoot, err)
	}

	// Also include explicit positional files/dirs outside projRoot or with non-standard names.
	for _, pos := range positionals {
		p := pos
		if !filepath.IsAbs(p) {
			p = filepath.Join(workDir, p)
		}
		info, err := os.Stat(p)
		if err != nil {
			continue
		}
		if !info.IsDir() {
			if strings.HasSuffix(p, ".py") || strings.HasSuffix(p, ".txt") {
				addCandidate(p, info)
			}
			continue
		}
		_ = filepath.WalkDir(p, func(sub string, d fs.DirEntry, werr error) error {
			if werr != nil || d.IsDir() {
				if d != nil && d.IsDir() && skipDirs[d.Name()] {
					return filepath.SkipDir
				}
				return nil
			}
			if strings.HasSuffix(sub, ".py") || (strings.HasPrefix(d.Name(), "test_") && strings.HasSuffix(sub, ".txt")) {
				inf, _ := d.Info()
				addCandidate(sub, inf)
			}
			return nil
		})
	}

	sort.Slice(out, func(i, j int) bool { return out[i].relPath < out[j].relPath })
	return out, nil
}

func computeDiscoveryKey(env *runEnv, parsed ParsedArgs, candidates []candidateFile, incremental bool) string {
	projRootRel := relSlashPath(env.proj.RepoRoot, env.proj.ProjectRoot)
	conftests := conftestInputs(env, candidates)
	invokerForm := ""
	if env != nil {
		invokerForm = invokerKeyForm(env.invokerEq, env.invokedForm)
	}

	h := sha256.New()
	writeHashField(h, "fmt", cache.FormatVersion)
	writeHashField(h, "projRoot", projRootRel)
	writeHashField(h, "pyVer", env.proj.Python.PythonVersion)
	writeHashField(h, "pytestVer", env.proj.Python.PytestVersion)
	for _, pf := range env.proj.ProjectFiles {
		writeHashField(h, "projFile", pf.Path+"\x00"+pf.Hash)
	}
	// conftest.py is not a project file. On 3.12+ the key is the skeleton plus
	// the bodies of pytest_* hooks: a fixture body cannot change which items
	// are collected. Older Pythons keep the whole-file hash.
	for _, cf := range conftests {
		writeHashField(h, "conftest", cf.Path+"\x00"+cf.Hash)
	}
	for _, f := range parsed.DiscoveryFlags {
		writeHashField(h, "flag", f)
	}
	for _, pos := range parsed.Positionals {
		writeHashField(h, "pos", pos)
	}
	if invokerForm != "" {
		writeHashField(h, "invokerForm", invokerForm)
	}
	// Candidate relpaths are not in the key. A new file must not miss the
	// lookup: the stored record holds the candidate set, and lookup diffs
	// the current set against it. incremental is kept so a caller that
	// disables the merge still names every candidate's size and mtime.
	if !incremental {
		for _, c := range candidates {
			writeHashField(h, "cand", fmt.Sprintf("%s\x00%d\x00%d", c.relPath, c.size, c.mtimeNano))
		}
	}
	key := hex.EncodeToString(h.Sum(nil))
	if env != nil && debugKeysEnabled() {
		env.discKeyDebug = key
		env.discInputsDebug = &debugDiscoveryInputs{
			FormatVersion:  cache.FormatVersion,
			ProjectRoot:    projRootRel,
			PythonVersion:  env.proj.Python.PythonVersion,
			PytestVersion:  env.proj.Python.PytestVersion,
			ProjectFiles:   env.proj.ProjectFiles,
			Conftests:      conftests,
			DiscoveryFlags: parsed.DiscoveryFlags,
			Positionals:    parsed.Positionals,
			InvokerKeyForm: invokerForm,
			Incremental:    incremental,
			CandidateCount: len(candidates),
		}
	}
	return key
}

// conftestInputs hashes every conftest.py from each candidate's directory up
// to the project root. A conftest outside that chain does not affect collection.
func conftestInputs(env *runEnv, candidates []candidateFile) []cache.DepHash {
	if env == nil || env.hasher == nil {
		return nil
	}
	stop := env.proj.ProjectRoot
	if stop == "" {
		stop = env.proj.RepoRoot
	}
	seen := map[string]struct{}{}
	var paths []string
	for _, c := range candidates {
		start := filepath.Dir(c.absPath)
		if !isInsideRepo(stop, start) && env.proj.RepoRoot != "" {
			stop = env.proj.RepoRoot
		}
		for _, dir := range ancestorDirs(start, stop) {
			p := filepath.Join(dir, "conftest.py")
			if !fileExists(p) {
				continue
			}
			rp := resolveRealPath(p)
			if _, ok := seen[rp]; ok {
				continue
			}
			seen[rp] = struct{}{}
			paths = append(paths, rp)
		}
	}
	sort.Strings(paths)
	out := make([]cache.DepHash, 0, len(paths))
	for _, p := range paths {
		digest, err := discoveryConftestHash(env, p)
		if err != nil || digest == "" {
			digest = "missing"
		}
		out = append(out, cache.DepHash{Path: relSlashPath(env.proj.RepoRoot, p), Hash: digest})
	}
	return out
}

// discoveryConftestHash is the part of a conftest that can change which
// items are collected. On 3.12+ that is the skeleton (module-level code,
// decorators, signatures) plus the bodies of functions whose name starts
// with pytest_. A fixture body is not in it. Segmentation needs 3.12;
// older interpreters, and a segment error, keep the whole-file hash.
func discoveryConftestHash(env *runEnv, absPath string) (string, error) {
	whole, err := env.hasher.HashDependency(absPath)
	if err != nil || whole == "" {
		return whole, err
	}
	if !pythonAtLeast(env.proj.Python.PythonVersion, 3, 12) || !fingerprint.IsNormalizableExt(absPath) {
		return whole, nil
	}
	facts, err := env.hasher.LoadSourceFacts(absPath)
	if err != nil || facts.SkeletonHash == "" || facts.DuplicateQual {
		return whole, err
	}
	h := sha256.New()
	writeHashField(h, "skel", facts.SkeletonHash)
	var hooks []string
	for _, b := range facts.Bodies {
		name := b.Qual
		if i := strings.LastIndex(name, "."); i >= 0 {
			name = name[i+1:]
		}
		if strings.HasPrefix(name, "pytest_") {
			hooks = append(hooks, b.Qual+" "+b.Hash)
		}
	}
	sort.Strings(hooks)
	for _, row := range hooks {
		writeHashField(h, "hook", row)
	}
	return "disc-conf-v1:" + hex.EncodeToString(h.Sum(nil)), nil
}

func hashCandidateContent(env *runEnv, c candidateFile) (string, error) {
	if env == nil || env.hasher == nil {
		return "", fmt.Errorf("no hasher")
	}
	return env.hasher.HashFile(c.absPath)
}

// splitChangedCandidates separates candidates whose stored content hash still
// matches from candidates that are new or edited. ok is false when the stored
// record has no per-candidate hashes, which is the pre-incremental format.
func splitChangedCandidates(env *runEnv, rec *cache.DiscoveryRecord, candidates []candidateFile) (kept, stale []storedCandidate, ok bool) {
	if rec == nil || len(rec.Candidates) == 0 {
		return nil, nil, false
	}
	prev := make(map[string]cache.DiscoveryCandidate, len(rec.Candidates))
	for _, c := range rec.Candidates {
		prev[c.Path] = c
	}
	matchedPrev := make(map[string]struct{}, len(candidates))
	for _, c := range candidates {
		matchedPrev[c.relPath] = struct{}{}
		old, exists := prev[c.relPath]
		if !exists || old.Hash == "" {
			stale = append(stale, storedCandidate{candidateFile: c})
			continue
		}
		hash, err := hashCandidateContent(env, c)
		if err != nil || hash == "" || hash != old.Hash {
			stale = append(stale, storedCandidate{candidateFile: c, prev: old})
			continue
		}
		kept = append(kept, storedCandidate{candidateFile: c, prev: old, unchanged: true})
	}
	// Preserve any extra non-candidate file collected by pytest (e.g. custom collector).
	for _, old := range rec.Candidates {
		if _, ok := matchedPrev[old.Path]; ok {
			continue
		}
		abs := old.Path
		if !filepath.IsAbs(abs) {
			abs = filepath.Join(env.proj.ProjectRoot, filepath.FromSlash(old.Path))
			abs = resolveRealPath(abs)
		}
		if old.Hash == "" || env == nil || env.hasher == nil {
			return nil, nil, false
		}
		hash, err := env.hasher.HashFile(abs)
		if err != nil || hash == "" || hash != old.Hash {
			return nil, nil, false
		}
		kept = append(kept, storedCandidate{
			candidateFile: candidateFile{relPath: old.Path, absPath: abs},
			prev:          old,
			unchanged:     true,
		})
	}
	return kept, stale, true
}

type storedCandidate struct {
	candidateFile
	prev      cache.DiscoveryCandidate
	unchanged bool
}

func collectedFromStored(env *runEnv, kept []storedCandidate) []string {
	var out []string
	for _, c := range kept {
		if c.prev.Collected {
			out = append(out, c.absPath)
		}
	}
	sort.Strings(out)
	return out
}

func saveCollected(env *runEnv, discKey string, candidates []candidateFile, files []string, exitCode int) {
	_ = saveCollectedWithWarnings(env, discKey, candidates, files, exitCode, nil)
}

func saveCollectedWithWarnings(env *runEnv, discKey string, candidates []candidateFile, files []string, exitCode int, uncollectedWarnings map[string][]cache.CachedWarning) []cache.CachedWarning {
	collected := make(map[string]struct{}, len(files))
	for _, f := range files {
		// The serial collect stores absolute realpaths. A chunk path that
		// is relative, or not yet resolved, would miss this map and every
		// candidate would be stored Collected:false.
		p := f
		if !filepath.IsAbs(p) && env != nil {
			p = filepath.Join(env.proj.ProjectRoot, p)
		}
		collected[resolveRealPath(p)] = struct{}{}
	}
	cands := make([]cache.DiscoveryCandidate, 0, len(candidates))
	seenCandAbs := make(map[string]struct{}, len(candidates))
	for _, c := range candidates {
		seenCandAbs[c.absPath] = struct{}{}
		hash, err := hashCandidateContent(env, c)
		if err != nil || hash == "" {
			// A record without this candidate's hash cannot be reused
			// incrementally. Store the file list only.
			_ = env.store.SaveDiscovery(cache.DiscoveryRecord{
				Key:         discKey,
				ProjectRoot: env.proj.ProjectRoot,
				Files:       files,
				ExitCode:    exitCode,
				UpdatedAt:   time.Now().UTC(),
			})
			return nil
		}
		_, ok := collected[c.absPath]
		cand := cache.DiscoveryCandidate{
			Path:      c.relPath,
			Hash:      hash,
			Collected: ok,
		}
		if !ok && len(uncollectedWarnings) > 0 {
			cand.Warnings = uncollectedWarnings[c.absPath]
		}
		cands = append(cands, cand)
	}
	for _, f := range files {
		p := f
		if !filepath.IsAbs(p) && env != nil {
			p = filepath.Join(env.proj.ProjectRoot, p)
		}
		abs := resolveRealPath(p)
		if _, ok := seenCandAbs[abs]; ok {
			continue
		}
		seenCandAbs[abs] = struct{}{}
		if env == nil || env.hasher == nil {
			continue
		}
		hash, err := env.hasher.HashFile(abs)
		if err != nil || hash == "" {
			continue
		}
		cands = append(cands, cache.DiscoveryCandidate{
			Path:      relSlashPath(env.proj.ProjectRoot, abs),
			Hash:      hash,
			Collected: true,
		})
	}
	saveDiscoveryCandidates(env, discKey, cands, exitCode)
	return collectUncollectedCandidateWarnings(cands)
}

func saveDiscoveryCandidates(env *runEnv, discKey string, cands []cache.DiscoveryCandidate, exitCode int) {
	files := make([]string, 0, len(cands))
	// Files on the record are absolute, matching what queryPytestCollect returns.
	// The candidate path is repo-relative, so resolve it back.
	for _, c := range cands {
		if !c.Collected {
			continue
		}
		abs := c.Path
		if !filepath.IsAbs(abs) {
			abs = filepath.Join(env.proj.ProjectRoot, filepath.FromSlash(c.Path))
			abs = resolveRealPath(abs)
		}
		files = append(files, abs)
	}
	sort.Strings(files)
	_ = env.store.SaveDiscovery(cache.DiscoveryRecord{
		Key:         discKey,
		ProjectRoot: env.proj.ProjectRoot,
		Files:       files,
		Candidates:  cands,
		ExitCode:    exitCode,
		UpdatedAt:   time.Now().UTC(),
	})
}

// noteSerialCollect marks a collect that used the serial --collect-only as a
// fallback. Verify mode runs that collect on purpose, beside the parallel
// one, so it does not count. A fallback does. Tests assert the line is
// absent when the parallel path is the only collect.
func noteSerialCollect(only []string) {
	if discoveryVerifyEnabled() {
		return
	}
	path := os.Getenv("PTC_DISCOVERY_TRACE")
	if path == "" {
		return
	}
	line := "serial full\n"
	if len(only) > 0 {
		line = "serial partial " + strings.Join(only, " ") + "\n"
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	_, _ = f.WriteString(line)
	_ = f.Close()
}

// noteCollectInvocation records one --collect-only for tests. PTC_DISCOVERY_TRACE
// is a path; each line is "full" or "partial <relpath> ...". Production runs
// leave it unset.
func noteCollectInvocation(only []string) {
	path := os.Getenv("PTC_DISCOVERY_TRACE")
	if path == "" {
		return
	}
	line := "full\n"
	if len(only) > 0 {
		line = "partial " + strings.Join(only, " ") + "\n"
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	_, _ = f.WriteString(line)
	_ = f.Close()
}

func queryPytestCollect(ctx context.Context, env *runEnv, workDir string, parsed ParsedArgs, only []string, stderr io.Writer) (files []string, exitCode int, stdoutBytes, stderrBytes []byte, err error) {
	files, _, exitCode, stdoutBytes, stderrBytes, err = queryPytestCollectWithWarnings(ctx, env, workDir, parsed, only, stderr)
	return files, exitCode, stdoutBytes, stderrBytes, err
}

func queryPytestCollectWithWarnings(ctx context.Context, env *runEnv, workDir string, parsed ParsedArgs, only []string, stderr io.Writer) (files []string, uncollected map[string][]cache.CachedWarning, exitCode int, stdoutBytes, stderrBytes []byte, err error) {
	inCanary := env != nil && env.inCanary
	if discoveryVerifyEnabled() && !inCanary {
		return queryPytestCollectVerifiedWithWarnings(ctx, env, workDir, parsed, only)
	}
	if env != nil && env.discoveryFellBack {
		files, exitCode, stdoutBytes, stderrBytes, err = queryPytestCollectSerial(ctx, env, workDir, parsed, only)
		return files, nil, exitCode, stdoutBytes, stderrBytes, err
	}
	files, uncollected, exitCode, stdoutBytes, stderrBytes, perr := parallelCollectWithWarnings(ctx, env, workDir, parsed, only)
	if perr == nil || isCollectionError(perr) {
		return files, uncollected, exitCode, stdoutBytes, stderrBytes, perr
	}
	// One line, once per collect that could not be trusted. The serial path
	// then reports collection errors exactly as it does today.
	noteDiscoveryFallback(env, stderr, perr.Error())
	files, exitCode, stdoutBytes, stderrBytes, err = queryPytestCollectSerial(ctx, env, workDir, parsed, only)
	return files, nil, exitCode, stdoutBytes, stderrBytes, err
}

func isCollectionError(err error) bool {
	_, ok := err.(*collectionError)
	return ok
}

func collectionErrorCountOf(err error) int {
	col, ok := err.(*collectionError)
	if !ok || col == nil {
		return 0
	}
	return col.n
}

func collectionWarningCountOf(err error) int {
	col, ok := err.(*collectionError)
	if !ok || col == nil {
		return 0
	}
	return col.warnings
}

func queryPytestCollectSerial(ctx context.Context, env *runEnv, workDir string, parsed ParsedArgs, only []string) (files []string, exitCode int, stdoutBytes, stderrBytes []byte, err error) {
	if env != nil && env.invokedForm == integrate.HookFormScript && env.store != nil {
		if mErr := materializePlugin(env.store.RuntimeDir()); mErr != nil {
			return nil, 1, nil, nil, mErr
		}
	}
	args := append(pytestEntryPrefix(env), "-o", "addopts=", "--collect-only", "-q", "-rs")
	args = append(args, parsed.DiscoveryFlags...)
	if len(only) > 0 {
		// One collect over the stale paths. Discovery flags (-m, import mode)
		// still apply; the rest of the tree keeps its stored result.
		args = append(args, only...)
	} else {
		args = append(args, parsed.Positionals...)
	}
	// Verify runs this collect to compare. It is not a fallback, and the
	// parallel collect already recorded the invocation. A fallback (verify
	// off) records both, so a trace of two collects is a serial collect.
	if (!discoveryVerifyEnabled() || (env != nil && env.inCanary)) && (env == nil || !env.inCanary) {
		noteCollectInvocation(only)
		noteSerialCollect(only)
	}

	cmd := exec.Command(env.proj.Python.PythonBin, args...)
	cmd.Dir = workDir
	if env != nil && env.inCanary {
		cmd.Env = buildCanaryChildEnv()
	} else {
		cmd.Env = buildCleanChildEnv()
	}
	// buildCleanChildEnv strips PTC_*. The collect trace is a test counter,
	// not a cache input, so the child that runs --collect-only still sees it.
	if env == nil || !env.inCanary {
		if trace := os.Getenv("PTC_DISCOVERY_TRACE"); trace != "" {
			cmd.Env = append(cmd.Env, "PTC_DISCOVERY_TRACE="+trace)
		}
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	runErr := runInProcessGroup(ctx, cmd)
	code, err := readExitCode(runErr)
	if err != nil {
		return nil, 1, stdout.Bytes(), stderr.Bytes(), err
	}
	if code != 0 {
		if code == 5 {
			files = parseCollectOnlyOutput(stdout.Bytes(), workDir, env.proj.ProjectRoot)
			if len(files) > 0 {
				return files, 0, stdout.Bytes(), stderr.Bytes(), nil
			}
		}
		return nil, code, stdout.Bytes(), stderr.Bytes(), nil
	}
	files = parseCollectOnlyOutput(stdout.Bytes(), workDir, env.proj.ProjectRoot)
	if len(files) == 0 {
		return nil, 5, stdout.Bytes(), stderr.Bytes(), nil
	}
	return files, 0, stdout.Bytes(), stderr.Bytes(), nil
}

func parseCollectOnlyOutput(data []byte, workDir, projRoot string) []string {
	seen := make(map[string]struct{})
	var out []string
	addPath := func(cand string) {
		if cand == "" {
			return
		}
		if !filepath.IsAbs(cand) {
			p1 := filepath.Join(workDir, cand)
			if fileExists(p1) {
				cand = p1
			} else {
				cand = filepath.Join(projRoot, cand)
			}
		}
		if !fileExists(cand) {
			return
		}
		rp := resolveRealPath(cand)
		if _, ok := seen[rp]; !ok {
			seen[rp] = struct{}{}
			out = append(out, rp)
		}
	}
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "SKIPPED [") {
			if closeIdx := strings.Index(line, "] "); closeIdx > 0 {
				rest := line[closeIdx+2:]
				if colon := strings.IndexByte(rest, ':'); colon > 0 {
					addPath(rest[:colon])
				}
			}
			continue
		}
		filePart, _, hasNode := strings.Cut(line, "::")
		if !hasNode {
			continue
		}
		addPath(filePart)
	}
	sort.Strings(out)
	return out
}

func allFilesExist(files []string) bool {
	for _, f := range files {
		if !fileExists(f) {
			return false
		}
	}
	return true
}

func collectCrashed(exitCode int, outBytes, errBytes []byte, candidates []candidateFile) bool {
	if len(candidates) == 0 {
		return false
	}
	// Exit 0 is a finished collect: pytest printed the node ids, or the
	// parallel walk wrote them to result.json and os._exit'd (empty
	// capture). Exit 5 is "nothing collected", including a parallel walk
	// whose children selected nothing and printed nothing. Neither is a
	// crash. A dead process exits something else and leaves both streams
	// empty; that is the crash this fallback exists for.
	if exitCode == 0 || exitCode == 5 {
		return false
	}
	if exitCode != 2 && exitCode != 4 {
		return true
	}
	if len(bytes.TrimSpace(outBytes)) == 0 && len(bytes.TrimSpace(errBytes)) == 0 {
		return true
	}
	return false
}

func filterCandidatesByPositionals(workDir string, positionals []string, candidates []candidateFile) []string {
	if len(positionals) == 0 {
		out := make([]string, len(candidates))
		for i, c := range candidates {
			out[i] = c.absPath
		}
		return out
	}
	var posRoots []string
	for _, pos := range positionals {
		p := pos
		if !filepath.IsAbs(p) {
			p = filepath.Join(workDir, p)
		}
		posRoots = append(posRoots, resolveRealPath(p))
	}
	var out []string
	for _, c := range candidates {
		for _, root := range posRoots {
			if c.absPath == root || isInsideRepo(root, c.absPath) {
				out = append(out, c.absPath)
				break
			}
		}
	}
	return out
}
