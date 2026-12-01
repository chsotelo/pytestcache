package pytest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chsotelo/pytestcache/internal/cache"
	"github.com/chsotelo/pytestcache/internal/config"
	"github.com/chsotelo/pytestcache/internal/fingerprint"
)

func setupLargeSharedGraphFixture(t testing.TB, numTests, numModules int) (*runEnv, []*targetState, string) {
	t.Helper()
	repo := resolveRealPath(t.TempDir())
	cacheDir := resolveRealPath(t.TempDir())
	old := time.Now().Add(-time.Minute)

	writeAged := func(rel, content string) string {
		abs := filepath.Join(repo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(abs, old, old); err != nil {
			t.Fatal(err)
		}
		return abs
	}

	writeAged("app/__init__.py", "from app import mod_000\n")
	for i := 0; i < numModules; i++ {
		var body string
		switch {
		case i+2 < numModules:
			body = fmt.Sprintf("from app import mod_%03d, mod_%03d\nVAL_%d = %d\n", i+1, i+2, i, i)
		case i+1 < numModules:
			body = fmt.Sprintf("from app import mod_%03d\nVAL_%d = %d\n", i+1, i, i)
		default:
			body = fmt.Sprintf("VAL_%d = %d\n", i, i)
		}
		writeAged(fmt.Sprintf("app/mod_%03d.py", i), body)
	}
	writeAged("tests/conftest.py", "from app import mod_000\n")

	recDir := filepath.Join(cacheDir, "rec")
	if err := os.MkdirAll(recDir, 0o755); err != nil {
		t.Fatal(err)
	}

	testAbsPaths := make([]string, 0, numTests)
	for i := 0; i < numTests; i++ {
		rel := fmt.Sprintf("tests/test_%03d.py", i)
		modIdx := i % 10
		abs := writeAged(rel, fmt.Sprintf("from app.mod_%03d import VAL_%d\n\ndef test_val():\n    assert VAL_%d == %d\n", modIdx, modIdx, modIdx, modIdx))
		testAbsPaths = append(testAbsPaths, abs)

		nid := fmt.Sprintf("%s::test_val", rel)
		rec := pluginFileRecord{
			File:            rel,
			AbsFile:         abs,
			Tests:           map[string]string{nid: "passed"},
			ExpectedNodeids: []string{nid},
			DurationMs:      5,
			Output:          rel + " .",
		}
		data, err := json.Marshal(rec)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(recDir, fmt.Sprintf("rec-%03d.json", i)), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	store := cache.NewStore(cacheDir, repo)
	fileCache, err := cache.LoadFileHashCache(filepath.Join(store.RepoDir, "filehashes.json"))
	if err != nil {
		t.Fatal(err)
	}
	hasher := fingerprint.NewHasher(repo, nil, fileCache)
	hasher.Configure(fingerprint.HasherOptions{NormalizeHash: true})
	segs := fingerprint.NewSegmentCache()
	hasher.SetSourceCache(segs)

	cfg, _, err := config.Load(repo, repo)
	if err != nil {
		t.Fatal(err)
	}

	env := &runEnv{
		store:     store,
		fileCache: fileCache,
		hasher:    hasher,
		preMemo:   newHashMemo(),
		segments:  segs,
		cfg:       cfg,
		proj: ProjectInfo{
			ProjectRoot: repo,
			RepoRoot:    repo,
			Python: PythonEnv{
				PythonResolved: "/usr/bin/python3",
				PythonVersion:  "3.12.0",
				PytestVersion:  "8.0.0",
			},
		},
	}

	states, err := buildTargetStates(env, ParsedArgs{}, testAbsPaths)
	if err != nil {
		t.Fatal(err)
	}
	return env, states, recDir
}

// envReadBench is 200_000 os.environ reads under a 40-frame stack, after the
// plugin's wrapper is installed. It prints one line: "seconds <float>".
const envReadBench = `
import os, sys, time

def nest(n):
    if n:
        return nest(n - 1)
    t0 = time.perf_counter()
    for _ in range(200000):
        os.environ["PATH"]
    return time.perf_counter() - t0

print("seconds %.6f" % nest(40))
`

func TestEnvironReadWrapperMicrobench(t *testing.T) {
	requireLongTests(t)
	py := pythonWithPytest(t)
	dir := t.TempDir()
	if err := materializePlugin(dir); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(py, "-c", "import ptc_plugin\n"+envReadBench)
	cmd.Env = append(os.Environ(),
		"PYTHONPATH="+dir,
		"PTC_MODE=shared",
		"PTC_REPO_ROOT="+dir,
		"PTC_PROJECT_ROOT="+dir,
	)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("bench: %v\n%s", err, out.String())
	}
	var secs float64
	if _, err := fmt.Sscanf(out.String(), "seconds %f", &secs); err != nil {
		t.Fatalf("parse bench output %q: %v", out.String(), err)
	}
	t.Logf("200000 os.environ reads under a 40-frame stack: %.3fs", secs)
	if secs >= 3 {
		t.Fatalf("os.environ wrapper took %.3fs, want < 3s", secs)
	}
}

func TestPersistRunResultsLargeSharedGraphPerformance(t *testing.T) {
	requireLongTests(t)
	const numTests = 400
	const numModules = 500
	env, states, recDir := setupLargeSharedGraphFixture(t, numTests, numModules)
	window := openRunWindow(env, states)

	start := time.Now()
	tally, err := persistRunResults(persistRequest{
		env:    env,
		misses: states,
		recDir: recDir,
		wallMs: 1000,
		runCnt: numTests,
		window: window,
		stderr: io.Discard,
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("persistRunResults: %v", err)
	}
	if tally.passed != numTests || tally.failed != 0 || tally.errors != 0 {
		t.Fatalf("unexpected tally: %+v", tally)
	}
	t.Logf("persistRunResults (%d tests, %d modules): %v", numTests, numModules, elapsed)
	if elapsed >= 2*time.Second {
		t.Fatalf("persistRunResults took %v, want < 2s", elapsed)
	}

	// Verify all 400 files actually stored cache entries and hit on re-partition.
	env.preMemo = newHashMemo()
	warmStates, err := buildTargetStates(env, ParsedArgs{}, func() []string {
		out := make([]string, len(states))
		for i, s := range states {
			out[i] = s.absPath
		}
		return out
	}())
	if err != nil {
		t.Fatal(err)
	}
	hits, misses := partitionHits(env, warmStates, partitionOptions{noRevalidate: true})
	if len(hits) != numTests || len(misses) != 0 {
		t.Fatalf("warm lookup got %d hits, %d misses; want %d hits, 0 misses", len(hits), len(misses), numTests)
	}
}

func TestLookup426WarmFileHashCache(t *testing.T) {
	requireLongTests(t)
	const numTests = 426
	const numModules = 500
	env, states, _ := setupLargeSharedGraphFixture(t, numTests, numModules)
	// Prime the file-hash cache the way a previous run would have: one read
	// per module, facts stored by size and mtime.
	for i := 0; i < numModules; i++ {
		abs := filepath.Join(env.proj.RepoRoot, "app", fmt.Sprintf("mod_%03d.py", i))
		if _, err := env.hasher.LoadSourceFacts(abs); err != nil {
			t.Fatal(err)
		}
	}
	if err := env.fileCache.Save(); err != nil {
		t.Fatal(err)
	}
	// A fresh process: empty in-memory segment cache, warm file-hash cache.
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

	abs := make([]string, len(states))
	for i, st := range states {
		abs[i] = st.absPath
	}
	start := time.Now()
	built, err := buildTargetStates(env, ParsedArgs{}, abs)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = partitionHits(env, built, partitionOptions{noRevalidate: true})
	elapsed := time.Since(start)
	t.Logf("lookup %d files, %d modules, warm file-hash cache: %v", numTests, numModules, elapsed)
	if elapsed >= 300*time.Millisecond {
		t.Fatalf("warm lookup took %v, want < 300ms", elapsed)
	}
}

func BenchmarkLookup426WarmFileHashCache(b *testing.B) {
	env, states, _ := setupLargeSharedGraphFixture(b, 426, 500)
	for i := 0; i < 500; i++ {
		abs := filepath.Join(env.proj.RepoRoot, "app", fmt.Sprintf("mod_%03d.py", i))
		if _, err := env.hasher.LoadSourceFacts(abs); err != nil {
			b.Fatal(err)
		}
	}
	abs := make([]string, len(states))
	for i, st := range states {
		abs[i] = st.absPath
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		env.preMemo = newHashMemo()
		env.segments = fingerprint.NewSegmentCache()
		built, err := buildTargetStates(env, ParsedArgs{}, abs)
		if err != nil {
			b.Fatal(err)
		}
		_, _ = partitionHits(env, built, partitionOptions{noRevalidate: true})
	}
}

func BenchmarkPersistRunResults400x500(b *testing.B) {
	env, states, recDir := setupLargeSharedGraphFixture(b, 400, 500)
	window := openRunWindow(env, states)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tally, err := persistRunResults(persistRequest{
			env:    env,
			misses: states,
			recDir: recDir,
			wallMs: 1000,
			runCnt: 400,
			window: window,
			stderr: io.Discard,
		})
		if err != nil || tally.passed != 400 {
			b.Fatalf("persistRunResults failed: tally=%+v err=%v", tally, err)
		}
	}
}

func TestReplayShortSummaryFoldsSkipsByLocationAndReason(t *testing.T) {
	hits := []*targetState{
		{
			relPath: "tests/test_rate_limiting.py",
			hit: &cache.Entry{
				Tests: []cache.CachedTest{
					{
						NodeID:   "tests/test_rate_limiting.py::test_first",
						Outcome:  "skipped",
						Reason:   "Skipped: rate limiting disabled",
						SkipPath: "tests/test_rate_limiting.py",
						Lineno:   573,
					},
					{
						NodeID:   "tests/test_rate_limiting.py::test_second",
						Outcome:  "skipped",
						Reason:   "Skipped: rate limiting disabled",
						SkipPath: "tests/test_rate_limiting.py",
						Lineno:   618,
					},
					{
						NodeID:   "tests/test_rate_limiting.py::test_shared_one",
						Outcome:  "skipped",
						Reason:   "Skipped: no redis",
						SkipPath: "tests/conftest.py",
						Lineno:   42,
					},
				},
			},
		},
		{
			relPath: "tests/test_other.py",
			hit: &cache.Entry{
				Tests: []cache.CachedTest{
					{
						NodeID:   "tests/test_other.py::test_shared_two",
						Outcome:  "skipped",
						Reason:   "Skipped: no redis",
						SkipPath: "tests/conftest.py",
						Lineno:   42,
					},
					{
						NodeID:  "tests/test_other.py::test_ok",
						Outcome: "passed",
					},
					{
						NodeID:  "tests/test_other.py::test_xfail",
						Outcome: "xfailed",
						Reason:  "known bug",
					},
				},
			},
		},
	}

	var outRS bytes.Buffer
	replayShortSummary(&outRS, hits, "s")
	wantRS := strings.Join([]string{
		"=========================== short test summary info ============================",
		"SKIPPED [2] tests/conftest.py:42: no redis",
		"SKIPPED [1] tests/test_rate_limiting.py:573: rate limiting disabled",
		"SKIPPED [1] tests/test_rate_limiting.py:618: rate limiting disabled",
		"",
	}, "\n")
	if outRS.String() != wantRS {
		t.Fatalf("-rs mismatch:\ngot:\n%s\nwant:\n%s", outRS.String(), wantRS)
	}

	var outRA bytes.Buffer
	replayShortSummary(&outRA, hits, "A")
	wantRA := strings.Join([]string{
		"=========================== short test summary info ============================",
		"SKIPPED [2] tests/conftest.py:42: no redis",
		"SKIPPED [1] tests/test_rate_limiting.py:573: rate limiting disabled",
		"SKIPPED [1] tests/test_rate_limiting.py:618: rate limiting disabled",
		"XFAIL tests/test_other.py::test_xfail - known bug",
		"PASSED tests/test_other.py::test_ok",
		"",
	}, "\n")
	if outRA.String() != wantRA {
		t.Fatalf("-rA mismatch:\ngot:\n%s\nwant:\n%s", outRA.String(), wantRA)
	}
}

func TestMergeFileRecordsPreservesTestLocations(t *testing.T) {
	merged := mergeFileRecords([]pluginFileRecord{
		{
			File:            "tests/test_skips.py",
			ExpectedNodeids: []string{"tests/test_skips.py::test_a"},
			Tests:           map[string]string{"tests/test_skips.py::test_a": "skipped"},
			TestReasons:     map[string]string{"tests/test_skips.py::test_a": "Skipped: reason"},
			TestLocations: map[string]pluginTestLocation{
				"tests/test_skips.py::test_a": {Path: "tests/conftest.py", Lineno: 17},
			},
		},
	})
	if len(merged.tests) != 1 {
		t.Fatalf("expected 1 test, got %d", len(merged.tests))
	}
	got := merged.tests[0]
	if got.SkipPath != "tests/conftest.py" || got.Lineno != 17 || got.Reason != "Skipped: reason" {
		t.Fatalf("unexpected cached test: %+v", got)
	}
}
