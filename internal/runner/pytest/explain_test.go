package pytest

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chsotelo/pytestcache/internal/cache"
	"github.com/chsotelo/pytestcache/internal/config"
	"github.com/chsotelo/pytestcache/internal/fingerprint"
)

func TestDiagnoseMissReasons(t *testing.T) {
	repo := t.TempDir()
	modRel := "pkg/mod.py"
	writeRepoFile(t, repo, modRel, "def a():\n    return 1\n\ndef b():\n    return 2\n")
	writeRepoFile(t, repo, "tests/test_a.py", "def test_a():\n    assert True\n")

	env := newExplainEnv(t, repo)
	absTest := filepath.Join(repo, "tests", "test_a.py")
	st := &targetState{
		absPath:  absTest,
		relPath:  "tests/test_a.py",
		baseKey:  "base-1",
		fileHash: "filehash",
	}
	if got := diagnoseMiss(env, ParsedArgs{}, st); got != "no entry for this baseKey" {
		t.Fatalf("missing meta: %q", got)
	}

	stored := hashExplainVariant(t, env, cache.DepVariant{Deps: []string{modRel}})
	if err := env.store.SaveTestMeta(cache.TestFileMeta{
		TestFile:     "tests/test_a.py",
		BaseKey:      "base-1",
		Passed:       true,
		UpdatedAt:    time.Now().UTC(),
		LastPassDeps: stored,
	}); err != nil {
		t.Fatal(err)
	}
	if err := env.store.SaveDeps(cache.DepRecord{
		BaseKey:  "base-1",
		TestFile: "tests/test_a.py",
		Deps:     []string{modRel},
	}); err != nil {
		t.Fatal(err)
	}
	if got := diagnoseMiss(env, ParsedArgs{}, st); got != "cache entry missing or evicted" {
		t.Fatalf("unchanged dep must not look changed, got %q", got)
	}

	writeRepoFile(t, repo, modRel, "x = 1\n\ndef a():\n    return 1\n\ndef b():\n    return 2\n")
	reason := diagnoseMiss(env, ParsedArgs{}, st)
	if !containsAll(reason, "pkg/mod.py", "dependency changed") {
		t.Fatalf("expected the edited module, got %q", reason)
	}

	if err := env.store.SaveTestMeta(cache.TestFileMeta{
		TestFile:          "tests/test_a.py",
		BaseKey:           "base-1",
		Passed:            true,
		UncacheableReason: "socket.connect",
		UpdatedAt:         time.Now().UTC(),
		LastPassDeps:      stored,
	}); err != nil {
		t.Fatal(err)
	}
	if got := diagnoseMiss(env, ParsedArgs{}, st); !containsAll(got, "socket.connect") {
		t.Fatalf("expected uncacheable reason, got %q", got)
	}

	if err := env.store.SaveTestMeta(cache.TestFileMeta{
		TestFile:     "tests/test_a.py",
		BaseKey:      "base-1",
		Passed:       false,
		UpdatedAt:    time.Now().UTC(),
		LastPassDeps: stored,
	}); err != nil {
		t.Fatal(err)
	}
	if got := diagnoseMiss(env, ParsedArgs{}, st); !containsAll(got, "failed last run") {
		t.Fatalf("expected failed last run, got %q", got)
	}
}

// TestExplainNamesOnlyTheChangedPerFunctionDep persists two modules hashed the
// way lookup hashes them, then edits one skeleton and one executed body.
func TestExplainNamesOnlyTheChangedPerFunctionDep(t *testing.T) {
	repo := t.TempDir()
	changed := "pkg/changed.py"
	stable := "pkg/stable.py"
	writeRepoFile(t, repo, changed, "CONST = 1\n\ndef get():\n    return CONST\n\ndef other():\n    return 0\n")
	writeRepoFile(t, repo, stable, "VALUE = 2\n\ndef read():\n    return VALUE\n")
	writeRepoFile(t, repo, "tests/test_a.py", "def test_a():\n    assert True\n")

	env := newExplainEnv(t, repo)
	variant := cache.DepVariant{
		Deps: []string{changed, stable},
		ExecutedFuncs: []cache.ExecutedFunc{
			{File: changed, Qualname: "get"},
			{File: stable, Qualname: "read"},
		},
	}
	stored := hashExplainVariant(t, env, variant)
	skel, bodies := segmentRecords(env, "tests/test_a.py", "filehash", wholeExplainHashes(t, env, variant.Deps), variant.ExecutedFuncs, false)
	if err := env.store.SaveDeps(cache.DepRecord{
		BaseKey:       "base-fn",
		TestFile:      "tests/test_a.py",
		Deps:          variant.Deps,
		ExecutedFuncs: variant.ExecutedFuncs,
		Skeleton:      skel,
		Bodies:        bodies,
	}); err != nil {
		t.Fatal(err)
	}
	if err := env.store.SaveTestMeta(cache.TestFileMeta{
		TestFile:     "tests/test_a.py",
		BaseKey:      "base-fn",
		Passed:       true,
		UpdatedAt:    time.Now().UTC(),
		LastPassDeps: stored,
	}); err != nil {
		t.Fatal(err)
	}
	st := &targetState{
		absPath: filepath.Join(repo, "tests", "test_a.py"),
		relPath: "tests/test_a.py",
		baseKey: "base-fn",
	}

	writeRepoFile(t, repo, changed, "CONST = 1\nMODULE = 1\n\ndef get():\n    return CONST\n\ndef other():\n    return 0\n")
	skelReason := diagnoseMiss(env, ParsedArgs{}, st)
	if !strings.Contains(skelReason, changed+": skeleton changed") {
		t.Fatalf("skeleton edit must name %s skeleton, got %q", changed, skelReason)
	}
	if strings.Contains(skelReason, stable) || strings.Contains(skelReason, "body of") {
		t.Fatalf("skeleton edit must not name the other module or a body, got %q", skelReason)
	}

	writeRepoFile(t, repo, changed, "CONST = 1\n\ndef get():\n    return CONST + 1\n\ndef other():\n    return 0\n")
	bodyReason := diagnoseMiss(env, ParsedArgs{}, st)
	if !strings.Contains(bodyReason, changed+": body of get changed") {
		t.Fatalf("body edit must name get, got %q", bodyReason)
	}
	if strings.Contains(bodyReason, stable) || strings.Contains(bodyReason, "skeleton") || strings.Contains(bodyReason, "other") {
		t.Fatalf("body edit must not name the other module, the skeleton, or an unexecuted function, got %q", bodyReason)
	}
}

func TestExplainHostNowResolves(t *testing.T) {
	repo := t.TempDir()
	env := newExplainEnv(t, repo)
	env.hosts = fingerprint.NewHostResolver()
	env.hosts.SetLookup(func(ctx context.Context, host string) ([]string, error) {
		return []string{"192.0.2.1"}, nil
	})
	st := &targetState{
		absPath: filepath.Join(repo, "tests", "test_a.py"),
		relPath: "tests/test_a.py",
		baseKey: "base-host",
		hit: &cache.Entry{
			Deps: []cache.DepHash{{Path: "unresolved:redis.example", Hash: "unresolved"}},
		},
	}
	got := negativeInputMissReason(env, st)
	if !strings.Contains(got, "host redis.example now resolves") {
		t.Fatalf("explain = %q, want host redis.example now resolves", got)
	}

	env.hosts = fingerprint.NewHostResolver()
	env.hosts.SetLookup(func(ctx context.Context, host string) ([]string, error) {
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	})
	if got := negativeInputMissReason(env, st); got != "" {
		t.Fatalf("not-found must stay a hit, got %q", got)
	}
}

func newExplainEnv(t *testing.T, repo string) *runEnv {
	t.Helper()
	env := &runEnv{
		store:    cache.NewStore(t.TempDir(), repo),
		hasher:   fingerprint.NewHasher(repo, fingerprint.LoadGitState(repo), nil),
		preMemo:  newHashMemo(),
		segments: fingerprint.NewSegmentCache(),
		ports:    fingerprint.NewClosedPortProber(),
		hosts:    fingerprint.NewHostResolver(),
		cfg:      config.Config{NormalizeHash: true},
		proj:     ProjectInfo{RepoRoot: repo, ProjectRoot: repo},
	}
	env.hasher.Configure(fingerprint.HasherOptions{NormalizeHash: true})
	env.hasher.SetSourceCache(env.segments)
	return env
}

func hashExplainVariant(t *testing.T, env *runEnv, variant cache.DepVariant) []cache.DepHash {
	t.Helper()
	got, ok := env.hashVariantDeps(env.preMemo, variant)
	if !ok {
		t.Fatal("hashVariantDeps failed")
	}
	return got
}

func wholeExplainHashes(t *testing.T, env *runEnv, rels []string) []cache.DepHash {
	t.Helper()
	got, ok := env.hashDepPaths(rels)
	if !ok {
		t.Fatal("hashDepPaths failed")
	}
	return got
}

// TestExplainIgnoresAFailureOnOtherInputs fails a file under K2, restores the
// inputs of a passing entry K1, looks that entry up as a hit, and requires
// explain to print cached. A hit does not rewrite meta, matching testcache.
func TestExplainIgnoresAFailureOnOtherInputs(t *testing.T) {
	repo := t.TempDir()
	modRel := "pkg/mod.py"
	writeRepoFile(t, repo, modRel, "def a():\n    return 1\n")
	writeRepoFile(t, repo, "tests/test_a.py", "def test_a():\n    assert True\n")

	env := newExplainEnv(t, repo)
	variant := cache.DepVariant{Deps: []string{modRel}}
	passDeps := hashExplainVariant(t, env, variant)
	passKey := fingerprint.ComputeFullKey(fingerprint.FullKeyInputs{BaseKey: "base-1", Deps: passDeps})
	if err := env.store.SaveDeps(cache.DepRecord{
		BaseKey:  "base-1",
		TestFile: "tests/test_a.py",
		Deps:     []string{modRel},
	}); err != nil {
		t.Fatal(err)
	}
	if err := env.store.SaveEntry(cache.Entry{
		BaseKey:  "base-1",
		FullKey:  passKey,
		TestFile: "tests/test_a.py",
		Passed:   true,
		Deps:     passDeps,
	}); err != nil {
		t.Fatal(err)
	}
	if err := env.store.SaveTestMeta(cache.TestFileMeta{
		TestFile:        "tests/test_a.py",
		BaseKey:         "base-1",
		FullKey:         passKey,
		Passed:          true,
		UpdatedAt:       time.Now().UTC(),
		LastPassFullKey: passKey,
		LastPassDeps:    passDeps,
	}); err != nil {
		t.Fatal(err)
	}

	writeRepoFile(t, repo, modRel, "def a(x=1):\n    return 1\n")
	env.segments.ForgetPath(filepath.Join(repo, modRel))
	failDeps := hashExplainVariant(t, env, variant)
	failKey := fingerprint.ComputeFullKey(fingerprint.FullKeyInputs{BaseKey: "base-1", Deps: failDeps})
	if failKey == passKey {
		t.Fatal("the failing inputs must be a different fullKey")
	}
	if err := saveFailedMeta(env, &targetState{
		absPath: filepath.Join(repo, "tests/test_a.py"),
		relPath: "tests/test_a.py",
		baseKey: "base-1",
		fullKey: failKey,
	}, 10, ""); err != nil {
		t.Fatal(err)
	}

	writeRepoFile(t, repo, modRel, "def a():\n    return 1\n")
	// A real ptc run is a fresh process. Reuse the store so the saved entry is
	// visible, and drop the memo and segment bytes of the edited file.
	restored := newExplainEnv(t, repo)
	restored.store = env.store
	st := &targetState{
		absPath: filepath.Join(repo, "tests/test_a.py"),
		relPath: "tests/test_a.py",
		baseKey: "base-1",
	}
	if !restored.lookupCachedEntry(st) || st.hit == nil || !st.hit.Passed {
		t.Fatal("restored inputs must hit the passing entry")
	}
	// Explain prints cached on a hit and never calls diagnoseMiss. Calling it
	// here checks the same meta a miss would read.
	if got := diagnoseMiss(restored, ParsedArgs{}, st); strings.Contains(got, "failed last run") {
		t.Fatalf("a failure on other inputs must not be reported, got %q", got)
	}
}

func TestExplainQuarantineAndExcludeLabels(t *testing.T) {
	entry := cache.QuarantineEntry{FailedTests: []string{"tests/test_a.py::test_a"}}
	got := formatQuarantineExplainReason(entry)
	if !containsAll(got, "quarantined", "tests/test_a.py::test_a") {
		t.Fatalf("quarantine reason: %q", got)
	}
}

func writeRepoFile(t *testing.T, repo, rel, content string) {
	t.Helper()
	p := filepath.Join(repo, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func containsAll(s string, parts ...string) bool {
	for _, p := range parts {
		if !strings.Contains(s, p) {
			return false
		}
	}
	return true
}
