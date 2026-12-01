package pytest

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/chsotelo/pytestcache/internal/cache"
	"github.com/chsotelo/pytestcache/internal/fingerprint"
	"github.com/chsotelo/pytestcache/internal/pyimports"
)

type hashMemoEntry struct {
	done        chan struct{}
	ready       atomic.Bool
	absPath     string
	forgetEpoch uint64
	digest      string
	facts       fingerprint.SourceFacts
	hasFacts    bool
	skelDep     string
	bodyByQual  map[string]string
	err         error
}

type hashMemo struct {
	mu         sync.RWMutex
	entries    map[string]*hashMemoEntry
	relEntries map[string]*hashMemoEntry
}

func newHashMemo() *hashMemo {
	return &hashMemo{
		entries:    make(map[string]*hashMemoEntry),
		relEntries: make(map[string]*hashMemoEntry),
	}
}

func (m *hashMemo) hashDependency(h *fingerprint.Hasher, absPath string) (string, error) {
	return m.hashDependencyShared(h, absPath, nil)
}

// hashDependencyShared is hashDependency plus a process-wide source cache.
// The per-path memo still collapses concurrent callers; the segment cache
// keeps the bytes so a later segmentation does not read the file again.
func (m *hashMemo) hashDependencyShared(h *fingerprint.Hasher, absPath string, segs *fingerprint.SegmentCache) (string, error) {
	e, err := m.resolveEntry(h, absPath, segs)
	if err != nil {
		return "", err
	}
	return e.digest, nil
}

func (m *hashMemo) resolveEntry(h *fingerprint.Hasher, absPath string, segs *fingerprint.SegmentCache) (*hashMemoEntry, error) {
	curEpoch := segs.ForgetEpoch()
	compute := func() (*hashMemoEntry, error) {
		e := &hashMemoEntry{absPath: absPath, forgetEpoch: curEpoch}
		if segs == nil {
			d, err := h.HashDependency(absPath)
			e.digest, e.err = d, err
			return e, err
		}
		d, facts, hasFacts, err := hashDependencyCachedFacts(h, absPath, segs)
		e.digest = d
		e.facts = facts
		e.hasFacts = hasFacts
		e.err = err
		if err == nil && hasFacts && !facts.DuplicateQual && facts.SkeletonHash != "" {
			e.skelDep = fingerprint.SkeletonDepHash(facts.SkeletonHash)
			if len(facts.Bodies) > 0 {
				byQual := make(map[string]string, len(facts.Bodies))
				for _, b := range facts.Bodies {
					byQual[b.Qual] = b.Hash
				}
				e.bodyByQual = byQual
			}
		}
		return e, err
	}
	if m == nil {
		return compute()
	}
	m.mu.RLock()
	e, ok := m.entries[absPath]
	m.mu.RUnlock()
	if ok {
		if !e.ready.Load() {
			<-e.done
		}
		if e.forgetEpoch == curEpoch || segs == nil || segs.HasFacts(absPath) {
			return e, e.err
		}
	}

	m.mu.Lock()
	e, ok = m.entries[absPath]
	if ok && e.ready.Load() && e.forgetEpoch != curEpoch && segs != nil && !segs.HasFacts(absPath) {
		ok = false
	}
	if !ok {
		e = &hashMemoEntry{done: make(chan struct{}), absPath: absPath, forgetEpoch: curEpoch}
		m.entries[absPath] = e
		m.mu.Unlock()
		computed, err := compute()
		e.digest = computed.digest
		e.facts = computed.facts
		e.hasFacts = computed.hasFacts
		e.skelDep = computed.skelDep
		e.bodyByQual = computed.bodyByQual
		e.forgetEpoch = curEpoch
		e.err = err
		e.ready.Store(true)
		close(e.done)
		return e, e.err
	}
	m.mu.Unlock()
	if !e.ready.Load() {
		<-e.done
	}
	return e, e.err
}

func noteKnownImports(resolver *pyimports.Resolver, env *runEnv) {
	if resolver == nil || env == nil || env.segments == nil {
		return
	}
	for _, abs := range env.segments.FactPaths() {
		facts, ok := env.segments.Facts(abs)
		if !ok || !filepath.IsAbs(abs) {
			continue
		}
		resolver.SetKnownImports(abs, facts.Imports)
	}
}

func hashDependencyCached(h *fingerprint.Hasher, absPath string, segs *fingerprint.SegmentCache) (string, error) {
	d, _, _, err := hashDependencyCachedFacts(h, absPath, segs)
	return d, err
}

func hashDependencyCachedFacts(h *fingerprint.Hasher, absPath string, segs *fingerprint.SegmentCache) (string, fingerprint.SourceFacts, bool, error) {
	// Facts noted earlier this run were computed from a stat of this run.
	// Facts() checks that stat once per path and then returns the memo.
	// A digest from a previous run is not in this cache.
	if segs != nil {
		if facts, ok := segs.Facts(absPath); ok && facts.NormHash != "" {
			return facts.NormHash, facts, true, nil
		}
	}
	if tag, done, err := fingerprint.NonRegularHash(absPath); done || err != nil {
		return tag, fingerprint.SourceFacts{}, false, err
	}
	if h == nil || !fingerprint.IsNormalizableExt(absPath) {
		if segs == nil {
			d, err := h.HashFile(absPath)
			return d, fingerprint.SourceFacts{}, false, err
		}
		d, err := segs.RawHash(absPath)
		return d, fingerprint.SourceFacts{}, false, err
	}
	// One read covers the normalized hash, the segments and the imports.
	// A warm file-hash cache returns all three without reading.
	facts, err := h.LoadSourceFacts(absPath)
	if err != nil {
		if os.IsNotExist(err) {
			return "missing", fingerprint.SourceFacts{}, false, nil
		}
		return "", fingerprint.SourceFacts{}, false, err
	}
	if segs != nil {
		segs.NoteFacts(absPath, facts)
		if h != nil && h.RepoRoot() != "" {
			segs.NoteFacts(relSlashPath(h.RepoRoot(), absPath), facts)
		}
	}
	if facts.NormHash != "" {
		return facts.NormHash, facts, true, nil
	}
	return facts.Raw, facts, true, nil
}

// collectFileConftests finds every conftest.py from absTestFile's directory up to rootdir.
func collectFileConftests(env *runEnv, absTestFile string) ([]cache.DepHash, []string, error) {
	startDir := filepath.Dir(absTestFile)
	stopDir := env.proj.ProjectRoot
	if !isInsideRepo(stopDir, startDir) {
		stopDir = env.proj.RepoRoot
	}
	var paths []string
	for _, dir := range ancestorDirs(startDir, stopDir) {
		p := filepath.Join(dir, "conftest.py")
		if fileExists(p) {
			paths = append(paths, resolveRealPath(p))
		}
	}
	sort.Strings(paths)
	hashes := make([]cache.DepHash, 0, len(paths))
	for _, p := range paths {
		digest, err := conftestBaseHash(env, p)
		if err != nil {
			return nil, nil, err
		}
		hashes = append(hashes, cache.DepHash{
			Path: relSlashPath(env.proj.RepoRoot, p),
			Hash: digest,
		})
	}
	return hashes, paths, nil
}

// conftestBaseHash is the hash of a conftest that joins baseKey. On 3.12+
// that is the skeleton: decorators, signatures, module-level code, hook
// signatures. A body edit does not change it. [static] records (3.11 and
// older, or normalization off) keep the whole-file hash. A segment error
// falls back to the whole-file hash, the same rule a dependency uses.
func conftestBaseHash(env *runEnv, absPath string) (string, error) {
	whole, err := env.preMemo.hashDependency(env.hasher, absPath)
	if err != nil {
		return "", err
	}
	if env == nil || !env.cfg.NormalizeHash || !fingerprint.IsNormalizableExt(absPath) {
		return whole, nil
	}
	if env.proj.Python.PythonVersion != "" && !pythonAtLeast(env.proj.Python.PythonVersion, 3, 12) {
		return whole, nil
	}
	facts, err := env.hasher.LoadSourceFacts(absPath)
	if err != nil || facts.SkeletonHash == "" || facts.DuplicateQual {
		return whole, err
	}
	if env.segments != nil {
		env.segments.NoteFacts(absPath, facts)
		env.segments.NoteFacts(relSlashPath(env.proj.RepoRoot, absPath), facts)
	}
	return facts.SkeletonHash, nil
}

func pythonAtLeast(version string, major, minor int) bool {
	parts := strings.Split(version, ".")
	if len(parts) < 2 {
		return true
	}
	gotMajor, err1 := strconv.Atoi(parts[0])
	gotMinor, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil {
		return true
	}
	return gotMajor > major || (gotMajor == major && gotMinor >= minor)
}

func buildTargetBaseKeyInputs(env *runEnv, parsed ParsedArgs, absTestFile, fileHash string, conftests []cache.DepHash) fingerprint.BaseKeyInputs {
	normVer := ""
	if env.cfg.NormalizeHash {
		normVer = fingerprint.NormalizeVersion
	}
	invokerForm := ""
	if env != nil {
		invokerForm = invokerKeyForm(env.invokerEq, env.invokedForm)
	}
	return fingerprint.BaseKeyInputs{
		FormatVersion:     cache.FormatVersion,
		NormalizeVersion:  normVer,
		PythonResolved:    env.proj.Python.PythonResolved,
		PythonSize:        env.proj.Python.PythonSize,
		PythonMtimeNano:   env.proj.Python.PythonMtimeNano,
		PythonVersion:     env.proj.Python.PythonVersion,
		PytestVersion:     env.proj.Python.PytestVersion,
		InstalledPackages: env.proj.Python.InstalledPackages,
		ConfigHash:        env.cfgHash,
		ProjectFiles:      env.proj.ProjectFiles,
		ConftestFiles:     conftests,
		Args:              parsed.CacheableFlags,
		TestFile:          relSlashPath(env.proj.RepoRoot, absTestFile),
		TestFileHash:      fileHash,
		Env:               env.envPairs,
		InvokerForm:       invokerForm,
	}
}

func computeTargetBaseKey(env *runEnv, parsed ParsedArgs, absTestFile, fileHash string, conftests []cache.DepHash) string {
	return fingerprint.ComputeBaseKey(buildTargetBaseKeyInputs(env, parsed, absTestFile, fileHash, conftests))
}

func computeSessionWarningsKey(env *runEnv, parsed ParsedArgs, hits, misses []*targetState) string {
	h := sha256.New()
	writePair := func(tag, val string) {
		h.Write([]byte(tag))
		h.Write([]byte{0})
		h.Write([]byte(val))
		h.Write([]byte{0})
	}
	writePair("fmt", cache.FormatVersion)
	if env != nil {
		writePair("pyResolved", env.proj.Python.PythonResolved)
		writePair("pySize", strconv.FormatInt(env.proj.Python.PythonSize, 10))
		writePair("pyMtime", strconv.FormatInt(env.proj.Python.PythonMtimeNano, 10))
		writePair("pyVer", env.proj.Python.PythonVersion)
		writePair("pytestVer", env.proj.Python.PytestVersion)
		for _, pkg := range env.proj.Python.InstalledPackages {
			writePair("pkg", pkg)
		}
		writePair("cfgHash", env.cfgHash)
		for _, pf := range env.proj.ProjectFiles {
			writePair("projFile", pf.Path+"\x00"+pf.Hash)
		}
		conftestMap := make(map[string]string)
		for _, list := range [][]*targetState{hits, misses} {
			for _, st := range list {
				if st == nil {
					continue
				}
				for _, cf := range st.conftests {
					conftestMap[cf.Path] = cf.Hash
				}
			}
		}
		if env.proj.ProjectRoot != "" {
			rootConftest := filepath.Join(env.proj.ProjectRoot, "conftest.py")
			if fileExists(rootConftest) {
				rel := relSlashPath(env.proj.RepoRoot, resolveRealPath(rootConftest))
				if _, ok := conftestMap[rel]; !ok && env.hasher != nil {
					if digest, err := conftestBaseHash(env, resolveRealPath(rootConftest)); err == nil {
						conftestMap[rel] = digest
					}
				}
			}
		}
		conftestKeys := make([]string, 0, len(conftestMap))
		for k := range conftestMap {
			conftestKeys = append(conftestKeys, k)
		}
		sort.Strings(conftestKeys)
		for _, k := range conftestKeys {
			writePair("conftest", k+"\x00"+conftestMap[k])
		}
		for _, ep := range env.envPairs {
			if ep.Set {
				writePair("env", ep.Key+"="+ep.Value)
			} else {
				writePair("env", ep.Key+"\x01unset")
			}
		}
		if form := invokerKeyForm(env.invokerEq, env.invokedForm); form != "" {
			writePair("invokerForm", form)
		}
	}
	for _, f := range parsed.CacheableFlags {
		writePair("flag", f)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (e *runEnv) lookupCachedEntry(st *targetState) bool {
	if e.lookupFromIndex(st) {
		return st.hit != nil
	}
	return e.lookupFromJSON(st)
}

// lookupFromIndex answers from the compact index. false means "do not trust
// this record": missing, corrupt, or a fullKey the index named whose entry
// JSON did not validate. The caller then uses the JSON store for this
// baseKey. A hit still comes from LoadEntry, never from the index body.
func (e *runEnv) lookupFromIndex(st *targetState) bool {
	if e == nil || e.lookupIdx == nil || st == nil {
		return false
	}
	base, ok := e.lookupIdx.LookupBase(st.baseKey)
	if !ok {
		e.noteIndexMiss()
		return false
	}
	variants, ok := e.lookupIdx.ToDepVariants(base)
	if !ok || len(variants) == 0 {
		e.noteIndexMiss()
		return false
	}
	known := make(map[string]struct{}, len(base.FullKeys))
	for _, fk := range base.FullKeys {
		if fk.FullKey != "" {
			known[fk.FullKey] = struct{}{}
		}
	}
	// The index names which deps to hash and which fullKeys exist. The hash
	// of each dep comes from the file now, never from the entry or the
	// index. A stored digest is reused only when its validity key matches
	// that file, inside computeVariantKey.
	for i, variant := range variants {
		fullKey, deps, envs, ok := e.computeVariantKeyWithInputs(st.baseKey, variant)
		if !ok {
			continue
		}
		if i == 0 {
			st.fullKey = fullKey
			if debugKeysEnabled() {
				st.debugFullInputs = buildDebugFullKeyInputs("lookup-index", st.baseKey, variant, deps, envs, nil)
			}
		}
		if _, listed := known[fullKey]; !listed {
			continue
		}
		entry, err := e.store.LoadEntry(fullKey)
		if err != nil || entry == nil {
			e.noteIndexMiss()
			return false
		}
		st.fullKey = fullKey
		st.hit = entry
		if debugKeysEnabled() {
			st.debugFullInputs = buildDebugFullKeyInputs("lookup-index", st.baseKey, variant, deps, envs, nil)
		}
		return true
	}
	// No listed fullKey matched the current hashes. A stale index must not
	// turn a real hit into a run, so the caller confirms against JSON.
	return false
}

func (e *runEnv) lookupFromJSON(st *targetState) bool {
	rec, err := e.store.LoadDeps(st.baseKey)
	if err != nil || rec == nil {
		return false
	}
	for i, variant := range rec.Variants() {
		fullKey, deps, envs, ok := e.computeVariantKeyWithInputs(st.baseKey, variant)
		if !ok {
			continue
		}
		if i == 0 {
			st.fullKey = fullKey
			if debugKeysEnabled() {
				st.debugFullInputs = buildDebugFullKeyInputs("lookup-json", st.baseKey, variant, deps, envs, nil)
			}
		}
		if entry, err := e.store.LoadEntry(fullKey); err == nil && entry != nil {
			st.fullKey = fullKey
			st.hit = entry
			if debugKeysEnabled() {
				st.debugFullInputs = buildDebugFullKeyInputs("lookup-json", st.baseKey, variant, deps, envs, nil)
			}
			return true
		}
	}
	return false
}

func (e *runEnv) noteIndexMiss() {
	if e == nil {
		return
	}
	e.indexMu.Lock()
	e.indexMiss = true
	e.indexMu.Unlock()
}

func (e *runEnv) indexNeedsRebuild() bool {
	if e == nil {
		return false
	}
	e.indexMu.Lock()
	defer e.indexMu.Unlock()
	return e.indexMiss || e.lookupIdx == nil
}

func (e *runEnv) runtimeDir() string {
	if e == nil || e.store == nil {
		return ""
	}
	return e.store.RuntimeDir()
}

func (e *runEnv) computeVariantKey(baseKey string, variant cache.DepVariant) (string, bool) {
	key, _, _, ok := e.computeVariantKeyWithInputs(baseKey, variant)
	return key, ok
}

func (e *runEnv) computeVariantKeyWithInputs(baseKey string, variant cache.DepVariant) (string, []cache.DepHash, []fingerprint.EnvPair, bool) {
	depHashes, ok := e.hashVariantDeps(e.preMemo, variant)
	if !ok {
		return "", nil, nil, false
	}
	envs := fingerprint.LookupEnvPairsWithRuntime(variant.EnvVars, e.runtimeDir())
	key := fingerprint.ComputeFullKey(fingerprint.FullKeyInputs{
		BaseKey:    baseKey,
		Deps:       depHashes,
		Envs:       envs,
		StaticOnly: variant.StaticOnly,
	})
	return key, depHashes, envs, true
}

// hashVariantDeps hashes deps the same way persist and lookup do.
// [static] records and non-py paths keep whole-file hashes. On 3.12+ a repo
// .py module (other than conftest.py) is skeleton plus the bodies this
// variant executed. A segment miss falls back to the whole-file hash.
func (e *runEnv) hashVariantDeps(memo *hashMemo, variant cache.DepVariant) ([]cache.DepHash, bool) {
	whole, entries, ok := e.hashDepPathsWithMemoEntries(memo, variant.Deps)
	if !ok {
		return nil, false
	}
	var execByFile map[string][]string
	if len(variant.ExecutedFuncs) > 0 {
		execByFile = make(map[string][]string, len(variant.ExecutedFuncs))
		for _, ef := range variant.ExecutedFuncs {
			f := filepath.ToSlash(ef.File)
			execByFile[f] = append(execByFile[f], ef.Qualname)
		}
	}
	var instSet map[string]bool
	if variant.ProbeMode {
		instSet = make(map[string]bool, len(variant.InstrumentedFiles))
		for _, f := range variant.InstrumentedFiles {
			instSet[filepath.ToSlash(f)] = true
		}
	}
	var wholeSet map[string]bool
	if len(variant.WholeFileDeps) > 0 {
		wholeSet = make(map[string]bool, len(variant.WholeFileDeps))
		for _, f := range variant.WholeFileDeps {
			wholeSet[filepath.ToSlash(f)] = true
		}
	}
	out := make([]cache.DepHash, 0, len(variant.Deps))
	repoRoot := e.proj.RepoRoot
	for i, rel := range variant.Deps {
		key := filepath.ToSlash(rel)
		h := whole[i].Hash
		if _, isClosed := fingerprint.ParseClosedPort(key); isClosed {
			out = append(out, whole[i])
			continue
		}
		if _, unresolved := fingerprint.ParseUnresolvedHost(key); unresolved {
			out = append(out, whole[i])
			continue
		}
		if variant.StaticOnly || !e.cfg.NormalizeHash || !fingerprint.IsNormalizableExt(key) || h == "" || h == "missing" || strings.HasPrefix(h, "dir:") ||
			(variant.ProbeMode && !instSet[key]) || (wholeSet != nil && wholeSet[key]) {
			out = append(out, cache.DepHash{Path: key, Hash: h})
			continue
		}
		me := entries[i]
		if me != nil && me.hasFacts {
			if me.facts.DuplicateQual || me.facts.SkeletonHash == "" {
				out = append(out, cache.DepHash{Path: key, Hash: h})
				continue
			}
			var executed []string
			if execByFile != nil {
				executed = execByFile[key]
			}
			if len(executed) == 0 && me.skelDep != "" {
				out = append(out, cache.DepHash{Path: key, Hash: me.skelDep})
				continue
			}
			if fd, ok := fingerprint.FuncDepFromMap(key, me.facts.SkeletonHash, me.bodyByQual, executed); ok {
				out = append(out, cache.DepHash{Path: key, Hash: fd.Hash})
				continue
			}
			out = append(out, cache.DepHash{Path: key, Hash: h})
			continue
		}
		src, err := fingerprint.ReadRepoFile(repoRoot, key, e.segments)
		if err != nil {
			out = append(out, cache.DepHash{Path: key, Hash: h})
			continue
		}
		var executed []string
		if execByFile != nil {
			executed = execByFile[key]
		}
		fd := fingerprint.HashFuncDep(key, src, executed, h, true, e.segments)
		out = append(out, cache.DepHash{Path: key, Hash: fd.Hash})
	}
	return out, true
}

func (e *runEnv) hashDepPaths(relPaths []string) ([]cache.DepHash, bool) {
	return e.hashDepPathsWithMemo(e.preMemo, relPaths)
}

func (e *runEnv) hashDepPathsWithMemo(memo *hashMemo, relPaths []string) ([]cache.DepHash, bool) {
	hashes, _, ok := e.hashDepPathsWithMemoEntries(memo, relPaths)
	return hashes, ok
}

func (e *runEnv) hashDepPathsWithMemoEntries(memo *hashMemo, relPaths []string) ([]cache.DepHash, []*hashMemoEntry, bool) {
	n := len(relPaths)
	hashes := make([]cache.DepHash, n)
	entries := make([]*hashMemoEntry, n)
	if n == 0 {
		return hashes, entries, true
	}

	var missing []int
	curEpoch := e.segments.ForgetEpoch()
	if memo != nil {
		memo.mu.RLock()
		for i, rel := range relPaths {
			if _, ok := fingerprint.ParseClosedPort(rel); ok {
				hashes[i] = cache.DepHash{Path: rel, Hash: fingerprint.HashClosedPort(rel)}
				continue
			}
			if _, ok := fingerprint.ParseUnresolvedHost(rel); ok {
				hashes[i] = cache.DepHash{Path: rel, Hash: fingerprint.HashUnresolvedHost(rel)}
				continue
			}
			if me, ok := memo.relEntries[rel]; ok && me.ready.Load() && (me.forgetEpoch == curEpoch || e.segments == nil || e.segments.HasFacts(me.absPath)) {
				if me.err != nil {
					memo.mu.RUnlock()
					return nil, nil, false
				}
				hashes[i] = cache.DepHash{Path: rel, Hash: me.digest}
				entries[i] = me
				continue
			}
			missing = append(missing, i)
		}
		memo.mu.RUnlock()
		if len(missing) == 0 {
			return hashes, entries, true
		}
	} else {
		missing = make([]int, 0, n)
		for i, rel := range relPaths {
			if _, ok := fingerprint.ParseClosedPort(rel); ok {
				hashes[i] = cache.DepHash{Path: rel, Hash: fingerprint.HashClosedPort(rel)}
				continue
			}
			if _, ok := fingerprint.ParseUnresolvedHost(rel); ok {
				hashes[i] = cache.DepHash{Path: rel, Hash: fingerprint.HashUnresolvedHost(rel)}
				continue
			}
			missing = append(missing, i)
		}
		if len(missing) == 0 {
			return hashes, entries, true
		}
	}

	var failed atomic.Bool
	resolveOne := func(idx int) {
		rel := relPaths[idx]
		abs := filepath.Join(e.proj.RepoRoot, filepath.FromSlash(rel))
		me, err := memo.resolveEntry(e.hasher, abs, e.segments)
		if err != nil {
			failed.Store(true)
			return
		}
		hashes[idx] = cache.DepHash{Path: rel, Hash: me.digest}
		entries[idx] = me
	}
	if len(missing) >= 16 {
		parallelDo(len(missing), func(k int) {
			resolveOne(missing[k])
		})
	} else {
		for _, idx := range missing {
			resolveOne(idx)
		}
	}
	if failed.Load() {
		return nil, nil, false
	}
	if memo != nil {
		memo.mu.Lock()
		for _, idx := range missing {
			if me := entries[idx]; me != nil {
				memo.relEntries[relPaths[idx]] = me
			}
		}
		memo.mu.Unlock()
	}
	return hashes, entries, true
}
