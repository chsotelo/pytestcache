package pytest

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/chsotelo/pytestcache/internal/cache"
	"github.com/chsotelo/pytestcache/internal/config"
	"github.com/chsotelo/pytestcache/internal/fingerprint"
	"github.com/chsotelo/pytestcache/internal/pyimports"
)

// applyChangedSelection drops discovered files a change since base cannot reach.
// A git failure comes back as ChangedError so the CLI can print it and exit 2.
func applyChangedSelection(ctx context.Context, env *runEnv, parsed ParsedArgs, disc DiscoveryResult) (DiscoveryResult, int, error) {
	changed, err := changedFiles(ctx, env.proj.ProjectRoot, parsed.ChangedSince)
	if err != nil {
		return DiscoveryResult{}, 0, ChangedError{msg: err.Error()}
	}
	all := append(append([]string(nil), disc.Cacheable...), disc.Excluded...)
	kept, _, notAffected := selectAffected(env, parsed, all, changed)
	cacheable, excluded := splitExcluded(env, kept)
	return DiscoveryResult{
		Cacheable: cacheable,
		Excluded:  excluded,
		FromCache: disc.FromCache,
	}, notAffected, nil
}

// affectedReason says why a discovered test file is selected by --changed.
// A file is affected when it is itself changed, or when its dependency set
// contains a changed file. Via is that changed file, repo-relative.
type affectedReason struct {
	absPath string
	relPath string
	via     string
}

// selectAffected keeps the discovered files a change can reach.
// The dependency set is the static import closure always, plus the stored
// deps record (deps, conftest chain, read files) when one exists.
// A change to a project file that is part of the baseKey affects every file.
// notAffected is the count of discovered files left out.
func selectAffected(env *runEnv, parsed ParsedArgs, files, changed []string) (kept []string, reasons []affectedReason, notAffected int) {
	changedSet := changedPathSet(env.proj.RepoRoot, changed)
	if projectFileChanged(env, changedSet) {
		for _, abs := range files {
			reasons = append(reasons, affectedReason{
				absPath: abs,
				relPath: relSlashPath(env.proj.ProjectRoot, abs),
				via:     changedProjectFile(env, changedSet),
			})
		}
		return append([]string(nil), files...), reasons, 0
	}

	resolver := pyimports.NewResolver(pyimports.Options{
		RepoRoot:    env.proj.RepoRoot,
		SearchRoots: buildImportSearchRoots(env.proj),
	})
	for _, abs := range files {
		via := affectingChange(env, resolver, parsed, abs, changedSet)
		if via == "" {
			notAffected++
			continue
		}
		kept = append(kept, abs)
		reasons = append(reasons, affectedReason{
			absPath: abs,
			relPath: relSlashPath(env.proj.ProjectRoot, abs),
			via:     via,
		})
	}
	return kept, reasons, notAffected
}

// affectingChange returns the repo-relative changed path that selects abs, or "".
func affectingChange(env *runEnv, resolver *pyimports.Resolver, parsed ParsedArgs, abs string, changed map[string]struct{}) string {
	rel := relSlashPath(env.proj.RepoRoot, abs)
	if _, ok := changed[rel]; ok {
		return rel
	}
	for _, dep := range fileDependencySet(env, resolver, parsed, abs) {
		if _, ok := changed[dep]; ok {
			return dep
		}
	}
	return ""
}

// fileDependencySet is the static import closure plus, when a deps record
// exists, that record's deps and the file's conftest chain.
func fileDependencySet(env *runEnv, resolver *pyimports.Resolver, parsed ParsedArgs, abs string) []string {
	_, conftestAbs, err := collectFileConftests(env, abs)
	if err != nil {
		conftestAbs = nil
	}
	seeds := append([]string{abs}, conftestAbs...)
	seen := map[string]struct{}{}
	var out []string
	add := func(rel string) {
		rel = filepath.ToSlash(rel)
		if rel == "" || rel == "." || strings.HasPrefix(rel, "..") {
			return
		}
		if _, ok := fingerprint.ParseClosedPort(rel); ok {
			return
		}
		if _, dup := seen[rel]; dup {
			return
		}
		seen[rel] = struct{}{}
		out = append(out, rel)
	}
	for _, dep := range resolver.ResolveClosure(seeds) {
		add(dep)
	}
	for _, p := range conftestAbs {
		add(relSlashPath(env.proj.RepoRoot, p))
	}
	if rec := loadAnyDeps(env, parsed, abs); rec != nil {
		for _, variant := range rec.Variants() {
			for _, dep := range variant.Deps {
				add(dep)
			}
			for _, ef := range variant.ExecutedFuncs {
				add(ef.File)
			}
		}
	}
	return out
}

// loadAnyDeps returns a stored deps record for this file under the current
// baseKey inputs. The test file hash is part of the baseKey, so a changed
// test file has no record under the new key; the caller already selected it.
func loadAnyDeps(env *runEnv, parsed ParsedArgs, abs string) *cache.DepRecord {
	fileHash, err := env.preMemo.hashDependency(env.hasher, abs)
	if err != nil {
		return nil
	}
	conftests, _, err := collectFileConftests(env, abs)
	if err != nil {
		return nil
	}
	baseKey := computeTargetBaseKey(env, parsed, abs, fileHash, conftests)
	rec, err := env.store.LoadDeps(baseKey)
	if err != nil || rec == nil {
		return nil
	}
	return rec
}

func changedPathSet(repoRoot string, changed []string) map[string]struct{} {
	out := make(map[string]struct{}, len(changed))
	for _, abs := range changed {
		rel := relSlashPath(repoRoot, abs)
		if rel == "" || rel == "." || strings.HasPrefix(rel, "..") {
			continue
		}
		out[rel] = struct{}{}
	}
	return out
}

// projectFileChanged reports a change to a file that joins every baseKey.
func projectFileChanged(env *runEnv, changed map[string]struct{}) bool {
	for _, pf := range env.proj.ProjectFiles {
		if _, ok := changed[filepath.ToSlash(pf.Path)]; ok {
			return true
		}
	}
	return false
}

func splitExcluded(env *runEnv, files []string) (cacheable, excluded []string) {
	for _, f := range files {
		rel := relSlashPath(env.proj.ProjectRoot, f)
		if configExcluded(env, rel) {
			excluded = append(excluded, f)
			continue
		}
		cacheable = append(cacheable, f)
	}
	return cacheable, excluded
}

func configExcluded(env *runEnv, rel string) bool {
	return env != nil && config.IsExcluded(env.cfg.Exclude, rel)
}

func changedProjectFile(env *runEnv, changed map[string]struct{}) string {
	var found string
	for _, pf := range env.proj.ProjectFiles {
		p := filepath.ToSlash(pf.Path)
		if _, ok := changed[p]; !ok {
			continue
		}
		if found == "" || p < found {
			found = p
		}
	}
	return found
}
