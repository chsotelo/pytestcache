package pytest

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/chsotelo/pytestcache/internal/runlog"
)

func TestFusedDiscoverAndRunMatchesTwoStep(t *testing.T) {
	py := findMatrixPython(t, "3.11")
	if py == "" {
		py = findPython312PlusWithPytest(t)
	}
	if py == "" {
		t.Skip("skipping fused discovery test: no python with pytest found")
	}

	proj := resolveRealPath(t.TempDir())
	write := func(rel, src string) {
		t.Helper()
		p := filepath.Join(proj, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
		ageTestFile(t, p)
	}
	write("pyproject.toml", "[tool.pytest.ini_options]\ntestpaths = [\"tests\"]\n")
	write("ptc.json", `{"isolate": true, "revalidateRate": 0}`)
	write("conftest.py", "import pytest\n\n@pytest.fixture\ndef fx():\n    return 42\n")
	write("tests/test_pass.py", "def test_ok(fx):\n    assert fx == 42\n\ndef test_two():\n    assert True\n")
	write("tests/test_empty.py", "HELPER = 123\n")
	write("tests/test_deselected.py", "import pytest\n\n@pytest.mark.slow\ndef test_slow():\n    assert True\n")
	write("tests/test_skip_mod.py", "import pytest\npytest.skip('skip mod', allow_module_level=True)\n\ndef test_never():\n    assert False\n")

	cacheBase := t.TempDir()
	t.Setenv("PYTESTCACHE_DIR", cacheBase)
	t.Setenv("PYTESTCACHE_CONFIG_DIR", t.TempDir())
	t.Setenv("VIRTUAL_ENV", filepath.Dir(filepath.Dir(py)))
	t.Setenv("PTC_DISCOVERY_VERIFY", "1")

	var out1, err1 bytes.Buffer
	code1, err := New().RunTests(context.Background(), RunOptions{
		WorkDir:         proj,
		Args:            []string{"-m", "not slow"},
		NoRevalidate:    true,
		SkipCompatCheck: true,
		Stdout:          &out1,
		Stderr:          &err1,
	})
	if err != nil || code1 != 0 {
		t.Fatalf("fused cold run failed (code=%d, err=%v)\nstdout:\n%s\nstderr:\n%s", code1, err, out1.String(), err1.String())
	}
	if !strings.Contains(out1.String(), "2 passed, 1 skipped") {
		t.Fatalf("expected 2 passed, 1 skipped, got:\n%s", out1.String())
	}
	if !strings.Contains(out1.String(), "[ptc: 0 cached + 2 run]") {
		t.Fatalf("expected [ptc: 0 cached + 2 run] on cold fused run, got:\n%s", out1.String())
	}

	// Verify DiscoveryRecord shape & Collected flags match what two-step produces.
	env, err := prepareRunEnv(proj, &err1)
	if err != nil {
		t.Fatal(err)
	}
	candidates, err := discoverCandidateFiles(env.proj.ProjectRoot, proj, nil)
	if err != nil {
		t.Fatal(err)
	}
	discKey := computeDiscoveryKey(env, ParseArgs(nil, []string{"-m", "not slow"}), candidates, true)
	rec := env.store.LoadDiscovery(discKey)
	if rec == nil {
		t.Fatal("expected DiscoveryRecord saved after fused run")
	}
	byPath := map[string]bool{}
	for _, c := range rec.Candidates {
		byPath[c.Path] = c.Collected
	}
	if !byPath["tests/test_pass.py"] || !byPath["tests/test_skip_mod.py"] {
		t.Fatalf("expected test_pass.py and test_skip_mod.py Collected=true, got %+v", byPath)
	}
	if byPath["tests/test_empty.py"] || byPath["tests/test_deselected.py"] {
		t.Fatalf("expected test_empty.py and test_deselected.py Collected=false, got %+v", byPath)
	}

	// Second run: pure cache hit (both files cached, 0 run, no Python needed).
	t.Setenv("PTC_DISCOVERY_VERIFY", "")
	var out2, err2 bytes.Buffer
	code2, err := New().RunTests(context.Background(), RunOptions{
		WorkDir:         proj,
		Args:            []string{"-m", "not slow"},
		NoRevalidate:    true,
		SkipCompatCheck: true,
		Stdout:          &out2,
		Stderr:          &err2,
	})
	if err != nil || code2 != 0 {
		t.Fatalf("warm run failed (code=%d, err=%v)\nstdout:\n%s\nstderr:\n%s", code2, err, out2.String(), err2.String())
	}
	if !strings.Contains(out2.String(), "[ptc: 2 cached + 0 run]") {
		t.Fatalf("expected 2 cached + 0 run on warm run, got:\n%s", out2.String())
	}
}

func TestFusedSlowConftestLoadsOnce(t *testing.T) {
	py := findMatrixPython(t, "3.11")
	if py == "" {
		py = findPython312PlusWithPytest(t)
	}
	if py == "" {
		t.Skip("skipping slow conftest fused test: no python with pytest found")
	}

	proj := resolveRealPath(t.TempDir())
	counterFile := filepath.Join(t.TempDir(), "conftest_loads.txt")
	write := func(rel, src string) {
		t.Helper()
		p := filepath.Join(proj, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
		ageTestFile(t, p)
	}
	write("pyproject.toml", "[tool.pytest.ini_options]\ntestpaths = [\"tests\"]\n")
	write("ptc.json", `{"isolate": true, "revalidateRate": 0}`)
	conftestSrc := "import os\nwith open(\"" + filepath.ToSlash(counterFile) + "\", \"a\") as fh:\n    fh.write(str(os.getpid()) + \"\\n\")\n"
	write("conftest.py", conftestSrc)
	for _, name := range []string{"test_1.py", "test_2.py", "test_3.py", "test_4.py"} {
		write(filepath.Join("tests", name), "def test_ok():\n    assert True\n")
	}

	t.Setenv("PYTESTCACHE_CONFIG_DIR", t.TempDir())
	t.Setenv("VIRTUAL_ENV", filepath.Dir(filepath.Dir(py)))

	baseTwoStep := t.TempDir()
	t.Setenv("PYTESTCACHE_DIR", baseTwoStep)

	t.Setenv("PTC_FUSED_DISABLE", "1")
	var outTwo, errTwo bytes.Buffer
	t0 := time.Now()
	codeTwo, err := New().RunTests(context.Background(), RunOptions{WorkDir: proj, NoRevalidate: true, SkipCompatCheck: true, Stdout: &outTwo, Stderr: &errTwo})
	durTwo := time.Since(t0)
	if err != nil || codeTwo != 0 {
		t.Fatalf("two-step run failed (%d, %v)\n%s\n%s", codeTwo, err, outTwo.String(), errTwo.String())
	}
	loadsTwo, _ := os.ReadFile(counterFile)
	countTwo := len(strings.Split(strings.TrimSpace(string(loadsTwo)), "\n"))

	_ = os.Remove(counterFile)
	baseFused := t.TempDir()
	t.Setenv("PYTESTCACHE_DIR", baseFused)

	t.Setenv("PTC_FUSED_DISABLE", "")
	var outFused, errFused bytes.Buffer
	t1 := time.Now()
	codeFused, err := New().RunTests(context.Background(), RunOptions{WorkDir: proj, NoRevalidate: true, SkipCompatCheck: true, Stdout: &outFused, Stderr: &errFused})
	durFused := time.Since(t1)
	if err != nil || codeFused != 0 {
		t.Fatalf("fused run failed (%d, %v)\n%s\n%s", codeFused, err, outFused.String(), errFused.String())
	}
	loadsFused, _ := os.ReadFile(counterFile)
	countFused := len(strings.Split(strings.TrimSpace(string(loadsFused)), "\n"))

	t.Logf("conftest loads: two-step=%v (%d loads) vs fused=%v (%d load)", durTwo, countTwo, durFused, countFused)
	if countTwo != 2 {
		t.Fatalf("expected 2 conftest loads in two-step mode, got %d", countTwo)
	}
	if countFused != 1 {
		t.Fatalf("expected 1 conftest load in fused mode, got %d", countFused)
	}
}

func TestFusedCollectionErrorAndThreadFallback(t *testing.T) {
	py := findMatrixPython(t, "3.11")
	if py == "" {
		py = findPython312PlusWithPytest(t)
	}
	if py == "" {
		t.Skip("skipping fused error/fallback test: no python with pytest found")
	}

	// 1. Collection error in fused mode exits 2 and does not cache discovery.
	projErr := resolveRealPath(t.TempDir())
	if err := os.MkdirAll(filepath.Join(projErr, "tests"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(projErr, "pyproject.toml"), []byte("[tool.pytest.ini_options]\ntestpaths = [\"tests\"]\n"), 0o644)
	_ = os.WriteFile(filepath.Join(projErr, "tests", "test_bad.py"), []byte("raise RuntimeError('fused collect boom')\n"), 0o644)

	t.Setenv("PYTESTCACHE_DIR", t.TempDir())
	t.Setenv("PYTESTCACHE_CONFIG_DIR", t.TempDir())
	t.Setenv("VIRTUAL_ENV", filepath.Dir(filepath.Dir(py)))

	var outErr, errErr bytes.Buffer
	code, err := New().RunTests(context.Background(), RunOptions{WorkDir: projErr, NoRevalidate: true, SkipCompatCheck: true, Stdout: &outErr, Stderr: &errErr})
	if err != nil || code != 2 {
		t.Fatalf("expected exit 2 on collection error, got code=%d err=%v\nstdout:\n%s\nstderr:\n%s", code, err, outErr.String(), errErr.String())
	}

	// 2. Thread at fork time in conftest triggers clean fallback to two-step path.
	projThr := resolveRealPath(t.TempDir())
	if err := os.MkdirAll(filepath.Join(projThr, "tests"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(projThr, "pyproject.toml"), []byte("[tool.pytest.ini_options]\ntestpaths = [\"tests\"]\n"), 0o644)
	_ = os.WriteFile(filepath.Join(projThr, "conftest.py"), []byte("import threading\nt = threading.Thread(target=threading.Event().wait, daemon=True)\nt.start()\n"), 0o644)
	_ = os.WriteFile(filepath.Join(projThr, "tests", "test_ok.py"), []byte("def test_ok():\n    assert True\n"), 0o644)

	var outThr, errThr bytes.Buffer
	codeThr, err := New().RunTests(context.Background(), RunOptions{WorkDir: projThr, NoRevalidate: true, SkipCompatCheck: true, Stdout: &outThr, Stderr: &errThr})
	if err != nil || codeThr != 0 {
		t.Fatalf("expected thread fallback run to pass, got code=%d err=%v\nstdout:\n%s\nstderr:\n%s", codeThr, err, outThr.String(), errThr.String())
	}
	if !strings.Contains(errThr.String(), "discovery fallback:") {
		t.Fatalf("expected discovery fallback message on stderr, got:\n%s", errThr.String())
	}
}

func TestFusedColdRunExcludesUnselectedCandidatesFromCountsLogExplainAndCache(t *testing.T) {
	py := findMatrixPython(t, "3.11")
	if py == "" {
		py = findPython312PlusWithPytest(t)
	}
	if py == "" {
		t.Skip("skipping fused unselected candidates test: no python with pytest found")
	}

	proj := resolveRealPath(t.TempDir())
	write := func(rel, src string) {
		t.Helper()
		p := filepath.Join(proj, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
		ageTestFile(t, p)
	}
	write("pyproject.toml", "[tool.pytest.ini_options]\ntestpaths = [\"tests\"]\nmarkers = [\"slow\"]\n")
	write("ptc.json", `{"isolate": true, "revalidateRate": 0, "exclude": ["tests/test_excluded_empty.py", "tests/test_excluded_selected.py"]}`)
	write("tests/test_selected.py", "def test_ok():\n    assert True\n")
	write("tests/test_skip_mod.py", "import pytest\npytest.skip('skip mod', allow_module_level=True)\n\ndef test_never():\n    assert False\n")
	write("tests/test_empty.py", "print('UNSELECTED_EMPTY_NOISE')\nHELPER = 123\n")
	write("tests/test_deselected.py", "import pytest\nprint('UNSELECTED_DESELECTED_NOISE')\n\n@pytest.mark.slow\ndef test_slow():\n    assert True\n")
	write("tests/test_excluded_empty.py", "HELPER = 456\n")
	write("tests/test_excluded_selected.py", "def test_ex():\n    assert True\n")

	t.Setenv("PYTESTCACHE_CONFIG_DIR", t.TempDir())
	t.Setenv("VIRTUAL_ENV", filepath.Dir(filepath.Dir(py)))

	runWithMode := func(cacheDir, fusedDisable string) (string, runlog.FileCounts, []ExplainEntry) {
		t.Setenv("PYTESTCACHE_DIR", cacheDir)
		t.Setenv("PTC_FUSED_DISABLE", fusedDisable)
		tr := runlog.NewTrace(runlog.Record{})
		var out, errBuf bytes.Buffer
		args := []string{"-m", "not slow"}
		code, err := New().RunTests(context.Background(), RunOptions{
			WorkDir:         proj,
			Args:            args,
			NoRevalidate:    true,
			SkipCompatCheck: true,
			Stdout:          &out,
			Stderr:          &errBuf,
			Trace:           tr,
		})
		if err != nil || code != 0 {
			t.Fatalf("RunTests (fusedDisable=%q) failed (code=%d, err=%v)\nstdout:\n%s\nstderr:\n%s",
				fusedDisable, code, err, out.String(), errBuf.String())
		}
		entries, err := New().Explain(context.Background(), ExplainOptions{
			WorkDir: proj,
			Args:    args,
		})
		if err != nil {
			t.Fatalf("Explain (fusedDisable=%q) failed: %v", fusedDisable, err)
		}
		return out.String(), tr.CopyRecord().Files, entries
	}

	fusedCache := t.TempDir()
	fusedOut, fusedFiles, fusedExplain := runWithMode(fusedCache, "")
	twoStepOut, twoStepFiles, twoStepExplain := runWithMode(t.TempDir(), "1")

	if !strings.Contains(fusedOut, "[ptc: 0 cached + 3 run]") {
		t.Fatalf("expected fused summary '[ptc: 0 cached + 3 run]', got:\n%s", fusedOut)
	}
	if !strings.Contains(twoStepOut, "[ptc: 0 cached + 3 run]") {
		t.Fatalf("expected two-step summary '[ptc: 0 cached + 3 run]', got:\n%s", twoStepOut)
	}
	for _, unwanted := range []string{
		"test_empty.py",
		"test_deselected.py",
		"test_excluded_empty.py",
		"UNSELECTED_EMPTY_NOISE",
		"UNSELECTED_DESELECTED_NOISE",
	} {
		if strings.Contains(fusedOut, unwanted) {
			t.Fatalf("unselected candidate artifact %q appeared in fused output:\n%s", unwanted, fusedOut)
		}
	}

	if fusedFiles.Discovered != 3 || fusedFiles.Cached != 0 || fusedFiles.Run != 3 {
		t.Fatalf("fused runlog files = %+v, want Discovered=3 Cached=0 Run=3", fusedFiles)
	}
	if fusedFiles != twoStepFiles {
		t.Fatalf("fused runlog files %+v != two-step %+v", fusedFiles, twoStepFiles)
	}

	if len(fusedExplain) != 3 || len(twoStepExplain) != len(fusedExplain) {
		t.Fatalf("explain count mismatch: fused=%+v twoStep=%+v", fusedExplain, twoStepExplain)
	}
	for i := range fusedExplain {
		if !reflect.DeepEqual(fusedExplain[i], twoStepExplain[i]) {
			t.Fatalf("explain[%d] mismatch: fused=%+v twoStep=%+v", i, fusedExplain[i], twoStepExplain[i])
		}
	}

	// Verify unselected candidates were not stored as cache entries or meta.
	t.Setenv("PYTESTCACHE_DIR", fusedCache)
	t.Setenv("PTC_FUSED_DISABLE", "")
	env, err := prepareRunEnv(proj, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"tests/test_empty.py", "tests/test_deselected.py", "tests/test_excluded_empty.py", "tests/test_excluded_selected.py"} {
		if meta := env.store.LoadTestMeta(rel); meta != nil {
			t.Fatalf("unexpected TestFileMeta stored for %s: %+v", rel, meta)
		}
	}
	for _, rel := range []string{"tests/test_selected.py", "tests/test_skip_mod.py"} {
		if meta := env.store.LoadTestMeta(rel); meta == nil || !meta.Passed {
			t.Fatalf("expected passing TestFileMeta for %s, got %+v", rel, meta)
		}
	}

	// Collection error counts as run, while an unselected candidate in the same run does not.
	projErr := resolveRealPath(t.TempDir())
	for rel, src := range map[string]string{
		"pyproject.toml":     "[tool.pytest.ini_options]\ntestpaths = [\"tests\"]\n",
		"tests/test_ok.py":   "def test_ok():\n    assert True\n",
		"tests/test_bad.py":  "raise RuntimeError('collect boom')\n",
		"tests/test_none.py": "HELPER = 1\n",
	} {
		p := filepath.Join(projErr, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
		ageTestFile(t, p)
	}
	t.Setenv("PYTESTCACHE_DIR", t.TempDir())
	trErr := runlog.NewTrace(runlog.Record{})
	var outErr, errErr bytes.Buffer
	codeErr, err := New().RunTests(context.Background(), RunOptions{
		WorkDir:         projErr,
		NoRevalidate:    true,
		SkipCompatCheck: true,
		Stdout:          &outErr,
		Stderr:          &errErr,
		Trace:           trErr,
	})
	if err != nil || codeErr != 2 {
		t.Fatalf("expected exit 2 on collection error, got code=%d err=%v\nstdout:\n%s\nstderr:\n%s",
			codeErr, err, outErr.String(), errErr.String())
	}
	if !strings.Contains(outErr.String(), "[ptc: 0 cached + 2 run]") {
		t.Fatalf("expected '[ptc: 0 cached + 2 run]' with 1 selected + 1 collect error + 1 empty, got:\n%s", outErr.String())
	}
	filesErr := trErr.CopyRecord().Files
	if filesErr.Discovered != 2 || filesErr.Cached != 0 || filesErr.Run != 2 {
		t.Fatalf("collection-error runlog files = %+v, want Discovered=2 Cached=0 Run=2", filesErr)
	}
}
