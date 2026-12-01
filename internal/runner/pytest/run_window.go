package pytest

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/chsotelo/pytestcache/internal/cache"
	"github.com/chsotelo/pytestcache/internal/fingerprint"
)

const freshInputMargin = 2 * time.Second

type inputKind string

const (
	inputProjectFile inputKind = "proj"
	inputDep         inputKind = "dep"
)

type runWindow struct {
	start       time.Time
	mu          sync.Mutex
	before      map[string]string
	rejectMu    sync.Mutex
	rejectCache map[string]string
}

func openRunWindow(env *runEnv, misses []*targetState) *runWindow {
	win := &runWindow{
		start:       time.Now(),
		before:      make(map[string]string),
		rejectCache: make(map[string]string),
	}
	for _, pf := range env.proj.ProjectFiles {
		win.rememberHash(inputProjectFile, pf.Path, pf.Hash)
	}
	for _, st := range misses {
		win.rememberHash(inputDep, relSlashPath(env.proj.RepoRoot, st.absPath), st.fileHash)
		for _, cf := range st.conftests {
			win.rememberHash(inputProjectFile, cf.Path, cf.Hash)
		}
		for _, d := range env.hashKnownDeps(st) {
			win.rememberHash(inputDep, d.Path, d.Hash)
		}
	}
	return win
}

func (w *runWindow) rememberHash(kind inputKind, id, hash string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.before[string(kind)+"\x00"+id] = hash
}

func (w *runWindow) lookupHash(kind inputKind, id string) (string, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	h, ok := w.before[string(kind)+"\x00"+id]
	return h, ok
}

func (e *runEnv) hashKnownDeps(st *targetState) []cache.DepHash {
	var paths []string
	if rec, _ := e.store.LoadDeps(st.baseKey); rec != nil {
		paths = rec.Deps
	} else if meta := e.store.LoadTestMeta(relSlashPath(e.proj.RepoRoot, st.absPath)); meta != nil {
		for _, d := range meta.LastPassDeps {
			paths = append(paths, d.Path)
		}
	}
	hashes, _ := e.hashDepPaths(paths)
	return hashes
}

func (w *runWindow) rejectFile(env *runEnv, kind inputKind, dep cache.DepHash) string {
	cacheKey := string(kind) + "\x00" + dep.Path + "\x00" + dep.Hash
	w.rejectMu.Lock()
	if reason, ok := w.rejectCache[cacheKey]; ok {
		w.rejectMu.Unlock()
		return reason
	}
	w.rejectMu.Unlock()

	reason := w.computeRejectFile(env, kind, dep)

	w.rejectMu.Lock()
	w.rejectCache[cacheKey] = reason
	w.rejectMu.Unlock()
	return reason
}

func (w *runWindow) computeRejectFile(env *runEnv, kind inputKind, dep cache.DepHash) string {
	if prev, ok := w.lookupHash(kind, dep.Path); ok && prev != dep.Hash {
		return fmt.Sprintf("changed during the run: %s", dep.Path)
	}
	if _, ok := fingerprint.ParseClosedPort(dep.Path); ok {
		return ""
	}
	abs := filepath.Join(env.proj.RepoRoot, filepath.FromSlash(dep.Path))
	info, err := os.Stat(abs)
	if err == nil && info.Mode().IsRegular() && !info.ModTime().Before(w.start.Add(-freshInputMargin)) {
		return fmt.Sprintf("modified during or within %s before run: %s", freshInputMargin, dep.Path)
	}
	return ""
}

func (w *runWindow) rejectProjectAndConftest(env *runEnv, st *targetState) string {
	for _, pf := range env.proj.ProjectFiles {
		if reason := w.rejectFile(env, inputProjectFile, pf); reason != "" {
			return reason
		}
	}
	for _, cf := range st.conftests {
		if reason := w.rejectFile(env, inputProjectFile, cf); reason != "" {
			return reason
		}
	}
	return ""
}

func (w *runWindow) rejectModule(env *runEnv, st *targetState, deps []cache.DepHash, memo *hashMemo) string {
	if reason := w.rejectProjectAndConftest(env, st); reason != "" {
		return reason
	}
	relTest := relSlashPath(env.proj.RepoRoot, st.absPath)
	testHash, err := memo.hashDependency(env.hasher, st.absPath)
	if err != nil {
		return fmt.Sprintf("unreadable after run: %s", relTest)
	}
	if reason := w.rejectFile(env, inputDep, cache.DepHash{Path: relTest, Hash: testHash}); reason != "" {
		return reason
	}
	for _, d := range deps {
		if reason := w.rejectFile(env, inputDep, d); reason != "" {
			return reason
		}
	}
	return ""
}
