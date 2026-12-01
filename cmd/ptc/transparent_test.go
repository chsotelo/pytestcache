package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/chsotelo/pytestcache/internal/integrate"
	"github.com/chsotelo/pytestcache/internal/runlog"
)

func installTransparentLayout(t *testing.T) (prefix, ptcBin, hookDir string) {
	t.Helper()
	prefix = t.TempDir()
	ptcBin = filepath.Join(prefix, "bin", "ptc")
	if err := os.MkdirAll(filepath.Dir(ptcBin), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("go", "build", "-o", ptcBin, ".").CombinedOutput(); err != nil {
		t.Fatalf("go build ptc: %v\n%s", err, out)
	}
	hookDir = integrate.HookDir(ptcBin)
	if err := os.MkdirAll(hookDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hookDir, integrate.HookFile), integrate.HookSource(), 0o644); err != nil {
		t.Fatal(err)
	}
	return prefix, ptcBin, hookDir
}

func makeTransparentProject(t *testing.T) string {
	t.Helper()
	proj := t.TempDir()
	writeAgedFile(t, filepath.Join(proj, "pyproject.toml"), "[tool.pytest.ini_options]\ntestpaths = [\"tests\"]\nmarkers = [\"slow: slow tests\"]\n")
	writeAgedFile(t, filepath.Join(proj, "tests", "test_alpha.py"), `import pytest

@pytest.mark.slow
def test_slow_case():
    assert True

def test_fast_case():
    assert 1 + 1 == 2
`)
	writeAgedFile(t, filepath.Join(proj, "tests", "test_beta.py"), `def test_beta():
    assert "ok" == "ok"
`)
	return proj
}

func TestTransparentModeEndToEnd(t *testing.T) {
	venvDir, venvPy, _ := findMatrixVenv(true)
	if venvDir == "" {
		t.Skip("skipping transparent mode e2e: no matrix venv with pytest available")
	}
	hasXdist := exec.Command(venvPy, "-c", "import xdist").Run() == nil

	_, ptcBin, hookDir := installTransparentLayout(t)
	userCfg := noRevalidateConfigDir(t)
	pytestBin := filepath.Join(venvDir, "bin", "pytest")

	baseEnv := func(cacheDir string, extra map[string]string) []string {
		merged := map[string]string{
			"PYTHONPATH":         hookDir,
			integrate.EnvHookDir: hookDir,
		}
		for k, v := range extra {
			merged[k] = v
		}
		return e2eEnv(venvDir, cacheDir, userCfg, merged)
	}

	t.Run("console_script_pytest_and_py_test_and_python_m_pytest_and_make", func(t *testing.T) {
		proj := makeTransparentProject(t)
		cacheDir := t.TempDir()
		env := baseEnv(cacheDir, nil)

		// 1. `pytest` console script: cold run -> 2 run, then warm hit -> 2 cached.
		out1, code1 := runCmd(t, pytestBin, nil, proj, env)
		if code1 != 0 || !strings.Contains(out1, "[ptc: 0 cached + 2 run]") {
			t.Fatalf("pytest cold run did not go through ptc (code=%d):\n%s", code1, out1)
		}
		out2, code2 := runCmd(t, pytestBin, nil, proj, env)
		if code2 != 0 || !strings.Contains(out2, "[ptc: 2 cached + 0 run]") {
			t.Fatalf("pytest warm run did not replay from cache (code=%d):\n%s", code2, out2)
		}

		// 2. `py.test` console script: hits the same cache!
		customBin := t.TempDir()
		pyTestScript := filepath.Join(customBin, "py.test")
		writeAgedFile(t, pyTestScript, fmt.Sprintf("#!%s\nimport sys\nfrom pytest import console_main\nif __name__ == '__main__':\n    sys.exit(console_main())\n", venvPy))
		if err := os.Chmod(pyTestScript, 0o755); err != nil {
			t.Fatal(err)
		}
		outPyTest, codePT := runCmd(t, pyTestScript, nil, proj, env)
		if codePT != 0 || !strings.Contains(outPyTest, "[ptc: 2 cached + 0 run]") {
			t.Fatalf("py.test did not go through ptc (code=%d):\n%s", codePT, outPyTest)
		}

		// 3. `python -m pytest` and `python -mpytest`: hit the same cache!
		outMod, codeMod := runCmd(t, venvPy, []string{"-m", "pytest"}, proj, env)
		if codeMod != 0 || !strings.Contains(outMod, "[ptc: 2 cached + 0 run]") {
			t.Fatalf("python -m pytest did not go through ptc (code=%d):\n%s", codeMod, outMod)
		}
		outModCompact, codeModC := runCmd(t, venvPy, []string{"-mpytest"}, proj, env)
		if codeModC != 0 || !strings.Contains(outModCompact, "[ptc: 2 cached + 0 run]") {
			t.Fatalf("python -mpytest did not go through ptc (code=%d):\n%s", codeModC, outModCompact)
		}

		// 4. `make test`: goes through ptc.
		if makeBin, err := exec.LookPath("make"); err == nil {
			writeAgedFile(t, filepath.Join(proj, "Makefile"), "test:\n\t"+pytestBin+"\n")
			outMake, codeMake := runCmd(t, makeBin, []string{"test"}, proj, env)
			if codeMake != 0 || !strings.Contains(outMake, "[ptc: 2 cached + 0 run]") {
				t.Fatalf("make test did not go through ptc (code=%d):\n%s", codeMake, outMake)
			}
		}

		// Verify run log recorded hook invoker.
		runs, err := runlog.OpenLog(cacheDir).ReadAll()
		if err != nil || len(runs) == 0 {
			t.Fatalf("expected logged runs, err=%v len=%d", err, len(runs))
		}
		for _, r := range runs {
			if r.Record.InvokedBy != runlog.InvokerHook {
				t.Fatalf("expected InvokedBy=hook, got %q", r.Record.InvokedBy)
			}
		}
	})

	t.Run("non_pytest_programmatic_main_and_interpreter_flags_untouched", func(t *testing.T) {
		proj := makeTransparentProject(t)
		cacheDir := t.TempDir()
		env := baseEnv(cacheDir, nil)

		// 1. Programmatic pytest.main() in python -c and in a script.
		outC, codeC := runCmd(t, venvPy, []string{"-c", "import pytest, sys; sys.exit(pytest.main(['tests']))"}, proj, env)
		if codeC != 0 || strings.Contains(outC, "[ptc:") {
			t.Fatalf("programmatic pytest.main(-c) must run untouched (code=%d):\n%s", codeC, outC)
		}
		runnerScript := filepath.Join(proj, "run_tests.py")
		writeAgedFile(t, runnerScript, "import pytest, sys\nsys.exit(pytest.main(['tests']))\n")
		outS, codeS := runCmd(t, venvPy, []string{runnerScript}, proj, env)
		if codeS != 0 || strings.Contains(outS, "[ptc:") {
			t.Fatalf("programmatic pytest.main(script) must run untouched (code=%d):\n%s", codeS, outS)
		}

		// 2. Non-pytest custom script literally named `pytest` must run untouched.
		fakePytest := filepath.Join(t.TempDir(), "pytest")
		writeAgedFile(t, fakePytest, fmt.Sprintf("#!%s\nprint('CUSTOM_SCRIPT_OK')\n", venvPy))
		if err := os.Chmod(fakePytest, 0o755); err != nil {
			t.Fatal(err)
		}
		outFake, codeFake := runCmd(t, fakePytest, nil, proj, env)
		if codeFake != 0 || !strings.Contains(outFake, "CUSTOM_SCRIPT_OK") || strings.Contains(outFake, "[ptc:") {
			t.Fatalf("non-pytest script named pytest must run untouched (code=%d):\n%s", codeFake, outFake)
		}

		// 3. Python interpreter flags (-O, -W, -X utf8, -B, -E, -I, -S, -s) before -m pytest or script must run untouched.
		plainFlagEnv := e2eEnv(venvDir, cacheDir, userCfg, nil)
		flagCases := [][]string{
			{"-O"},
			{"-W", "error"},
			{"-X", "utf8"},
			{"-B"},
			{"-E"},
			{"-I"},
			{"-S"},
			{"-s"},
		}
		for _, fc := range flagCases {
			modArgs := append(append([]string{}, fc...), "-m", "pytest")
			_, plainModCode := runCmd(t, venvPy, modArgs, proj, plainFlagEnv)
			outOpt, codeOpt := runCmd(t, venvPy, modArgs, proj, env)
			if codeOpt != plainModCode || strings.Contains(outOpt, "[ptc:") {
				t.Fatalf("python %v must match plain python (code=%d, plain=%d):\n%s", modArgs, codeOpt, plainModCode, outOpt)
			}
			scrArgs := append(append([]string{}, fc...), pytestBin)
			_, plainScrCode := runCmd(t, venvPy, scrArgs, proj, plainFlagEnv)
			outScr, codeScr := runCmd(t, venvPy, scrArgs, proj, env)
			if codeScr != plainScrCode || strings.Contains(outScr, "[ptc:") {
				t.Fatalf("python %v must match plain python (code=%d, plain=%d):\n%s", scrArgs, codeScr, plainScrCode, outScr)
			}
		}
	})

	t.Run("no_recursion_for_pytester_xdist_and_descendants", func(t *testing.T) {
		proj := t.TempDir()
		writeAgedFile(t, filepath.Join(proj, "pyproject.toml"), "[tool.pytest.ini_options]\ntestpaths = [\"tests\"]\nmarkers = [\"slow: slow tests\"]\n")
		writeAgedFile(t, filepath.Join(proj, "tests", "test_nested.py"), `import os, subprocess, sys

pytest_plugins = ["pytester"]

def test_pytester_in_process(pytester):
    pytester.makepyfile("def test_inner():\n    assert True\n")
    res = pytester.runpytest()
    res.assert_outcomes(passed=1)

def test_descendant_pytest_does_not_recurse():
    out = subprocess.check_output([sys.executable, "-m", "pytest", "--version"], text=True)
    assert "pytest" in out
    # Run an actual tiny test via subprocess in a fresh temp dir: must NOT go through ptc.
    import tempfile
    with tempfile.TemporaryDirectory() as td:
        with open(os.path.join(td, "test_sub.py"), "w") as fh:
            fh.write("def test_s(): assert True\n")
        res = subprocess.run([sys.executable, "-m", "pytest", td], capture_output=True, text=True, check=True)
        assert "[ptc:" not in res.stdout
`)
		cacheDir := t.TempDir()
		env := baseEnv(cacheDir, nil)
		out, code := runCmd(t, pytestBin, nil, proj, env)
		if code != 0 || !strings.Contains(out, "[ptc:") {
			t.Fatalf("nested pytester/descendant test failed (code=%d):\n%s", code, out)
		}

		// xdist worker guard: PYTEST_XDIST_WORKER set -> hook inert.
		workerEnv := baseEnv(cacheDir, map[string]string{"PYTEST_XDIST_WORKER": "gw0"})
		outW, codeW := runCmd(t, pytestBin, nil, proj, workerEnv)
		if codeW != 0 || strings.Contains(outW, "[ptc:") {
			t.Fatalf("xdist worker env must be untouched (code=%d):\n%s", codeW, outW)
		}
	})

	t.Run("user_pythonpath_addopts_and_cache_key_parity", func(t *testing.T) {
		proj := t.TempDir()
		customLib := t.TempDir()
		writeAgedFile(t, filepath.Join(customLib, "myhelper.py"), "VALUE = 42\n")
		writeAgedFile(t, filepath.Join(proj, "pyproject.toml"), "[tool.pytest.ini_options]\ntestpaths = [\"tests\"]\nmarkers = [\"slow: slow tests\"]\n")
		writeAgedFile(t, filepath.Join(proj, "tests", "test_env_preserve.py"), `import myhelper
def test_helper_import():
    assert myhelper.VALUE == 42
`)
		cacheDir := t.TempDir()

		// 1. Direct `ptc pytest` WITHOUT hookDir on PYTHONPATH.
		directEnv := e2eEnv(venvDir, cacheDir, userCfg, map[string]string{
			"PYTHONPATH":     customLib,
			"PYTEST_ADDOPTS": "-q",
		})
		out1, code1 := runCmd(t, ptcBin, []string{"pytest"}, proj, directEnv)
		if code1 != 0 || !strings.Contains(out1, "[ptc: 0 cached + 1 run]") {
			t.Fatalf("direct ptc cold run failed (code=%d):\n%s", code1, out1)
		}

		// 2. Transparent `pytest` WITH hookDir prepended to customLib on PYTHONPATH and PYTEST_ADDOPTS=-q:
		// must hit the exact same cache key!
		transEnv := baseEnv(cacheDir, map[string]string{
			"PYTHONPATH":     hookDir + string(filepath.ListSeparator) + customLib,
			"PYTEST_ADDOPTS": "-q",
		})
		out2, code2 := runCmd(t, pytestBin, nil, proj, transEnv)
		if code2 != 0 || !strings.Contains(out2, "[ptc: 1 cached + 0 run]") {
			t.Fatalf("transparent run did not share cache key with direct ptc (code=%d):\n%s", code2, out2)
		}

		// 3. PYTEST_ADDOPTS with an unsupported option (-k) must pass through untouched.
		kEnv := baseEnv(cacheDir, map[string]string{
			"PYTHONPATH":     hookDir + string(filepath.ListSeparator) + customLib,
			"PYTEST_ADDOPTS": "-k test_helper_import",
		})
		outK, codeK := runCmd(t, pytestBin, nil, proj, kEnv)
		if codeK != 0 || strings.Contains(outK, "[ptc:") {
			t.Fatalf("PYTEST_ADDOPTS=-k must pass through untouched (code=%d):\n%s", codeK, outK)
		}
	})

	t.Run("supported_vs_passthrough_options", func(t *testing.T) {
		proj := makeTransparentProject(t)
		cacheDir := t.TempDir()
		env := baseEnv(cacheDir, nil)

		// Warm up once
		if out, code := runCmd(t, pytestBin, nil, proj, env); code != 0 || !strings.Contains(out, "[ptc:") {
			t.Fatalf("warmup failed (code=%d):\n%s", code, out)
		}

		// Supported options must be served by ptc.
		supportedCases := [][]string{
			{"-q"},
			{"-v"},
			{"-x"},
			{"-s"},
			{"--tb=short"},
			{"--color=no"},
			{"--no-header"},
			{"--strict-markers"},
			{"--strict-config"},
			{"-m", "not slow"},
			{"--import-mode=importlib"},
			{"-rA"},
			{"-p", "no:cacheprovider"},
			{"-p", "no:xdist"},
			{"--durations=1"},
			{"--junit-xml=" + filepath.Join(t.TempDir(), "junit.xml")},
		}
		if hasXdist {
			supportedCases = append(supportedCases, []string{"-n", "2", "--dist", "loadfile"})
		}
		for _, args := range supportedCases {
			out, code := runCmd(t, pytestBin, args, proj, env)
			if code != 0 || !strings.Contains(out, "[ptc:") {
				t.Errorf("supported args %v should go through ptc (code=%d):\n%s", args, code, out)
			}
		}

		// Unsupported options must stay silent and pass through to plain pytest.
		passthroughCases := []struct {
			args     []string
			wantCode int
		}{
			{[]string{"--help"}, 0},
			{[]string{"-h"}, 0},
			{[]string{"--version"}, 0},
			{[]string{"-V"}, 0},
			{[]string{"--collect-only"}, 0},
			{[]string{"--co"}, 0},
			{[]string{"--fixtures"}, 0},
			{[]string{"--lf"}, 0},
			{[]string{"--ff"}, 0},
			{[]string{"--sw"}, 0},
			{[]string{"-k", "test_fast_case"}, 0},
			{[]string{"tests/test_alpha.py::test_fast_case"}, 0},
			{[]string{"--pdb", "-k", "nonexistent_skip"}, 5},
			{[]string{"--trace", "-k", "nonexistent_skip"}, 5},
			{[]string{"--dist", "each"}, 0},
			{[]string{"-p", "no_such_plugin"}, 4},
			{[]string{"--unknown-ptc-test-flag"}, 4},
		}
		for _, tc := range passthroughCases {
			out, code := runCmd(t, pytestBin, tc.args, proj, env)
			if strings.Contains(out, "[ptc:") {
				t.Errorf("passthrough args %v should NOT go through ptc:\n%s", tc.args, out)
			}
			// When xdist is absent, --dist each gives exit 4; when present it runs and exits 0.
			// pytest 7.4 exits 1 on plugin ImportError while pytest 8/9 exit 4.
			if tc.args[0] == "-p" {
				if code != 1 && code != 4 {
					t.Errorf("passthrough args %v exit = %d, want 1 or 4\n%s", tc.args, code, out)
				}
			} else if !(tc.args[0] == "--dist" && !hasXdist) && code != tc.wantCode {
				t.Errorf("passthrough args %v exit = %d, want %d\n%s", tc.args, code, tc.wantCode, out)
			}
		}
	})

	t.Run("missing_binary_and_incompatible_verdict_stay_silent", func(t *testing.T) {
		proj := makeTransparentProject(t)
		cacheDir := t.TempDir()

		// 1. Missing ptc binary -> silent plain pytest.
		envMissing := baseEnv(cacheDir, map[string]string{
			integrate.EnvHookBin: filepath.Join(t.TempDir(), "missing-ptc"),
		})
		outM, codeM := runCmd(t, pytestBin, nil, proj, envMissing)
		if codeM != 0 || strings.Contains(outM, "[ptc:") || strings.Contains(outM, "ptc:") {
			t.Fatalf("missing ptc binary must stay silent and run plain pytest (code=%d):\n%s", codeM, outM)
		}

		// 2. Non-executable ptc binary -> silent plain pytest.
		nonExec := filepath.Join(t.TempDir(), "ptc-noexec")
		if err := os.WriteFile(nonExec, []byte("#!/bin/sh\nexit 99\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		envNoExec := baseEnv(cacheDir, map[string]string{
			integrate.EnvHookBin: nonExec,
		})
		outN, codeN := runCmd(t, pytestBin, nil, proj, envNoExec)
		if codeN != 0 || strings.Contains(outN, "[ptc:") || strings.Contains(outN, "ptc:") {
			t.Fatalf("non-exec ptc binary must stay silent and run plain pytest (code=%d):\n%s", codeN, outN)
		}

		// 3. Incompatible canary verdict -> silent plain pytest when invoked via hook.
		// Build a ptc wrapper or plant an incompatible verdict? Easiest: point PTC_BIN at a real ptc,
		// and plant an incompatible compat/*.json for the project's canary key.
		// We can run `ptc doctor` first to find/create the compat file, then flip compatible=false.
		envCompat := baseEnv(cacheDir, nil)
		if out, code := runCmd(t, ptcBin, []string{"doctor"}, proj, envCompat); code != 0 {
			t.Fatalf("doctor setup failed (code=%d):\n%s", code, out)
		}
		compatFiles, _ := filepath.Glob(filepath.Join(cacheDir, "compat", "*.json"))
		if len(compatFiles) != 1 {
			t.Fatalf("expected 1 compat verdict file, got %v", compatFiles)
		}
		data, err := os.ReadFile(compatFiles[0])
		if err != nil {
			t.Fatal(err)
		}
		bad := strings.Replace(string(data), `"compatible": true`, `"compatible": false, "reason": "simulated mismatch"`, 1)
		if err := os.WriteFile(compatFiles[0], []byte(bad), 0o644); err != nil {
			t.Fatal(err)
		}
		outInc, codeInc := runCmd(t, pytestBin, nil, proj, envCompat)
		if codeInc != 0 || strings.Contains(outInc, "[ptc:") || strings.Contains(outInc, "ptc: warning:") {
			t.Fatalf("incompatible verdict in transparent mode must stay silent and run plain pytest (code=%d):\n%s", codeInc, outInc)
		}
	})

	t.Run("half_configured_environments_never_import_error", func(t *testing.T) {
		proj := makeTransparentProject(t)
		cacheDir := t.TempDir()

		// 1. PYTHONPATH overwritten (e.g. IDE runner / Makefile `PYTHONPATH=src pytest`).
		envOverwritten := baseEnv(cacheDir, map[string]string{
			"PYTHONPATH": proj,
		})
		out1, code1 := runCmd(t, pytestBin, nil, proj, envOverwritten)
		if code1 != 0 || strings.Contains(out1, "[ptc:") || strings.Contains(out1, "ImportError") {
			t.Fatalf("overwritten PYTHONPATH should run plain pytest cleanly (code=%d):\n%s", code1, out1)
		}

		// 2. python -E -m pytest and python -I -m pytest (Python ignores PYTHONPATH).
		envFull := baseEnv(cacheDir, nil)
		for _, flag := range []string{"-E", "-I"} {
			outF, codeF := runCmd(t, venvPy, []string{flag, "-m", "pytest"}, proj, envFull)
			if codeF != 0 || strings.Contains(outF, "[ptc:") || strings.Contains(outF, "ModuleNotFoundError") {
				t.Fatalf("python %s -m pytest failed (code=%d):\n%s", flag, codeF, outF)
			}
		}

		// 3. Clean env (`env -i` equivalent): no PYTHONPATH, no PTC_*.
		cleanEnv := []string{"PATH=" + filepath.Join(venvDir, "bin") + ":/usr/bin:/bin", "HOME=" + t.TempDir()}
		outClean, codeClean := runCmd(t, pytestBin, nil, proj, cleanEnv)
		if codeClean != 0 || strings.Contains(outClean, "[ptc:") {
			t.Fatalf("clean env must run plain pytest cleanly (code=%d):\n%s", codeClean, outClean)
		}
	})

	t.Run("chains_downstream_sitecustomize_and_honors_PTC_DISABLE", func(t *testing.T) {
		proj := makeTransparentProject(t)
		cacheDir := t.TempDir()

		downstreamDir := t.TempDir()
		marker := filepath.Join(t.TempDir(), "downstream.txt")
		writeAgedFile(t, filepath.Join(downstreamDir, "sitecustomize.py"), fmt.Sprintf("open(%q, 'a').write('RAN\\n')\n", marker))

		env := baseEnv(cacheDir, map[string]string{
			"PYTHONPATH":  hookDir + string(filepath.ListSeparator) + downstreamDir,
			"PTC_DISABLE": "1",
		})
		out, code := runCmd(t, pytestBin, nil, proj, env)
		if code != 0 || strings.Contains(out, "[ptc:") {
			t.Fatalf("PTC_DISABLE=1 must bypass ptc (code=%d):\n%s", code, out)
		}
		gotMarker, err := os.ReadFile(marker)
		if err != nil || !strings.Contains(string(gotMarker), "RAN") {
			t.Fatalf("downstream sitecustomize.py did not run when PTC_DISABLE=1: err=%v content=%q", err, string(gotMarker))
		}
	})

	t.Run("old_python39_m_pytest_and_script", func(t *testing.T) {
		py39 := findMatrixVenvForVersions([]string{"3.9"})
		if py39 == "" {
			t.Skip("no Python 3.9 matrix venv available")
		}
		vpy := filepath.Join(py39, "bin", "python")
		if exec.Command(vpy, "-c", "import pytest").Run() != nil {
			t.Skip("Python 3.9 matrix python cannot run in sandbox")
		}
		vpytest := filepath.Join(py39, "bin", "pytest")
		proj := makeTransparentProject(t)
		cacheDir := t.TempDir()
		env := e2eEnv(py39, cacheDir, userCfg, map[string]string{
			"PYTHONPATH":         hookDir,
			integrate.EnvHookDir: hookDir,
		})
		out, code := runCmd(t, vpy, []string{"-m", "pytest"}, proj, env)
		if code != 0 || !strings.Contains(out, "[ptc:") {
			t.Fatalf("python 3.9 -m pytest did not go through ptc (code=%d):\n%s", code, out)
		}
		outS, codeS := runCmd(t, vpytest, nil, proj, env)
		if codeS != 0 || !strings.Contains(outS, "[ptc: 2 cached + 0 run]") {
			t.Fatalf("python 3.9 pytest script did not share warm cache (code=%d):\n%s", codeS, outS)
		}

		// C/POSIX locale + PYTHON* env vars must still be served on Python 3.9.
		for _, kv := range [][2]string{
			{"LC_ALL", "C"},
			{"PYTHONUTF8", "1"},
			{"PYTHONDONTWRITEBYTECODE", "1"},
			{"PYTHONOPTIMIZE", "1"},
			{"PYTHONWARNINGS", "error"},
			{"PYTHONDEVMODE", "1"},
			{"PYTHONNOUSERSITE", "1"},
			{"PYTHONHASHSEED", "42"},
		} {
			envVar := e2eEnv(py39, t.TempDir(), userCfg, map[string]string{
				"PYTHONPATH":         hookDir,
				integrate.EnvHookDir: hookDir,
				kv[0]:                kv[1],
			})
			outE, codeE := runCmd(t, vpy, []string{"-m", "pytest"}, proj, envVar)
			if codeE != 0 || !strings.Contains(outE, "[ptc:") {
				t.Fatalf("python 3.9 -m pytest with %s=%s did not go through ptc (code=%d):\n%s", kv[0], kv[1], codeE, outE)
			}
			outES, codeES := runCmd(t, vpytest, nil, proj, envVar)
			if codeES != 0 || !strings.Contains(outES, "[ptc:") {
				t.Fatalf("python 3.9 pytest script with %s=%s did not go through ptc (code=%d):\n%s", kv[0], kv[1], codeES, outES)
			}
		}

		// Real CLI flags on Python 3.9 must pass through untouched.
		plain39Env := e2eEnv(py39, cacheDir, userCfg, nil)
		for _, fc := range [][]string{{"-O"}, {"-W", "error"}, {"-X", "utf8"}, {"-B"}, {"-E"}, {"-I"}, {"-S"}, {"-s"}} {
			args := append(append([]string{}, fc...), "-m", "pytest")
			_, plainCode := runCmd(t, vpy, args, proj, plain39Env)
			outF, codeF := runCmd(t, vpy, args, proj, env)
			if codeF != plainCode || strings.Contains(outF, "[ptc:") {
				t.Fatalf("python 3.9 %v must pass through untouched (code=%d, plain=%d):\n%s", args, codeF, plainCode, outF)
			}
		}
	})

	t.Run("optimize_mode_compat_verdict_isolated_and_warnings_preserved", func(t *testing.T) {
		proj := makeTransparentProject(t)
		cacheDir := t.TempDir()
		optEnv := e2eEnv(venvDir, cacheDir, userCfg, map[string]string{"PYTHONOPTIMIZE": "1"})
		unflaggedEnv := e2eEnv(venvDir, cacheDir, userCfg, nil)

		out1, code1 := runCmd(t, ptcBin, []string{"pytest", "-q"}, proj, optEnv)
		if code1 != 0 || !strings.Contains(out1, "[ptc: 0 cached + 2 run]") || !strings.Contains(out1, "1 warning") {
			t.Fatalf("PYTHONOPTIMIZE=1 ptc pytest -q cold failed (code=%d):\n%s", code1, out1)
		}
		outDoc, codeDoc := runCmd(t, ptcBin, []string{"doctor"}, proj, optEnv)
		if codeDoc != 0 || !strings.Contains(outDoc, "verdict: compatible") {
			t.Fatalf("PYTHONOPTIMIZE=1 ptc doctor failed (code=%d):\n%s", codeDoc, outDoc)
		}
		out2, code2 := runCmd(t, ptcBin, []string{"pytest", "-q"}, proj, optEnv)
		if code2 != 0 || !strings.Contains(out2, "[ptc: 2 cached + 0 run]") || !strings.Contains(out2, "1 warning") || !strings.Contains(out2, "PytestConfigWarning") {
			t.Fatalf("PYTHONOPTIMIZE=1 ptc pytest -q warm failed (code=%d):\n%s", code2, out2)
		}
		// Unflagged run in the same cache dir must be served immediately without manual rerun.
		out3, code3 := runCmd(t, ptcBin, []string{"pytest", "-q"}, proj, unflaggedEnv)
		if code3 != 0 || !strings.Contains(out3, "[ptc: 0 cached + 2 run]") || strings.Contains(out3, "1 warning") {
			t.Fatalf("unflagged ptc pytest -q after PYTHONOPTIMIZE=1 failed (code=%d):\n%s", code3, out3)
		}
	})

	t.Run("pytest_vs_python_m_pytest_sharing_and_separation", func(t *testing.T) {
		// Case A: project with top-level module in cwd and NO pythonpath/PYTHONPATH/.pth:
		// `pytest` and `python -m pytest` have different effective sys.path and MUST NOT share entries.
		projSep := t.TempDir()
		writeAgedFile(t, filepath.Join(projSep, "pyproject.toml"), "[tool.pytest.ini_options]\ntestpaths = [\"tests\"]\n")
		writeAgedFile(t, filepath.Join(projSep, "mymod.py"), "VALUE = 99\n")
		writeAgedFile(t, filepath.Join(projSep, "tests", "test_ok.py"), "def test_ok():\n    assert True\n")
		cacheSep := t.TempDir()
		envSep := baseEnv(cacheSep, nil)

		// 1. Console-script pytest cold then warm.
		outS1, codeS1 := runCmd(t, pytestBin, nil, projSep, envSep)
		if codeS1 != 0 || !strings.Contains(outS1, "[ptc: 0 cached + 1 run]") {
			t.Fatalf("separate pytest cold failed (code=%d):\n%s", codeS1, outS1)
		}
		outS2, codeS2 := runCmd(t, pytestBin, nil, projSep, envSep)
		if codeS2 != 0 || !strings.Contains(outS2, "[ptc: 1 cached + 0 run]") {
			t.Fatalf("separate pytest warm failed (code=%d):\n%s", codeS2, outS2)
		}

		// 2. python -m pytest MUST NOT hit console-script cache entry (0 cached + 1 run), then warms independently.
		outM1, codeM1 := runCmd(t, venvPy, []string{"-m", "pytest"}, projSep, envSep)
		if codeM1 != 0 || !strings.Contains(outM1, "[ptc: 0 cached + 1 run]") {
			t.Fatalf("separate python -m pytest should miss script cache (code=%d):\n%s", codeM1, outM1)
		}
		outM2, codeM2 := runCmd(t, venvPy, []string{"-m", "pytest"}, projSep, envSep)
		if codeM2 != 0 || !strings.Contains(outM2, "[ptc: 1 cached + 0 run]") {
			t.Fatalf("separate python -m pytest warm failed (code=%d):\n%s", codeM2, outM2)
		}
		// Console-script pytest stays warm on its own key space.
		outS3, codeS3 := runCmd(t, pytestBin, nil, projSep, envSep)
		if codeS3 != 0 || !strings.Contains(outS3, "[ptc: 1 cached + 0 run]") {
			t.Fatalf("separate pytest did not stay warm (code=%d):\n%s", codeS3, outS3)
		}

		// Correctness check: a test importing mymod from cwd MUST fail under `pytest` (same as plain pytest)
		// and pass under `python -m pytest`.
		writeAgedFile(t, filepath.Join(projSep, "tests", "test_import_cwd.py"), "import mymod\ndef test_import():\n    assert mymod.VALUE == 99\n")
		plainEnv := e2eEnv(venvDir, cacheSep, userCfg, nil)
		_, plainCode := runCmd(t, pytestBin, nil, projSep, plainEnv)
		outScriptFail, scriptFailCode := runCmd(t, pytestBin, nil, projSep, envSep)
		if plainCode == 0 || scriptFailCode != plainCode {
			t.Fatalf("transparent pytest must fail identically to plain pytest (plain=%d script=%d):\n%s", plainCode, scriptFailCode, outScriptFail)
		}
		outModPass, modPassCode := runCmd(t, venvPy, []string{"-m", "pytest"}, projSep, envSep)
		if modPassCode != 0 || !strings.Contains(outModPass, "[ptc: 1 cached + 1 run]") {
			t.Fatalf("python -m pytest should pass with cwd on sys.path (code=%d):\n%s", modPassCode, outModPass)
		}

		// Direct `ptc pytest` uses the module ("-m pytest") key space, so it shares
		// entries with `python -m pytest` via hook and stays separate from `pytest` script.
		outDirectSep, codeDirectSep := runCmd(t, ptcBin, []string{"pytest"}, projSep, plainEnv)
		if codeDirectSep != 0 || !strings.Contains(outDirectSep, "[ptc: 2 cached + 0 run]") {
			t.Fatalf("direct ptc pytest should share warm entries with hook python -m pytest (code=%d):\n%s", codeDirectSep, outDirectSep)
		}

		// `ptc explain` must state that cache entries are kept separate and name mymod.py.
		expSep, expSepCode := runCmd(t, ptcBin, []string{"explain"}, projSep, plainEnv)
		if expSepCode != 0 || !strings.Contains(expSep, "keep separate cache entries") || !strings.Contains(expSep, "mymod.py") {
			t.Fatalf("explain missing separation detail (code=%d):\n%s", expSepCode, expSep)
		}

		// Case B: project adds `pythonpath = ["."]` -> cwd is on sys.path for both forms, so they SHARE cache entries!
		projShared := t.TempDir()
		writeAgedFile(t, filepath.Join(projShared, "pyproject.toml"), "[tool.pytest.ini_options]\ntestpaths = [\"tests\"]\npythonpath = [\".\"]\n")
		writeAgedFile(t, filepath.Join(projShared, "mymod.py"), "VALUE = 99\n")
		writeAgedFile(t, filepath.Join(projShared, "tests", "test_import_cwd.py"), "import mymod\ndef test_import():\n    assert mymod.VALUE == 99\n")
		cacheShared := t.TempDir()
		envShared := baseEnv(cacheShared, nil)
		plainSharedEnv := e2eEnv(venvDir, cacheShared, userCfg, nil)

		outSh1, codeSh1 := runCmd(t, pytestBin, nil, projShared, envShared)
		if codeSh1 != 0 || !strings.Contains(outSh1, "[ptc: 0 cached + 1 run]") {
			t.Fatalf("shared pytest cold failed (code=%d):\n%s", codeSh1, outSh1)
		}
		outSh2, codeSh2 := runCmd(t, venvPy, []string{"-m", "pytest"}, projShared, envShared)
		if codeSh2 != 0 || !strings.Contains(outSh2, "[ptc: 1 cached + 0 run]") {
			t.Fatalf("shared python -m pytest did not hit pytest cache (code=%d):\n%s", codeSh2, outSh2)
		}
		outSh3, codeSh3 := runCmd(t, ptcBin, []string{"pytest"}, projShared, plainSharedEnv)
		if codeSh3 != 0 || !strings.Contains(outSh3, "[ptc: 1 cached + 0 run]") {
			t.Fatalf("direct ptc pytest did not hit hook pytest cache when equivalent (code=%d):\n%s", codeSh3, outSh3)
		}

		// Reverse direction when equivalent: direct `ptc pytest` warms, then hook `pytest` and hook `python -m pytest` hit.
		cacheSharedRev := t.TempDir()
		envSharedRev := baseEnv(cacheSharedRev, nil)
		plainSharedRevEnv := e2eEnv(venvDir, cacheSharedRev, userCfg, nil)
		outRev1, codeRev1 := runCmd(t, ptcBin, []string{"pytest"}, projShared, plainSharedRevEnv)
		if codeRev1 != 0 || !strings.Contains(outRev1, "[ptc: 0 cached + 1 run]") {
			t.Fatalf("direct ptc pytest cold failed (code=%d):\n%s", codeRev1, outRev1)
		}
		outRev2, codeRev2 := runCmd(t, pytestBin, nil, projShared, envSharedRev)
		if codeRev2 != 0 || !strings.Contains(outRev2, "[ptc: 1 cached + 0 run]") {
			t.Fatalf("hook pytest did not hit direct ptc pytest cache when equivalent (code=%d):\n%s", codeRev2, outRev2)
		}
		outRev3, codeRev3 := runCmd(t, venvPy, []string{"-m", "pytest"}, projShared, envSharedRev)
		if codeRev3 != 0 || !strings.Contains(outRev3, "[ptc: 1 cached + 0 run]") {
			t.Fatalf("hook python -m pytest did not hit direct ptc pytest cache when equivalent (code=%d):\n%s", codeRev3, outRev3)
		}

		expSh, expShCode := runCmd(t, ptcBin, []string{"explain"}, projShared, plainSharedEnv)
		if expShCode != 0 || !strings.Contains(expSh, "share cache entries") {
			t.Fatalf("explain missing share detail (code=%d):\n%s", expShCode, expSh)
		}
	})

	t.Run("ini_addopts_unsupported_identical_to_plain_pytest", func(t *testing.T) {
		timingRe := regexp.MustCompile(` in [0-9]+\.[0-9]+s`)
		normalizeOut := func(s, root string) string {
			s = strings.ReplaceAll(s, root, "<ROOT>")
			s = timingRe.ReplaceAllString(s, " in <TIME>")
			return s
		}

		for _, tc := range []struct {
			name    string
			cfgFile string
			cfgBody string
			fail    bool
		}{
			{
				name:    "pytest_ini_k_filter",
				cfgFile: "pytest.ini",
				cfgBody: "[pytest]\naddopts = -k test_fast_case\ntestpaths = tests\nmarkers = slow: slow tests\n",
			},
			{
				name:    "pyproject_o_option_with_failing_test",
				cfgFile: "pyproject.toml",
				cfgBody: "[tool.pytest.ini_options]\ntestpaths = [\"tests\"]\nmarkers = [\"slow: slow tests\"]\naddopts = \"-o filterwarnings=default\"\n",
				fail:    true,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				mkProj := func() string {
					p := t.TempDir()
					writeAgedFile(t, filepath.Join(p, tc.cfgFile), tc.cfgBody)
					writeAgedFile(t, filepath.Join(p, "tests", "test_alpha.py"), "def test_fast_case():\n    assert True\n")
					bodyBeta := "def test_beta():\n    assert True\n"
					if tc.fail {
						bodyBeta = "def test_beta():\n    assert 1 == 2\n"
					}
					writeAgedFile(t, filepath.Join(p, "tests", "test_beta.py"), bodyBeta)
					return p
				}
				plainProj := mkProj()
				transProj := mkProj()
				plainEnv := e2eEnv(venvDir, t.TempDir(), userCfg, nil)
				transEnv := baseEnv(t.TempDir(), nil)

				plainOut, plainCode := runCmd(t, pytestBin, nil, plainProj, plainEnv)
				transOut, transCode := runCmd(t, pytestBin, nil, transProj, transEnv)
				if strings.Contains(transOut, "[ptc:") {
					t.Fatalf("ini unsupported addopts must pass through without [ptc:] banner:\n%s", transOut)
				}
				if transCode != plainCode {
					t.Fatalf("exit code mismatch: transparent=%d plain=%d\ntrans:\n%s\nplain:\n%s", transCode, plainCode, transOut, plainOut)
				}
				if normalizeOut(transOut, resolveRealPath(transProj)) != normalizeOut(plainOut, resolveRealPath(plainProj)) {
					t.Fatalf("output mismatch:\n--- transparent ---\n%s\n--- plain ---\n%s", transOut, plainOut)
				}
			})
		}
	})

	t.Run("chains_downstream_sitecustomize_served_passthrough_and_subproc", func(t *testing.T) {
		proj := t.TempDir()
		writeAgedFile(t, filepath.Join(proj, "pyproject.toml"), "[tool.pytest.ini_options]\ntestpaths = [\"tests\"]\n")
		writeAgedFile(t, filepath.Join(proj, "data", "val.txt"), "hello\n")
		writeAgedFile(t, filepath.Join(proj, "tests", "test_chain.py"), `import os, subprocess, sys

def test_chain_and_subproc():
    assert os.environ.get("DOWNSTREAM_SITE_RAN") == "1"
    res = subprocess.run(
        [sys.executable, "-c", "import os; assert os.environ.get('DOWNSTREAM_SITE_RAN') == '1'; print(open('data/val.txt').read().strip())"],
        capture_output=True, text=True, check=True,
    )
    assert res.stdout.strip() == "hello"
`)
		downstreamDir := t.TempDir()
		marker := filepath.Join(t.TempDir(), "downstream.log")
		writeAgedFile(t, filepath.Join(downstreamDir, "sitecustomize.py"), fmt.Sprintf(
			"import os\nos.environ['DOWNSTREAM_SITE_RAN'] = '1'\nwith open(%q, 'a') as fh:\n    fh.write(f'PID={os.getpid()}\\n')\n",
			marker,
		))

		cacheDir := t.TempDir()
		env := baseEnv(cacheDir, map[string]string{
			"PYTHONPATH": hookDir + string(filepath.ListSeparator) + downstreamDir,
		})

		// 1. Pass-through via unsupported option (-k): downstream sitecustomize runs exactly once.
		_ = os.Remove(marker)
		outPass, codePass := runCmd(t, pytestBin, []string{"-k", "test_chain_and_subproc"}, proj, env)
		if codePass != 0 || strings.Contains(outPass, "[ptc:") {
			t.Fatalf("passthrough -k failed (code=%d):\n%s", codePass, outPass)
		}
		passLines, err := os.ReadFile(marker)
		if err != nil {
			t.Fatalf("read downstream marker after passthrough: %v", err)
		}
		if got := strings.Count(string(passLines), "PID="); got != 2 {
			// 1 for pytest process + 1 for python subprocess launched inside test_chain_and_subproc
			t.Fatalf("expected 2 PID entries (1 pytest + 1 child subproc) in passthrough, got %d:\n%s", got, string(passLines))
		}

		// 2. Served cold run: downstream sitecustomize chains in both ptc pytest worker and traced subprocess,
		// and subprocess file read of data/val.txt is still traced for cache invalidation.
		_ = os.Remove(marker)
		outCold, codeCold := runCmd(t, pytestBin, nil, proj, env)
		if codeCold != 0 || !strings.Contains(outCold, "[ptc: 0 cached + 1 run]") {
			t.Fatalf("served cold run failed (code=%d):\n%s", codeCold, outCold)
		}
		outWarm, codeWarm := runCmd(t, pytestBin, nil, proj, env)
		if codeWarm != 0 || !strings.Contains(outWarm, "[ptc: 1 cached + 0 run]") {
			t.Fatalf("served warm run failed (code=%d):\n%s", codeWarm, outWarm)
		}
		// Edit data/val.txt read by subprocess -> cache must invalidate!
		writeAgedFile(t, filepath.Join(proj, "data", "val.txt"), "changed\n")
		outInv, codeInv := runCmd(t, pytestBin, nil, proj, env)
		if codeInv == 0 || strings.Contains(outInv, "[ptc: 1 cached") {
			t.Fatalf("subproc dependency edit must invalidate and fail (code=%d):\n%s", codeInv, outInv)
		}
	})

	t.Run("warm_handover_overhead_under_100ms", func(t *testing.T) {
		proj := makeTransparentProject(t)
		cacheDir := t.TempDir()
		env := baseEnv(cacheDir, nil)

		// Warm the cache first.
		if out, code := runCmd(t, pytestBin, nil, proj, env); code != 0 || !strings.Contains(out, "[ptc: 0 cached + 2 run]") {
			t.Fatalf("warmup failed (code=%d):\n%s", code, out)
		}

		plainEnv := e2eEnv(venvDir, cacheDir, userCfg, nil)
		if expBefore, expCode := runCmd(t, ptcBin, []string{"explain"}, proj, plainEnv); expCode != 0 || !strings.Contains(expBefore, "test_alpha.py: cached") {
			t.Fatalf("explain before direct warm (code=%d):\n%s", expCode, expBefore)
		}

		const iters = 7
		directTimes := make([]time.Duration, 0, iters)
		transTimes := make([]time.Duration, 0, iters)
		plainTimes := make([]time.Duration, 0, iters)

		for i := 0; i < iters; i++ {
			t0 := time.Now()
			if out, code := runCmd(t, ptcBin, []string{"pytest"}, proj, plainEnv); code != 0 || !strings.Contains(out, "[ptc: 2 cached + 0 run]") {
				expOut, _ := runCmd(t, ptcBin, []string{"explain"}, proj, plainEnv)
				t.Fatalf("direct warm failed: %s\nexplain:\n%s", out, expOut)
			}
			directTimes = append(directTimes, time.Since(t0))

			t1 := time.Now()
			if out, code := runCmd(t, pytestBin, nil, proj, env); code != 0 || !strings.Contains(out, "[ptc: 2 cached + 0 run]") {
				t.Fatalf("transparent warm failed: %s", out)
			}
			transTimes = append(transTimes, time.Since(t1))

			t2 := time.Now()
			if out, code := runCmd(t, pytestBin, nil, proj, plainEnv); code != 0 {
				t.Fatalf("plain pytest failed: %s", out)
			}
			plainTimes = append(plainTimes, time.Since(t2))
		}
		sort.Slice(directTimes, func(i, j int) bool { return directTimes[i] < directTimes[j] })
		sort.Slice(transTimes, func(i, j int) bool { return transTimes[i] < transTimes[j] })
		sort.Slice(plainTimes, func(i, j int) bool { return plainTimes[i] < plainTimes[j] })

		directMed := directTimes[iters/2]
		transMed := transTimes[iters/2]
		plainMed := plainTimes[iters/2]
		overhead := transMed - directMed
		t.Logf("warm medians: direct=%v transparent=%v handover_overhead=%v plain_pytest=%v",
			directMed.Round(time.Millisecond), transMed.Round(time.Millisecond),
			overhead.Round(time.Millisecond), plainMed.Round(time.Millisecond))
		if overhead > 100*time.Millisecond {
			t.Fatalf("transparent handover overhead %v exceeded 100ms budget", overhead)
		}
	})
}

func TestTransparentRootConftestPythonpathSharing(t *testing.T) {
	venvDir, venvPy, _ := findMatrixVenv(true)
	if venvDir == "" {
		t.Skip("skipping transparent mode e2e: no matrix venv with pytest available")
	}
	root := repoRootFromCmdPTC(t)
	installScript := filepath.Join(root, "scripts", "install.sh")

	home := t.TempDir()
	zdot := filepath.Join(home, "zdot")
	prefix := filepath.Join(home, "prefix")
	if err := os.MkdirAll(zdot, 0o755); err != nil {
		t.Fatal(err)
	}
	instEnv := isolatedScriptEnv(home, zdot, prefix, "PTC_VERSION=v0.0.0-test")
	if out, code := runCmd(t, "bash", []string{installScript}, root, instEnv); code != 0 {
		t.Fatalf("install.sh failed (code=%d):\n%s", code, out)
	}
	ptcBin := filepath.Join(prefix, "bin", "ptc")
	hookDir := integrate.HookDir(ptcBin)
	userCfg := noRevalidateConfigDir(t)
	pytestBin := filepath.Join(venvDir, "bin", "pytest")
	args := []string{"-p", "no:cacheprovider", "-rfE"}

	makeProj := func(t *testing.T) string {
		t.Helper()
		proj := t.TempDir()
		writeAgedFile(t, filepath.Join(proj, "pyproject.toml"), "[tool.pytest.ini_options]\npythonpath = [\".\"]\ntestpaths = [\"tests\"]\n")
		writeAgedFile(t, filepath.Join(proj, "app", "__init__.py"), "NAME = 'myapp'\n")
		writeAgedFile(t, filepath.Join(proj, "app", "service.py"), "import os\ndef greet():\n    _ = os.environ.get('PYTHONPATH', '')\n    _ = os.environ.get('_', '')\n    return 'hello'\n")
		writeAgedFile(t, filepath.Join(proj, "conftest.py"), "import os, pytest\nimport app\nfrom app.service import greet\n\n_ = os.environ.get('PYTHONPATH', '')\n\n@pytest.fixture\ndef greeting():\n    return greet()\n")
		writeAgedFile(t, filepath.Join(proj, "tests", "test_one.py"), "from app.service import greet\n\ndef test_one(greeting):\n    assert greeting == greet()\n")
		writeAgedFile(t, filepath.Join(proj, "tests", "test_two.py"), "import app\n\ndef test_two():\n    assert app.NAME == 'myapp'\n")
		writeAgedFile(t, filepath.Join(proj, "tests", "test_env.py"), `import os

def test_env_enumeration():
    copy_env = os.environ.copy()
    dict_env = dict(os.environ)
    keys_list = list(os.environ.keys())
    assert set(copy_env) == set(dict_env) == set(keys_list)
    assert "PATH" in dict_env
    # Check sorted enumeration matches too.
    snap = {k: os.environ[k] for k in sorted(os.environ)}
    assert set(snap) == set(dict_env)
`)
		return proj
	}

	t.Run("script_warms_module_and_direct_hit", func(t *testing.T) {
		proj := makeProj(t)
		cacheDir := t.TempDir()
		hookEnv := e2eEnv(venvDir, cacheDir, userCfg, map[string]string{
			"HOME":               home,
			"PYTHONPATH":         hookDir,
			integrate.EnvHookDir: hookDir,
		})
		directEnv := e2eEnv(venvDir, cacheDir, userCfg, map[string]string{
			"HOME": home,
		})

		if out1, code1 := runCmd(t, pytestBin, args, proj, hookEnv); code1 != 0 || !strings.Contains(out1, "[ptc: 0 cached + 3 run]") {
			t.Fatalf("script warm failed (code=%d):\n%s", code1, out1)
		}
		if outMod, codeMod := runCmd(t, venvPy, append([]string{"-m", "pytest"}, args...), proj, hookEnv); codeMod != 0 || !strings.Contains(outMod, "[ptc: 3 cached + 0 run]") {
			t.Fatalf("module run after script warm missed cache (code=%d):\n%s", codeMod, outMod)
		}
		if outDir, codeDir := runCmd(t, ptcBin, append([]string{"pytest"}, args...), proj, directEnv); codeDir != 0 || !strings.Contains(outDir, "[ptc: 3 cached + 0 run]") {
			t.Fatalf("direct ptc pytest after script warm missed cache (code=%d):\n%s", codeDir, outDir)
		}
		expOut, expCode := runCmd(t, ptcBin, append([]string{"explain", "tests/test_one.py"}, args...), proj, directEnv)
		if expCode != 0 || !strings.Contains(expOut, "tests/test_one.py: cached") || !strings.Contains(expOut, "share cache entries (cwd is already on sys.path via pytest pythonpath config)") {
			t.Fatalf("explain mismatch (code=%d):\n%s", expCode, expOut)
		}
	})

	t.Run("module_warms_script_and_direct_hit", func(t *testing.T) {
		proj := makeProj(t)
		cacheDir := t.TempDir()
		hookEnv := e2eEnv(venvDir, cacheDir, userCfg, map[string]string{
			"HOME":               home,
			"PYTHONPATH":         hookDir,
			integrate.EnvHookDir: hookDir,
		})
		directEnv := e2eEnv(venvDir, cacheDir, userCfg, map[string]string{
			"HOME": home,
		})

		if out1, code1 := runCmd(t, venvPy, append([]string{"-m", "pytest"}, args...), proj, hookEnv); code1 != 0 || !strings.Contains(out1, "[ptc: 0 cached + 3 run]") {
			t.Fatalf("module warm failed (code=%d):\n%s", code1, out1)
		}
		if outScript, codeScript := runCmd(t, pytestBin, args, proj, hookEnv); codeScript != 0 || !strings.Contains(outScript, "[ptc: 3 cached + 0 run]") {
			t.Fatalf("script run after module warm missed cache (code=%d):\n%s", codeScript, outScript)
		}
		if outDir, codeDir := runCmd(t, ptcBin, append([]string{"pytest"}, args...), proj, directEnv); codeDir != 0 || !strings.Contains(outDir, "[ptc: 3 cached + 0 run]") {
			t.Fatalf("direct ptc pytest after module warm missed cache (code=%d):\n%s", codeDir, outDir)
		}
	})

	t.Run("direct_warms_script_and_module_hit", func(t *testing.T) {
		proj := makeProj(t)
		cacheDir := t.TempDir()
		hookEnv := e2eEnv(venvDir, cacheDir, userCfg, map[string]string{
			"HOME":               home,
			"PYTHONPATH":         hookDir,
			integrate.EnvHookDir: hookDir,
		})
		directEnv := e2eEnv(venvDir, cacheDir, userCfg, map[string]string{
			"HOME": home,
		})

		if out1, code1 := runCmd(t, ptcBin, append([]string{"pytest"}, args...), proj, directEnv); code1 != 0 || !strings.Contains(out1, "[ptc: 0 cached + 3 run]") {
			t.Fatalf("direct warm failed (code=%d):\n%s", code1, out1)
		}
		if outScript, codeScript := runCmd(t, pytestBin, args, proj, hookEnv); codeScript != 0 || !strings.Contains(outScript, "[ptc: 3 cached + 0 run]") {
			t.Fatalf("script run after direct warm missed cache (code=%d):\n%s", codeScript, outScript)
		}
		if outMod, codeMod := runCmd(t, venvPy, append([]string{"-m", "pytest"}, args...), proj, hookEnv); codeMod != 0 || !strings.Contains(outMod, "[ptc: 3 cached + 0 run]") {
			t.Fatalf("module run after direct warm missed cache (code=%d):\n%s", codeMod, outMod)
		}
	})

	t.Run("cold_fused_then_warm_zygote_same_form_and_env_parity", func(t *testing.T) {
		proj := makeProj(t)
		dumpFile := filepath.Join(t.TempDir(), "env_dump.txt")
		writeAgedFile(t, filepath.Join(proj, "tests", "test_env.py"), fmt.Sprintf(`import json, os

def test_env_enumeration():
    copy_env = os.environ.copy()
    dict_env = dict(os.environ)
    keys_list = list(os.environ.keys())
    assert set(copy_env) == set(dict_env) == set(keys_list)
    names = sorted(k for k in dict_env if not k.startswith(("PTC_", "PYTESTCACHE_", "PYTEST_")) and k != "_")
    with open(%q, "a", encoding="utf-8") as fh:
        fh.write(json.dumps({"mode": os.environ.get("PTC_MODE", ""), "names": names}) + "\n")
`, dumpFile))

		cacheDir := t.TempDir()
		fusedEnv := e2eEnv(venvDir, cacheDir, userCfg, map[string]string{
			"HOME":               home,
			"PYTHONPATH":         hookDir,
			integrate.EnvHookDir: hookDir,
		})
		zygoteEnv := e2eEnv(venvDir, cacheDir, userCfg, map[string]string{
			"HOME":               home,
			"PYTHONPATH":         hookDir,
			integrate.EnvHookDir: hookDir,
			"PTC_FUSED_DISABLE":  "1",
		})

		// 1. Cold fused run warms all 3 files.
		if out1, code1 := runCmd(t, pytestBin, args, proj, fusedEnv); code1 != 0 || !strings.Contains(out1, "[ptc: 0 cached + 3 run]") {
			t.Fatalf("cold fused run failed (code=%d):\n%s", code1, out1)
		}
		// 2. Warm non-fused/zygote path on same form hits all 3 files.
		if out2, code2 := runCmd(t, pytestBin, args, proj, zygoteEnv); code2 != 0 || !strings.Contains(out2, "[ptc: 3 cached + 0 run]") {
			t.Fatalf("warm zygote run after cold fused missed cache (code=%d):\n%s", code2, out2)
		}
		// 3. Edit test_two.py only -> test_two runs in PTC_MODE=zygote while test_env and test_one stay cached.
		writeAgedFile(t, filepath.Join(proj, "tests", "test_two.py"), "import app\n\ndef test_two():\n    assert app.NAME == 'myapp'\n    assert 1 == 1\n")
		if out3, code3 := runCmd(t, pytestBin, args, proj, fusedEnv); code3 != 0 || !strings.Contains(out3, "[ptc: 2 cached + 1 run]") {
			t.Fatalf("warm zygote run after single file edit missed cache (code=%d):\n%s", code3, out3)
		}

		// 4. Compare test-visible env name set directly between PTC_MODE=fused and PTC_MODE=zygote.
		cacheZyg := t.TempDir()
		zygColdEnv := e2eEnv(venvDir, cacheZyg, userCfg, map[string]string{
			"HOME":               home,
			"PYTHONPATH":         hookDir,
			integrate.EnvHookDir: hookDir,
			"PTC_FUSED_DISABLE":  "1",
		})
		if outZ, codeZ := runCmd(t, pytestBin, args, proj, zygColdEnv); codeZ != 0 || !strings.Contains(outZ, "[ptc: 0 cached + 3 run]") {
			t.Fatalf("cold zygote run failed (code=%d):\n%s", codeZ, outZ)
		}
		rawDump, err := os.ReadFile(dumpFile)
		if err != nil {
			t.Fatalf("read env dump: %v", err)
		}
		lines := strings.Split(strings.TrimSpace(string(rawDump)), "\n")
		if len(lines) != 2 {
			t.Fatalf("expected 2 env dump lines (1 fused + 1 zygote), got %d:\n%s", len(lines), string(rawDump))
		}
		// Strip mode field and assert the visible env name lists match identically.
		normNames := func(line string) string {
			idx := strings.Index(line, `"names":`)
			if idx < 0 {
				return line
			}
			return line[idx:]
		}
		if normNames(lines[0]) != normNames(lines[1]) {
			t.Fatalf("fused vs zygote visible env names differ:\n  first:  %s\n  second: %s", lines[0], lines[1])
		}
	})
}

// withLocaleEnv drops LANG/LC_ALL/LC_CTYPE and applies overrides, so a
// subtest can run the same commands in the C locale and in a UTF-8 locale.
func withLocaleEnv(base []string, overrides map[string]string) []string {
	drop := map[string]struct{}{"LANG": {}, "LC_ALL": {}, "LC_CTYPE": {}}
	for k := range overrides {
		drop[k] = struct{}{}
	}
	var env []string
	for _, entry := range base {
		k, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if _, skip := drop[k]; skip {
			continue
		}
		env = append(env, entry)
	}
	for k, v := range overrides {
		env = append(env, k+"="+v)
	}
	return env
}

func utf8LocaleValue() string {
	if runtime.GOOS == "darwin" {
		return "en_US.UTF-8"
	}
	return "C.UTF-8"
}

func TestTransparentLocalesAndTrampolineShareEntries(t *testing.T) {
	venvDir, venvPy, _ := findMatrixVenv(true)
	if venvDir == "" {
		t.Skip("skipping transparent mode e2e: no matrix venv with pytest available")
	}
	_, ptcBin, hookDir := installTransparentLayout(t)
	userCfg := noRevalidateConfigDir(t)
	pytestBin := filepath.Join(venvDir, "bin", "pytest")
	args := []string{"-p", "no:cacheprovider"}

	makeProj := func(t *testing.T) string {
		t.Helper()
		proj := t.TempDir()
		writeAgedFile(t, filepath.Join(proj, "pyproject.toml"), "[tool.pytest.ini_options]\ntestpaths = [\"tests\"]\n")
		writeAgedFile(t, filepath.Join(proj, "tests", "test_env.py"), `import os

def test_env_enumeration():
    names = list(os.environ)
    assert "PATH" in names

def test_reads_lc_ctype():
    # A direct read must stay a per-variable dependency. The value is whatever
    # the interpreter coerced or the user exported; the assertion only checks
    # the read happened.
    _ = os.environ.get("LC_CTYPE", "")
    assert True
`)
		return proj
	}

	locales := []struct {
		name string
		env  map[string]string
	}{
		{"c_locale", nil},
		{"utf8_locale", map[string]string{"LC_ALL": utf8LocaleValue()}},
	}
	for _, lc := range locales {
		t.Run(lc.name, func(t *testing.T) {
			proj := makeProj(t)
			cacheDir := t.TempDir()
			hookEnv := withLocaleEnv(e2eEnv(venvDir, cacheDir, userCfg, map[string]string{
				"PYTHONPATH":         hookDir,
				integrate.EnvHookDir: hookDir,
			}), lc.env)
			directEnv := withLocaleEnv(e2eEnv(venvDir, cacheDir, userCfg, nil), lc.env)

			// The planted-incompatible-verdict case: doctor and the hook must
			// share the canary key, so a verdict doctor writes is honoured.
			if out, code := runCmd(t, ptcBin, []string{"doctor"}, proj, directEnv); code != 0 {
				t.Fatalf("doctor setup failed (code=%d):\n%s", code, out)
			}
			compatFiles, _ := filepath.Glob(filepath.Join(cacheDir, "compat", "*.json"))
			if len(compatFiles) != 1 {
				t.Fatalf("expected 1 compat verdict, got %v", compatFiles)
			}
			data, err := os.ReadFile(compatFiles[0])
			if err != nil {
				t.Fatal(err)
			}
			bad := strings.Replace(string(data), `"compatible": true`, `"compatible": false, "reason": "simulated mismatch"`, 1)
			if err := os.WriteFile(compatFiles[0], []byte(bad), 0o644); err != nil {
				t.Fatal(err)
			}
			outInc, codeInc := runCmd(t, pytestBin, args, proj, hookEnv)
			if codeInc != 0 || strings.Contains(outInc, "[ptc:") || strings.Contains(outInc, "ptc: warning:") {
				t.Fatalf("planted incompatible verdict must be honoured via the hook (code=%d):\n%s", codeInc, outInc)
			}
			if err := os.Remove(compatFiles[0]); err != nil {
				t.Fatal(err)
			}

			if out1, code1 := runCmd(t, pytestBin, args, proj, hookEnv); code1 != 0 || !strings.Contains(out1, "[ptc: 0 cached + 1 run]") {
				t.Fatalf("script cold run failed (code=%d):\n%s", code1, out1)
			}
			if outMod, codeMod := runCmd(t, venvPy, append([]string{"-m", "pytest"}, args...), proj, hookEnv); codeMod != 0 || !strings.Contains(outMod, "[ptc: 1 cached + 0 run]") {
				t.Fatalf("module run after script warm missed cache (code=%d):\n%s", codeMod, outMod)
			}
			if outDir, codeDir := runCmd(t, ptcBin, append([]string{"pytest"}, args...), proj, directEnv); codeDir != 0 || !strings.Contains(outDir, "[ptc: 1 cached + 0 run]") {
				t.Fatalf("direct ptc pytest after script warm missed cache (code=%d):\n%s", codeDir, outDir)
			}
		})
	}

	t.Run("sh_trampoline_with_exported_oldpwd_ps1", func(t *testing.T) {
		proj := makeProj(t)
		cacheDir := t.TempDir()
		// A long venv path makes pip write the console script as a #!/bin/sh
		// trampoline. /bin/sh drops PS1 and resets OLDPWD, so the script form
		// must still share entries with the module form and with direct ptc.
		longDir := filepath.Join(t.TempDir(), strings.Repeat("d", 140))
		if err := os.MkdirAll(longDir, 0o755); err != nil {
			t.Fatal(err)
		}
		tramp := filepath.Join(longDir, "pytest")
		body := "#!/bin/sh\n'''exec' '" + venvPy + "' \"$0\" \"$@\"\n' '''\nimport sys\nfrom pytest import console_main\nif __name__ == '__main__':\n    sys.exit(console_main())\n"
		if err := os.WriteFile(tramp, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		shared := map[string]string{
			"OLDPWD": "/tmp/previous",
			"PS1":    "\\u@\\h \\$ ",
		}
		hookEnv := e2eEnv(venvDir, cacheDir, userCfg, mergeEnv(shared, map[string]string{
			"PYTHONPATH":         hookDir,
			integrate.EnvHookDir: hookDir,
		}))
		directEnv := e2eEnv(venvDir, cacheDir, userCfg, shared)

		if out1, code1 := runCmd(t, tramp, args, proj, hookEnv); code1 != 0 || !strings.Contains(out1, "[ptc: 0 cached + 1 run]") {
			t.Fatalf("trampoline cold run failed (code=%d):\n%s", code1, out1)
		}
		if outMod, codeMod := runCmd(t, venvPy, append([]string{"-m", "pytest"}, args...), proj, hookEnv); codeMod != 0 || !strings.Contains(outMod, "[ptc: 1 cached + 0 run]") {
			t.Fatalf("module run after trampoline warm missed cache (code=%d):\n%s", codeMod, outMod)
		}
		if outDir, codeDir := runCmd(t, ptcBin, append([]string{"pytest"}, args...), proj, directEnv); codeDir != 0 || !strings.Contains(outDir, "[ptc: 1 cached + 0 run]") {
			t.Fatalf("direct ptc pytest after trampoline warm missed cache (code=%d):\n%s", codeDir, outDir)
		}
	})
}

func TestTransparentDarwinStrippedEnvSharesCFEncoding(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("CoreFoundation adds __CF_USER_TEXT_ENCODING on macOS only")
	}
	venvDir, venvPy, _ := findMatrixVenv(true)
	if venvDir == "" {
		t.Skip("skipping transparent mode e2e: no matrix venv with pytest available")
	}
	_, ptcBin, hookDir := installTransparentLayout(t)
	userCfg := noRevalidateConfigDir(t)
	pytestBin := filepath.Join(venvDir, "bin", "pytest")
	args := []string{"-p", "no:cacheprovider"}

	// env -i equivalent: no __CF_USER_TEXT_ENCODING. The Go binary never has it.
	// The interpreter that runs the tests adds it, so both forms share entries.
	stripped := func(t *testing.T, cacheDir string) (hookEnv, directEnv []string) {
		t.Helper()
		base := []string{
			"PATH=" + filepath.Join(venvDir, "bin") + ":/usr/bin:/bin",
			"HOME=" + t.TempDir(),
			"TERM=dumb",
			"PYTESTCACHE_DIR=" + cacheDir,
			"PYTESTCACHE_CONFIG_DIR=" + userCfg,
			"VIRTUAL_ENV=" + venvDir,
		}
		return append(append([]string{}, base...),
			"PYTHONPATH="+hookDir,
			integrate.EnvHookDir+"="+hookDir,
		), append([]string{}, base...)
	}
	projBody := func(t *testing.T, body string) string {
		t.Helper()
		dir := t.TempDir()
		writeAgedFile(t, filepath.Join(dir, "pyproject.toml"), "[tool.pytest.ini_options]\ntestpaths = [\"tests\"]\n")
		writeAgedFile(t, filepath.Join(dir, "tests", "test_cf.py"), body)
		return dir
	}
	// Enumeration only. No direct read, so the file depends on the name set.
	enumBody := "import os\n\ndef test_enumerates():\n    names = sorted(os.environ)\n    assert names\n"
	// A direct read records the value this process has. The hook's interpreter
	// has one; the Go binary does not. Crossing forms misses.
	readBody := "import os\n\ndef test_reads():\n    _ = os.environ.get(\"__CF_USER_TEXT_ENCODING\")\n    assert True\n"

	run := func(t *testing.T, bin string, binArgs []string, dir string, env []string) (string, int, string) {
		t.Helper()
		dump := filepath.Join(t.TempDir(), "keys.jsonl")
		withDump := append(append([]string{}, env...), "PTC_DEBUG_KEYS="+dump)
		out, code := runCmd(t, bin, binArgs, dir, withDump)
		raw, _ := os.ReadFile(dump)
		return out, code, string(raw)
	}
	failWithKeys := func(t *testing.T, msg string, runs ...string) {
		t.Helper()
		var b strings.Builder
		b.WriteString(msg)
		fmt.Fprintf(&b, "\n%s", debugKeyDiff(runs...))
		t.Fatal(b.String())
	}

	t.Run("hook_warms_direct_hits", func(t *testing.T) {
		dir := projBody(t, enumBody)
		hookEnv, directEnv := stripped(t, t.TempDir())
		out1, code1, keys1 := run(t, pytestBin, args, dir, hookEnv)
		if code1 != 0 || !strings.Contains(out1, "[ptc: 0 cached + 1 run]") {
			failWithKeys(t, fmt.Sprintf("hook warm failed (code=%d):\n%s", code1, out1), keys1)
		}
		outSame, codeSame, keysSame := run(t, pytestBin, args, dir, hookEnv)
		if codeSame != 0 || !strings.Contains(outSame, "[ptc: 1 cached + 0 run]") {
			failWithKeys(t, fmt.Sprintf("second hook run of the same form missed cache (code=%d):\n%s", codeSame, outSame), keys1, keysSame)
		}
		out2, code2, keys2 := run(t, ptcBin, append([]string{"pytest"}, args...), dir, directEnv)
		if code2 != 0 || !strings.Contains(out2, "[ptc: 1 cached + 0 run]") {
			failWithKeys(t, fmt.Sprintf("direct after hook warm missed cache (code=%d):\n%s", code2, out2), keysSame, keys2)
		}
	})

	t.Run("direct_warms_hook_hits", func(t *testing.T) {
		dir := projBody(t, enumBody)
		hookEnv, directEnv := stripped(t, t.TempDir())
		out1, code1, keys1 := run(t, ptcBin, append([]string{"pytest"}, args...), dir, directEnv)
		if code1 != 0 || !strings.Contains(out1, "[ptc: 0 cached + 1 run]") {
			failWithKeys(t, fmt.Sprintf("direct warm failed (code=%d):\n%s", code1, out1), keys1)
		}
		outSame, codeSame, keysSame := run(t, ptcBin, append([]string{"pytest"}, args...), dir, directEnv)
		if codeSame != 0 || !strings.Contains(outSame, "[ptc: 1 cached + 0 run]") {
			failWithKeys(t, fmt.Sprintf("second direct run of the same form missed cache (code=%d):\n%s", codeSame, outSame), keys1, keysSame)
		}
		out2, code2, keys2 := run(t, venvPy, append([]string{"-m", "pytest"}, args...), dir, hookEnv)
		if code2 != 0 || !strings.Contains(out2, "[ptc: 1 cached + 0 run]") {
			failWithKeys(t, fmt.Sprintf("hook after direct warm missed cache (code=%d):\n%s", code2, out2), keysSame, keys2)
		}
	})

	t.Run("direct_read_misses_across_forms", func(t *testing.T) {
		dir := projBody(t, readBody)
		hookEnv, directEnv := stripped(t, t.TempDir())
		out1, code1, keys1 := run(t, pytestBin, args, dir, hookEnv)
		if code1 != 0 || !strings.Contains(out1, "[ptc: 0 cached + 1 run]") {
			failWithKeys(t, fmt.Sprintf("hook warm of a direct read failed (code=%d):\n%s", code1, out1), keys1)
		}
		outSame, codeSame, keysSame := run(t, pytestBin, args, dir, hookEnv)
		if codeSame != 0 || !strings.Contains(outSame, "[ptc: 1 cached + 0 run]") {
			failWithKeys(t, fmt.Sprintf("same form after a direct read missed cache (code=%d):\n%s", codeSame, outSame), keys1, keysSame)
		}
		outCross, codeCross, keysCross := run(t, ptcBin, append([]string{"pytest"}, args...), dir, directEnv)
		if codeCross != 0 || !strings.Contains(outCross, "[ptc: 0 cached + 1 run]") {
			failWithKeys(t, fmt.Sprintf("direct read must miss across forms (code=%d):\n%s", codeCross, outCross), keysSame, keysCross)
		}
		if !strings.Contains(outCross, "1 passed") {
			failWithKeys(t, fmt.Sprintf("cross-form rerun must still pass:\n%s", outCross), keysCross)
		}
	})
}

// debugKeyDiff prints each run's reason and the key fields that differ
// between runs, so a cache miss names its cause.
func debugKeyDiff(runs ...string) string {
	type row struct {
		reason string
		fields map[string]string
		raw    string
	}
	var rows []row
	for _, raw := range runs {
		line := strings.TrimSpace(raw)
		if i := strings.IndexByte(line, '\n'); i >= 0 {
			line = line[:i]
		}
		if line == "" {
			rows = append(rows, row{reason: "(no PTC_DEBUG_KEYS output)"})
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			rows = append(rows, row{reason: "unparsed", raw: line})
			continue
		}
		fields := map[string]string{}
		flattenDebug(fields, "", rec)
		reason, _ := rec["reason"].(string)
		rows = append(rows, row{reason: reason, fields: fields})
	}
	var b strings.Builder
	for i, r := range rows {
		fmt.Fprintf(&b, "run %d reason=%s\n", i+1, r.reason)
		if r.raw != "" {
			fmt.Fprintf(&b, "  %s\n", r.raw)
		}
	}
	if len(rows) < 2 {
		if len(rows) == 1 && rows[0].fields != nil {
			b.WriteString(formatDebugFields(rows[0].fields))
		}
		return b.String()
	}
	seen := map[string]struct{}{}
	for _, r := range rows {
		for k := range r.fields {
			seen[k] = struct{}{}
		}
	}
	var keys []string
	for k := range seen {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		first := ""
		if rows[0].fields != nil {
			first = rows[0].fields[k]
		}
		differ := false
		for _, r := range rows[1:] {
			got := ""
			if r.fields != nil {
				got = r.fields[k]
			}
			if got != first {
				differ = true
				break
			}
		}
		if !differ {
			continue
		}
		fmt.Fprintf(&b, "  %s:\n", k)
		for i, r := range rows {
			got := ""
			if r.fields != nil {
				got = r.fields[k]
			}
			fmt.Fprintf(&b, "    [%d] %s\n", i+1, got)
		}
	}
	return b.String()
}

func flattenDebug(out map[string]string, prefix string, v any) {
	switch val := v.(type) {
	case map[string]any:
		var keys []string
		for k := range val {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			next := k
			if prefix != "" {
				next = prefix + "." + k
			}
			flattenDebug(out, next, val[k])
		}
	default:
		data, err := json.Marshal(val)
		if err != nil {
			out[prefix] = fmt.Sprint(val)
			return
		}
		out[prefix] = string(data)
	}
}

func formatDebugFields(fields map[string]string) string {
	var keys []string
	for k := range fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&b, "  %s=%s\n", k, fields[k])
	}
	return b.String()
}

func mergeEnv(parts ...map[string]string) map[string]string {
	out := map[string]string{}
	for _, p := range parts {
		for k, v := range p {
			out[k] = v
		}
	}
	return out
}
