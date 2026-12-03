package pytest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/chsotelo/pytestcache/internal/cache"
	"github.com/chsotelo/pytestcache/internal/fingerprint"
)

const (
	hashMissing     = "missing"
	unsetEnvDisplay = "<unset>"
)

// ExplainOptions configures a cache explanation query.
type ExplainOptions struct {
	WorkDir string
	Args    []string
}

// ExplainEntry describes the cache status and miss reason for one test file.
// With --changed, Affected is false for a file the change does not reach and
// Reason names that. An affected file keeps the usual cache reason, and Via
// is the changed dependency that selected it.
type ExplainEntry struct {
	Path     string                      `json:"path"`
	Cached   bool                        `json:"cached"`
	Affected bool                        `json:"affected,omitempty"`
	Via      string                      `json:"via,omitempty"`
	Reason   string                      `json:"reason"`
	Evidence []cache.UncacheableEvidence `json:"evidence,omitempty"`
}

// ExplainReport combines per-file cache status with the exact InvokerEquivalence
// decision used for key computation in that run environment.
type ExplainReport struct {
	Entries []ExplainEntry     `json:"entries"`
	Invoker InvokerEquivalence `json:"invoker"`
}

// Explain inspects cacheability and miss causes for test files.
// A warm discovery list is reused, so that query does not start Python. A cold
// list is collected the same way `ptc pytest` collects it, and that list is
// stored. Explain never runs tests and never writes entries, deps or meta.
func (r *Runner) Explain(ctx context.Context, opts ExplainOptions) ([]ExplainEntry, error) {
	rep, err := r.ExplainDetailed(ctx, opts)
	if err != nil {
		return nil, err
	}
	return rep.Entries, nil
}

// ExplainDetailed returns the same result as Explain alongside the exact
// InvokerEquivalence decision that governed baseKey and discovery key computation.
func (r *Runner) ExplainDetailed(ctx context.Context, opts ExplainOptions) (ExplainReport, error) {
	workDir := resolveRealPath(opts.WorkDir)
	repoRoot := fingerprint.FindRepoRoot(workDir)
	pyCfg := LoadPytestConfig(workDir, repoRoot)
	parsed := ParseArgsWithEnv(pyCfg.AddOpts, os.Getenv("PYTEST_ADDOPTS"), opts.Args)
	if parsed.ChangedMissing {
		return ExplainReport{}, ChangedError{msg: "--changed requires a base (commit, branch or ref)"}
	}

	env, err := prepareRunEnv(workDir, os.Stderr)
	if err != nil {
		return ExplainReport{}, err
	}

	disc, err := DiscoverTargets(ctx, env, workDir, parsed, ioDiscard{}, ioDiscard{})
	if err != nil {
		return ExplainReport{}, err
	}

	var viaByAbs map[string]string
	var unaffected []ExplainEntry
	if parsed.Changed {
		changed, chErr := changedFiles(ctx, env.proj.ProjectRoot, parsed.ChangedSince)
		if chErr != nil {
			return ExplainReport{}, ChangedError{msg: chErr.Error()}
		}
		all := append(append([]string(nil), disc.Cacheable...), disc.Excluded...)
		kept, reasons, _ := selectAffected(env, parsed, all, changed)
		viaByAbs = make(map[string]string, len(reasons))
		for _, reason := range reasons {
			viaByAbs[reason.absPath] = reason.via
		}
		for _, abs := range all {
			if _, ok := viaByAbs[abs]; ok {
				continue
			}
			unaffected = append(unaffected, ExplainEntry{
				Path:   relSlashPath(env.proj.ProjectRoot, abs),
				Reason: "not affected",
			})
		}
		cacheable, excluded := splitExcluded(env, kept)
		disc.Cacheable = cacheable
		disc.Excluded = excluded
	}

	entries := make([]ExplainEntry, 0, len(disc.Cacheable)+len(disc.Excluded)+len(unaffected))
	for _, abs := range disc.Excluded {
		entry := ExplainEntry{
			Path:   relSlashPath(env.proj.ProjectRoot, abs),
			Reason: "excluded by ptc.json",
		}
		if parsed.Changed {
			entry.Affected = true
			entry.Via = viaByAbs[abs]
		}
		entries = append(entries, entry)
	}

	states, err := buildTargetStates(env, parsed, disc.Cacheable)
	if err != nil {
		return ExplainReport{}, err
	}
	for _, st := range states {
		relRepo := relSlashPath(env.proj.RepoRoot, st.absPath)
		via := ""
		affected := false
		if parsed.Changed {
			via = viaByAbs[st.absPath]
			affected = true
		}
		if qEntry, quarantined := env.quarantine.lookupEntry(relRepo); quarantined {
			entries = append(entries, explainCacheEntry(st, false, affected, via, formatQuarantineExplainReason(qEntry)))
			continue
		}
		if env.lookupCachedEntry(st) {
			if reason := negativeInputMissReason(env, st); reason != "" {
				entries = append(entries, explainCacheEntry(st, false, affected, via, reason))
				continue
			}
			entries = append(entries, explainCacheEntry(st, true, affected, via, "cached"))
			continue
		}
		reason, evidence := diagnoseMissDetailed(env, parsed, st)
		entry := explainCacheEntry(st, false, affected, via, reason)
		entry.Evidence = evidence
		entries = append(entries, entry)
	}
	entries = append(entries, unaffected...)

	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	return ExplainReport{
		Entries: entries,
		Invoker: env.invokerEq,
	}, nil
}

func explainCacheEntry(st *targetState, cached, affected bool, via, reason string) ExplainEntry {
	return ExplainEntry{
		Path:     st.relPath,
		Cached:   cached,
		Affected: affected,
		Via:      via,
		Reason:   reason,
	}
}

// ioDiscard drops discovery output: explain must not print pytest's collect output.
type ioDiscard struct{}

func (ioDiscard) Write(p []byte) (int, error) { return len(p), nil }

// closedPortMissReason names a stored closed port that is no longer refused.
// Explain uses it when the entry would otherwise be a hit.
func negativeInputMissReason(env *runEnv, st *targetState) string {
	port := closedPortMissReason(env, st)
	host := unresolvedHostMissReason(env, st)
	if port == "" {
		return host
	}
	if host == "" {
		return port
	}
	return port + "; " + host
}

// unresolvedHostMissReason names a stored unresolved host that now resolves,
// or whose lookup failed for a reason other than not-found.
func unresolvedHostMissReason(env *runEnv, st *targetState) string {
	if st == nil || env == nil || env.hosts == nil {
		return ""
	}
	deps := negativeInputDeps(st)
	if len(deps) == 0 {
		if rec, err := env.store.LoadDeps(st.baseKey); err == nil && rec != nil {
			deps = rec.Deps
		}
	}
	var parts []string
	seen := map[string]struct{}{}
	for _, path := range deps {
		host, ok := fingerprint.ParseUnresolvedHost(path)
		if !ok {
			continue
		}
		if _, dup := seen[host.Host]; dup {
			continue
		}
		seen[host.Host] = struct{}{}
		err := env.hosts.Resolve(host)
		if err == nil {
			continue
		}
		if errors.Is(err, fingerprint.ErrHostResolves) {
			parts = append(parts, fmt.Sprintf("host %s now resolves", host.Host))
			continue
		}
		parts = append(parts, fmt.Sprintf("host %s: %s", host.Host, err.Error()))
	}
	if len(parts) == 0 {
		return ""
	}
	sort.Strings(parts)
	return strings.Join(parts, "; ")
}

func closedPortMissReason(env *runEnv, st *targetState) string {
	if st == nil || env == nil || env.ports == nil {
		return ""
	}
	deps := closedPortDeps(st)
	if len(deps) == 0 {
		if rec, err := env.store.LoadDeps(st.baseKey); err == nil && rec != nil {
			deps = rec.Deps
		}
	}
	var open []string
	seen := map[string]struct{}{}
	for _, path := range deps {
		addr, ok := fingerprint.ParseClosedPort(path)
		if !ok {
			continue
		}
		if _, dup := seen[addr.String()]; dup {
			continue
		}
		seen[addr.String()] = struct{}{}
		if err := env.ports.Probe(addr); err != nil {
			open = append(open, addr.String())
		}
	}
	if len(open) == 0 {
		return ""
	}
	sort.Strings(open)
	parts := make([]string, len(open))
	for i, addr := range open {
		parts[i] = fmt.Sprintf("local port %s is now open", addr)
	}
	return strings.Join(parts, "; ")
}

func diagnoseMiss(env *runEnv, parsed ParsedArgs, st *targetState) string {
	reason, _ := diagnoseMissDetailed(env, parsed, st)
	return reason
}

func diagnoseMissDetailed(env *runEnv, _ ParsedArgs, st *targetState) (string, []cache.UncacheableEvidence) {
	relRepo := relSlashPath(env.proj.RepoRoot, st.absPath)
	meta := env.store.LoadTestMeta(relRepo)
	if meta == nil {
		return "no entry for this baseKey", nil
	}

	var reasons []string
	var evidence []cache.UncacheableEvidence
	if portReason := negativeInputMissReason(env, st); portReason != "" {
		reasons = append(reasons, portReason)
	}
	// A hit is not a rewrite, so Passed stays false after a later failure on other
	// inputs. The failure belongs to the inputs being explained only when its
	// fullKey is the current one.
	if !meta.Passed && (meta.FullKey == "" || meta.FullKey == st.fullKey) {
		reasons = append(reasons, "failed last run")
	}
	if meta.BaseKey != "" && meta.BaseKey != st.baseKey {
		reasons = append(reasons, diffBaseInputs()...)
	}
	if meta.UncacheableReason != "" {
		reasons = append(reasons, meta.UncacheableReason)
		if meta.Passed && len(meta.UncacheableEvidence) > 0 {
			evidence = dedupAndCapEvidence(meta.UncacheableEvidence, maxUncacheableEvidence)
		}
	}
	reasons = append(reasons, diffDepsAndEnv(env, st, meta)...)
	if len(reasons) == 0 {
		if rec, _ := env.store.LoadDeps(st.baseKey); rec == nil {
			return "no entry for this baseKey", nil
		}
		// Inputs still match the last pass, so the miss is the entry itself.
		key := meta.LastPassFullKey
		if key == "" {
			key = meta.FullKey
		}
		if key == "" {
			return "cache entry missing or evicted", nil
		}
		entry, err := env.store.LoadEntry(key)
		if err != nil || entry == nil {
			return "cache entry missing or evicted", nil
		}
		return "cache entry missing or evicted", nil
	}
	return strings.Join(dedupStrings(reasons), "; "), evidence
}

func diffBaseInputs() []string {
	return []string{"baseKey changed (python, pytest, project files, flags or allowlisted env)"}
}

func diffDepsAndEnv(env *runEnv, st *targetState, meta *cache.TestFileMeta) []string {
	var reasons []string
	rec, _ := env.store.LoadDeps(st.baseKey)
	if rec != nil {
		// LastPassDeps and the dep record are the same HashVariantDeps result.
		// Recompute with the stored executed set so an fdep hash is not compared
		// to a whole-file hash. A fresh memo: the lookup memo still holds the
		// bytes from before this edit.
		reasons = append(reasons, diffVariantDeps(env, rec.Variants()[0], meta.LastPassDeps)...)
	} else {
		reasons = append(reasons, diffWholeDepHashes(env, meta.LastPassDeps)...)
	}
	for _, oldEnv := range meta.LastPassEnv {
		curVal, curSet := fingerprint.LookupEnvValueWithRuntime(oldEnv.Key, env.runtimeDir())
		if oldEnv.Set != curSet || (curSet && oldEnv.Value != curVal) {
			reasons = append(reasons, formatEnvChange(oldEnv.Key, formatEnvVal(oldEnv.Value, oldEnv.Set), formatEnvVal(curVal, curSet)))
		}
	}
	return reasons
}

// diffVariantDeps recomputes each stored dependency through hashVariantDeps and
// reports only the paths whose digest changed. A per-function module is then
// named by skeleton or by the executed function bodies that changed.
func diffVariantDeps(env *runEnv, variant cache.DepVariant, stored []cache.DepHash) []string {
	if len(stored) == 0 {
		stored = nil
	}
	// Lookup memoized these files. Drop that so an edit since the last pass is visible.
	for _, rel := range variant.Deps {
		env.segments.ForgetPath(filepath.Join(env.proj.RepoRoot, filepath.FromSlash(rel)))
	}
	current, ok := env.hashVariantDeps(newHashMemo(), variant)
	if !ok {
		return diffWholeDepHashes(env, stored)
	}
	curByPath := make(map[string]string, len(current))
	for _, d := range current {
		curByPath[d.Path] = d.Hash
	}
	var reasons []string
	seen := make(map[string]struct{}, len(stored))
	for _, old := range stored {
		seen[old.Path] = struct{}{}
		curHash, found := curByPath[old.Path]
		if _, isClosed := fingerprint.ParseClosedPort(old.Path); isClosed {
			continue
		}
		shown := displayDepPath(env, old.Path)
		if !found {
			reasons = append(reasons, fmt.Sprintf("dependency unreadable: %s", shown))
			continue
		}
		if curHash == old.Hash {
			continue
		}
		reasons = append(reasons, describeDepChange(env, variant, old.Path, old.Hash, curHash))
	}
	for _, cur := range current {
		if _, ok := seen[cur.Path]; ok {
			continue
		}
		if _, isClosed := fingerprint.ParseClosedPort(cur.Path); isClosed {
			continue
		}
		reasons = append(reasons, fmt.Sprintf("new file: %s (%s, %s→%s)", displayDepPath(env, cur.Path), hashKind(cur.Hash), hashMissing, shortHash(cur.Hash)))
	}
	return reasons
}

func describeDepChange(env *runEnv, variant cache.DepVariant, rel, oldHash, curHash string) string {
	shown := displayDepPath(env, rel)
	if !variant.StaticOnly && strings.HasPrefix(oldHash, "fdep-") {
		if detail := describeFuncDepChange(env, variant, rel); detail != "" {
			return fmt.Sprintf("dependency changed: %s: %s", shown, detail)
		}
	}
	return fmt.Sprintf("dependency changed: %s (%s, %s→%s)", shown, hashKind(oldHash), shortHash(oldHash), shortHash(curHash))
}

// describeFuncDepChange names the skeleton and the executed function bodies
// whose segment hash differs from the hashes stored with the variant.
func describeFuncDepChange(env *runEnv, variant cache.DepVariant, rel string) string {
	cur, ok := currentSegment(env, rel)
	if !ok || cur.wholeFile {
		return ""
	}
	var parts []string
	if old, stored := variant.Skeleton[rel]; stored && old != cur.skeleton {
		parts = append(parts, "skeleton changed")
	}
	prefix := rel + "\x00"
	for key, oldHash := range variant.Bodies {
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		qual := strings.TrimPrefix(key, prefix)
		body, found := cur.bodies[qual]
		switch {
		case !found:
			parts = append(parts, fmt.Sprintf("function %s removed", qual))
		case body != oldHash:
			parts = append(parts, fmt.Sprintf("body of %s changed", qual))
		}
	}
	sort.Strings(parts)
	return strings.Join(parts, "; ")
}

// diffWholeDepHashes is the fallback when no dep record is stored. It compares
// whole-file hashes, which is what a data file and a static record use.
func diffWholeDepHashes(env *runEnv, oldDeps []cache.DepHash) []string {
	var reasons []string
	for _, oldDep := range oldDeps {
		if _, isClosed := fingerprint.ParseClosedPort(oldDep.Path); isClosed {
			continue
		}
		abs := filepath.Join(env.proj.RepoRoot, filepath.FromSlash(oldDep.Path))
		curHash, err := env.hasher.HashDependency(abs)
		shown := displayDepPath(env, oldDep.Path)
		if err != nil {
			reasons = append(reasons, fmt.Sprintf("dependency unreadable: %s", shown))
			continue
		}
		if curHash == oldDep.Hash {
			continue
		}
		kind := hashKind(oldDep.Hash)
		switch {
		case oldDep.Hash == hashMissing && curHash != hashMissing:
			reasons = append(reasons, fmt.Sprintf("new file: %s (%s, %s→%s)", shown, kind, hashMissing, shortHash(curHash)))
		case oldDep.Hash != hashMissing && curHash == hashMissing:
			reasons = append(reasons, fmt.Sprintf("missing file: %s (%s, %s→%s)", shown, kind, shortHash(oldDep.Hash), hashMissing))
		default:
			reasons = append(reasons, fmt.Sprintf("dependency changed: %s (%s, %s→%s)", shown, kind, shortHash(oldDep.Hash), shortHash(curHash)))
		}
	}
	return reasons
}

type currentSegments struct {
	skeleton  string
	whole     string
	wholeFile bool
	bodies    map[string]string
}

func currentSegment(env *runEnv, rel string) (currentSegments, bool) {
	abs := filepath.Join(env.proj.RepoRoot, filepath.FromSlash(rel))
	env.segments.ForgetPath(abs)
	whole, err := env.hasher.HashDependency(abs)
	if err != nil {
		return currentSegments{}, false
	}
	out := currentSegments{whole: whole, bodies: map[string]string{}}
	if !env.cfg.NormalizeHash || !fingerprint.IsNormalizableExt(rel) || fingerprint.IsTestOrConftest(rel) {
		out.wholeFile = true
		return out, true
	}
	src, err := fingerprint.ReadRepoFile(env.proj.RepoRoot, rel, env.segments)
	if err != nil {
		out.wholeFile = true
		return out, true
	}
	seg, err := env.segments.Segment(rel, src)
	if err != nil {
		out.wholeFile = true
		return out, true
	}
	out.skeleton = seg.SkeletonHash
	for qual, body := range seg.BodyByQual() {
		out.bodies[qual] = body.Hash
	}
	return out, true
}

func hashKind(h string) string {
	switch {
	case h == "" || h == hashMissing:
		return h
	case strings.HasPrefix(h, "seg-"):
		return "segment"
	case strings.HasPrefix(h, "fdep-"):
		return "function"
	case strings.HasPrefix(h, "norm-"):
		return "normalized"
	case strings.HasPrefix(h, "raw:"):
		return "raw"
	case strings.HasPrefix(h, "dir:"):
		return "directory"
	case h == fingerprint.ClosedPortHash:
		return "closed"
	default:
		return "hash"
	}
}

func displayDepPath(env *runEnv, repoRelPath string) string {
	if env.proj.ProjectRoot != "" && env.proj.ProjectRoot != env.proj.RepoRoot {
		abs := filepath.Join(env.proj.RepoRoot, filepath.FromSlash(repoRelPath))
		projRel := relSlashPath(env.proj.ProjectRoot, abs)
		if !strings.HasPrefix(projRel, "..") {
			return projRel
		}
	}
	return repoRelPath
}

func formatEnvChange(key, oldDisplay, curDisplay string) string {
	if key == fingerprint.EnvNamesKey {
		return "the set of environment variables changed (the test lists os.environ): " +
			fingerprint.DescribeEnvNamesChange(strings.Trim(oldDisplay, `"`), strings.Trim(curDisplay, `"`))
	}
	return fmt.Sprintf("env var changed: %s (%s→%s)", key, oldDisplay, curDisplay)
}

func shortHash(h string) string {
	if h == "" || h == hashMissing {
		return h
	}
	if tag, hexPart, ok := strings.Cut(h, ":"); ok && len(hexPart) > 8 {
		return tag + ":" + hexPart[:8]
	}
	if len(h) > 12 {
		return h[:12]
	}
	return h
}

func formatEnvVal(val string, set bool) string {
	if !set {
		return unsetEnvDisplay
	}
	return fmt.Sprintf("%q", val)
}
