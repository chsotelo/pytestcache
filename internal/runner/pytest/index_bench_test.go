package pytest

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/chsotelo/pytestcache/internal/cache"
	"github.com/chsotelo/pytestcache/internal/fingerprint"
)

// TestLookupIndexWarmUnder100ms is the B2 budget: 426 files and about 500
// shared modules, answered from a warm index, under 100 ms. The JSON store
// is still read for the entry of each hit; the index replaces the deps and
// meta scans.
func TestLookupIndexWarmUnder100ms(t *testing.T) {
	requireLongTests(t)
	const numTests = 426
	const numModules = 500
	env, states, recDir := setupLargeSharedGraphFixture(t, numTests, numModules)
	window := openRunWindow(env, states)
	if _, err := persistRunResults(persistRequest{
		env: env, misses: states, recDir: recDir, wallMs: 1000, runCnt: numTests, window: window,
	}); err != nil {
		t.Fatal(err)
	}
	if err := env.store.RebuildLookupIndex(); err != nil {
		t.Fatal(err)
	}
	idx, ok := env.store.LoadLookupIndex()
	if !ok {
		t.Fatal("warm index did not load")
	}
	env.lookupIdx = idx
	env.indexMiss = false

	// A fresh process in steady state: empty segment cache, file-hash cache
	// reloaded from disk, fixture files older than the 2s stat cutoff so
	// that cache is consulted. Aging happens before the cache is saved:
	// os.Chtimes moves ctime, and a digest stored under the previous ctime
	// must not be reused. A nil segment cache is not that process: every
	// target would re-segment every module.
	// os.Chtimes sets ctime to now. The on-disk cache refuses a stamp whose
	// ctime is inside the cutoff, so lower the cutoff and wait past it.
	// Sleeping the production 2s would dominate the measurement.
	prevCutoff := cache.StatModTimeCutoff
	cache.StatModTimeCutoff = 50 * time.Millisecond
	t.Cleanup(func() { cache.StatModTimeCutoff = prevCutoff })
	aged := time.Now().Add(-time.Minute)
	if err := filepath.Walk(env.proj.RepoRoot, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		return os.Chtimes(path, aged, aged)
	}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(cache.StatModTimeCutoff + 20*time.Millisecond)
	env.fileCache = cache.NewFileHashCache(filepath.Join(env.store.RepoDir, "filehashes.json"))
	env.hasher = fingerprint.NewHasher(env.proj.RepoRoot, nil, env.fileCache)
	env.hasher.Configure(fingerprint.HasherOptions{NormalizeHash: true})
	env.segments = fingerprint.NewSegmentCache()
	env.hasher.SetSourceCache(env.segments)
	env.preMemo = newHashMemo()
	for _, st := range states {
		if _, err := env.hasher.HashFile(st.absPath); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < numModules; i++ {
		abs := filepath.Join(env.proj.RepoRoot, "app", fmt.Sprintf("mod_%03d.py", i))
		if _, err := env.hasher.LoadSourceFacts(abs); err != nil {
			t.Fatal(err)
		}
	}
	if err := env.fileCache.Save(); err != nil {
		t.Fatal(err)
	}
	reloaded, err := cache.LoadFileHashCache(filepath.Join(env.store.RepoDir, "filehashes.json"))
	if err != nil {
		t.Fatal(err)
	}
	env.fileCache = reloaded
	env.hasher = fingerprint.NewHasher(env.proj.RepoRoot, nil, reloaded)
	env.hasher.Configure(fingerprint.HasherOptions{NormalizeHash: true})
	env.segments = fingerprint.NewSegmentCache()
	env.hasher.SetSourceCache(env.segments)
	env.preMemo = newHashMemo()
	// The stamps are older than the production cutoff now. Restore it
	// before the timed lookup so the measurement uses the real rule.
	cache.StatModTimeCutoff = prevCutoff

	start := time.Now()
	hits := 0
	for _, st := range states {
		st.hit = nil
		st.fullKey = ""
		if env.lookupCachedEntry(st) && st.hit != nil {
			hits++
		}
	}
	elapsed := time.Since(start)
	if hits != numTests {
		t.Fatalf("hits = %d, want %d", hits, numTests)
	}
	t.Logf("warm index lookup (%d files, %d modules): %s", numTests, numModules, elapsed)
	if elapsed > 100*time.Millisecond {
		t.Fatalf("lookup took %s, want < 100ms", elapsed)
	}
}

// TestLookupMissesSameSizeOldMtimeEdit is the e2e data/input.txt edit.
// The file is rewritten at the same length and its mtime is set back.
// Lookup must miss: the stored hash is not the file now.
func TestLookupMissesSameSizeOldMtimeEdit(t *testing.T) {
	env, states, recDir := setupLargeSharedGraphFixture(t, 1, 2)
	window := openRunWindow(env, states)
	if _, err := persistRunResults(persistRequest{
		env: env, misses: states, recDir: recDir, wallMs: 10, runCnt: 1, window: window,
	}); err != nil {
		t.Fatal(err)
	}
	if err := env.store.RebuildLookupIndex(); err != nil {
		t.Fatal(err)
	}
	idx, ok := env.store.LoadLookupIndex()
	if !ok {
		t.Fatal("index")
	}
	env.lookupIdx = idx

	dep := filepath.Join(env.proj.RepoRoot, "app", "mod_000.py")
	info, err := os.Stat(dep)
	if err != nil {
		t.Fatal(err)
	}
	body := make([]byte, info.Size())
	for i := range body {
		body[i] = 'x'
	}
	if err := os.WriteFile(dep, body, 0o644); err != nil {
		t.Fatal(err)
	}
	// Same size, mtime set back. ctime moved with the write.
	if err := os.Chtimes(dep, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	// A fresh process: the in-memory hash memo and segment cache are empty,
	// and the file-hash cache is what the previous run saved.
	if err := env.fileCache.Save(); err != nil {
		t.Fatal(err)
	}
	reloaded, err := cache.LoadFileHashCache(filepath.Join(env.store.RepoDir, "filehashes.json"))
	if err != nil {
		t.Fatal(err)
	}
	env.fileCache = reloaded
	env.hasher = fingerprint.NewHasher(env.proj.RepoRoot, nil, reloaded)
	env.hasher.Configure(fingerprint.HasherOptions{NormalizeHash: true})
	env.preMemo = newHashMemo()
	env.segments = fingerprint.NewSegmentCache()
	env.hasher.SetSourceCache(env.segments)
	st := states[0]
	st.hit = nil
	st.fullKey = ""
	if env.lookupCachedEntry(st) && st.hit != nil {
		t.Fatal("lookup hit after a same-size old-mtime edit of a dependency")
	}
}

func TestLookupIndexMissMatchesJSON(t *testing.T) {
	env, states, recDir := setupLargeSharedGraphFixture(t, 4, 6)
	window := openRunWindow(env, states)
	if _, err := persistRunResults(persistRequest{
		env: env, misses: states, recDir: recDir, wallMs: 10, runCnt: 4, window: window,
	}); err != nil {
		t.Fatal(err)
	}
	// No index: JSON answers.
	env.lookupIdx = nil
	var jsonHits []string
	for _, st := range states {
		st.hit = nil
		if env.lookupCachedEntry(st) && st.hit != nil {
			jsonHits = append(jsonHits, st.baseKey+":"+st.fullKey)
		}
		st.hit = nil
		st.fullKey = ""
	}
	if err := env.store.RebuildLookupIndex(); err != nil {
		t.Fatal(err)
	}
	idx, ok := env.store.LoadLookupIndex()
	if !ok {
		t.Fatal("index")
	}
	env.lookupIdx = idx
	var idxHits []string
	for _, st := range states {
		if env.lookupCachedEntry(st) && st.hit != nil {
			idxHits = append(idxHits, st.baseKey+":"+st.fullKey)
		}
	}
	if len(jsonHits) != len(idxHits) {
		t.Fatalf("json %v index %v", jsonHits, idxHits)
	}
	for i := range jsonHits {
		if jsonHits[i] != idxHits[i] {
			t.Fatalf("hit %d: json %s index %s", i, jsonHits[i], idxHits[i])
		}
	}
	// A truncated index is ignored and the JSON path still hits.
	data, err := osRead(env.store.IndexPath())
	if err != nil {
		t.Fatal(err)
	}
	if err := osWrite(env.store.IndexPath(), data[:20]); err != nil {
		t.Fatal(err)
	}
	if _, ok := env.store.LoadLookupIndex(); ok {
		t.Fatal("truncated index loaded")
	}
	env.lookupIdx = nil
	for _, st := range states {
		st.hit = nil
		st.fullKey = ""
		if !env.lookupCachedEntry(st) {
			t.Fatalf("JSON fallback missed %s", st.relPath)
		}
	}
}

func osRead(path string) ([]byte, error) {
	return os.ReadFile(path)
}

func osWrite(path string, data []byte) error {
	return os.WriteFile(path, data, 0o644)
}

func TestIndexQuarantineFlag(t *testing.T) {
	env, states, recDir := setupLargeSharedGraphFixture(t, 1, 2)
	window := openRunWindow(env, states)
	if _, err := persistRunResults(persistRequest{
		env: env, misses: states, recDir: recDir, wallMs: 10, runCnt: 1, window: window,
	}); err != nil {
		t.Fatal(err)
	}
	if err := env.store.RebuildLookupIndex(); err != nil {
		t.Fatal(err)
	}
	rel := relSlashPath(env.proj.RepoRoot, states[0].absPath)
	if err := env.store.AddQuarantine(cache.QuarantineEntry{TestFile: rel, Date: "2026-01-01", Reason: "test"}); err != nil {
		t.Fatal(err)
	}
	env.noteQuarantineIndex(rel, true)
	// The flag is queued. The command writes the index once, here.
	env.finishLookupIndex()
	idx, ok := env.store.LoadLookupIndex()
	if !ok {
		t.Fatal("index")
	}
	base, found := idx.LookupBase(states[0].baseKey)
	if !found || !base.Meta.Quarantined {
		t.Fatalf("quarantine flag: found=%v meta=%+v", found, base.Meta)
	}
}
