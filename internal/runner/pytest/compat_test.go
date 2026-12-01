package pytest

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCheckVersionSupport(t *testing.T) {
	cases := []struct {
		py      string
		pytest  string
		wantErr string
	}{
		{"3.9.6", "7.4.3", ""},
		{"3.11.18", "8.3.3", ""},
		{"3.12.0", "9.2.0", ""},
		{"3.13.18", "9.1.1", ""},
		{"3.13.0", "8.0.0rc1", ""},
		// Upper pytest versions are no longer blocked by an allowlist; the canary verifies them.
		{"3.14.0", "10.0.0", ""},
		{"3.15.0", "11.2.0", ""},
		{"3.8.18", "7.4.3", "Python 3.8.18 is unsupported"},
		{"2.7.18", "7.4.3", "Python 2.7.18 is unsupported"},
		{"3.11.0", "7.3.2", "pytest 7.3.2 is unsupported"},
		{"3.11.0", "6.2.5", "pytest 6.2.5 is unsupported"},
		{"3.11.0", "unknown", "pytest not found or version unknown"},
		{"3.11.0", "", "pytest not found or version unknown"},
	}
	for _, tc := range cases {
		got := checkVersionSupport(tc.py, tc.pytest)
		if tc.wantErr == "" {
			if got != "" {
				t.Errorf("checkVersionSupport(%q, %q) = %q, want empty", tc.py, tc.pytest, got)
			}
		} else if !strings.Contains(got, tc.wantErr) {
			t.Errorf("checkVersionSupport(%q, %q) = %q, want substring %q", tc.py, tc.pytest, got, tc.wantErr)
		}
	}
}

func TestRunTestsFallsBackWithWarningWhenIncompatible(t *testing.T) {
	repo := resolveRealPath(t.TempDir())
	if err := os.MkdirAll(filepath.Join(repo, "tests"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "tests", "test_ok.py"), []byte("def test_ok():\n    assert True\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Fake a python3 binary in a local venv-like bin dir whose Python version is unsupported.
	fakeVenv := t.TempDir()
	fakeBinDir := filepath.Join(fakeVenv, "bin")
	if err := os.MkdirAll(fakeBinDir, 0o755); err != nil {
		t.Fatal(err)
	}
	fakePy := filepath.Join(fakeBinDir, "python3")
	script := `#!/bin/sh
if [ "$1" = "-c" ]; then
  echo '{"v": "3.8.0", "s": []}'
  exit 0
fi
if [ "$1" = "-m" ] && [ "$2" = "pytest" ]; then
  echo "1 passed in 0.01s"
  exit 0
fi
exit 1
`
	if err := os.WriteFile(fakePy, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("VIRTUAL_ENV", fakeVenv)
	t.Setenv("PYTESTCACHE_DIR", t.TempDir())

	var out, errBuf bytes.Buffer
	code, err := New().RunTests(context.Background(), RunOptions{
		WorkDir: repo,
		Stdout:  &out,
		Stderr:  &errBuf,
	})
	if err != nil {
		t.Fatalf("RunTests failed: %v", err)
	}
	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	if !strings.Contains(errBuf.String(), "ptc: warning:") || !strings.Contains(errBuf.String(), "running plain pytest uncached") {
		t.Fatalf("expected one-line fallback warning on stderr, got:\n%s", errBuf.String())
	}
	if !strings.Contains(out.String(), "1 passed") {
		t.Fatalf("expected passthrough pytest output, got:\n%s", out.String())
	}
}

func TestCompareCanaryDetectsMismatches(t *testing.T) {
	baseXML := []byte(`<?xml version="1.0" encoding="utf-8"?><testsuites><testsuite name="pytest" tests="2"><testcase classname="tests.test_a" name="test_p" /><testcase classname="tests.test_a" name="test_f"><failure message="bad">fail</failure></testcase></testsuite></testsuites>`)
	baseOut := `=========================== short test summary info ============================
PASSED tests/test_a.py::test_p
FAILED tests/test_a.py::test_f - assert 1 == 2
SKIPPED [1] tests/test_a.py:1: sk
======================== 1 failed, 1 passed, 1 skipped in 0.02s ========================
`
	plain := canaryExecResult{exitCode: 1, stdout: baseOut, xmlData: baseXML}
	same := canaryExecResult{exitCode: 1, stdout: baseOut + " (cached)\n1 failed, 1 passed, 1 skipped in 0.02s [ptc: 1 cached + 1 run]\n", xmlData: baseXML}
	if diff := compareCanarySuite("replay", plain, same, true); diff != "" {
		t.Fatalf("expected equal canary results, got: %s", diff)
	}

	// Missing [ptc: ...] line must not silently pass using pytest's inner summary line.
	noPTCSummary := canaryExecResult{exitCode: 1, stdout: baseOut + " (cached)\n", xmlData: baseXML}
	if diff := compareCanarySuite("replay", plain, noPTCSummary, true); !strings.Contains(diff, "ptc summary line missing") {
		t.Fatalf("expected missing ptc summary line error, got: %q", diff)
	}

	// ANSI color codes in plain/ptc summary still parse.
	ansiPlain := canaryExecResult{
		exitCode: 1,
		stdout:   strings.ReplaceAll(baseOut, "1 failed, 1 passed, 1 skipped in 0.02s", "\x1b[31m1 failed\x1b[0m, \x1b[32m1 passed\x1b[0m, \x1b[33m1 skipped\x1b[0m in 0.02s"),
		xmlData:  baseXML,
	}
	if diff := compareCanarySuite("replay", ansiPlain, same, true); diff != "" {
		t.Fatalf("expected ANSI summary to parse cleanly, got: %s", diff)
	}

	// Exit code mismatch
	badExit := same
	badExit.exitCode = 0
	if diff := compareCanarySuite("cold", plain, badExit, false); !strings.Contains(diff, "exit code mismatch") {
		t.Fatalf("expected exit code mismatch, got: %q", diff)
	}

	// JUnit mismatch
	badXML := same
	badXML.xmlData = []byte(`<?xml version="1.0" encoding="utf-8"?><testsuites><testsuite name="pytest"><testcase classname="tests.test_a" name="test_p" /></testsuite></testsuites>`)
	if diff := compareCanarySuite("cold", plain, badXML, false); !strings.Contains(diff, "missing junit testcase") {
		t.Fatalf("expected junit mismatch, got: %q", diff)
	}

	// Nodeid outcome mismatch
	badNode := same
	badNode.stdout = strings.ReplaceAll(same.stdout, "PASSED tests/test_a.py::test_p", "FAILED tests/test_a.py::test_p")
	if diff := compareCanarySuite("cold", plain, badNode, false); !strings.Contains(diff, "nodeid outcome mismatch") {
		t.Fatalf("expected nodeid outcome mismatch, got: %q", diff)
	}

	// Summary count mismatch
	badCount := same
	badCount.stdout = strings.ReplaceAll(same.stdout, "1 failed, 1 passed, 1 skipped", "1 failed, 2 passed, 1 skipped")
	if diff := compareCanarySuite("cold", plain, badCount, false); !strings.Contains(diff, "summary count mismatch") {
		t.Fatalf("expected summary count mismatch, got: %q", diff)
	}
}

func TestCanarySelfVerificationAndCaching(t *testing.T) {
	py := findMatrixPython(t, "3.11")
	if py == "" {
		py = findPython312PlusWithPytest(t)
	}
	if py == "" {
		t.Skip("skipping canary e2e: no python with pytest found")
	}

	cacheBase := t.TempDir()
	t.Setenv("PYTESTCACHE_DIR", cacheBase)
	t.Setenv("PYTESTCACHE_CONFIG_DIR", t.TempDir())
	t.Setenv("VIRTUAL_ENV", filepath.Dir(filepath.Dir(py)))

	repo := resolveRealPath(t.TempDir())
	if err := os.MkdirAll(filepath.Join(repo, "tests"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "tests", "test_ok.py"), []byte("def test_ok():\n    assert True\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Seed a cached verdict and verify Doctor reads it without rerunning the canary.
	proj, err := InspectProject(repo, cacheBase)
	if err != nil {
		t.Fatal(err)
	}
	key, pluginsHash := computeCanaryKey(proj.Python)
	verdictPath := filepath.Join(cacheBase, compatSubdir, key+".json")
	if err := writeCanaryVerdict(verdictPath, canaryVerdict{
		Key:           key,
		PytestVersion: proj.Python.PytestVersion,
		PythonVersion: proj.Python.PythonVersion,
		PluginsHash:   pluginsHash,
		PluginCount:   len(proj.Python.InstalledPackages),
		PTCVersion:    PTCVersion,
		PluginHash:    embeddedPluginHash(),
		Compatible:    true,
		DurationMs:    17,
		CheckedAt:     time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}

	rep1, err := New().Doctor(context.Background(), DoctorOptions{WorkDir: repo})
	if err != nil {
		t.Fatalf("Doctor cached failed: %v", err)
	}
	if !rep1.Compatible || !rep1.Cached || rep1.DurationMs != 17 {
		t.Fatalf("expected seeded cached compatible verdict, got: %+v", rep1)
	}

	// 2. Doctor --rerun forces fresh canary run even when PTC_DISABLE=1, PYTEST_ADDOPTS, and user exclude exist.
	t.Setenv("PTC_DISABLE", "1")
	t.Setenv("PYTEST_ADDOPTS", "-k nonexistent_test")
	cfgDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(cfgDir, "config.json"), []byte(`{"exclude":["tests/**"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PYTESTCACHE_CONFIG_DIR", cfgDir)
	start := time.Now()
	rep2, err := New().Doctor(context.Background(), DoctorOptions{WorkDir: repo, Rerun: true})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Doctor rerun failed: %v", err)
	}
	if !rep2.Compatible || rep2.Cached {
		t.Fatalf("expected fresh compatible verdict with Rerun=true, got: %+v", rep2)
	}
	t.Logf("canary fresh duration: %v (reported %dms)", elapsed, rep2.DurationMs)

	// 3. Subsequent Doctor run without --rerun reads the freshly cached verdict immediately.
	rep3, err := New().Doctor(context.Background(), DoctorOptions{WorkDir: repo})
	if err != nil {
		t.Fatalf("Doctor cached after rerun failed: %v", err)
	}
	if !rep3.Compatible || !rep3.Cached || rep3.CheckedAt != rep2.CheckedAt {
		t.Fatalf("expected cached verdict from fresh run, got: %+v (want CheckedAt=%s)", rep3, rep2.CheckedAt)
	}
}

func TestCanaryIncompatibleFallsBackWithWarning(t *testing.T) {
	py := findMatrixPython(t, "3.11")
	if py == "" {
		py = findPython312PlusWithPytest(t)
	}
	if py == "" {
		t.Skip("skipping canary incompatible test: no python with pytest found")
	}

	cacheBase := t.TempDir()
	t.Setenv("PYTESTCACHE_DIR", cacheBase)
	t.Setenv("PYTESTCACHE_CONFIG_DIR", t.TempDir())
	t.Setenv("VIRTUAL_ENV", filepath.Dir(filepath.Dir(py)))

	repo := resolveRealPath(t.TempDir())
	if err := os.MkdirAll(filepath.Join(repo, "tests"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "tests", "test_ok.py"), []byte("def test_ok():\n    assert True\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Inspect the project python, then plant an incompatible cached verdict for that triple.
	proj, err := InspectProject(repo, cacheBase)
	if err != nil {
		t.Fatal(err)
	}
	key, pluginsHash := computeCanaryKey(proj.Python)
	verdictPath := filepath.Join(cacheBase, compatSubdir, key+".json")
	if err := writeCanaryVerdict(verdictPath, canaryVerdict{
		Key:           key,
		PytestVersion: proj.Python.PytestVersion,
		PythonVersion: proj.Python.PythonVersion,
		PluginsHash:   pluginsHash,
		PTCVersion:    PTCVersion,
		PluginHash:    embeddedPluginHash(),
		Compatible:    false,
		Reason:        "canary cold exit code mismatch: plain=1 ptc=0",
		CheckedAt:     time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}

	var out, errBuf bytes.Buffer
	code, err := New().RunTests(context.Background(), RunOptions{
		WorkDir: repo,
		Stdout:  &out,
		Stderr:  &errBuf,
	})
	if err != nil || code != 0 {
		t.Fatalf("RunTests fallback failed (code=%d, err=%v)\nstdout:\n%s\nstderr:\n%s", code, err, out.String(), errBuf.String())
	}
	if !strings.Contains(errBuf.String(), "canary cold exit code mismatch: plain=1 ptc=0") {
		t.Fatalf("expected warning naming first difference, got:\n%s", errBuf.String())
	}
	if strings.Contains(out.String(), "[ptc:") {
		t.Fatalf("expected plain pytest passthrough when incompatible, got:\n%s", out.String())
	}
}

func TestCanaryKeyVariesWithInterpreterEnvAndIsIndependentOfAddopts(t *testing.T) {
	py := PythonEnv{
		PythonResolved:    "/usr/bin/python3",
		PythonSize:        12345,
		PythonMtimeNano:   67890,
		PythonVersion:     "3.11.9",
		PytestVersion:     "7.4.4",
		InstalledPackages: []string{"pytest-7.4.4.dist-info"},
	}
	clearEnv := func(t *testing.T) {
		t.Helper()
		saved := map[string]string{}
		had := map[string]bool{}
		for _, k := range []string{
			"PYTHONOPTIMIZE", "PYTHONDEVMODE", "PYTHONWARNINGS", "PYTHONUTF8",
			"PYTHONPATH", "LC_ALL", "LC_CTYPE", "LANG", "PYTHONCOERCECLOCALE",
			"PYTEST_ADDOPTS", "PYTEST_PLUGINS", "PYTEST_DISABLE_PLUGIN_AUTOLOAD",
			"PTC_HOOK_DIR", "PTC_INVOKED_FORM", "FORCE_COLOR",
		} {
			v, ok := os.LookupEnv(k)
			saved[k] = v
			had[k] = ok
			os.Unsetenv(k)
		}
		t.Cleanup(func() {
			for k, ok := range had {
				if ok {
					os.Setenv(k, saved[k])
				} else {
					os.Unsetenv(k)
				}
			}
		})
	}

	clearEnv(t)
	baseKey, _ := computeCanaryKey(py)

	// Inputs that change interpreter/plugin behaviour must produce distinct canary keys.
	for _, tc := range []struct {
		key string
		val string
	}{
		{"PYTHONOPTIMIZE", "1"},
		{"PYTHONDEVMODE", "1"},
		{"PYTHONWARNINGS", "error"},
		{"PYTHONUTF8", "1"},
		{"PYTHONPATH", "/tmp/custom-site"},
		{"LC_ALL", "C"},
		{"LC_CTYPE", "en_GB.UTF-8"},
		{"PYTEST_DISABLE_PLUGIN_AUTOLOAD", "1"},
	} {
		t.Run("changes_"+tc.key, func(t *testing.T) {
			clearEnv(t)
			t.Setenv(tc.key, tc.val)
			got, _ := computeCanaryKey(py)
			if got == baseKey {
				t.Fatalf("computeCanaryKey did not change when %s=%s", tc.key, tc.val)
			}
		})
	}

	// Inputs the canary strips/ignores (or hook metadata) must keep the same canary key.
	hookDir := t.TempDir()
	for _, tc := range []struct {
		name string
		env  map[string]string
	}{
		{"PYTEST_ADDOPTS", map[string]string{"PYTEST_ADDOPTS": "-k smoke"}},
		{"PYTEST_PLUGINS", map[string]string{"PYTEST_PLUGINS": "some_local_plugin"}},
		{"FORCE_COLOR", map[string]string{"FORCE_COLOR": "1"}},
		{"PTC_INVOKED_FORM", map[string]string{"PTC_INVOKED_FORM": "script"}},
		{"hook_PYTHONPATH", map[string]string{"PTC_HOOK_DIR": hookDir, "PYTHONPATH": hookDir}},
		// The C locale coerces to this value. A hook that already has it and a
		// doctor that does not must share the canary key.
		{"coerced_LC_CTYPE", map[string]string{"LC_CTYPE": "C.UTF-8"}},
	} {
		t.Run("independent_"+tc.name, func(t *testing.T) {
			clearEnv(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			got, _ := computeCanaryKey(py)
			if got != baseKey {
				t.Fatalf("computeCanaryKey changed for %s: got=%s want=%s", tc.name, got, baseKey)
			}
		})
	}
}

func TestCanaryIncompatibleVerdictExpiresAfterTTL(t *testing.T) {
	py := findMatrixPython(t, "3.11")
	if py == "" {
		py = findPython312PlusWithPytest(t)
	}
	if py == "" {
		t.Skip("skipping canary TTL test: no python with pytest found")
	}

	cacheBase := t.TempDir()
	t.Setenv("PYTESTCACHE_DIR", cacheBase)
	t.Setenv("PYTESTCACHE_CONFIG_DIR", t.TempDir())
	t.Setenv("VIRTUAL_ENV", filepath.Dir(filepath.Dir(py)))

	repo := resolveRealPath(t.TempDir())
	if err := os.MkdirAll(filepath.Join(repo, "tests"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "tests", "test_ok.py"), []byte("def test_ok():\n    assert True\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	proj, err := InspectProject(repo, cacheBase)
	if err != nil {
		t.Fatal(err)
	}
	key, pluginsHash := computeCanaryKey(proj.Python)
	verdictPath := filepath.Join(cacheBase, compatSubdir, key+".json")
	staleTime := time.Now().UTC().Add(-(incompatibleVerdictTTL + time.Hour))
	if err := writeCanaryVerdict(verdictPath, canaryVerdict{
		Key:           key,
		PytestVersion: proj.Python.PytestVersion,
		PythonVersion: proj.Python.PythonVersion,
		PluginsHash:   pluginsHash,
		PTCVersion:    PTCVersion,
		PluginHash:    embeddedPluginHash(),
		Compatible:    false,
		Reason:        "stale transient mismatch",
		CheckedAt:     staleTime.Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}

	if _, ok := readCanaryVerdict(verdictPath, key); ok {
		t.Fatal("expired incompatible verdict must not be trusted")
	}

	// RunTests re-measures automatically without --rerun and serves the run.
	var out, errBuf bytes.Buffer
	code, err := New().RunTests(context.Background(), RunOptions{
		WorkDir: repo,
		Stdout:  &out,
		Stderr:  &errBuf,
	})
	if err != nil || code != 0 || !strings.Contains(out.String(), "[ptc: 0 cached + 1 run]") {
		t.Fatalf("RunTests after expired incompatible verdict failed (code=%d, err=%v)\nstdout:\n%s\nstderr:\n%s",
			code, err, out.String(), errBuf.String())
	}
}

func TestCanarySequenceOptimizeThenUnflaggedServed(t *testing.T) {
	py := findMatrixPython(t, "3.11")
	if py == "" {
		py = findPython312PlusWithPytest(t)
	}
	if py == "" {
		t.Skip("skipping optimize sequence test: no python with pytest found")
	}

	cacheBase := t.TempDir()
	t.Setenv("PYTESTCACHE_DIR", cacheBase)
	t.Setenv("PYTESTCACHE_CONFIG_DIR", t.TempDir())
	t.Setenv("VIRTUAL_ENV", filepath.Dir(filepath.Dir(py)))

	repo := resolveRealPath(t.TempDir())
	if err := os.MkdirAll(filepath.Join(repo, "tests"), 0o755); err != nil {
		t.Fatal(err)
	}
	testFile := filepath.Join(repo, "tests", "test_ok.py")
	if err := os.WriteFile(testFile, []byte("def test_ok():\n    assert True\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-time.Minute)
	_ = os.Chtimes(testFile, past, past)

	// 1. PYTHONOPTIMIZE=1 cold then warm: served by ptc AND preserves the PytestConfigWarning + warning count.
	t.Setenv("PYTHONOPTIMIZE", "1")
	var outOpt1, errOpt1 bytes.Buffer
	code1, err := New().RunTests(context.Background(), RunOptions{
		WorkDir:      repo,
		Args:         []string{"-q"},
		NoRevalidate: true,
		Stdout:       &outOpt1,
		Stderr:       &errOpt1,
	})
	if err != nil || code1 != 0 || !strings.Contains(outOpt1.String(), "[ptc: 0 cached + 1 run]") || !strings.Contains(outOpt1.String(), "1 warning") {
		t.Fatalf("PYTHONOPTIMIZE=1 cold failed (code=%d, err=%v)\nstdout:\n%s\nstderr:\n%s",
			code1, err, outOpt1.String(), errOpt1.String())
	}

	var outOpt2, errOpt2 bytes.Buffer
	code2, err := New().RunTests(context.Background(), RunOptions{
		WorkDir:      repo,
		Args:         []string{"-q"},
		NoRevalidate: true,
		Stdout:       &outOpt2,
		Stderr:       &errOpt2,
	})
	if err != nil || code2 != 0 || !strings.Contains(outOpt2.String(), "[ptc: 1 cached + 0 run]") ||
		!strings.Contains(outOpt2.String(), "1 warning") || !strings.Contains(outOpt2.String(), "PytestConfigWarning") {
		t.Fatalf("PYTHONOPTIMIZE=1 warm failed (code=%d, err=%v)\nstdout:\n%s\nstderr:\n%s",
			code2, err, outOpt2.String(), errOpt2.String())
	}

	// 2. Even if an incompatible verdict is recorded under PYTHONOPTIMIZE=1, unflagged run is STILL served immediately.
	projOpt, err := InspectProject(repo, cacheBase)
	if err != nil {
		t.Fatal(err)
	}
	optKey, optPkgHash := computeCanaryKey(projOpt.Python)
	if err := writeCanaryVerdict(filepath.Join(cacheBase, compatSubdir, optKey+".json"), canaryVerdict{
		Key:           optKey,
		PytestVersion: projOpt.Python.PytestVersion,
		PythonVersion: projOpt.Python.PythonVersion,
		PluginsHash:   optPkgHash,
		PTCVersion:    PTCVersion,
		PluginHash:    embeddedPluginHash(),
		Compatible:    false,
		Reason:        "simulated optimize incompatibility",
		CheckedAt:     time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}

	t.Setenv("PYTHONOPTIMIZE", "")
	var outUnflagged, errUnflagged bytes.Buffer
	code3, err := New().RunTests(context.Background(), RunOptions{
		WorkDir:      repo,
		Args:         []string{"-q"},
		NoRevalidate: true,
		Stdout:       &outUnflagged,
		Stderr:       &errUnflagged,
	})
	if err != nil || code3 != 0 || !strings.Contains(outUnflagged.String(), "[ptc: 0 cached + 1 run]") {
		t.Fatalf("unflagged run after PYTHONOPTIMIZE=1 incompatible verdict must be served without manual rerun (code=%d, err=%v)\nstdout:\n%s\nstderr:\n%s",
			code3, err, outUnflagged.String(), errUnflagged.String())
	}
	if strings.Contains(outUnflagged.String(), "1 warning") {
		t.Fatalf("unflagged run must not carry over PYTHONOPTIMIZE=1 warning:\n%s", outUnflagged.String())
	}
}

func TestSessionWarningsReproducedColdWarmMixedAndFallback(t *testing.T) {
	py := findMatrixPython(t, "3.11")
	if py == "" {
		py = findPython312PlusWithPytest(t)
	}
	if py == "" {
		t.Skip("skipping session warnings test: no python with pytest found")
	}

	cacheBase := t.TempDir()
	t.Setenv("PYTESTCACHE_DIR", cacheBase)
	t.Setenv("PYTESTCACHE_CONFIG_DIR", t.TempDir())
	t.Setenv("VIRTUAL_ENV", filepath.Dir(filepath.Dir(py)))

	repo := resolveRealPath(t.TempDir())
	if err := os.MkdirAll(filepath.Join(repo, "tests"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Trigger a config-time PytestConfigWarning (unknown_opt) + a conftest warning + a test-time UserWarning.
	writeTestFile := func(rel, content string) {
		t.Helper()
		p := filepath.Join(repo, rel)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		past := time.Now().Add(-time.Minute)
		_ = os.Chtimes(p, past, past)
	}
	writeTestFile("pyproject.toml", "[tool.pytest.ini_options]\ntestpaths = [\"tests\"]\nunknown_opt = true\n")
	writeTestFile("tests/test_ok.py", "def test_ok():\n    assert True\n")
	writeTestFile("tests/test_warn.py", "import warnings\ndef test_warn():\n    warnings.warn(\"hello from test\", UserWarning)\n    assert True\n")

	// 1. Cold run: 2 warnings (1 config + 1 test).
	var outCold bytes.Buffer
	codeCold, err := New().RunTests(context.Background(), RunOptions{
		WorkDir:      repo,
		NoRevalidate: true,
		Stdout:       &outCold,
		Stderr:       &bytes.Buffer{},
	})
	if err != nil || codeCold != 0 || !strings.Contains(outCold.String(), "2 passed, 2 warnings") || !strings.Contains(outCold.String(), "[ptc: 0 cached + 2 run]") {
		t.Fatalf("cold run warning mismatch (code=%d, err=%v):\n%s", codeCold, err, outCold.String())
	}

	// 2. Warm run: reproduces both warnings summary and "2 passed, 2 warnings".
	var outWarm bytes.Buffer
	codeWarm, err := New().RunTests(context.Background(), RunOptions{
		WorkDir:      repo,
		NoRevalidate: true,
		Stdout:       &outWarm,
		Stderr:       &bytes.Buffer{},
	})
	if err != nil || codeWarm != 0 || !strings.Contains(outWarm.String(), "2 passed, 2 warnings") ||
		!strings.Contains(outWarm.String(), "[ptc: 2 cached + 0 run]") ||
		!strings.Contains(outWarm.String(), "Unknown config option: unknown_opt") ||
		!strings.Contains(outWarm.String(), "hello from test") {
		t.Fatalf("warm run warning mismatch (code=%d, err=%v):\n%s", codeWarm, err, outWarm.String())
	}

	// 3. Mixed run (edit test_ok.py so test_warn.py stays cached): still reports 2 warnings.
	writeTestFile("tests/test_ok.py", "def test_ok():\n    assert 1 == 1\n")
	var outMixed bytes.Buffer
	codeMixed, err := New().RunTests(context.Background(), RunOptions{
		WorkDir:      repo,
		NoRevalidate: true,
		Stdout:       &outMixed,
		Stderr:       &bytes.Buffer{},
	})
	if err != nil || codeMixed != 0 || !strings.Contains(outMixed.String(), "2 passed, 2 warnings") ||
		!strings.Contains(outMixed.String(), "[ptc: 1 cached + 1 run]") {
		t.Fatalf("mixed run warning mismatch (code=%d, err=%v):\n%s", codeMixed, err, outMixed.String())
	}

	// 4. -p no:warnings suppresses warnings cleanly (0 warnings).
	var outDisabled bytes.Buffer
	codeDis, err := New().RunTests(context.Background(), RunOptions{
		WorkDir:      repo,
		Args:         []string{"-p", "no:warnings"},
		NoRevalidate: true,
		Stdout:       &outDisabled,
		Stderr:       &bytes.Buffer{},
	})
	if err != nil || codeDis != 0 || strings.Contains(outDisabled.String(), "warning") {
		t.Fatalf("-p no:warnings should report 0 warnings (code=%d, err=%v):\n%s", codeDis, err, outDisabled.String())
	}

	// 5. Missing SessionWarnings record on a warm run must fail closed to plain pytest (never silently drop).
	swFiles, _ := filepath.Glob(filepath.Join(cacheBase, "*", "discovery", "sw-*.json"))
	if len(swFiles) == 0 {
		t.Fatalf("expected session warnings file under %s", cacheBase)
	}
	for _, f := range swFiles {
		_ = os.Remove(f)
	}
	var outFallback bytes.Buffer
	codeFB, err := New().RunTests(context.Background(), RunOptions{
		WorkDir:      repo,
		NoRevalidate: true,
		Stdout:       &outFallback,
		Stderr:       &bytes.Buffer{},
	})
	if err != nil || codeFB != 0 || !strings.Contains(outFallback.String(), "2 warnings") || strings.Contains(outFallback.String(), "[ptc:") {
		t.Fatalf("missing session warnings on warm run must fall back to plain pytest (code=%d, err=%v):\n%s", codeFB, err, outFallback.String())
	}
}

func TestZeroInoInheritedSocketDoesNotHideNewSockets(t *testing.T) {
	py := findMatrixPython(t, "3.11")
	if py == "" {
		py = findPython312PlusWithPytest(t)
	}
	if py == "" {
		t.Skip("skipping zero-ino socket test: no python with pytest found")
	}

	pluginDir := t.TempDir()
	if err := materializePlugin(pluginDir); err != nil {
		t.Fatal(err)
	}
	script := `import os, socket, sys
# Create an AF_INET socket BEFORE importing ptc_plugin (simulates an inherited
# (0, 0) inode socket fd on macOS).
inherited = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
sys.path.insert(0, os.environ["PTC_PLUGIN_DIR"])
import ptc_plugin
assert (0, 0) not in ptc_plugin._INHERITED_SOCKET_IDS
# Now open a new connected socketpair and ensure _new_connected_sockets detects it.
a, b = socket.socketpair()
found = ptc_plugin._new_connected_sockets()
assert len(found) >= 2, f"expected >=2 new sockets, got {found}"
a.close()
b.close()
inherited.close()
print("ZERO_INO_OK")
`
	cmd := exec.Command(py, "-c", script)
	cmd.Env = append(os.Environ(), "PTC_PLUGIN_DIR="+pluginDir)
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "ZERO_INO_OK") {
		t.Fatalf("zero-ino socket test failed (err=%v):\n%s", err, out)
	}
}

func TestCanonicalizePythonResolvedSiblingsAndCanaryVerdict(t *testing.T) {
	binDir := filepath.Join(resolveRealPath(t.TempDir()), "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	content := []byte("#!/bin/sh\necho python\n")
	py := filepath.Join(binDir, "python")
	py3 := filepath.Join(binDir, "python3")
	py313 := filepath.Join(binDir, "python3.13")
	for _, p := range []string{py, py3, py313} {
		if err := os.WriteFile(p, content, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Simulate copies created at slightly different mtimes (no pyvenv.cfg).
	t1 := time.Now().Add(-3 * time.Minute)
	t2 := time.Now().Add(-2 * time.Minute)
	t3 := time.Now().Add(-1 * time.Minute)
	_ = os.Chtimes(py, t1, t1)
	_ = os.Chtimes(py3, t2, t2)
	_ = os.Chtimes(py313, t3, t3)

	var envs []PythonEnv
	for _, p := range []string{py, py3, py313} {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		canon, cinfo := canonicalizePythonResolved(p, info)
		if canon != py3 {
			t.Fatalf("canonicalizePythonResolved(%s) = %s, want %s", p, canon, py3)
		}
		envs = append(envs, PythonEnv{
			PythonBin:         p,
			PythonResolved:    canon,
			PythonSize:        cinfo.Size(),
			PythonMtimeNano:   cinfo.ModTime().UnixNano(),
			PythonVersion:     "3.13.18",
			PytestVersion:     "7.4.4",
			InstalledPackages: []string{"pytest-7.4.4.dist-info"},
		})
	}
	k0, _ := computeCanaryKey(envs[0])
	for i := 1; i < len(envs); i++ {
		ki, _ := computeCanaryKey(envs[i])
		if ki != k0 {
			t.Fatalf("canary key mismatch across siblings (%s vs %s): %s != %s", envs[0].PythonBin, envs[i].PythonBin, k0, ki)
		}
	}

	// Hardlinked python3 <-> python3.13 without python3 copy still canonicalizes identically.
	binDir2 := filepath.Join(resolveRealPath(t.TempDir()), "bin")
	if err := os.MkdirAll(binDir2, 0o755); err != nil {
		t.Fatal(err)
	}
	p313 := filepath.Join(binDir2, "python3.13")
	if err := os.WriteFile(p313, content, 0o755); err != nil {
		t.Fatal(err)
	}
	p3 := filepath.Join(binDir2, "python3")
	if err := os.Link(p313, p3); err == nil {
		i313, _ := os.Stat(p313)
		i3, _ := os.Stat(p3)
		c313, _ := canonicalizePythonResolved(p313, i313)
		c3, _ := canonicalizePythonResolved(p3, i3)
		if c313 != c3 || c3 != p3 {
			t.Fatalf("hardlink canonicalization mismatch: %s vs %s (want %s)", c313, c3, p3)
		}
	}

	// Planting an incompatible verdict under doctor's key (python3) is honoured by hook (python3.13).
	cacheBase := t.TempDir()
	path := filepath.Join(cacheBase, compatSubdir, k0+".json")
	if err := writeCanaryVerdict(path, canaryVerdict{
		Key:        k0,
		Compatible: false,
		Reason:     "simulated mismatch",
		CheckedAt:  time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}
	got, ok := readCanaryVerdict(path, k0)
	if !ok || got.Compatible {
		t.Fatalf("expected incompatible verdict for sibling key %s, got ok=%v verdict=%+v", k0, ok, got)
	}
}
