package pytest

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
)

func ageTestFile(t *testing.T, p string) {
	t.Helper()
	old := time.Now().Add(-time.Minute)
	if err := os.Chtimes(p, old, old); err != nil {
		t.Fatal(err)
	}
}

type recordedFunc struct {
	File        string `json:"file"`
	FirstLineno int    `json:"firstLineno"`
	Qualname    string `json:"qualname"`
}

func collectFeatureFuncs(t *testing.T, pyBin, pluginDir, proj, mode, probeEnv string) ([]recordedFunc, bool, []string) {
	t.Helper()
	recDir := t.TempDir()
	var cmd *exec.Cmd
	if mode == "zygote" {
		filesFile := filepath.Join(t.TempDir(), "files.txt")
		testFiles := []string{
			filepath.Join(proj, "tests", "test_features.py"),
			filepath.Join(proj, "tests", "test_unconsumed.py"),
		}
		if err := os.WriteFile(filesFile, []byte(strings.Join(testFiles, "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		cmd = exec.Command(pyBin, "-m", "pytest", "-o", "addopts=", "-p", "ptc_plugin", "-q")
		cmd.Env = append(os.Environ(),
			"PYTHONPATH="+pluginDir,
			"PTC_MODE=zygote",
			"PTC_FILES_FILE="+filesFile,
			"PTC_JOBS=2",
			"PTC_RECORD_DIR="+recDir,
			"PTC_REPO_ROOT="+proj,
			"PTC_PROJECT_ROOT="+proj,
			"PTC_PROBE_DEPS="+probeEnv,
		)
	} else {
		cmd = exec.Command(pyBin, "-m", "pytest", "-o", "addopts=", "-p", "ptc_plugin", "-q",
			"tests/test_features.py", "tests/test_unconsumed.py")
		cmd.Env = append(os.Environ(),
			"PYTHONPATH="+pluginDir,
			"PTC_MODE=shared",
			"PTC_RECORD_DIR="+recDir,
			"PTC_REPO_ROOT="+proj,
			"PTC_PROJECT_ROOT="+proj,
			"PTC_PROBE_DEPS="+probeEnv,
		)
	}
	cmd.Dir = proj
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("pytest (%s, probe=%q) failed: %v\n%s", mode, probeEnv, err, out)
	}
	entries, err := os.ReadDir(recDir)
	if err != nil {
		t.Fatal(err)
	}
	var got []recordedFunc
	var instrumented []string
	var probeMode bool
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".json" || e.Name() == "zygote.json" || strings.HasPrefix(e.Name(), "session-") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(recDir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		var rec pluginFileRecord
		if err := json.Unmarshal(data, &rec); err != nil {
			continue
		}
		if rec.File != "tests/test_features.py" {
			continue
		}
		probeMode = rec.ProbeMode
		instrumented = rec.InstrumentedFiles
		for _, ef := range rec.ExecutedFuncs {
			if ef.File == "pkg/features.py" {
				got = append(got, recordedFunc{
					File:        ef.File,
					FirstLineno: ef.FirstLineno,
					Qualname:    ef.Qualname,
				})
			}
		}
	}
	sort.Slice(got, func(i, j int) bool {
		if got[i].FirstLineno != got[j].FirstLineno {
			return got[i].FirstLineno < got[j].FirstLineno
		}
		return got[i].Qualname < got[j].Qualname
	})
	return got, probeMode, instrumented
}

func TestProbeVsMonitoringEquivalence(t *testing.T) {
	py := findPython312PlusWithPytest(t)
	if py == "" {
		t.Skip("skipping probe equivalence test: no Python >= 3.12 with pytest found")
	}
	pluginDir := t.TempDir()
	if err := materializePlugin(pluginDir); err != nil {
		t.Fatal(err)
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
	}
	write("pkg/__init__.py", "")
	write("pkg/features.py", `from __future__ import annotations
import functools

GLOBAL_VAL = 10

def deco(fn):
    @functools.wraps(fn)
    def wrapper(*args, **kwargs):
        return fn(*args, **kwargs) + 1
    return wrapper

@deco
def decorated(x: int) -> int:
    """Decorated doc."""
    return x * 2

def gen_used():
    yield 1
    yield 2

def gen_unused():
    yield 99

async def coro_used():
    return 42

async def coro_unused():
    return 0

def outer(n):
    def inner(k):
        return n + k
    return inner

def make_counter():
    c = 0
    def inc():
        nonlocal c
        c += 1
        return c
    return inc

def bump_global():
    global GLOBAL_VAL
    GLOBAL_VAL += 1
    return GLOBAL_VAL

def doc_only():
    """Only a docstring."""

def unused_func():
    return 123

lam = lambda x: x + 5

class Widget:
    def method(self, v):
        return v + 3

    @classmethod
    def cm(cls, v):
        return v + 4

    @staticmethod
    def sm(v):
        return v + 5

    @property
    def prop(self):
        return 7

    def unused_method(self):
        return 8

def raises_on_line_77():
    x = 1
    raise ValueError("boom")
`)
	write("tests/test_features.py", `import asyncio
import inspect
import traceback
from pkg import features

def test_all_constructs():
    assert features.decorated(3) == 7
    assert list(features.gen_used()) == [1, 2]
    assert asyncio.run(features.coro_used()) == 42
    fn = features.outer(5)
    assert fn(6) == 11
    cnt = features.make_counter()
    assert cnt() == 1
    assert features.bump_global() == 11
    assert features.doc_only() is None
    assert features.lam(2) == 7
    w = features.Widget()
    assert w.method(1) == 4
    assert features.Widget.cm(1) == 5
    assert features.Widget.sm(1) == 6
    assert w.prop == 7

    # Traceback line numbers must remain unchanged.
    try:
        features.raises_on_line_77()
    except ValueError as exc:
        tb = traceback.extract_tb(exc.__traceback__)
        assert tb[-1].lineno == 77, f"expected line 77, got {tb[-1].lineno}"
    else:
        raise AssertionError("expected ValueError")

    # inspect.getsource must still return original source.
    src = inspect.getsource(features.Widget.method)
    assert "def method(self, v):" in src
    assert "return v + 3" in src
    src_dec = inspect.getsource(features.decorated)
    assert "@deco" in src_dec
`)
	// Separate file creates a generator without advancing it -> gen_unused must NOT be recorded.
	write("tests/test_unconsumed.py", `from pkg import features

def test_unconsumed_gen():
    g = features.gen_unused()
    assert g is not None
`)

	for _, mode := range []string{"zygote", "shared"} {
		monFuncs, monProbeMode, _ := collectFeatureFuncs(t, py, pluginDir, proj, mode, "0")
		if monProbeMode {
			t.Fatalf("mode=%s: expected sys.monitoring mode when PTC_PROBE_DEPS=0", mode)
		}
		probeFuncs, gotProbeMode, instrumented := collectFeatureFuncs(t, py, pluginDir, proj, mode, "1")
		if !gotProbeMode {
			t.Fatalf("mode=%s: expected probeMode=true when PTC_PROBE_DEPS=1", mode)
		}
		if !reflect.DeepEqual(monFuncs, probeFuncs) {
			t.Fatalf("mode=%s: executedFuncs mismatch between sys.monitoring and AST probes:\nsys.monitoring: %#v\nprobes:         %#v", mode, monFuncs, probeFuncs)
		}
		foundPkg := false
		for _, p := range instrumented {
			if p == "pkg/features.py" {
				foundPkg = true
				break
			}
		}
		if !foundPkg {
			t.Fatalf("mode=%s: expected pkg/features.py in instrumentedFiles, got %v", mode, instrumented)
		}
		// Spot check that expected qualnames are present and unused/lambdas are absent.
		quals := map[string]bool{}
		for _, ef := range probeFuncs {
			quals[ef.Qualname] = true
		}
		for _, want := range []string{
			"deco", "deco.<locals>.wrapper", "decorated",
			"gen_used", "coro_used", "outer", "outer.<locals>.inner",
			"make_counter", "make_counter.<locals>.inc", "bump_global",
			"doc_only", "Widget.method", "Widget.cm", "Widget.sm", "Widget.prop",
			"raises_on_line_77",
		} {
			if !quals[want] {
				t.Errorf("mode=%s: missing expected qualname %q in %v", mode, want, probeFuncs)
			}
		}
		for _, unwanted := range []string{"unused_func", "unused_method", "Widget.unused_method", "gen_unused", "coro_unused", "<lambda>"} {
			if quals[unwanted] {
				t.Errorf("mode=%s: unexpected qualname %q in %v", mode, unwanted, probeFuncs)
			}
		}
	}
}

func TestProbeFailClosedUninstrumented(t *testing.T) {
	// The probe loader only runs on Python < 3.12. RunTests starts Python with a clean
	// environment, so PTC_PROBE_DEPS cannot force probe mode on a newer interpreter, where
	// sys.monitoring tracks the assertion-rewritten module per function instead.
	py := findMatrixPython(t, "3.11")
	if py == "" {
		t.Skip("skipping fail-closed probe test: research/matrix/py3.11-pytest* not present")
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
	write("pyproject.toml", "[tool.pytest.ini_options]\npythonpath = [\".\"]\ntestpaths = [\"tests\"]\n")
	write("pkg/__init__.py", "")
	write("pkg/probed.py", "def used():\n    return 1\n\ndef unused():\n    return 2\n")
	// register_assert_rewrite makes pytest's AssertionRewritingHook load pkg/rewritten.py,
	// so our probe loader must skip it and Go must fall back to whole-file hashing for it.
	write("pkg/rewritten.py", "def rw_used():\n    return 10\n\ndef rw_unused():\n    return 20\n")
	write("pkg/execd.py", "def exec_used():\n    return 30\n\ndef exec_unused():\n    return 40\n")
	write("conftest.py", "import pytest\npytest.register_assert_rewrite('pkg.rewritten')\n")
	write("tests/test_mix.py", `from pathlib import Path
from pkg.probed import used
from pkg.rewritten import rw_used

def test_mix():
    assert used() == 1
    assert rw_used() == 10
    ns = {}
    src = Path("pkg/execd.py").read_text(encoding="utf-8")
    exec(compile(src, "pkg/execd.py", "exec"), ns)
    assert ns["exec_used"]() == 30
`)

	t.Setenv("PYTESTCACHE_DIR", t.TempDir())
	t.Setenv("PYTESTCACHE_CONFIG_DIR", t.TempDir())
	t.Setenv("PTC_PROBE_DEPS", "1")
	venvRoot := filepath.Dir(filepath.Dir(py))
	t.Setenv("VIRTUAL_ENV", venvRoot)

	runOnce := func() string {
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
	if !strings.Contains(out1, "[ptc: 0 cached + 1 run]") {
		t.Fatalf("expected cold run, got:\n%s", out1)
	}
	out2 := runOnce()
	if !strings.Contains(out2, "[ptc: 1 cached + 0 run]") {
		t.Fatalf("expected warm hit, got:\n%s", out2)
	}
	if strings.Contains(out2, "[static]") {
		t.Fatalf("expected non-static per-function probe record, got:\n%s", out2)
	}

	// Edit unused function in probed module -> stays cached!
	write("pkg/probed.py", "def used():\n    return 1\n\ndef unused():\n    return 999\n")
	out3 := runOnce()
	if !strings.Contains(out3, "[ptc: 1 cached + 0 run]") {
		t.Fatalf("editing unused function in probed module should stay cached, got:\n%s", out3)
	}

	// Edit unused function in assertion-rewritten module (NOT instrumented) -> MUST rerun!
	write("pkg/rewritten.py", "def rw_used():\n    return 10\n\ndef rw_unused():\n    return 999\n")
	out4 := runOnce()
	if !strings.Contains(out4, "[ptc: 0 cached + 1 run]") {
		t.Fatalf("editing uninstrumented assertion-rewritten module must rerun (fail closed), got:\n%s", out4)
	}

	// Warm again, then edit exec()'d file -> MUST rerun!
	out5 := runOnce()
	if !strings.Contains(out5, "[ptc: 1 cached + 0 run]") {
		t.Fatalf("expected warm hit, got:\n%s", out5)
	}
	write("pkg/execd.py", "def exec_used():\n    return 30\n\ndef exec_unused():\n    return 999\n")
	out6 := runOnce()
	if !strings.Contains(out6, "[ptc: 0 cached + 1 run]") {
		t.Fatalf("editing exec()'d uninstrumented module must rerun, got:\n%s", out6)
	}
}

func TestProbePython311PerFunctionE2E(t *testing.T) {
	py := findMatrixPython(t, "3.11")
	if py == "" {
		t.Skip("skipping Python 3.11 probe e2e: research/matrix/py3.11-pytest* not present")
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
	write("pyproject.toml", "[tool.pytest.ini_options]\npythonpath = [\".\"]\ntestpaths = [\"tests\"]\n")
	write("pkg/__init__.py", "")
	write("pkg/mod.py", "def a():\n    return 1\n\ndef b():\n    return 2\n")
	write("tests/test_a.py", "from pkg.mod import a\n\ndef test_a():\n    assert a() == 1\n")
	write("tests/test_b.py", "from pkg.mod import b\n\ndef test_b():\n    assert b() == 2\n")

	t.Setenv("PYTESTCACHE_DIR", t.TempDir())
	t.Setenv("PYTESTCACHE_CONFIG_DIR", t.TempDir())
	t.Setenv("VIRTUAL_ENV", filepath.Dir(filepath.Dir(py)))

	runOnce := func() string {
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
	if !strings.Contains(out1, "[ptc: 0 cached + 2 run]") {
		t.Fatalf("expected cold 2 run, got:\n%s", out1)
	}
	out2 := runOnce()
	if !strings.Contains(out2, "[ptc: 2 cached + 0 run]") {
		t.Fatalf("expected warm 2 cached, got:\n%s", out2)
	}
	if strings.Contains(out2, "[static]") {
		t.Fatalf("expected Python 3.11 probes not to mark [static], got:\n%s", out2)
	}

	// Edit a() body -> only test_a.py reruns!
	write("pkg/mod.py", "def a():\n    return 1 + 0\n\ndef b():\n    return 2\n")
	out3 := runOnce()
	if !strings.Contains(out3, "[ptc: 1 cached + 1 run]") {
		t.Fatalf("expected 1 cached + 1 run on Python 3.11 after editing a(), got:\n%s", out3)
	}
	if !strings.Contains(out3, "test_b.py . (cached)") {
		t.Fatalf("expected test_b.py cached, got:\n%s", out3)
	}
}
