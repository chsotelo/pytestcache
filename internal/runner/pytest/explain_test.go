package pytest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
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

func TestExplainOldRecordWithoutEvidence(t *testing.T) {
	repo := resolveRealPath(t.TempDir())
	cacheDir := t.TempDir()
	writeRepoFile(t, repo, "pyproject.toml", "[tool.pytest.ini_options]\ntestpaths = [\"tests\"]\n")
	writeRepoFile(t, repo, "tests/test_old.py", "def test_old():\n    assert True\n")
	writeRepoFile(t, repo, "tests/test_failed.py", "def test_failed():\n    assert False\n")

	t.Setenv("PYTESTCACHE_DIR", cacheDir)
	t.Setenv("PYTESTCACHE_CONFIG_DIR", t.TempDir())

	env, err := prepareRunEnv(repo, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	parsed := ParseArgsWithEnv(env.proj.PytestCfg.AddOpts, "", nil)
	absOld := resolveRealPath(filepath.Join(repo, "tests/test_old.py"))
	absFail := resolveRealPath(filepath.Join(repo, "tests/test_failed.py"))
	cands := discoverCandidateOrFatal(t, env, parsed)
	discKey := computeDiscoveryKey(env, parsed, cands, true)
	saveCollectedWithWarnings(env, discKey, cands, []string{absOld, absFail}, 0, nil)
	states, err := buildTargetStates(env, parsed, []string{absOld, absFail})
	if err != nil {
		t.Fatal(err)
	}
	baseByPath := map[string]string{}
	for _, st := range states {
		baseByPath[st.relPath] = st.baseKey
	}

	// Write a legacy meta JSON without uncacheableEvidence field.
	oldMeta := map[string]any{
		"formatVersion":     cache.FormatVersion,
		"testFile":          "tests/test_old.py",
		"baseKey":           baseByPath["tests/test_old.py"],
		"passed":            true,
		"uncacheableReason": "socket.connect",
		"updatedAt":         time.Now().UTC().Format(time.RFC3339),
	}
	rawOld, err := json.Marshal(oldMeta)
	if err != nil {
		t.Fatal(err)
	}
	oldMetaPath := filepath.Join(env.store.RepoDir, "meta")
	if err := os.MkdirAll(oldMetaPath, 0o755); err != nil {
		t.Fatal(err)
	}
	// Save via Store first to locate exact hashed filename, then overwrite with legacy JSON.
	if err := env.store.SaveTestMeta(cache.TestFileMeta{TestFile: "tests/test_old.py"}); err != nil {
		t.Fatal(err)
	}
	metaFiles, err := os.ReadDir(oldMetaPath)
	if err != nil || len(metaFiles) != 1 {
		t.Fatalf("expected 1 meta file, got %v %v", metaFiles, err)
	}
	if err := os.WriteFile(filepath.Join(oldMetaPath, metaFiles[0].Name()), rawOld, 0o644); err != nil {
		t.Fatal(err)
	}
	_ = absOld

	// Save a failed meta that also carries an uncacheableReason: failed files must be explained as today.
	if err := env.store.SaveTestMeta(cache.TestFileMeta{
		TestFile:          "tests/test_failed.py",
		BaseKey:           "fail-base",
		Passed:            false,
		UncacheableReason: "socket.connect",
		UncacheableEvidence: []cache.UncacheableEvidence{{
			Reason:  "socket.connect",
			Address: "127.0.0.1:9999",
		}},
		UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	_ = absFail

	rep, err := New().ExplainDetailed(context.Background(), ExplainOptions{WorkDir: repo})
	if err != nil {
		t.Fatal(err)
	}
	byPath := map[string]ExplainEntry{}
	for _, e := range rep.Entries {
		byPath[e.Path] = e
	}
	oldEntry := byPath["tests/test_old.py"]
	if oldEntry.Cached || oldEntry.Reason != "socket.connect" || len(oldEntry.Evidence) != 0 {
		t.Fatalf("legacy uncacheable entry mismatch: %+v", oldEntry)
	}
	failEntry := byPath["tests/test_failed.py"]
	if failEntry.Cached || !strings.Contains(failEntry.Reason, "failed last run") || len(failEntry.Evidence) != 0 {
		t.Fatalf("failed entry must be explained without uncacheable evidence: %+v", failEntry)
	}
}

func discoverCandidateOrFatal(t *testing.T, env *runEnv, parsed ParsedArgs) []candidateFile {
	t.Helper()
	cands, err := discoverCandidateFiles(env.proj.ProjectRoot, env.proj.ProjectRoot, parsed.Positionals)
	if err != nil {
		t.Fatal(err)
	}
	return cands
}

func TestMergeAndCapUncacheableEvidence(t *testing.T) {
	var items []cache.UncacheableEvidence
	for i := 0; i < 15; i++ {
		items = append(items, cache.UncacheableEvidence{
			Reason:     "subprocess.Popen",
			Executable: "/bin/echo",
			Args:       []string{fmt.Sprintf("arg-%d", i)},
			NodeID:     "tests/test_cap.py::test_many",
		})
		// Duplicate entry immediately after.
		items = append(items, cache.UncacheableEvidence{
			Reason:     "subprocess.Popen",
			Executable: "/bin/echo",
			Args:       []string{fmt.Sprintf("arg-%d", i)},
			NodeID:     "tests/test_cap.py::test_many",
		})
	}
	merged := mergeFileRecords([]pluginFileRecord{{
		File:                "tests/test_cap.py",
		Tests:               map[string]string{"tests/test_cap.py::test_many": "passed"},
		ExpectedNodeids:     []string{"tests/test_cap.py::test_many"},
		UncacheableReasons:  []string{"subprocess.Popen"},
		UncacheableEvidence: items,
	}})
	if len(merged.uncacheableEvidence) != maxUncacheableEvidence {
		t.Fatalf("got %d evidence entries, want cap %d", len(merged.uncacheableEvidence), maxUncacheableEvidence)
	}
	for i := 0; i < maxUncacheableEvidence; i++ {
		wantArg := fmt.Sprintf("arg-%d", i)
		if len(merged.uncacheableEvidence[i].Args) != 1 || merged.uncacheableEvidence[i].Args[0] != wantArg {
			t.Fatalf("evidence[%d].Args = %v, want [%s]", i, merged.uncacheableEvidence[i].Args, wantArg)
		}
	}
}

func TestExplainUncacheableEvidenceLiveSocketAndSubprocess(t *testing.T) {
	py := findMatrixPython(t, "3.11")
	if py == "" {
		py = findPython312PlusWithPytest(t)
	}
	if py == "" {
		t.Skip("skipping live uncacheable evidence test: no python with pytest found")
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("skipping socket evidence test (loopback listen blocked): %v", err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	extAddr := ln.Addr().String()

	proj := resolveRealPath(t.TempDir())
	write := func(rel, src string) {
		t.Helper()
		writeRepoFile(t, proj, rel, src)
		ageTestFile(t, filepath.Join(proj, filepath.FromSlash(rel)))
	}

	write("pyproject.toml", "[tool.pytest.ini_options]\ntestpaths = [\"tests\"]\n")
	write("ptc.json", `{"isolate": true, "revalidateRate": 0}`)
	write("tests/test_pure_ok.py", "def test_ok():\n    assert True\n")
	write("tests/test_self_sock.py", `import socket

_KEEP = []

def test_bind_and_connect_self():
    srv = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    srv.bind(("127.0.0.1", 0))
    srv.listen(1)
    _KEEP.append(srv)
    port = srv.getsockname()[1]
    cli = socket.create_connection(("127.0.0.1", port), timeout=2.0)
    conn, _ = srv.accept()
    conn.close()
    cli.close()
`)
	write("tests/test_child_bound_sock.py", `import subprocess, sys

def test_child_binds_parent_connects():
    code = (
        "import socket; "
        "srv = socket.socket(socket.AF_INET, socket.SOCK_STREAM); "
        "srv.bind(('127.0.0.1', 0)); "
        "srv.listen(1); "
        "port = srv.getsockname()[1]; "
        "cli = socket.create_connection(('127.0.0.1', port), timeout=2.0); "
        "conn, _ = srv.accept(); "
        "conn.close(); "
        "cli.close()"
    )
    res = subprocess.run([sys.executable, "-c", code], check=True)
    assert res.returncode == 0
`)
	write("tests/test_ext_loopback.py", fmt.Sprintf(`import socket

def test_connect_external_loopback():
    host, port = %q.split(":")
    cli = socket.create_connection((host, int(port)), timeout=2.0)
    cli.close()
`, extAddr))
	write("tests/test_nonloopback_sock.py", `import socket

def test_connect_nonloopback():
    s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    s.settimeout(0.05)
    try:
        s.connect(("192.0.2.1", 9))
    except OSError:
        pass
    finally:
        s.close()
`)
	write("tests/test_unix_sock.py", `import os, socket, tempfile

def test_connect_unix():
    if not hasattr(socket, "AF_UNIX"):
        return
    with tempfile.TemporaryDirectory() as td:
        path = os.path.join(td, "svc.sock")
        s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        try:
            s.connect(path)
        except OSError:
            pass
        finally:
            s.close()
`)
	write("tests/test_subproc.py", `import shutil, subprocess

def test_popen_echo():
    exe = shutil.which("echo") or "/bin/echo"
    res = subprocess.run([exe, "alpha", "beta", "gamma"], capture_output=True, text=True, check=True)
    assert "alpha" in res.stdout
`)
	write("tests/test_untraced_sub.py", `import subprocess, sys

def test_isolated_python():
    res = subprocess.run([sys.executable, "-I", "-c", "print('ok')"], capture_output=True, text=True, check=True)
    assert res.stdout.strip() == "ok"
`)
	write("tests/test_ossystem.py", `import os

def test_os_system():
    rc = os.system("true")
    assert rc == 0
`)
	write("tests/test_getaddrinfo.py", `import socket

def test_nonloopback_getaddrinfo():
    res = socket.getaddrinfo("192.0.2.1", 443, 0, 0, 0, socket.AI_NUMERICHOST)
    assert len(res) > 0
`)
	write("tests/test_cap_many.py", `import shutil, subprocess

def test_many_subprocs():
    exe = shutil.which("echo") or "/bin/echo"
    for i in range(14):
        subprocess.run([exe, f"item-{i}"], capture_output=True, check=True)
`)

	t.Setenv("PYTESTCACHE_DIR", t.TempDir())
	t.Setenv("PYTESTCACHE_CONFIG_DIR", t.TempDir())
	t.Setenv("VIRTUAL_ENV", filepath.Dir(filepath.Dir(py)))

	runOnce := func() string {
		t.Helper()
		var out, errBuf bytes.Buffer
		code, err := New().RunTests(context.Background(), RunOptions{
			WorkDir:         proj,
			NoRevalidate:    true,
			SkipCompatCheck: true,
			Stdout:          &out,
			Stderr:          &errBuf,
		})
		if err != nil || code != 0 {
			t.Fatalf("RunTests failed (code=%d, err=%v)\nstdout:\n%s\nstderr:\n%s", code, err, out.String(), errBuf.String())
		}
		return out.String()
	}

	out1 := runOnce()
	if !strings.Contains(out1, "[ptc: 0 cached + 11 run]") {
		t.Fatalf("expected cold 0 cached + 11 run, got:\n%s", out1)
	}
	// Cacheability must be unchanged: only test_pure_ok.py is cached on the second run.
	out2 := runOnce()
	if !strings.Contains(out2, "[ptc: 1 cached + 10 run]") {
		t.Fatalf("expected warm 1 cached + 10 run, got:\n%s", out2)
	}

	entries, err := New().Explain(context.Background(), ExplainOptions{WorkDir: proj})
	if err != nil {
		t.Fatal(err)
	}
	byPath := make(map[string]ExplainEntry, len(entries))
	for _, e := range entries {
		byPath[e.Path] = e
	}

	if e := byPath["tests/test_pure_ok.py"]; !e.Cached || e.Reason != "cached" || len(e.Evidence) != 0 {
		t.Fatalf("cached file unexpected: %+v", e)
	}

	// Self-bound loopback socket (bind + connect).
	selfEntry := byPath["tests/test_self_sock.py"]
	if selfEntry.Cached || len(selfEntry.Evidence) < 2 {
		t.Fatalf("expected bind+connect evidence for test_self_sock.py, got %+v", selfEntry)
	}
	var sawBind, sawSelfConnect bool
	for _, ev := range selfEntry.Evidence {
		if ev.NodeID != "tests/test_self_sock.py::test_bind_and_connect_self" {
			t.Fatalf("unexpected nodeid in self_sock: %+v", ev)
		}
		if ev.Loopback == nil || !*ev.Loopback || ev.SelfBound == nil || !*ev.SelfBound {
			t.Fatalf("expected loopback=true self_bound=true in self_sock, got %+v", ev)
		}
		if !strings.HasPrefix(ev.Address, "127.0.0.1:") || strings.HasSuffix(ev.Address, ":0") {
			t.Fatalf("expected resolved 127.0.0.1:<port> address, got %+v", ev)
		}
		if ev.Reason == "socket.bind" {
			sawBind = true
		}
		if ev.Reason == "socket.connect" {
			sawSelfConnect = true
		}
	}
	if !sawBind || !sawSelfConnect {
		t.Fatalf("missing bind (%v) or connect (%v) in %+v", sawBind, sawSelfConnect, selfEntry.Evidence)
	}

	// Child-bound port connected to by parent.
	childEntry := byPath["tests/test_child_bound_sock.py"]
	var sawChildConnect bool
	for _, ev := range childEntry.Evidence {
		if ev.Reason == "socket.connect" {
			sawChildConnect = true
			if ev.Loopback == nil || !*ev.Loopback || ev.SelfBound == nil || !*ev.SelfBound {
				t.Fatalf("child-bound connect must have loopback=true self_bound=true, got %+v", ev)
			}
			if ev.NodeID != "tests/test_child_bound_sock.py::test_child_binds_parent_connects" {
				t.Fatalf("unexpected nodeid in child_bound_sock: %+v", ev)
			}
		}
	}
	if !sawChildConnect {
		t.Fatalf("expected socket.connect evidence for child-bound socket, got %+v", childEntry.Evidence)
	}

	// External loopback listener (not self-bound).
	extEntry := byPath["tests/test_ext_loopback.py"]
	if len(extEntry.Evidence) != 1 {
		t.Fatalf("expected 1 evidence for test_ext_loopback.py, got %+v", extEntry)
	}
	extEv := extEntry.Evidence[0]
	if extEv.Reason != "socket.connect" || extEv.Address != extAddr ||
		extEv.Loopback == nil || !*extEv.Loopback ||
		extEv.SelfBound == nil || *extEv.SelfBound ||
		extEv.NodeID != "tests/test_ext_loopback.py::test_connect_external_loopback" {
		t.Fatalf("unexpected external loopback evidence: %+v", extEv)
	}

	// Non-loopback socket.
	nonLoopEntry := byPath["tests/test_nonloopback_sock.py"]
	if len(nonLoopEntry.Evidence) != 1 {
		t.Fatalf("expected 1 evidence for test_nonloopback_sock.py, got %+v", nonLoopEntry)
	}
	nlEv := nonLoopEntry.Evidence[0]
	if nlEv.Reason != "socket.connect" || nlEv.Address != "192.0.2.1:9" ||
		nlEv.Loopback == nil || *nlEv.Loopback ||
		nlEv.SelfBound == nil || *nlEv.SelfBound ||
		nlEv.NodeID != "tests/test_nonloopback_sock.py::test_connect_nonloopback" {
		t.Fatalf("unexpected non-loopback evidence: %+v", nlEv)
	}

	// Unix socket connect.
	unixEntry := byPath["tests/test_unix_sock.py"]
	if len(unixEntry.Evidence) != 1 {
		t.Fatalf("expected 1 evidence for test_unix_sock.py, got %+v", unixEntry)
	}
	uEv := unixEntry.Evidence[0]
	if uEv.Reason != "socket.connect" || !strings.HasSuffix(uEv.Address, "/svc.sock") ||
		uEv.Loopback == nil || *uEv.Loopback ||
		uEv.NodeID != "tests/test_unix_sock.py::test_connect_unix" {
		t.Fatalf("unexpected unix socket evidence: %+v", uEv)
	}

	// Subprocess Popen.
	subEntry := byPath["tests/test_subproc.py"]
	if len(subEntry.Evidence) != 1 {
		t.Fatalf("expected 1 evidence for test_subproc.py, got %+v", subEntry)
	}
	sEv := subEntry.Evidence[0]
	if sEv.Reason != "subprocess.Popen" || !strings.Contains(sEv.Executable, "echo") ||
		len(sEv.Args) != 3 || sEv.Args[0] != "alpha" ||
		sEv.NodeID != "tests/test_subproc.py::test_popen_echo" {
		t.Fatalf("unexpected subprocess evidence: %+v", sEv)
	}

	// Subprocess untraced (-I).
	untracedEntry := byPath["tests/test_untraced_sub.py"]
	if untracedEntry.Reason != "subprocess.untraced" || len(untracedEntry.Evidence) != 1 {
		t.Fatalf("unexpected untraced entry: %+v", untracedEntry)
	}
	utEv := untracedEntry.Evidence[0]
	if utEv.Reason != "subprocess.untraced" || utEv.Executable == "" ||
		len(utEv.Args) == 0 || utEv.Args[0] != "-I" ||
		utEv.NodeID != "tests/test_untraced_sub.py::test_isolated_python" {
		t.Fatalf("unexpected untraced evidence: %+v", utEv)
	}

	// os.system.
	sysEntry := byPath["tests/test_ossystem.py"]
	if len(sysEntry.Evidence) != 1 {
		t.Fatalf("expected 1 evidence for test_ossystem.py, got %+v", sysEntry)
	}
	sysEv := sysEntry.Evidence[0]
	if sysEv.Reason != "os.system" || sysEv.Detail != "true" || sysEv.NodeID != "tests/test_ossystem.py::test_os_system" {
		t.Fatalf("unexpected os.system evidence: %+v", sysEv)
	}

	// socket.getaddrinfo.
	gaiEntry := byPath["tests/test_getaddrinfo.py"]
	if len(gaiEntry.Evidence) != 1 {
		t.Fatalf("expected 1 evidence for test_getaddrinfo.py, got %+v", gaiEntry)
	}
	gaiEv := gaiEntry.Evidence[0]
	if gaiEv.Reason != "socket.getaddrinfo" || gaiEv.Detail != "192.0.2.1:443" || gaiEv.NodeID != "tests/test_getaddrinfo.py::test_nonloopback_getaddrinfo" {
		t.Fatalf("unexpected getaddrinfo evidence: %+v", gaiEv)
	}

	// Cap at 10 distinct entries.
	capEntry := byPath["tests/test_cap_many.py"]
	if len(capEntry.Evidence) != 10 {
		t.Fatalf("expected 10 capped evidence entries for test_cap_many.py, got %d: %+v", len(capEntry.Evidence), capEntry.Evidence)
	}
}
