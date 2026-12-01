package pytest

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDoctestTxtPreservedAcrossIncrementalDiscovery(t *testing.T) {
	py := matrixOrPytestPython(t)
	repo := resolveRealPath(t.TempDir())
	writeWalkFile(t, repo, "tests/test_unit.py", "def test_ok():\n    assert True\n")
	writeWalkFile(t, repo, "tests/test_doctest.txt", "Example:\n    >>> 1 + 1\n    2\n")

	t.Setenv("PTC_DISCOVERY_VERIFY", "1")
	env := makeWalkTestEnv(t, repo, py)
	parsed := ParseArgs(env.proj.PytestCfg.AddOpts, nil)

	var out1, err1 bytes.Buffer
	d1, err := DiscoverTargets(context.Background(), env, repo, parsed, &out1, &err1)
	if err != nil || d1.ExitCode != 0 {
		t.Fatalf("cold DiscoverTargets failed: code=%d err=%v\nout:\n%s\nerr:\n%s", d1.ExitCode, err, out1.String(), err1.String())
	}
	if len(d1.Cacheable) != 2 {
		t.Fatalf("cold discovered %d files, want 2: %v", len(d1.Cacheable), d1.Cacheable)
	}

	var out2, err2 bytes.Buffer
	d2, err := DiscoverTargets(context.Background(), env, repo, parsed, &out2, &err2)
	if err != nil || d2.ExitCode != 0 {
		t.Fatalf("warm DiscoverTargets failed: code=%d err=%v\nout:\n%s\nerr:\n%s", d2.ExitCode, err, out2.String(), err2.String())
	}
	if !d2.FromCache {
		t.Fatalf("expected warm discovery FromCache=true")
	}
	if len(d2.Cacheable) != 2 {
		t.Fatalf("warm discovered %d files, want 2 (doctest txt dropped?): %v", len(d2.Cacheable), d2.Cacheable)
	}
}

func TestModuleLevelImportOrSkipDiscoveredCachedAndReplayed(t *testing.T) {
	py := matrixOrPytestPython(t)
	repo := resolveRealPath(t.TempDir())
	writeWalkFile(t, repo, "tests/test_ok.py", "def test_pass():\n    assert True\n")
	writeWalkFile(t, repo, "tests/test_skipmod.py", "import pytest\npytest.importorskip(\"ptc_definitely_missing_mod_xyz\")\n\ndef test_never():\n    assert False\n")
	past := time.Now().Add(-5 * time.Second)
	for _, rel := range []string{"tests/test_ok.py", "tests/test_skipmod.py"} {
		_ = os.Chtimes(filepath.Join(repo, rel), past, past)
	}

	cacheDir := resolveRealPath(t.TempDir())
	t.Setenv("VIRTUAL_ENV", filepath.Dir(filepath.Dir(py)))
	t.Setenv("PYTESTCACHE_DIR", cacheDir)
	t.Setenv("PTC_DISCOVERY_VERIFY", "1")

	coldXML := filepath.Join(t.TempDir(), "cold.xml")
	var coldOut, coldErr bytes.Buffer
	code, err := New().RunTests(context.Background(), RunOptions{
		WorkDir:         repo,
		Args:            []string{"-q", "--junit-xml=" + coldXML},
		NoRevalidate:    true,
		SkipCompatCheck: true,
		Stdout:          &coldOut,
		Stderr:          &coldErr,
	})
	if err != nil || code != 0 {
		t.Fatalf("cold RunTests failed: code=%d err=%v\nout:\n%s\nerr:\n%s", code, err, coldOut.String(), coldErr.String())
	}
	coldBytes, err := os.ReadFile(coldXML)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(coldBytes), "test_skipmod") || !strings.Contains(string(coldBytes), "skipped=\"1\"") {
		t.Fatalf("cold junit xml missing collection skip:\n%s", string(coldBytes))
	}

	warmXML := filepath.Join(t.TempDir(), "warm.xml")
	var warmOut, warmErr bytes.Buffer
	code, err = New().RunTests(context.Background(), RunOptions{
		WorkDir:         repo,
		Args:            []string{"-q", "--junit-xml=" + warmXML},
		NoRevalidate:    true,
		SkipCompatCheck: true,
		Stdout:          &warmOut,
		Stderr:          &warmErr,
	})
	if err != nil || code != 0 {
		t.Fatalf("warm RunTests failed: code=%d err=%v\nout:\n%s\nerr:\n%s", code, err, warmOut.String(), warmErr.String())
	}
	if !strings.Contains(warmOut.String(), "2 cached + 0 run") {
		t.Fatalf("expected both test_ok and test_skipmod cached; stdout:\n%s", warmOut.String())
	}
	warmBytes, err := os.ReadFile(warmXML)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(warmBytes), "test_skipmod") || !strings.Contains(string(warmBytes), "skipped=\"1\"") {
		t.Fatalf("warm junit xml missing collection skip:\n%s", string(warmBytes))
	}
}

func TestZygoteChildTmpRootIsolation(t *testing.T) {
	py := matrixOrPytestPython(t)
	repo := resolveRealPath(t.TempDir())
	for i := 0; i < 6; i++ {
		writeWalkFile(t, repo, fmt.Sprintf("tests/test_tmp_%d.py", i), fmt.Sprintf(`import os, subprocess, sys

def test_isolated_temproot(tmp_path_factory):
    root = os.environ.get("PYTEST_DEBUG_TEMPROOT", "")
    assert root, "expected child PYTEST_DEBUG_TEMPROOT"
    base = tmp_path_factory.getbasetemp()
    assert str(base).startswith(os.path.realpath(root))
    for k in range(5):
        sub = tmp_path_factory.mktemp(f"child_{k}")
        assert sub.exists()
    assert base.exists()
`))
	}

	cacheDir := resolveRealPath(t.TempDir())
	t.Setenv("VIRTUAL_ENV", filepath.Dir(filepath.Dir(py)))
	t.Setenv("PYTESTCACHE_DIR", cacheDir)

	var out, errBuf bytes.Buffer
	code, err := New().RunTests(context.Background(), RunOptions{
		WorkDir:         repo,
		Args:            []string{"-n", "6", "-q"},
		NoRevalidate:    true,
		SkipCompatCheck: true,
		Stdout:          &out,
		Stderr:          &errBuf,
	})
	if err != nil || code != 0 {
		t.Fatalf("parallel zygote tmp isolation test failed: code=%d err=%v\nout:\n%s\nerr:\n%s", code, err, out.String(), errBuf.String())
	}
}
