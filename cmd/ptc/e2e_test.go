package main

import (
	"bytes"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const e2eFileAge = time.Minute

func TestEndToEndPytestCache(t *testing.T) {
	var venvDir, venvPy string
	if extVenv := strings.TrimSpace(os.Getenv("PTC_E2E_VENV")); extVenv != "" {
		absVenv, err := filepath.Abs(extVenv)
		if err != nil {
			t.Fatalf("resolve PTC_E2E_VENV %q: %v", extVenv, err)
		}
		venvDir = absVenv
		venvPy = filepath.Join(venvDir, "bin", "python")
		if _, err := os.Stat(venvPy); err != nil {
			t.Fatalf("PTC_E2E_VENV missing python at %s: %v", venvPy, err)
		}
		if out, err := exec.Command(venvPy, "-c", "import pytest; print(pytest.__version__)").CombinedOutput(); err != nil {
			t.Fatalf("PTC_E2E_VENV %s cannot import pytest: %v\n%s", venvDir, err, out)
		} else {
			t.Logf("using PTC_E2E_VENV=%s (pytest %s)", venvDir, strings.TrimSpace(string(out)))
		}
	} else if matDir, matPy, ver := findMatrixVenv(true); matDir != "" {
		venvDir = matDir
		venvPy = matPy
		t.Logf("using matrix venv %s (pytest %s)", venvDir, ver)
	} else {
		py3, err := exec.LookPath("python3")
		if err != nil {
			t.Skipf("skipping e2e tests: python3 not found in PATH (%v)", err)
		}

		venvDir = filepath.Join(t.TempDir(), "venv")
		if out, err := exec.Command(py3, "-m", "venv", venvDir).CombinedOutput(); err != nil {
			t.Skipf("skipping e2e tests: python3 -m venv failed: %v\n%s", err, out)
		}
		pipBin := filepath.Join(venvDir, "bin", "pip")
		venvPy = filepath.Join(venvDir, "bin", "python")

		// Install pytest and pytest-xdist into the temp venv.
		pipCmd := exec.Command(pipBin, "install", "--quiet", "pytest", "pytest-xdist")
		if out, err := pipCmd.CombinedOutput(); err != nil {
			// Retry pytest alone to give a clearer skip message if network is missing.
			if out2, err2 := exec.Command(pipBin, "install", "--quiet", "pytest").CombinedOutput(); err2 != nil {
				t.Skipf("skipping e2e tests: pip install pytest failed (network unavailable?): %v\n%s", err2, out2)
			}
			t.Logf("pytest-xdist unavailable (%v\n%s); xdist subtests will skip", err, out)
		}
	}

	hasXdist := exec.Command(venvPy, "-c", "import xdist").Run() == nil
	// One user config for the whole test: revalidateRate 0, so existing steps see
	// exact hit counts. Phase 2 steps opt in by writing ptc.json in the project.
	userCfg := noRevalidateConfigDir(t)

	// Build ptc binary once for subprocess exit-code parity checks.
	ptcBin := filepath.Join(t.TempDir(), "ptc")
	if out, err := exec.Command("go", "build", "-o", ptcBin, ".").CombinedOutput(); err != nil {
		t.Fatalf("go build ptc: %v\n%s", err, out)
	}

	e2eCompatSeedDir = t.TempDir()
	t.Cleanup(func() { e2eCompatSeedDir = "" })

	t.Run("canary_compat_once", func(t *testing.T) {
		proj := copyPyprojFixture(t)
		env := e2eEnv(venvDir, e2eCompatSeedDir, userCfg, nil)
		out1, code1 := runCmd(t, ptcBin, []string{"doctor"}, proj, env)
		if code1 != 0 || !strings.Contains(out1, "verdict: compatible (fresh") {
			t.Fatalf("expected fresh compatible doctor verdict (code=%d):\n%s", code1, out1)
		}
		out2, code2 := runCmd(t, ptcBin, []string{"doctor"}, proj, env)
		if code2 != 0 || !strings.Contains(out2, "verdict: compatible (cached") {
			t.Fatalf("expected cached compatible doctor verdict (code=%d):\n%s", code2, out2)
		}
	})

	t.Run("zygote_core_workflow", func(t *testing.T) {
		runCoreE2ESuite(t, ptcBin, venvDir, userCfg, "", false)
	})

	t.Run("exit_codes_match_pytest", func(t *testing.T) {
		proj := copyPyprojFixture(t)
		cacheDir := t.TempDir()
		env := e2eEnv(venvDir, cacheDir, userCfg, nil)

		// All pass -> 0
		_, codePTC := runCmd(t, ptcBin, []string{"pytest"}, proj, env)
		_, codePytest := runCmd(t, venvPy, []string{"-m", "pytest"}, proj, env)
		if codePTC != 0 || codePTC != codePytest {
			t.Fatalf("all pass exit mismatch: ptc=%d pytest=%d", codePTC, codePytest)
		}

		// No tests -> 5
		_, codePTC = runCmd(t, ptcBin, []string{"pytest", "-m", "nonexistent_marker"}, proj, env)
		_, codePytest = runCmd(t, venvPy, []string{"-m", "pytest", "-m", "nonexistent_marker"}, proj, env)
		if codePTC != 5 || codePTC != codePytest {
			t.Fatalf("no tests exit mismatch: ptc=%d pytest=%d", codePTC, codePytest)
		}

		// Usage error -> 4
		_, codePTC = runCmd(t, ptcBin, []string{"pytest", "--definitely-invalid-pytest-flag"}, proj, env)
		_, codePytest = runCmd(t, venvPy, []string{"-m", "pytest", "--definitely-invalid-pytest-flag"}, proj, env)
		if codePTC != 4 || codePTC != codePytest {
			t.Fatalf("usage error exit mismatch: ptc=%d pytest=%d", codePTC, codePytest)
		}

		// One failure -> 1 (and never cached)
		failTest := filepath.Join(proj, "tests", "test_fail.py")
		writeAgedFile(t, failTest, "def test_always_fails():\n    assert 1 == 2\n")

		out1, codePTC := runCmd(t, ptcBin, []string{"pytest"}, proj, env)
		_, codePytest = runCmd(t, venvPy, []string{"-m", "pytest"}, proj, env)
		if codePTC != 1 || codePTC != codePytest {
			t.Fatalf("one failure exit mismatch: ptc=%d pytest=%d\nout:\n%s", codePTC, codePytest, out1)
		}

		// Second run: failing test must rerun and still exit 1 (never cached).
		out2, codePTC2 := runCmd(t, ptcBin, []string{"pytest"}, proj, env)
		if codePTC2 != 1 {
			t.Fatalf("expected failing test to rerun and exit 1, got %d\n%s", codePTC2, out2)
		}
		assertCachedCounts(t, out2, 4, 3)
		if strings.Contains(out2, "test_fail.py . (cached)") {
			t.Fatalf("failing test must never be cached:\n%s", out2)
		}
	})

	t.Run("xdist_addopts_loadfile_and_load_zygote", func(t *testing.T) {
		if !hasXdist {
			t.Skip("pytest-xdist not installed in venv")
		}
		runCoreE2ESuite(t, ptcBin, venvDir, userCfg, `addopts = "-n 2 --dist loadfile"`, false)

		// Also verify --dist load on CLI through zygote.
		proj := copyPyprojFixture(t)
		setAddopts(t, proj, `addopts = "-n 2 --dist loadfile"`)
		cacheDir := t.TempDir()
		env := e2eEnv(venvDir, cacheDir, userCfg, nil)

		out1, code1 := runCmd(t, ptcBin, []string{"pytest", "--dist", "load"}, proj, env)
		if code1 != 0 {
			t.Fatalf("cold --dist load failed (%d):\n%s", code1, out1)
		}
		assertCachedCounts(t, out1, 0, 6)

		out2, code2 := runCmd(t, ptcBin, []string{"pytest", "--dist", "load"}, proj, env)
		if code2 != 0 {
			t.Fatalf("warm --dist load failed (%d):\n%s", code2, out2)
		}
		assertCachedCounts(t, out2, 4, 2)
	})

	t.Run("xdist_shared_process_isolate_false", func(t *testing.T) {
		if !hasXdist {
			t.Skip("pytest-xdist not installed in venv")
		}
		runCoreE2ESuite(t, ptcBin, venvDir, userCfg, `addopts = "-n 2 --dist loadfile"`, true)

		// Verify --dist load with isolate=false (multiple tests in one file split across workers).
		proj := copyPyprojFixture(t)
		setAddopts(t, proj, `addopts = "-n 2 --dist load"`)
		writeAgedFile(t, filepath.Join(proj, "ptc.json"), `{"isolate": false}`)
		// Add multiple tests to test_pure.py so xdist --dist load splits them across gw0/gw1.
		writeAgedFile(t, filepath.Join(proj, "tests", "test_pure.py"), `from mypkg.math_ops import add

def test_pure_1():
    assert add(1, 2) == 3

def test_pure_2():
    assert add(3, 4) == 7

def test_pure_3():
    assert add(5, 6) == 11

def test_pure_4():
    assert add(7, 8) == 15
`)
		cacheDir := t.TempDir()
		env := e2eEnv(venvDir, cacheDir, userCfg, nil)

		out1, code1 := runCmd(t, ptcBin, []string{"pytest"}, proj, env)
		if code1 != 0 {
			t.Fatalf("cold shared --dist load failed (%d):\n%s", code1, out1)
		}
		assertCachedCounts(t, out1, 0, 6)

		out2, code2 := runCmd(t, ptcBin, []string{"pytest"}, proj, env)
		if code2 != 0 {
			t.Fatalf("warm shared --dist load failed (%d):\n%s", code2, out2)
		}
		assertCachedCounts(t, out2, 4, 2)
		if !strings.Contains(out2, "[shared-process]") {
			t.Fatalf("expected [shared-process] marker in replay:\n%s", out2)
		}
	})

	t.Run("zygote_ignores_inherited_stdin_socket", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("zygote is POSIX-only")
		}
		proj := t.TempDir()
		writeAgedFile(t, filepath.Join(proj, "pyproject.toml"), "[tool.pytest.ini_options]\ntestpaths = [\"tests\"]\n")
		writeAgedFile(t, filepath.Join(proj, "tests", "test_a.py"), "def test_a():\n    assert True\n")
		writeAgedFile(t, filepath.Join(proj, "tests", "test_b.py"), "def test_b():\n    assert True\n")

		cacheDir := t.TempDir()
		env := e2eEnv(venvDir, cacheDir, userCfg, nil)
		fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
		if err != nil {
			t.Fatalf("socketpair: %v", err)
		}
		defer syscall.Close(fds[0])
		stdin := os.NewFile(uintptr(fds[1]), "stdin-socket")
		defer stdin.Close()

		out, code := runCmdStdin(t, ptcBin, []string{"pytest"}, proj, env, stdin)
		if code != 0 {
			t.Fatalf("socket stdin run failed (%d):\n%s", code, out)
		}
		if strings.Contains(out, "ptc: zygote fallback:") {
			t.Fatalf("inherited stdin socket must not fall back:\n%s", out)
		}
		assertCachedCounts(t, out, 0, 2)
		if anomaly := anomalyDetail(t, cacheDir, "zygote_fallback"); anomaly != "" {
			t.Fatalf("run log recorded zygote_fallback: %s", anomaly)
		}

		// Same tree, same stdin shape: both files were isolated, so both hit.
		out2, code2 := runCmdStdin(t, ptcBin, []string{"pytest"}, proj, env, stdin)
		if code2 != 0 {
			t.Fatalf("warm socket-stdin run failed (%d):\n%s", code2, out2)
		}
		assertCachedCounts(t, out2, 2, 0)
		if strings.Contains(out2, "[shared-process]") {
			t.Fatalf("socket stdin stored a shared-process result:\n%s", out2)
		}
	})

	t.Run("zygote_falls_back_on_conftest_socket", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("zygote is POSIX-only")
		}
		proj := t.TempDir()
		writeAgedFile(t, filepath.Join(proj, "pyproject.toml"), "[tool.pytest.ini_options]\ntestpaths = [\"tests\"]\n")
		// Opened at conftest import, which is after the plugin import snapshot.
		writeAgedFile(t, filepath.Join(proj, "tests", "conftest.py"), `import socket
_srv = socket.socket()
_srv.bind(("127.0.0.1", 0))
_srv.listen(1)
_cli = socket.socket()
_cli.connect(_srv.getsockname())
_conn, _ = _srv.accept()
`)
		writeAgedFile(t, filepath.Join(proj, "tests", "test_a.py"), "def test_a():\n    assert True\n")
		writeAgedFile(t, filepath.Join(proj, "tests", "test_b.py"), "def test_b():\n    assert True\n")

		cacheDir := t.TempDir()
		env := e2eEnv(venvDir, cacheDir, userCfg, nil)
		out, code := runCmd(t, ptcBin, []string{"pytest"}, proj, env)
		if code != 0 {
			t.Fatalf("conftest-socket run failed (%d):\n%s", code, out)
		}
		if !strings.Contains(out, "ptc: zygote fallback:") {
			t.Fatalf("expected a printed zygote fallback reason:\n%s", out)
		}
		if !strings.Contains(out, "AF_INET") {
			t.Fatalf("fallback reason must name the socket family:\n%s", out)
		}
		assertCachedCounts(t, out, 0, 2)
		detail := anomalyDetail(t, cacheDir, "zygote_fallback")
		if detail == "" {
			t.Fatal("run log missing zygote_fallback anomaly")
		}
		if !strings.Contains(detail, "fd ") || !strings.Contains(detail, "AF_INET") {
			t.Fatalf("anomaly detail = %q", detail)
		}

		out2, code2 := runCmd(t, ptcBin, []string{"pytest"}, proj, env)
		if code2 != 0 {
			t.Fatalf("warm conftest-socket run failed (%d):\n%s", code2, out2)
		}
		assertCachedCounts(t, out2, 2, 0)
		if !strings.Contains(out2, "[shared-process]") {
			t.Fatalf("fallback result must replay as shared-process:\n%s", out2)
		}
	})

	t.Run("zygote_process_isolation", func(t *testing.T) {
		proj := t.TempDir()
		writeAgedFile(t, filepath.Join(proj, "pyproject.toml"), "[tool.pytest.ini_options]\npythonpath = [\".\"]\ntestpaths = [\"tests\"]\n")
		writeAgedFile(t, filepath.Join(proj, "state_mod.py"), "SHARED = False\n")
		writeAgedFile(t, filepath.Join(proj, "tests", "test_01_setter.py"), "import state_mod\n\ndef test_sets_state():\n    state_mod.SHARED = True\n    assert state_mod.SHARED\n")
		writeAgedFile(t, filepath.Join(proj, "tests", "test_02_reader.py"), "import state_mod\n\ndef test_expects_state():\n    assert state_mod.SHARED is True\n")

		cacheDir := t.TempDir()
		env := e2eEnv(venvDir, cacheDir, userCfg, nil)

		// Through the zygote, test_02_reader.py runs in its own forked child, so B fails every time.
		out1, code1 := runCmd(t, ptcBin, []string{"pytest"}, proj, env)
		if code1 != 1 {
			t.Fatalf("expected zygote isolation failure (exit 1), got %d\n%s", code1, out1)
		}

		out2, code2 := runCmd(t, ptcBin, []string{"pytest"}, proj, env)
		if code2 != 1 {
			t.Fatalf("expected B to remain uncached and fail again (exit 1), got %d\n%s", code2, out2)
		}
		// Only test_01_setter.py was cached; test_02_reader.py reran and failed.
		assertCachedCounts(t, out2, 1, 1)
	})

	t.Run("zygote_failing_file_first_does_not_drop_later_files", func(t *testing.T) {
		proj := t.TempDir()
		writeAgedFile(t, filepath.Join(proj, "pyproject.toml"), "[tool.pytest.ini_options]\ntestpaths = [\"tests\"]\n")
		writeAgedFile(t, filepath.Join(proj, "tests", "test_00_fail.py"), "def test_fail():\n    assert 1 == 2\n")
		passingFiles := []string{
			"test_01_ok.py",
			"test_02_ok.py",
			"test_03_ok.py",
			"test_04_ok.py",
			"test_05_ok.py",
			"test_06_ok.py",
		}
		for i, name := range passingFiles {
			writeAgedFile(t, filepath.Join(proj, "tests", name), fmt.Sprintf("def test_pass_%d_a():\n    assert True\n\ndef test_pass_%d_b():\n    assert True\n", i, i))
		}

		cacheDir := t.TempDir()
		env := e2eEnv(venvDir, cacheDir, userCfg, nil)

		plainOut, plainCode := runCmd(t, venvPy, []string{"-m", "pytest"}, proj, env)
		ptcOut, ptcCode := runCmd(t, ptcBin, []string{"pytest", "-n", "2"}, proj, env)
		if ptcCode != plainCode || ptcCode != 1 {
			t.Fatalf("exit code mismatch: ptc=%d plain=%d\nptc:\n%s\nplain:\n%s", ptcCode, plainCode, ptcOut, plainOut)
		}
		for _, f := range append([]string{"test_00_fail.py"}, passingFiles...) {
			if !strings.Contains(ptcOut, f) {
				t.Fatalf("missing outcome for %s in ptc output:\n%s", f, ptcOut)
			}
		}
		if !strings.Contains(plainOut, "1 failed, 12 passed") {
			t.Fatalf("unexpected plain pytest summary:\n%s", plainOut)
		}
		if !strings.Contains(ptcOut, "1 failed, 12 passed") {
			t.Fatalf("expected ptc summary to match plain pytest (1 failed, 12 passed):\n%s", ptcOut)
		}
		assertCachedCounts(t, ptcOut, 0, 7)

		// Second run: all 6 passing files cached, only test_00_fail.py reruns.
		ptcOut2, ptcCode2 := runCmd(t, ptcBin, []string{"pytest", "-n", "2"}, proj, env)
		if ptcCode2 != 1 {
			t.Fatalf("second run exit=%d, want 1\n%s", ptcCode2, ptcOut2)
		}
		assertCachedCounts(t, ptcOut2, 6, 1)
		if !strings.Contains(ptcOut2, "1 failed, 12 passed") {
			t.Fatalf("expected second run summary to contain 1 failed, 12 passed:\n%s", ptcOut2)
		}
	})

	t.Run("child_os_exit_without_reports_is_never_silent", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			content string
		}{
			{
				name:    "at_import",
				content: "import os\nos._exit(3)\n\ndef test_unreachable():\n    assert True\n",
			},
			{
				name:    "in_test",
				content: "import os\n\ndef test_ok_first():\n    assert True\n\ndef test_hard_exit():\n    os._exit(3)\n",
			},
			{
				name:    "exit_zero_without_reports",
				content: "import os\n\ndef test_exit_zero():\n    os._exit(0)\n",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				proj := t.TempDir()
				writeAgedFile(t, filepath.Join(proj, "pyproject.toml"), "[tool.pytest.ini_options]\ntestpaths = [\"tests\"]\n")
				writeAgedFile(t, filepath.Join(proj, "tests", "test_01_crash.py"), tc.content)
				writeAgedFile(t, filepath.Join(proj, "tests", "test_02_ok.py"), "def test_ok():\n    assert True\n")

				cacheDir := t.TempDir()
				env := e2eEnv(venvDir, cacheDir, userCfg, nil)

				out1, code1 := runCmd(t, ptcBin, []string{"pytest"}, proj, env)
				if code1 == 0 {
					t.Fatalf("expected nonzero exit code when child exits without reports, got 0\n%s", out1)
				}
				if !strings.Contains(out1, "test_01_crash.py") {
					t.Fatalf("expected crashed file mentioned in output:\n%s", out1)
				}
				if !strings.Contains(out1, "1 error") {
					t.Fatalf("expected 1 error in summary:\n%s", out1)
				}

				// Second run: passing file is cached, crashed file was never stored and still errors.
				out2, code2 := runCmd(t, ptcBin, []string{"pytest"}, proj, env)
				if code2 == 0 {
					t.Fatalf("expected nonzero exit code on second run, got 0\n%s", out2)
				}
				assertCachedCounts(t, out2, 1, 1)
				if !strings.Contains(out2, "1 passed, 1 error") {
					t.Fatalf("expected 1 passed, 1 error in second run summary:\n%s", out2)
				}
			})
		}
	})

	t.Run("errors_reported_separately_from_failed", func(t *testing.T) {
		proj := t.TempDir()
		writeAgedFile(t, filepath.Join(proj, "pyproject.toml"), "[tool.pytest.ini_options]\ntestpaths = [\"tests\"]\n")
		writeAgedFile(t, filepath.Join(proj, "tests", "test_mixed.py"), `import pytest

@pytest.fixture
def broken_fixture():
    raise RuntimeError("boom in setup")

def test_one_failure():
    assert 1 == 2

def test_err_1(broken_fixture):
    pass

def test_err_2(broken_fixture):
    pass

def test_err_3(broken_fixture):
    pass

def test_err_4(broken_fixture):
    pass

def test_err_5(broken_fixture):
    pass
`)
		cacheDir := t.TempDir()
		env := e2eEnv(venvDir, cacheDir, userCfg, nil)

		plainOut, plainCode := runCmd(t, venvPy, []string{"-m", "pytest"}, proj, env)
		ptcOut, ptcCode := runCmd(t, ptcBin, []string{"pytest"}, proj, env)
		if ptcCode != plainCode || ptcCode != 1 {
			t.Fatalf("exit mismatch: ptc=%d plain=%d\nptc:\n%s\nplain:\n%s", ptcCode, plainCode, ptcOut, plainOut)
		}
		if !strings.Contains(plainOut, "1 failed, 5 errors") {
			t.Fatalf("unexpected plain pytest summary:\n%s", plainOut)
		}
		// Both pytest's own summary and ptc's summary line must say "1 failed, 5 errors".
		lines := strings.Split(strings.TrimSpace(ptcOut), "\n")
		lastLine := lines[len(lines)-1]
		if !strings.Contains(lastLine, "1 failed, 5 errors in ") {
			t.Fatalf("expected ptc summary line to say '1 failed, 5 errors', got %q\nfull:\n%s", lastLine, ptcOut)
		}
		if !strings.Contains(ptcOut, "1 failed, 5 errors") {
			t.Fatalf("expected '1 failed, 5 errors' in output:\n%s", ptcOut)
		}

		// Also verify collection error matches plain pytest exit code 2 and reports "1 error".
		colProj := t.TempDir()
		writeAgedFile(t, filepath.Join(colProj, "pyproject.toml"), "[tool.pytest.ini_options]\ntestpaths = [\"tests\"]\n")
		writeAgedFile(t, filepath.Join(colProj, "tests", "test_collect_err.py"), "raise RuntimeError('cannot collect')\n")

		plainColOut, plainColCode := runCmd(t, venvPy, []string{"-m", "pytest"}, colProj, env)
		ptcColOut, ptcColCode := runCmd(t, ptcBin, []string{"pytest"}, colProj, env)
		if ptcColCode != plainColCode || ptcColCode != 2 {
			t.Fatalf("collection error exit mismatch: ptc=%d plain=%d\nptc:\n%s\nplain:\n%s", ptcColCode, plainColCode, ptcColOut, plainColOut)
		}
		colLines := strings.Split(strings.TrimSpace(ptcColOut), "\n")
		if !strings.Contains(colLines[len(colLines)-1], "1 error in ") {
			t.Fatalf("expected collection error ptc summary '1 error in ...', got %q\nplain:\n%s\nptc:\n%s", colLines[len(colLines)-1], plainColOut, ptcColOut)
		}
	})

	t.Run("output_only_flags_do_not_bust_cache", func(t *testing.T) {
		proj := t.TempDir()
		writeAgedFile(t, filepath.Join(proj, "pyproject.toml"), "[tool.pytest.ini_options]\ntestpaths = [\"tests\"]\n")
		writeAgedFile(t, filepath.Join(proj, "tests", "test_a.py"), "def test_a():\n    assert 1 + 1 == 2\n")
		writeAgedFile(t, filepath.Join(proj, "tests", "test_b.py"), "def test_b():\n    assert 2 + 2 == 4\n")

		cacheDir := t.TempDir()
		env := e2eEnv(venvDir, cacheDir, userCfg, nil)

		out1, code1 := runCmd(t, ptcBin, []string{"pytest", "-q", "tests"}, proj, env)
		if code1 != 0 {
			t.Fatalf("cold -q run failed (%d):\n%s", code1, out1)
		}
		assertCachedCounts(t, out1, 0, 2)

		out2, code2 := runCmd(t, ptcBin, []string{"pytest", "tests"}, proj, env)
		if code2 != 0 {
			t.Fatalf("warm run without -q failed (%d):\n%s", code2, out2)
		}
		assertCachedCounts(t, out2, 2, 0)

		out3, code3 := runCmd(t, ptcBin, []string{"pytest", "-v", "-ra", "--tb=short", "--color=no", "--no-header", "-p", "no:cacheprovider", "tests"}, proj, env)
		if code3 != 0 {
			t.Fatalf("warm run with output flags failed (%d):\n%s", code3, out3)
		}
		assertCachedCounts(t, out3, 2, 0)
	})

	t.Run("short_test_summary_info_with_r_flags", func(t *testing.T) {
		proj := t.TempDir()
		writeAgedFile(t, filepath.Join(proj, "pyproject.toml"), "[tool.pytest.ini_options]\ntestpaths = [\"tests\"]\n")
		writeAgedFile(t, filepath.Join(proj, "tests", "conftest.py"), `import pytest

@pytest.fixture
def shared_skip_fixture():
    pytest.skip("shared fixture skip")
`)
		writeAgedFile(t, filepath.Join(proj, "tests", "test_fail.py"), "import pytest\n\ndef test_bad():\n    assert 1 == 2\n\ndef test_uncached_skip():\n    pytest.skip(\"uncached skip reason\")\n")
		writeAgedFile(t, filepath.Join(proj, "tests", "test_pass_a.py"), "def test_ok_a():\n    assert True\n")
		writeAgedFile(t, filepath.Join(proj, "tests", "test_pass_b.py"), "def test_ok_b():\n    assert True\n")
		writeAgedFile(t, filepath.Join(proj, "tests", "test_skips_xfail.py"), `import pytest

def test_runtime_skip():
    pytest.skip("runtime skip reason")

def test_same_reason_first():
    pytest.skip("duplicate skip reason")

def test_same_reason_second():
    pytest.skip("duplicate skip reason")

def test_fixture_skip_one(shared_skip_fixture):
    pass

def test_fixture_skip_two(shared_skip_fixture):
    pass

@pytest.mark.parametrize("v", [1, 2])
def test_param_skip(v):
    pytest.skip("param skip reason")

@pytest.mark.skipif(True, reason="skipif reason")
def test_mark_skipif():
    assert False

@pytest.mark.xfail(reason="expected xfail reason")
def test_xfail():
    assert False
`)

		cacheDir := t.TempDir()
		env := e2eEnv(venvDir, cacheDir, userCfg, nil)

		plainOut, plainCode := runCmd(t, venvPy, []string{"-m", "pytest", "-rA"}, proj, env)
		if plainCode != 1 {
			t.Fatalf("plain pytest exit=%d, want 1\n%s", plainCode, plainOut)
		}
		if !strings.Contains(plainOut, "short test summary info") {
			t.Fatalf("expected plain pytest to print short test summary info:\n%s", plainOut)
		}

		// Cold run: all 4 files run in zygote mode.
		out1, code1 := runCmd(t, ptcBin, []string{"pytest", "-rA"}, proj, env)
		if code1 != 1 {
			t.Fatalf("cold ptc -rA exit=%d, want 1\n%s", code1, out1)
		}
		assertCachedCounts(t, out1, 0, 4)

		// Warm mixed run (-rA): 3 passing/skipping files cached/replayed, 1 failing file rerun.
		out2, code2 := runCmd(t, ptcBin, []string{"pytest", "-rA"}, proj, env)
		if code2 != 1 {
			t.Fatalf("warm ptc -rA exit=%d, want 1\n%s", code2, out2)
		}
		assertCachedCounts(t, out2, 3, 1)

		// Warm mixed run (-ra): 3 cached, 1 rerun.
		out2ra, code2ra := runCmd(t, ptcBin, []string{"pytest", "-ra"}, proj, env)
		if code2ra != 1 {
			t.Fatalf("warm ptc -ra exit=%d, want 1\n%s", code2ra, out2ra)
		}
		assertCachedCounts(t, out2ra, 3, 1)

		// Mixed run SKIPPED lines must match plain pytest -rA exactly (including distinct line numbers and fixture folding).
		plainMixedSkipped := extractSummarySkippedLines(plainOut)
		if len(plainMixedSkipped) == 0 {
			t.Fatalf("expected SKIPPED lines in plain pytest -rA:\n%s", plainOut)
		}
		for _, out := range []string{out1, out2, out2ra} {
			if strings.Contains(out, "INTERNALERROR") || strings.Contains(out, "Traceback") {
				t.Fatalf("unexpected internal error / traceback in output:\n%s", out)
			}
			if !strings.Contains(out, "short test summary info") {
				t.Fatalf("expected 'short test summary info' section in output:\n%s", out)
			}
			if !strings.Contains(out, "FAILED tests/test_fail.py::test_bad") {
				t.Fatalf("expected FAILED id in short test summary:\n%s", out)
			}
			gotMixedSkipped := extractSummarySkippedLines(out)
			if strings.Join(gotMixedSkipped, "\n") != strings.Join(plainMixedSkipped, "\n") {
				t.Fatalf("mixed run SKIPPED lines mismatch vs plain pytest:\ngot:\n%s\nwant:\n%s\nfull out:\n%s",
					strings.Join(gotMixedSkipped, "\n"), strings.Join(plainMixedSkipped, "\n"), out)
			}
			if !strings.Contains(out, "XFAIL tests/test_skips_xfail.py::test_xfail - expected xfail reason") {
				t.Fatalf("expected XFAIL line in short test summary:\n%s", out)
			}
		}
		for _, out := range []string{out1, out2} {
			if !strings.Contains(out, "PASSED tests/test_pass_a.py::test_ok_a") {
				t.Fatalf("expected PASSED test_ok_a id in short test summary:\n%s", out)
			}
			if !strings.Contains(out, "PASSED tests/test_pass_b.py::test_ok_b") {
				t.Fatalf("expected PASSED test_ok_b id in short test summary:\n%s", out)
			}
		}
		if strings.Contains(out2ra, "PASSED tests/test_pass_a.py::test_ok_a") {
			t.Fatalf("did not expect PASSED lines with -ra:\n%s", out2ra)
		}

		// Full cache hit on passing/skipping/xfail files with -rA, -ra, and -rs compared against plain pytest.
		subsetArgs := []string{"tests/test_pass_a.py", "tests/test_pass_b.py", "tests/test_skips_xfail.py"}
		plainFullRA, plainFullRACode := runCmd(t, venvPy, append([]string{"-m", "pytest", "-rA"}, subsetArgs...), proj, env)
		if plainFullRACode != 0 {
			t.Fatalf("plain full subset -rA exit=%d, want 0\n%s", plainFullRACode, plainFullRA)
		}
		plainFullRS, plainFullRSCode := runCmd(t, venvPy, append([]string{"-m", "pytest", "-rs"}, subsetArgs...), proj, env)
		if plainFullRSCode != 0 {
			t.Fatalf("plain full subset -rs exit=%d, want 0\n%s", plainFullRSCode, plainFullRS)
		}
		wantFullSkippedRA := extractSummarySkippedLines(plainFullRA)
		wantFullSkippedRS := extractSummarySkippedLines(plainFullRS)
		if len(wantFullSkippedRA) != 7 {
			t.Fatalf("expected 7 SKIPPED lines (6 distinct lines + 1 folded [2] parametrized skip), got %d:\n%s",
				len(wantFullSkippedRA), strings.Join(wantFullSkippedRA, "\n"))
		}
		if !strings.Contains(strings.Join(wantFullSkippedRA, "\n"), "SKIPPED [2] ") {
			t.Fatalf("expected a folded SKIPPED [2] line in plain pytest output:\n%s", strings.Join(wantFullSkippedRA, "\n"))
		}

		out3, code3 := runCmd(t, ptcBin, append([]string{"pytest", "-rA"}, subsetArgs...), proj, env)
		if code3 != 0 {
			t.Fatalf("full-hit ptc -rA exit=%d, want 0\n%s", code3, out3)
		}
		assertCachedCounts(t, out3, 3, 0)

		out3ra, code3ra := runCmd(t, ptcBin, append([]string{"pytest", "-ra"}, subsetArgs...), proj, env)
		if code3ra != 0 {
			t.Fatalf("full-hit ptc -ra exit=%d, want 0\n%s", code3ra, out3ra)
		}
		assertCachedCounts(t, out3ra, 3, 0)

		out3rs, code3rs := runCmd(t, ptcBin, append([]string{"pytest", "-rs"}, subsetArgs...), proj, env)
		if code3rs != 0 {
			t.Fatalf("full-hit ptc -rs exit=%d, want 0\n%s", code3rs, out3rs)
		}
		assertCachedCounts(t, out3rs, 3, 0)

		for _, tc := range []struct {
			name string
			out  string
			want []string
		}{
			{name: "-rA", out: out3, want: wantFullSkippedRA},
			{name: "-ra", out: out3ra, want: wantFullSkippedRA},
			{name: "-rs", out: out3rs, want: wantFullSkippedRS},
		} {
			if strings.Contains(tc.out, "INTERNALERROR") || strings.Contains(tc.out, "Traceback") {
				t.Fatalf("unexpected internal error / traceback in full-hit %s output:\n%s", tc.name, tc.out)
			}
			if !strings.Contains(tc.out, "short test summary info") {
				t.Fatalf("expected 'short test summary info' section on full-hit %s:\n%s", tc.name, tc.out)
			}
			got := extractSummarySkippedLines(tc.out)
			if strings.Join(got, "\n") != strings.Join(tc.want, "\n") {
				t.Fatalf("full-hit %s SKIPPED lines mismatch vs plain pytest:\ngot:\n%s\nwant:\n%s\nfull out:\n%s",
					tc.name, strings.Join(got, "\n"), strings.Join(tc.want, "\n"), tc.out)
			}
		}
		for _, out := range []string{out3, out3ra} {
			if !strings.Contains(out, "XFAIL tests/test_skips_xfail.py::test_xfail - expected xfail reason") {
				t.Fatalf("expected XFAIL test_xfail in full-hit short test summary:\n%s", out)
			}
		}
		if strings.Contains(out3rs, "XFAIL ") || strings.Contains(out3rs, "PASSED ") {
			t.Fatalf("did not expect XFAIL or PASSED lines in full-hit -rs:\n%s", out3rs)
		}
		if !strings.Contains(out3, "PASSED tests/test_pass_a.py::test_ok_a") || !strings.Contains(out3, "PASSED tests/test_pass_b.py::test_ok_b") {
			t.Fatalf("expected PASSED ids in full-hit -rA short test summary:\n%s", out3)
		}
		if strings.Contains(out3ra, "PASSED tests/test_pass_a.py::test_ok_a") {
			t.Fatalf("did not expect PASSED lines in full-hit -ra:\n%s", out3ra)
		}
	})

	t.Run("terminal_summary_failure_preserves_exit_code_and_summary", func(t *testing.T) {
		proj := t.TempDir()
		writeAgedFile(t, filepath.Join(proj, "pyproject.toml"), "[tool.pytest.ini_options]\ntestpaths = [\"tests\"]\n")
		writeAgedFile(t, filepath.Join(proj, "tests", "conftest.py"), `def pytest_terminal_summary(terminalreporter, exitstatus, config):
    raise RuntimeError("boom in terminal summary")
`)
		writeAgedFile(t, filepath.Join(proj, "tests", "test_ok.py"), "def test_ok():\n    assert True\n")
		writeAgedFile(t, filepath.Join(proj, "tests", "test_other.py"), "def test_other():\n    assert True\n")

		cacheDir := t.TempDir()
		env := e2eEnv(venvDir, cacheDir, userCfg, nil)

		// Cold run: all tests pass despite terminal summary raising; exit code must stay 0 and summary line must print.
		out1, code1 := runCmd(t, ptcBin, []string{"pytest", "-rA"}, proj, env)
		if code1 != 0 {
			t.Fatalf("cold run exit=%d, want 0\n%s", code1, out1)
		}
		if strings.Contains(out1, "Traceback") {
			t.Fatalf("did not expect unhandled Traceback:\n%s", out1)
		}
		assertCachedCounts(t, out1, 0, 2)
		if !strings.Contains(out1, "2 passed in ") {
			t.Fatalf("expected '2 passed in ...' summary line:\n%s", out1)
		}

		// Edit one file for a mixed run with a failure -> exit code must be 1 and summary line must print.
		writeAgedFile(t, filepath.Join(proj, "tests", "test_other.py"), "def test_other():\n    assert 1 == 2\n")
		out2, code2 := runCmd(t, ptcBin, []string{"pytest", "-rA"}, proj, env)
		if code2 != 1 {
			t.Fatalf("mixed fail run exit=%d, want 1\n%s", code2, out2)
		}
		if strings.Contains(out2, "Traceback") {
			t.Fatalf("did not expect unhandled Traceback in mixed fail run:\n%s", out2)
		}
		assertCachedCounts(t, out2, 1, 1)
		if !strings.Contains(out2, "1 failed, 1 passed in ") {
			t.Fatalf("expected '1 failed, 1 passed in ...' summary line:\n%s", out2)
		}
	})

	t.Run("env_enumeration_across_shells", func(t *testing.T) {
		proj := t.TempDir()
		writeAgedFile(t, filepath.Join(proj, "pyproject.toml"), "[tool.pytest.ini_options]\ntestpaths = [\"tests\"]\n")
		writeAgedFile(t, filepath.Join(proj, "tests", "conftest.py"), `import os

SETTINGS_LOWER = {k.lower(): v for k, v in os.environ.items()}
EXPLICIT_CFG = os.environ.get("MY_EXPLICIT_KEY", "")
`)
		writeAgedFile(t, filepath.Join(proj, "tests", "test_settings.py"), `import os
import conftest

def test_enumerated_and_explicit():
    assert "path" in conftest.SETTINGS_LOWER
    assert conftest.EXPLICIT_CFG == os.getenv("MY_EXPLICIT_KEY", "")
`)
		writeAgedFile(t, filepath.Join(proj, "tests", "test_copy_dict.py"), `import os

def test_copy_dict_values():
    c = os.environ.copy()
    d = dict(os.environ)
    vals = list(os.environ.values())
    assert len(c) == len(d) == len(vals)
    assert "MY_EXPLICIT_KEY" in os.environ
`)

		cacheDir := t.TempDir()

		// 1. Cold run with SOME_SESSION_ID=1 and MY_EXPLICIT_KEY=alpha.
		env1 := e2eEnv(venvDir, cacheDir, userCfg, map[string]string{
			"SOME_SESSION_ID": "1",
			"MY_EXPLICIT_KEY": "alpha",
		})
		out1, code1 := runCmd(t, ptcBin, []string{"pytest"}, proj, env1)
		if code1 != 0 {
			t.Fatalf("cold run failed (%d):\n%s", code1, out1)
		}
		assertCachedCounts(t, out1, 0, 2)

		// 2. Different value of unrelated SOME_SESSION_ID=2 -> must hit all cached files.
		env2 := e2eEnv(venvDir, cacheDir, userCfg, map[string]string{
			"SOME_SESSION_ID": "2",
			"MY_EXPLICIT_KEY": "alpha",
		})
		out2, code2 := runCmd(t, ptcBin, []string{"pytest"}, proj, env2)
		if code2 != 0 {
			t.Fatalf("unrelated env value change run failed (%d):\n%s", code2, out2)
		}
		assertCachedCounts(t, out2, 2, 0)

		// 3. Adding PTC_* env var must not bust the names set -> still all hits.
		envPTC := e2eEnv(venvDir, cacheDir, userCfg, map[string]string{
			"SOME_SESSION_ID": "3",
			"MY_EXPLICIT_KEY": "alpha",
			"PTC_VERBOSE":     "0",
		})
		outPTC, codePTC := runCmd(t, ptcBin, []string{"pytest"}, proj, envPTC)
		if codePTC != 0 {
			t.Fatalf("PTC_* env run failed (%d):\n%s", codePTC, outPTC)
		}
		assertCachedCounts(t, outPTC, 2, 0)

		// 4. Change the explicitly read key MY_EXPLICIT_KEY -> must rerun.
		env3 := e2eEnv(venvDir, cacheDir, userCfg, map[string]string{
			"SOME_SESSION_ID": "3",
			"MY_EXPLICIT_KEY": "beta",
		})
		out3, code3 := runCmd(t, ptcBin, []string{"pytest"}, proj, env3)
		if code3 != 0 {
			t.Fatalf("explicit key change run failed (%d):\n%s", code3, out3)
		}
		assertCachedCounts(t, out3, 0, 2)

		// 5. Add a brand-new variable name -> ptc:env-names changes, must rerun.
		env4 := e2eEnv(venvDir, cacheDir, userCfg, map[string]string{
			"SOME_SESSION_ID":   "3",
			"MY_EXPLICIT_KEY":   "beta",
			"BRAND_NEW_ENV_VAR": "present",
		})
		out4, code4 := runCmd(t, ptcBin, []string{"pytest"}, proj, env4)
		if code4 != 0 {
			t.Fatalf("new env var name run failed (%d):\n%s", code4, out4)
		}
		assertCachedCounts(t, out4, 0, 2)

		// 6. Subsequent run with different SOME_SESSION_ID=4 -> hits again under new names set.
		env5 := e2eEnv(venvDir, cacheDir, userCfg, map[string]string{
			"SOME_SESSION_ID":   "4",
			"MY_EXPLICIT_KEY":   "beta",
			"BRAND_NEW_ENV_VAR": "present",
		})
		out5, code5 := runCmd(t, ptcBin, []string{"pytest"}, proj, env5)
		if code5 != 0 {
			t.Fatalf("warm run after new env var failed (%d):\n%s", code5, out5)
		}
		assertCachedCounts(t, out5, 2, 0)
	})

	t.Run("incremental_discovery", func(t *testing.T) {
		runIncrementalDiscoveryE2E(t, ptcBin, venvDir, userCfg)
	})

	t.Run("parallel_discovery_verify", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("parallel discovery is POSIX-only")
		}
		runParallelDiscoveryE2E(t, ptcBin, venvDir, userCfg, hasXdist)
	})

	t.Run("lookup_index_concurrent_and_gc", func(t *testing.T) {
		runLookupIndexE2E(t, ptcBin, venvDir, userCfg)
	})

	t.Run("output_parity", func(t *testing.T) {
		venvPy := filepath.Join(venvDir, "bin", "python")
		runOutputParityE2E(t, ptcBin, venvPy, venvDir, userCfg)
	})

	t.Run("network_name_resolution_and_socket_events", func(t *testing.T) {
		proj := t.TempDir()
		writeAgedFile(t, filepath.Join(proj, "pyproject.toml"), "[tool.pytest.ini_options]\ntestpaths = [\"tests\"]\n")
		writeAgedFile(t, filepath.Join(proj, "tests", "test_getaddrinfo_skip.py"), `import socket
import pytest

def test_failed_dns_then_skip():
    try:
        socket.getaddrinfo("nonexistent.invalid", 6379)
    except OSError:
        pytest.skip("no server reachable")
`)
		writeAgedFile(t, filepath.Join(proj, "tests", "test_asyncio_getaddrinfo_skip.py"), `import asyncio
import pytest

def test_asyncio_failed_dns_then_skip():
    async def probe():
        loop = asyncio.get_running_loop()
        return await loop.getaddrinfo("nonexistent.invalid", 6379)

    try:
        asyncio.run(probe())
    except OSError:
        pytest.skip("no async server reachable")
`)
		writeAgedFile(t, filepath.Join(proj, "tests", "test_localhost_resolve.py"), `import asyncio
import socket

def test_sync_localhost_resolve():
    res = socket.getaddrinfo("localhost", 6379)
    assert len(res) > 0
    assert socket.getaddrinfo("127.0.0.1", 6379)
    assert socket.getaddrinfo("::1", 6379)

def test_async_localhost_resolve():
    async def probe():
        loop = asyncio.get_running_loop()
        return await loop.getaddrinfo("localhost", 6379)

    res = asyncio.run(probe())
    assert len(res) > 0
`)
		writeAgedFile(t, filepath.Join(proj, "tests", "test_unix_socket.py"), `import os
import socket
import tempfile

def test_af_unix_bind_and_sendto():
    if not hasattr(socket, "AF_UNIX"):
        return
    with tempfile.TemporaryDirectory() as td:
        srv_path = os.path.join(td, "srv.sock")
        srv = socket.socket(socket.AF_UNIX, socket.SOCK_DGRAM)
        srv.bind(srv_path)
        cli = socket.socket(socket.AF_UNIX, socket.SOCK_DGRAM)
        cli.sendto(b"ping", srv_path)
        data = srv.recv(16)
        cli.close()
        srv.close()
        assert data == b"ping"
`)
		writeAgedFile(t, filepath.Join(proj, "tests", "test_udp_bind.py"), `import socket

def test_inet_bind_uncacheable():
    srv = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    srv.bind(("127.0.0.1", 0))
    port = srv.getsockname()[1]
    srv.close()
    assert port > 0
`)

		cacheDir := t.TempDir()
		env := e2eEnv(venvDir, cacheDir, userCfg, nil)

		// Cold run: all 5 files run.
		out1, code1 := runCmd(t, ptcBin, []string{"pytest"}, proj, env)
		if code1 != 0 {
			t.Fatalf("cold network audit run failed (%d):\n%s", code1, out1)
		}
		assertCachedCounts(t, out1, 0, 5)

		// Second run: a name that fails with EAI_NONAME is a negative input, so
		// those files are cached. The INET bind stays uncacheable.
		out2, code2 := runCmd(t, ptcBin, []string{"pytest"}, proj, env)
		if code2 != 0 {
			t.Fatalf("second network audit run failed (%d):\n%s", code2, out2)
		}
		assertCachedCounts(t, out2, 4, 1)
		assertCachedFileStatus(t, out2, "test_localhost_resolve.py", true)
		assertCachedFileStatus(t, out2, "test_unix_socket.py", true)
		assertCachedFileStatus(t, out2, "test_getaddrinfo_skip.py", true)
		assertCachedFileStatus(t, out2, "test_asyncio_getaddrinfo_skip.py", true)
		assertCachedFileStatus(t, out2, "test_udp_bind.py", false)

		// Third run: the unresolved-host files stay cached. The bind still runs.
		out3, code3 := runCmd(t, ptcBin, []string{"pytest"}, proj, env)
		if code3 != 0 {
			t.Fatalf("third network audit run failed (%d):\n%s", code3, out3)
		}
		assertCachedCounts(t, out3, 4, 1)
		assertCachedFileStatus(t, out3, "test_localhost_resolve.py", true)
		assertCachedFileStatus(t, out3, "test_unix_socket.py", true)
		assertCachedFileStatus(t, out3, "test_getaddrinfo_skip.py", true)
		assertCachedFileStatus(t, out3, "test_asyncio_getaddrinfo_skip.py", true)
		assertCachedFileStatus(t, out3, "test_udp_bind.py", false)
	})

	t.Run("per_function_deps", func(t *testing.T) {
		if strings.TrimSpace(os.Getenv("PTC_E2E_VENV")) != "" {
			maj, min, ok := pythonVersion(venvPy)
			if !ok {
				t.Fatalf("failed to detect python version for %s", venvPy)
			}
			hasConftestFuncDep := maj > 3 || (maj == 3 && min >= 12)
			runPerFunctionDepE2E(t, ptcBin, venvDir, userCfg, hasConftestFuncDep)
			return
		}
		venv312 := findMatrixVenvForVersions([]string{"3.13", "3.12", "3.14", "3.15"})
		if venv312 == "" {
			py312 := findPythonAtLeast(t, 3, 12)
			if py312 == "" {
				t.Skip("skipping per-function dep e2e: no Python >= 3.12 on PATH (tried python3.14, python3.13, python3.12, python3)")
			}
			venv312 = makeE2EVenv(t, py312)
		}
		runPerFunctionDepE2E(t, ptcBin, venv312, userCfg, true)

		if venv311 := findMatrixVenvForVersions([]string{"3.11"}); venv311 != "" {
			runPerFunctionDepE2E(t, ptcBin, venv311, userCfg, false)
		} else if py311 := findPythonExact(3, 11); py311 != "" {
			venv311 := makeE2EVenv(t, py311)
			runPerFunctionDepE2E(t, ptcBin, venv311, userCfg, false)
		} else {
			t.Log("python3.11 not on PATH; skipping 3.11 probe e2e check")
		}
	})

	t.Run("phase2_revalidate_quarantine_explain_verify_log", func(t *testing.T) {
		runPhase2E2E(t, ptcBin, venvDir, userCfg)
	})

	t.Run("closed_loopback_port", func(t *testing.T) {
		runClosedLoopbackE2E(t, ptcBin, venvDir, userCfg)
	})

	t.Run("closed_unspecified_port", func(t *testing.T) {
		runClosedUnspecifiedE2E(t, ptcBin, venvPy, venvDir, userCfg)
	})

	t.Run("changed_selects_importers", func(t *testing.T) {
		runChangedE2E(t, ptcBin, venvDir, userCfg)
	})

	t.Run("offthread_name_resolution_uncacheable", func(t *testing.T) {
		runOffthreadResolveE2E(t, ptcBin, venvDir, userCfg, false)
		runOffthreadResolveE2E(t, ptcBin, venvDir, userCfg, true)
	})

	t.Run("oneshot_server_matches_pytest", func(t *testing.T) {
		runOneshotServerE2E(t, ptcBin, venvPy, venvDir, userCfg)
	})
}

// runPhase2E2E covers revalidation sampling, quarantine, explain, verify and the run log.
func runPhase2E2E(t *testing.T, ptcBin, venvDir, userCfg string) {
	t.Helper()
	proj := copyPyprojFixture(t)
	writeAgedFile(t, filepath.Join(proj, "ptc.json"), `{"revalidateRate":1}`)
	// Hidden input: a counter file outside the repo. The dependency model cannot see it.
	hidden := filepath.Join(t.TempDir(), "hidden-counter.txt")
	writeAgedFile(t, filepath.Join(proj, "tests", "test_hidden.py"), fmt.Sprintf(`from pathlib import Path

def test_hidden_counter():
    p = Path(%q)
    seen = p.exists()
    p.write_text("seen")
    assert not seen
`, hidden))

	cacheDir := t.TempDir()
	env := e2eEnv(venvDir, cacheDir, userCfg, nil)

	out1, code1 := runCmd(t, ptcBin, []string{"pytest", "tests/test_pure.py", "tests/test_hidden.py"}, proj, env)
	if code1 != 0 {
		t.Fatalf("cold phase2 run failed (%d):\n%s", code1, out1)
	}
	assertCachedCounts(t, out1, 0, 2)

	// (a) rate 1 re-runs every cacheable file and marks them.
	out2, code2 := runCmd(t, ptcBin, []string{"pytest", "tests/test_pure.py", "tests/test_hidden.py"}, proj, env)
	if code2 != 1 {
		t.Fatalf("revalidation run exit=%d, want 1 (hidden counter flips):\n%s", code2, out2)
	}
	if !strings.Contains(out2, "test_pure.py") || !strings.Contains(out2, "(revalidated)") {
		t.Fatalf("expected test_pure.py marked (revalidated):\n%s", out2)
	}
	if !strings.Contains(out2, "test_hidden.py") || !regexp.MustCompile(`(?m)^.*test_hidden\.py.*\(revalidated\)`).MatchString(out2) {
		t.Fatalf("expected test_hidden.py marked (revalidated):\n%s", out2)
	}

	// (b) the hidden failure is quarantined and the next run does not replay it.
	qOut, qCode := runCmd(t, ptcBin, []string{"quarantine"}, proj, env)
	if qCode != 0 || !strings.Contains(qOut, "test_hidden.py") {
		t.Fatalf("quarantine list exit=%d:\n%s", qCode, qOut)
	}
	_ = os.Remove(hidden)
	out3, code3 := runCmd(t, ptcBin, []string{"pytest", "--no-revalidate", "tests/test_hidden.py"}, proj, env)
	if code3 != 0 {
		t.Fatalf("quarantined file should pass when re-run, exit=%d:\n%s", code3, out3)
	}
	assertCachedCounts(t, out3, 0, 1)
	if strings.Contains(out3, "(cached)") {
		t.Fatalf("quarantined file must not be served from the cache:\n%s", out3)
	}
	cleared, clearCode := runCmd(t, ptcBin, []string{"quarantine", "--clear", "tests/test_hidden.py"}, proj, env)
	if clearCode != 0 || !strings.Contains(cleared, "cleared quarantine") {
		t.Fatalf("clear exit=%d:\n%s", clearCode, cleared)
	}

	// (c) explain prints cached for a hit and names the changed dependency after a data edit.
	// Own project and cache: the hidden-change scenario left test_hidden.py failing.
	proj = copyPyprojFixture(t)
	cacheDir = t.TempDir()
	env = e2eEnv(venvDir, cacheDir, userCfg, nil)
	coldReads, coldCode := runCmd(t, ptcBin, []string{"pytest", "--no-revalidate", "tests/test_reads.py"}, proj, env)
	if coldCode != 0 {
		t.Fatalf("cold reads run failed (%d):\n%s", coldCode, coldReads)
	}
	warm, warmCode := runCmd(t, ptcBin, []string{"pytest", "--no-revalidate", "tests/test_reads.py"}, proj, env)
	if warmCode != 0 {
		t.Fatalf("warm reads run failed (%d):\n%s", warmCode, warm)
	}
	// Discovery was cached for the whole suite, not for this path. explain must collect.
	suite, suiteCode := runCmd(t, ptcBin, []string{"pytest", "--no-revalidate"}, proj, env)
	if suiteCode != 0 {
		t.Fatalf("suite run before explain failed (%d):\n%s", suiteCode, suite)
	}
	explainedPath, pathCode := runCmd(t, ptcBin, []string{"explain", "tests/test_pure.py"}, proj, env)
	if pathCode != 0 || !strings.Contains(explainedPath, "tests/test_pure.py: cached") {
		t.Fatalf("explain of a path never passed to pytest exit=%d:\n%s", pathCode, explainedPath)
	}

	explained, exCode := runCmd(t, ptcBin, []string{"explain", "tests/test_reads.py"}, proj, env)
	if exCode != 0 || !strings.Contains(explained, "cached") {
		t.Fatalf("explain hit exit=%d:\n%s", exCode, explained)
	}
	writeAgedFile(t, filepath.Join(proj, "data", "input.txt"), "hello-phase2\n")
	explained2, exCode2 := runCmd(t, ptcBin, []string{"explain", "tests/test_reads.py"}, proj, env)
	if exCode2 != 0 || !strings.Contains(explained2, "input.txt") || !strings.Contains(explained2, "not cached") {
		t.Fatalf("explain after data edit exit=%d:\n%s", exCode2, explained2)
	}

	// (d) verify exits nonzero on the hidden-change scenario and 0 when everything matches.
	proj = copyPyprojFixture(t)
	cacheDir = t.TempDir()
	env = e2eEnv(venvDir, cacheDir, userCfg, nil)
	hidden = filepath.Join(t.TempDir(), "hidden-counter.txt")
	writeAgedFile(t, filepath.Join(proj, "tests", "test_hidden.py"), fmt.Sprintf(`from pathlib import Path

def test_hidden_counter():
    p = Path(%q)
    seen = p.exists()
    p.write_text("seen")
    assert not seen
`, hidden))
	if err := os.Remove(hidden); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	seed, seedCode := runCmd(t, ptcBin, []string{"pytest", "--no-revalidate", "tests/test_hidden.py"}, proj, env)
	if seedCode != 0 {
		t.Fatalf("reseed hidden file failed (%d):\n%s", seedCode, seed)
	}
	if _, err := os.Stat(hidden); err != nil {
		t.Fatalf("hidden counter was not created: %v", err)
	}
	vOut, vCode := runCmd(t, ptcBin, []string{"verify", "tests/test_hidden.py"}, proj, env)
	if vCode == 0 || !strings.Contains(vOut, "stale") {
		t.Fatalf("verify hidden mismatch exit=%d:\n%s", vCode, vOut)
	}
	okOut, okCode := runCmd(t, ptcBin, []string{"verify", "tests/test_pure.py"}, proj, env)
	if okCode != 0 {
		t.Fatalf("verify matching file exit=%d:\n%s", okCode, okOut)
	}

	// (e) the log's last line is a valid record of the last run.
	logOut, logCode := runCmd(t, ptcBin, []string{"log", "-n", "1", "--json"}, proj, env)
	if logCode != 0 {
		t.Fatalf("ptc log exit=%d:\n%s", logCode, logOut)
	}
	line := strings.TrimSpace(logOut)
	if !strings.Contains(line, `"command":"verify"`) || !strings.Contains(line, `"ptc_exit"`) {
		t.Fatalf("expected a verify record, got:\n%s", logOut)
	}
}

// runPerFunctionDepE2E checks skeleton/body invalidation across all Python versions.
// hasConftestFuncDep is true on 3.12+ (where conftest.py uses sys.monitoring too).
func runPerFunctionDepE2E(t *testing.T, ptcBin, venvDir, userCfg string, hasConftestFuncDep bool) {
	t.Helper()
	proj := t.TempDir()
	writeAgedFile(t, filepath.Join(proj, "pyproject.toml"), "[tool.pytest.ini_options]\npythonpath = [\".\"]\ntestpaths = [\"tests\"]\n")
	writeAgedFile(t, filepath.Join(proj, "pkg", "__init__.py"), "")
	mod := "def a():\n    \"\"\"a doc\"\"\"\n    return 1\n\ndef b(n=1):\n    return n\n"
	writeAgedFile(t, filepath.Join(proj, "pkg", "mod.py"), mod)
	writeAgedFile(t, filepath.Join(proj, "tests", "test_a.py"), "from pkg.mod import a\n\ndef test_a():\n    assert a() == 1\n")
	writeAgedFile(t, filepath.Join(proj, "tests", "test_b.py"), "from pkg.mod import b\n\ndef test_b():\n    assert b() == 1\n")

	cacheDir := t.TempDir()
	env := e2eEnv(venvDir, cacheDir, userCfg, nil)

	out1, code1 := runCmd(t, ptcBin, []string{"pytest"}, proj, env)
	if code1 != 0 {
		t.Fatalf("cold per-function run failed (%d):\n%s", code1, out1)
	}
	assertCachedCounts(t, out1, 0, 2)

	out2, code2 := runCmd(t, ptcBin, []string{"pytest"}, proj, env)
	if code2 != 0 {
		t.Fatalf("warm per-function run failed (%d):\n%s", code2, out2)
	}
	assertCachedCounts(t, out2, 2, 0)

	// Body edit of a(). Only test_a reruns (3.12+ sys.monitoring and <3.12 probes).
	writeAgedFile(t, filepath.Join(proj, "pkg", "mod.py"), "def a():\n    \"\"\"a doc\"\"\"\n    return 1 + 0\n\ndef b(n=1):\n    return n\n")
	outBody, codeBody := runCmd(t, ptcBin, []string{"pytest"}, proj, env)
	if codeBody != 0 {
		t.Fatalf("body edit run failed (%d):\n%s", codeBody, outBody)
	}
	assertCachedCounts(t, outBody, 1, 1)
	assertCachedFileStatus(t, outBody, "test_a.py", false)
	assertCachedFileStatus(t, outBody, "test_b.py", true)

	// Comment and docstring edits change nothing.
	writeAgedFile(t, filepath.Join(proj, "pkg", "mod.py"), "# comment\n\ndef a():\n    \"\"\"edited doc\"\"\"\n    return 1 + 0\n\ndef b(n=1):\n    return n\n")
	outDoc, codeDoc := runCmd(t, ptcBin, []string{"pytest"}, proj, env)
	if codeDoc != 0 {
		t.Fatalf("docstring edit run failed (%d):\n%s", codeDoc, outDoc)
	}
	assertCachedCounts(t, outDoc, 2, 0)

	// Annotation is skeleton and does not change b()'s result: both rerun, both pass.
	writeAgedFile(t, filepath.Join(proj, "pkg", "mod.py"), "# comment\n\ndef a():\n    \"\"\"edited doc\"\"\"\n    return 1 + 0\n\ndef b(n: int = 1):\n    return n\n")
	outSkel, codeSkel := runCmd(t, ptcBin, []string{"pytest"}, proj, env)
	if codeSkel != 0 {
		t.Fatalf("skeleton edit run failed (%d):\n%s", codeSkel, outSkel)
	}
	assertCachedCounts(t, outSkel, 0, 2)
	assertCachedFileStatus(t, outSkel, "test_a.py", false)
	assertCachedFileStatus(t, outSkel, "test_b.py", false)

	// Comment lines prepended to the package module shift every line number.
	// Body identity is co_qualname, so nothing reruns.
	writeAgedFile(t, filepath.Join(proj, "pkg", "mod.py"), "# shifted\n# lines\n\ndef a():\n    \"\"\"edited doc\"\"\"\n    return 1 + 0\n\ndef b(n: int = 1):\n    return n\n")
	outShift, codeShift := runCmd(t, ptcBin, []string{"pytest"}, proj, env)
	if codeShift != 0 {
		t.Fatalf("comment-shift run failed (%d):\n%s", codeShift, outShift)
	}
	assertCachedCounts(t, outShift, 2, 0)

	// A class with a method plus module-level code. Test A calls a(); test B
	// calls the method. Editing the method body reruns only B. The class body
	// and module-level code are skeleton, not executed functions.
	writeAgedFile(t, filepath.Join(proj, "pkg", "mod.py"), "VALUE = 1\n\nclass Box:\n    def method(self):\n        return 1\n\ndef a():\n    return VALUE\n")
	writeAgedFile(t, filepath.Join(proj, "tests", "test_a.py"), "from pkg.mod import a\n\ndef test_a():\n    assert a() == 1\n")
	writeAgedFile(t, filepath.Join(proj, "tests", "test_b.py"), "from pkg.mod import Box\n\ndef test_b():\n    assert Box().method() == 1\n")
	outCls, codeCls := runCmd(t, ptcBin, []string{"pytest"}, proj, env)
	if codeCls != 0 {
		t.Fatalf("class fixture cold run failed (%d):\n%s", codeCls, outCls)
	}
	outCls2, codeCls2 := runCmd(t, ptcBin, []string{"pytest"}, proj, env)
	if codeCls2 != 0 {
		t.Fatalf("class fixture warm run failed (%d):\n%s", codeCls2, outCls2)
	}
	assertCachedCounts(t, outCls2, 2, 0)

	writeAgedFile(t, filepath.Join(proj, "pkg", "mod.py"), "VALUE = 1\n\nclass Box:\n    def method(self):\n        return 1 + 0\n\ndef a():\n    return VALUE\n")
	outMeth, codeMeth := runCmd(t, ptcBin, []string{"pytest"}, proj, env)
	if codeMeth != 0 {
		t.Fatalf("method body edit run failed (%d):\n%s", codeMeth, outMeth)
	}
	assertCachedCounts(t, outMeth, 1, 1)
	assertCachedFileStatus(t, outMeth, "test_a.py", true)
	assertCachedFileStatus(t, outMeth, "test_b.py", false)

	// f() runs at import from conftest (zygote). g() is called by A. h() by
	// nobody. B imports m and calls nothing. A body edit of h reruns nothing;
	// of g reruns only A; of f reruns A and B; a skeleton edit reruns both.
	writeAgedFile(t, filepath.Join(proj, "conftest.py"), "import pkg.m as m\nm.f()\n")
	writeAgedFile(t, filepath.Join(proj, "pkg", "m.py"), "def f():\n    return 1\n\ndef g():\n    return 1\n\ndef h():\n    return 1\n")
	writeAgedFile(t, filepath.Join(proj, "tests", "test_a.py"), "import pkg.m as m\n\ndef test_g():\n    assert m.g() == 1\n")
	writeAgedFile(t, filepath.Join(proj, "tests", "test_b.py"), "import pkg.m\n\ndef test_imports():\n    assert True\n")
	outImp, codeImp := runCmd(t, ptcBin, []string{"pytest"}, proj, env)
	if codeImp != 0 {
		t.Fatalf("import-time cold run failed (%d):\n%s", codeImp, outImp)
	}
	outImp2, codeImp2 := runCmd(t, ptcBin, []string{"pytest"}, proj, env)
	if codeImp2 != 0 {
		t.Fatalf("import-time warm run failed (%d):\n%s", codeImp2, outImp2)
	}
	assertCachedCounts(t, outImp2, 2, 0)

	writeAgedFile(t, filepath.Join(proj, "pkg", "m.py"), "def f():\n    return 1\n\ndef g():\n    return 1\n\ndef h():\n    return 1 + 0\n")
	outH, codeH := runCmd(t, ptcBin, []string{"pytest"}, proj, env)
	if codeH != 0 {
		t.Fatalf("unused body edit run failed (%d):\n%s", codeH, outH)
	}
	assertCachedCounts(t, outH, 2, 0)

	writeAgedFile(t, filepath.Join(proj, "pkg", "m.py"), "def f():\n    return 1\n\ndef g():\n    return 1 + 0\n\ndef h():\n    return 1 + 0\n")
	outG, codeG := runCmd(t, ptcBin, []string{"pytest"}, proj, env)
	if codeG != 0 {
		t.Fatalf("g body edit run failed (%d):\n%s", codeG, outG)
	}
	assertCachedCounts(t, outG, 1, 1)
	assertCachedFileStatus(t, outG, "test_a.py", false)
	assertCachedFileStatus(t, outG, "test_b.py", true)

	writeAgedFile(t, filepath.Join(proj, "pkg", "m.py"), "def f():\n    return 1 + 0\n\ndef g():\n    return 1 + 0\n\ndef h():\n    return 1 + 0\n")
	outF, codeF := runCmd(t, ptcBin, []string{"pytest"}, proj, env)
	if codeF != 0 {
		t.Fatalf("zygote body edit run failed (%d):\n%s", codeF, outF)
	}
	assertCachedCounts(t, outF, 0, 2)
	assertCachedFileStatus(t, outF, "test_a.py", false)
	assertCachedFileStatus(t, outF, "test_b.py", false)

	writeAgedFile(t, filepath.Join(proj, "pkg", "m.py"), "CONST = 1\n\ndef f():\n    return 1 + 0\n\ndef g():\n    return 1 + 0\n\ndef h():\n    return 1 + 0\n")
	outSk, codeSk := runCmd(t, ptcBin, []string{"pytest"}, proj, env)
	if codeSk != 0 {
		t.Fatalf("module skeleton edit run failed (%d):\n%s", codeSk, outSk)
	}
	assertCachedCounts(t, outSk, 0, 2)

	if !hasConftestFuncDep {
		return
	}
	runConftestFuncDepE2E(t, ptcBin, venvDir, userCfg)
}

// runConftestFuncDepE2E is the 3.12+ rule for conftest.py: the skeleton joins
// baseKey, and the bodies a file executed join its dependency hash. Fixture
// A uses fx1, fixture B uses fx2. Editing fx1 reruns only A. A hook body that
// runs in the zygote reruns both. Adding autouse=True is a skeleton edit and
// reruns both.
func runConftestFuncDepE2E(t *testing.T, ptcBin, venvDir, userCfg string) {
	t.Helper()
	proj := t.TempDir()
	writeAgedFile(t, filepath.Join(proj, "pyproject.toml"), "[tool.pytest.ini_options]\ntestpaths = [\"tests\"]\n")
	writeAgedFile(t, filepath.Join(proj, "tests", "conftest.py"), `import pytest

def pytest_configure(config):
    config._ptc_mark = 1

@pytest.fixture
def fx1():
    return 1

@pytest.fixture
def fx2():
    return 2
`)
	writeAgedFile(t, filepath.Join(proj, "tests", "test_a.py"), "def test_a(fx1):\n    assert fx1 == 1\n")
	writeAgedFile(t, filepath.Join(proj, "tests", "test_b.py"), "def test_b(fx2):\n    assert fx2 == 2\n")
	cacheDir := t.TempDir()
	env := e2eEnv(venvDir, cacheDir, userCfg, nil)

	out1, code1 := runCmd(t, ptcBin, []string{"pytest"}, proj, env)
	if code1 != 0 {
		t.Fatalf("conftest cold run failed (%d):\n%s", code1, out1)
	}
	out2, code2 := runCmd(t, ptcBin, []string{"pytest"}, proj, env)
	if code2 != 0 {
		t.Fatalf("conftest warm run failed (%d):\n%s", code2, out2)
	}
	assertCachedCounts(t, out2, 2, 0)

	writeAgedFile(t, filepath.Join(proj, "tests", "conftest.py"), `import pytest

def pytest_configure(config):
    config._ptc_mark = 1

@pytest.fixture
def fx1():
    return 1 + 0

@pytest.fixture
def fx2():
    return 2
`)
	outFx, codeFx := runCmd(t, ptcBin, []string{"pytest"}, proj, env)
	if codeFx != 0 {
		t.Fatalf("fx1 body edit run failed (%d):\n%s", codeFx, outFx)
	}
	assertCachedCounts(t, outFx, 1, 1)
	assertCachedFileStatus(t, outFx, "test_a.py", false)
	assertCachedFileStatus(t, outFx, "test_b.py", true)

	writeAgedFile(t, filepath.Join(proj, "tests", "conftest.py"), `import pytest

def pytest_configure(config):
    config._ptc_mark = 1 + 0

@pytest.fixture
def fx1():
    return 1 + 0

@pytest.fixture
def fx2():
    return 2
`)
	outHook, codeHook := runCmd(t, ptcBin, []string{"pytest"}, proj, env)
	if codeHook != 0 {
		t.Fatalf("pytest_configure body edit run failed (%d):\n%s", codeHook, outHook)
	}
	assertCachedCounts(t, outHook, 0, 2)

	writeAgedFile(t, filepath.Join(proj, "tests", "conftest.py"), `import pytest

def pytest_configure(config):
    config._ptc_mark = 1 + 0

@pytest.fixture
def fx1():
    return 1 + 0

@pytest.fixture(autouse=True)
def fx2():
    return 2
`)
	outAuto, codeAuto := runCmd(t, ptcBin, []string{"pytest"}, proj, env)
	if codeAuto != 0 {
		t.Fatalf("autouse edit run failed (%d):\n%s", codeAuto, outAuto)
	}
	assertCachedCounts(t, outAuto, 0, 2)
	assertCachedFileStatus(t, outAuto, "test_a.py", false)
	assertCachedFileStatus(t, outAuto, "test_b.py", false)
}

func findMatrixVenv(preferXdist bool) (venvDir, venvPy, pytestVer string) {
	versions := []string{"3.13", "3.12", "3.14", "3.15", "3.11", "3.10", "3.9"}
	var fallbackDir, fallbackPy, fallbackVer string
	for _, mm := range versions {
		pattern := filepath.Join("..", "..", "research", "matrix", "py"+mm+"-pytest*")
		matches, err := filepath.Glob(pattern)
		if err != nil {
			continue
		}
		for _, m := range matches {
			absDir, err := filepath.Abs(m)
			if err != nil {
				absDir = m
			}
			py := filepath.Join(absDir, "bin", "python")
			out, err := exec.Command(py, "-c", "import pytest; print(pytest.__version__)").Output()
			if err != nil {
				continue
			}
			ver := strings.TrimSpace(string(out))
			if !preferXdist || exec.Command(py, "-c", "import xdist").Run() == nil {
				return absDir, py, ver
			}
			if fallbackDir == "" {
				fallbackDir, fallbackPy, fallbackVer = absDir, py, ver
			}
		}
	}
	return fallbackDir, fallbackPy, fallbackVer
}

func findMatrixVenvForVersions(versions []string) string {
	for _, mm := range versions {
		pattern := filepath.Join("..", "..", "research", "matrix", "py"+mm+"-pytest*")
		matches, err := filepath.Glob(pattern)
		if err != nil {
			continue
		}
		for _, m := range matches {
			absDir, err := filepath.Abs(m)
			if err != nil {
				absDir = m
			}
			py := filepath.Join(absDir, "bin", "python")
			if exec.Command(py, "-c", "import pytest").Run() == nil {
				return absDir
			}
		}
	}
	return ""
}

func makeE2EVenv(t *testing.T, python string) string {
	t.Helper()
	venvDir := filepath.Join(t.TempDir(), "venv")
	if out, err := exec.Command(python, "-m", "venv", venvDir).CombinedOutput(); err != nil {
		t.Skipf("skipping e2e: %s -m venv failed: %v\n%s", python, err, out)
	}
	pipBin := filepath.Join(venvDir, "bin", "pip")
	if out, err := exec.Command(pipBin, "install", "--quiet", "pytest").CombinedOutput(); err != nil {
		t.Skipf("skipping e2e: pip install pytest failed (network unavailable?): %v\n%s", err, out)
	}
	return venvDir
}

// findPythonAtLeast returns a python binary whose version is >= major.minor.
// Search order for 3.12 is python3.14, python3.13, python3.12, then python3
// when that interpreter itself is new enough.
func findPythonAtLeast(t *testing.T, major, minor int) string {
	t.Helper()
	names := []string{"python3.14", "python3.13", "python3.12", "python3.11", "python3"}
	for _, name := range names {
		p, err := exec.LookPath(name)
		if err != nil {
			continue
		}
		gotMajor, gotMinor, ok := pythonVersion(p)
		if ok && (gotMajor > major || (gotMajor == major && gotMinor >= minor)) {
			return p
		}
	}
	return ""
}

func findPythonExact(major, minor int) string {
	name := fmt.Sprintf("python%d.%d", major, minor)
	p, err := exec.LookPath(name)
	if err != nil {
		return ""
	}
	gotMajor, gotMinor, ok := pythonVersion(p)
	if !ok || gotMajor != major || gotMinor != minor {
		return ""
	}
	return p
}

func pythonVersion(bin string) (major, minor int, ok bool) {
	out, err := exec.Command(bin, "-c", "import sys; print('%d.%d' % sys.version_info[:2])").Output()
	if err != nil {
		return 0, 0, false
	}
	parts := strings.Split(strings.TrimSpace(string(out)), ".")
	if len(parts) < 2 {
		return 0, 0, false
	}
	major, err = strconv.Atoi(parts[0])
	if err != nil {
		return 0, 0, false
	}
	minor, err = strconv.Atoi(parts[1])
	if err != nil {
		return 0, 0, false
	}
	return major, minor, true
}

// runClosedLoopbackE2E covers a refused loopback connect as a negative input.
// The port number travels in CLOSED_PORT_UNDER_TEST. ptc strips PTC_* from the
// pytest child, so that namespace is invisible here. The test reads the key
// explicitly, which records it; the value stays constant across a step.
func runClosedLoopbackE2E(t *testing.T, ptcBin, venvDir, userCfg string) {
	t.Helper()
	proj := t.TempDir()
	writeAgedFile(t, filepath.Join(proj, "pyproject.toml"), "[tool.pytest.ini_options]\ntestpaths = [\"tests\"]\n")
	writeAgedFile(t, filepath.Join(proj, "tests", "test_closed_port.py"), `import os
import socket

def test_refused_loopback():
    port = int(os.environ["CLOSED_PORT_UNDER_TEST"])
    sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    try:
        sock.connect(("127.0.0.1", port))
    except ConnectionRefusedError:
        return
    finally:
        sock.close()
    raise AssertionError("expected connection refused")
`)
	writeAgedFile(t, filepath.Join(proj, "tests", "test_open_port.py"), `import os
import socket

def test_connects_to_listener():
    port = int(os.environ["CLOSED_PORT_UNDER_TEST"])
    sock = socket.create_connection(("127.0.0.1", port), timeout=2.0)
    sock.close()
`)
	writeAgedFile(t, filepath.Join(proj, "tests", "test_nonloopback.py"), `import socket

def test_nonloopback_stays_uncacheable():
    sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    sock.settimeout(0.05)
    try:
        sock.connect(("192.0.2.1", 9))
    except OSError:
        return
    finally:
        sock.close()
    raise AssertionError("TEST-NET connect must not succeed")
`)

	cacheDir := t.TempDir()
	port := freeLoopbackPort(t)
	env := e2eEnv(venvDir, cacheDir, userCfg, map[string]string{
		"CLOSED_PORT_UNDER_TEST": itoa(port),
	})

	// Cold: the refused connect is stored.
	out1, code1 := runCmd(t, ptcBin, []string{"pytest", "tests/test_closed_port.py"}, proj, env)
	if code1 != 0 {
		t.Fatalf("cold closed-port run failed (%d):\n%s", code1, out1)
	}
	assertCachedCounts(t, out1, 0, 1)

	// Second run hits.
	out2, code2 := runCmd(t, ptcBin, []string{"pytest", "tests/test_closed_port.py"}, proj, env)
	if code2 != 0 {
		t.Fatalf("warm closed-port run failed (%d):\n%s", code2, out2)
	}
	assertCachedCounts(t, out2, 1, 0)
	assertCachedFileStatus(t, out2, "test_closed_port.py", true)

	// Listener up: the hit is invalid, the file reruns, explain names the port.
	ln := listenLoopback(t, port)
	outOpen, codeOpen := runCmd(t, ptcBin, []string{"pytest", "tests/test_closed_port.py"}, proj, env)
	if codeOpen == 0 {
		t.Fatalf("open port must fail the refused-connect assertion:\n%s", outOpen)
	}
	assertCachedCounts(t, outOpen, 0, 1)
	assertCachedFileStatus(t, outOpen, "test_closed_port.py", false)
	explainOut, explainCode := runCmd(t, ptcBin, []string{"explain", "tests/test_closed_port.py"}, proj, env)
	if explainCode != 0 {
		t.Fatalf("explain failed (%d):\n%s", explainCode, explainOut)
	}
	wantPort := "local port 127.0.0.1:" + itoa(port) + " is now open"
	if !strings.Contains(explainOut, wantPort) {
		t.Fatalf("explain missing %q:\n%s", wantPort, explainOut)
	}

	// A file that connects while the listener is up is never stored.
	outListen, codeListen := runCmd(t, ptcBin, []string{"pytest", "tests/test_open_port.py"}, proj, env)
	if codeListen != 0 {
		t.Fatalf("listening-port run failed (%d):\n%s", codeListen, outListen)
	}
	assertCachedCounts(t, outListen, 0, 1)
	outListen2, codeListen2 := runCmd(t, ptcBin, []string{"pytest", "tests/test_open_port.py"}, proj, env)
	if codeListen2 != 0 {
		t.Fatalf("second listening-port run failed (%d):\n%s", codeListen2, outListen2)
	}
	assertCachedCounts(t, outListen2, 0, 1)
	assertCachedFileStatus(t, outListen2, "test_open_port.py", false)
	// The open-port run of test_closed_port.py failed the refused assertion, so
	// it must not have written a new passing entry. The original pass stays.
	if n := countPassingMetas(t, cacheDir); n != 1 {
		t.Fatalf("open-port run stored %d passing metas, want the original 1", n)
	}
	_ = ln.Close()

	// Listener down: the original passing entry is valid again, so the first
	// run after the close hits. Nothing was stored while the port was open.
	outHit, codeHit := runCmd(t, ptcBin, []string{"pytest", "tests/test_closed_port.py"}, proj, env)
	if codeHit != 0 {
		t.Fatalf("post-close hit failed (%d):\n%s", codeHit, outHit)
	}
	assertCachedCounts(t, outHit, 1, 0)
	assertCachedFileStatus(t, outHit, "test_closed_port.py", true)
	if n := countPassingMetas(t, cacheDir); n != 1 {
		t.Fatalf("post-close run stored a new pass (%d metas), want the original 1", n)
	}

	// A non-loopback connect stays uncacheable.
	outFar, codeFar := runCmd(t, ptcBin, []string{"pytest", "tests/test_nonloopback.py"}, proj, env)
	if codeFar != 0 {
		t.Fatalf("non-loopback run failed (%d):\n%s", codeFar, outFar)
	}
	assertCachedCounts(t, outFar, 0, 1)
	outFar2, codeFar2 := runCmd(t, ptcBin, []string{"pytest", "tests/test_nonloopback.py"}, proj, env)
	if codeFar2 != 0 {
		t.Fatalf("second non-loopback run failed (%d):\n%s", codeFar2, outFar2)
	}
	assertCachedCounts(t, outFar2, 0, 1)
	assertCachedFileStatus(t, outFar2, "test_nonloopback.py", false)

	explainFar, explainFarCode := runCmd(t, ptcBin, []string{"explain", "tests/test_nonloopback.py"}, proj, env)
	if explainFarCode != 0 || !strings.Contains(explainFar, "192.0.2.1:9") || !strings.Contains(explainFar, "non-loopback") || !strings.Contains(explainFar, "tests/test_nonloopback.py::test_nonloopback_stays_uncacheable") {
		t.Fatalf("explain non-loopback missing evidence (code=%d):\n%s", explainFarCode, explainFar)
	}
	explainFarJSON, explainFarJSONCode := runCmd(t, ptcBin, []string{"explain", "--json", "tests/test_nonloopback.py"}, proj, env)
	if explainFarJSONCode != 0 || !strings.Contains(explainFarJSON, `"address": "192.0.2.1:9"`) || !strings.Contains(explainFarJSON, `"loopback": false`) {
		t.Fatalf("explain --json non-loopback unexpected (code=%d):\n%s", explainFarJSONCode, explainFarJSON)
	}
}

// runClosedUnspecifiedE2E covers refused connects to 0.0.0.0 and [::] (and
// verifies that open listeners, bind to 0.0.0.0, and UDP connects stay uncacheable).
func runClosedUnspecifiedE2E(t *testing.T, ptcBin, venvPy, venvDir, userCfg string) {
	t.Helper()
	proj := t.TempDir()
	writeAgedFile(t, filepath.Join(proj, "pyproject.toml"), "[tool.pytest.ini_options]\ntestpaths = [\"tests\"]\n")
	writeAgedFile(t, filepath.Join(proj, "tests", "test_closed_unspec4.py"), `import os
import socket

def test_refused_unspecified_v4():
    port = int(os.environ["CLOSED_UNSPEC4_PORT"])
    sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    try:
        sock.connect(("0.0.0.0", port))
    except ConnectionRefusedError:
        return
    finally:
        sock.close()
    raise AssertionError("expected connection refused")
`)
	writeAgedFile(t, filepath.Join(proj, "tests", "test_open_unspec4.py"), `import os
import socket

def test_connects_to_listener_v4():
    port = int(os.environ["CLOSED_UNSPEC4_PORT"])
    sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    sock.settimeout(2.0)
    try:
        sock.connect(("0.0.0.0", port))
    finally:
        sock.close()
`)
	writeAgedFile(t, filepath.Join(proj, "tests", "test_bind_unspec4.py"), `import socket

def test_bind_unspecified_uncacheable():
    srv = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    srv.bind(("0.0.0.0", 0))
    port = srv.getsockname()[1]
    srv.close()
    assert port > 0
`)
	writeAgedFile(t, filepath.Join(proj, "tests", "test_udp_connect_unspec4.py"), `import os
import socket

def test_udp_connect_unspecified_uncacheable():
    port = int(os.environ["CLOSED_UNSPEC4_PORT"])
    sock = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    try:
        sock.connect(("0.0.0.0", port))
    finally:
        sock.close()
`)

	cacheDir := t.TempDir()
	port4 := freeTCPPort(t, "tcp4", "0.0.0.0:0")
	env := e2eEnv(venvDir, cacheDir, userCfg, map[string]string{
		"CLOSED_UNSPEC4_PORT": itoa(port4),
	})

	// Cold: refused connect to 0.0.0.0:<closed> is stored.
	out1, code1 := runCmd(t, ptcBin, []string{"pytest", "tests/test_closed_unspec4.py"}, proj, env)
	if code1 != 0 {
		t.Fatalf("cold 0.0.0.0 closed-port run failed (%d):\n%s", code1, out1)
	}
	assertCachedCounts(t, out1, 0, 1)

	// Second run hits.
	out2, code2 := runCmd(t, ptcBin, []string{"pytest", "tests/test_closed_unspec4.py"}, proj, env)
	if code2 != 0 {
		t.Fatalf("warm 0.0.0.0 closed-port run failed (%d):\n%s", code2, out2)
	}
	assertCachedCounts(t, out2, 1, 0)
	assertCachedFileStatus(t, out2, "test_closed_unspec4.py", true)

	// Listener up on 0.0.0.0:<port>: hit must be invalidated (not a stale hit),
	// file reruns and fails the refusal assertion, explain names the port.
	ln4 := listenTCP(t, "tcp4", "0.0.0.0:"+itoa(port4))
	outOpen, codeOpen := runCmd(t, ptcBin, []string{"pytest", "tests/test_closed_unspec4.py"}, proj, env)
	if codeOpen == 0 {
		_ = ln4.Close()
		t.Fatalf("open 0.0.0.0 port must fail the refused-connect assertion:\n%s", outOpen)
	}
	assertCachedCounts(t, outOpen, 0, 1)
	assertCachedFileStatus(t, outOpen, "test_closed_unspec4.py", false)
	explainOut, explainCode := runCmd(t, ptcBin, []string{"explain", "tests/test_closed_unspec4.py"}, proj, env)
	if explainCode != 0 {
		_ = ln4.Close()
		t.Fatalf("explain failed (%d):\n%s", explainCode, explainOut)
	}
	wantPort := "local port 0.0.0.0:" + itoa(port4) + " is now open"
	if !strings.Contains(explainOut, wantPort) {
		_ = ln4.Close()
		t.Fatalf("explain missing %q:\n%s", wantPort, explainOut)
	}

	// Connecting to an accepting listener on 0.0.0.0:<port> is never cached, and
	// explain evidence reports loopback=false and local=true.
	outListen, codeListen := runCmd(t, ptcBin, []string{"pytest", "tests/test_open_unspec4.py"}, proj, env)
	if codeListen != 0 {
		_ = ln4.Close()
		t.Fatalf("listening 0.0.0.0 run failed (%d):\n%s", codeListen, outListen)
	}
	assertCachedCounts(t, outListen, 0, 1)
	outListen2, codeListen2 := runCmd(t, ptcBin, []string{"pytest", "tests/test_open_unspec4.py"}, proj, env)
	if codeListen2 != 0 {
		_ = ln4.Close()
		t.Fatalf("second listening 0.0.0.0 run failed (%d):\n%s", codeListen2, outListen2)
	}
	assertCachedCounts(t, outListen2, 0, 1)
	assertCachedFileStatus(t, outListen2, "test_open_unspec4.py", false)

	wantAddr4 := "0.0.0.0:" + itoa(port4)
	explainOpen, explainOpenCode := runCmd(t, ptcBin, []string{"explain", "tests/test_open_unspec4.py"}, proj, env)
	if explainOpenCode != 0 || !strings.Contains(explainOpen, wantAddr4) || !strings.Contains(explainOpen, "non-loopback") || !strings.Contains(explainOpen, "local") || !strings.Contains(explainOpen, "not self-bound") || !strings.Contains(explainOpen, "tests/test_open_unspec4.py::test_connects_to_listener_v4") {
		_ = ln4.Close()
		t.Fatalf("explain open 0.0.0.0 missing evidence (code=%d):\n%s", explainOpenCode, explainOpen)
	}
	explainOpenJSON, explainOpenJSONCode := runCmd(t, ptcBin, []string{"explain", "--json", "tests/test_open_unspec4.py"}, proj, env)
	if explainOpenJSONCode != 0 || !strings.Contains(explainOpenJSON, `"address": "`+wantAddr4+`"`) || !strings.Contains(explainOpenJSON, `"loopback": false`) || !strings.Contains(explainOpenJSON, `"local": true`) || !strings.Contains(explainOpenJSON, `"self_bound": false`) {
		_ = ln4.Close()
		t.Fatalf("explain --json open 0.0.0.0 unexpected (code=%d):\n%s", explainOpenJSONCode, explainOpenJSON)
	}
	if n := countPassingMetas(t, cacheDir); n != 1 {
		_ = ln4.Close()
		t.Fatalf("open-port run stored %d passing metas, want the original 1", n)
	}
	_ = ln4.Close()

	// Listener down: original closed-port entry is valid again and hits.
	outHit, codeHit := runCmd(t, ptcBin, []string{"pytest", "tests/test_closed_unspec4.py"}, proj, env)
	if codeHit != 0 {
		t.Fatalf("post-close 0.0.0.0 hit failed (%d):\n%s", codeHit, outHit)
	}
	assertCachedCounts(t, outHit, 1, 0)
	assertCachedFileStatus(t, outHit, "test_closed_unspec4.py", true)

	// bind to 0.0.0.0 behaves as before (uncacheable).
	outBind1, codeBind1 := runCmd(t, ptcBin, []string{"pytest", "tests/test_bind_unspec4.py"}, proj, env)
	if codeBind1 != 0 {
		t.Fatalf("bind 0.0.0.0 run 1 failed (%d):\n%s", codeBind1, outBind1)
	}
	assertCachedCounts(t, outBind1, 0, 1)
	outBind2, codeBind2 := runCmd(t, ptcBin, []string{"pytest", "tests/test_bind_unspec4.py"}, proj, env)
	if codeBind2 != 0 {
		t.Fatalf("bind 0.0.0.0 run 2 failed (%d):\n%s", codeBind2, outBind2)
	}
	assertCachedCounts(t, outBind2, 0, 1)
	assertCachedFileStatus(t, outBind2, "test_bind_unspec4.py", false)
	explainBind, explainBindCode := runCmd(t, ptcBin, []string{"explain", "tests/test_bind_unspec4.py"}, proj, env)
	if explainBindCode != 0 || !strings.Contains(explainBind, "socket.bind") || !strings.Contains(explainBind, "non-loopback") || !strings.Contains(explainBind, "self-bound") {
		t.Fatalf("explain bind 0.0.0.0 unexpected (code=%d):\n%s", explainBindCode, explainBind)
	}

	// UDP (SOCK_DGRAM) connect to 0.0.0.0 stays uncacheable.
	outUDP1, codeUDP1 := runCmd(t, ptcBin, []string{"pytest", "tests/test_udp_connect_unspec4.py"}, proj, env)
	if codeUDP1 != 0 {
		t.Fatalf("udp connect 0.0.0.0 run 1 failed (%d):\n%s", codeUDP1, outUDP1)
	}
	assertCachedCounts(t, outUDP1, 0, 1)
	outUDP2, codeUDP2 := runCmd(t, ptcBin, []string{"pytest", "tests/test_udp_connect_unspec4.py"}, proj, env)
	if codeUDP2 != 0 {
		t.Fatalf("udp connect 0.0.0.0 run 2 failed (%d):\n%s", codeUDP2, outUDP2)
	}
	assertCachedCounts(t, outUDP2, 0, 1)
	assertCachedFileStatus(t, outUDP2, "test_udp_connect_unspec4.py", false)

	t.Run("ipv6", func(t *testing.T) {
		lnProbe, err := net.Listen("tcp6", "[::]:0")
		if err != nil {
			t.Skipf("skipping IPv6 unspecified test: %v", err)
		}
		_, portStr, err := net.SplitHostPort(lnProbe.Addr().String())
		_ = lnProbe.Close()
		if err != nil {
			t.Skipf("skipping IPv6 unspecified test: %v", err)
		}
		port6, err := strconv.Atoi(portStr)
		if err != nil || port6 <= 0 {
			t.Skipf("skipping IPv6 unspecified test: invalid port %q", portStr)
		}
		if err := exec.Command(venvPy, "-c", "import socket; s=socket.socket(socket.AF_INET6, socket.SOCK_STREAM); s.bind(('::', 0)); s.close()").Run(); err != nil {
			t.Skipf("skipping IPv6 unspecified test (python AF_INET6 unavailable): %v", err)
		}

		writeAgedFile(t, filepath.Join(proj, "tests", "test_closed_unspec6.py"), `import os
import socket

def test_refused_unspecified_v6():
    port = int(os.environ["CLOSED_UNSPEC6_PORT"])
    sock = socket.socket(socket.AF_INET6, socket.SOCK_STREAM)
    try:
        sock.connect(("0:0:0:0:0:0:0:0", port))
    except ConnectionRefusedError:
        return
    finally:
        sock.close()
    raise AssertionError("expected connection refused")
`)
		writeAgedFile(t, filepath.Join(proj, "tests", "test_open_unspec6.py"), `import os
import socket

def test_connects_to_listener_v6():
    port = int(os.environ["CLOSED_UNSPEC6_PORT"])
    sock = socket.socket(socket.AF_INET6, socket.SOCK_STREAM)
    sock.settimeout(2.0)
    try:
        sock.connect(("::", port))
    finally:
        sock.close()
`)
		env6 := e2eEnv(venvDir, cacheDir, userCfg, map[string]string{
			"CLOSED_UNSPEC4_PORT": itoa(port4),
			"CLOSED_UNSPEC6_PORT": itoa(port6),
		})

		out6_1, code6_1 := runCmd(t, ptcBin, []string{"pytest", "tests/test_closed_unspec6.py"}, proj, env6)
		if code6_1 != 0 {
			t.Fatalf("cold [::] closed-port run failed (%d):\n%s", code6_1, out6_1)
		}
		assertCachedCounts(t, out6_1, 0, 1)

		out6_2, code6_2 := runCmd(t, ptcBin, []string{"pytest", "tests/test_closed_unspec6.py"}, proj, env6)
		if code6_2 != 0 {
			t.Fatalf("warm [::] closed-port run failed (%d):\n%s", code6_2, out6_2)
		}
		assertCachedCounts(t, out6_2, 1, 0)
		assertCachedFileStatus(t, out6_2, "test_closed_unspec6.py", true)

		ln6 := listenTCP(t, "tcp6", "[::]:"+itoa(port6))
		defer ln6.Close()

		out6Open, code6Open := runCmd(t, ptcBin, []string{"pytest", "tests/test_closed_unspec6.py"}, proj, env6)
		if code6Open == 0 {
			t.Fatalf("open [::] port must fail the refused-connect assertion:\n%s", out6Open)
		}
		assertCachedCounts(t, out6Open, 0, 1)
		assertCachedFileStatus(t, out6Open, "test_closed_unspec6.py", false)

		out6Listen, code6Listen := runCmd(t, ptcBin, []string{"pytest", "tests/test_open_unspec6.py"}, proj, env6)
		if code6Listen != 0 {
			t.Fatalf("listening [::] run failed (%d):\n%s", code6Listen, out6Listen)
		}
		assertCachedCounts(t, out6Listen, 0, 1)
		out6Listen2, code6Listen2 := runCmd(t, ptcBin, []string{"pytest", "tests/test_open_unspec6.py"}, proj, env6)
		if code6Listen2 != 0 {
			t.Fatalf("second listening [::] run failed (%d):\n%s", code6Listen2, out6Listen2)
		}
		assertCachedCounts(t, out6Listen2, 0, 1)
		assertCachedFileStatus(t, out6Listen2, "test_open_unspec6.py", false)

		wantAddr6 := "[::]:" + itoa(port6)
		explain6, explain6Code := runCmd(t, ptcBin, []string{"explain", "tests/test_open_unspec6.py"}, proj, env6)
		if explain6Code != 0 || !strings.Contains(explain6, wantAddr6) || !strings.Contains(explain6, "non-loopback") || !strings.Contains(explain6, "local") || !strings.Contains(explain6, "not self-bound") {
			t.Fatalf("explain open [::] missing evidence (code=%d):\n%s", explain6Code, explain6)
		}
		explain6JSON, explain6JSONCode := runCmd(t, ptcBin, []string{"explain", "--json", "tests/test_open_unspec6.py"}, proj, env6)
		if explain6JSONCode != 0 || !strings.Contains(explain6JSON, `"address": "`+wantAddr6+`"`) || !strings.Contains(explain6JSON, `"loopback": false`) || !strings.Contains(explain6JSON, `"local": true`) {
			t.Fatalf("explain --json open [::] unexpected (code=%d):\n%s", explain6JSONCode, explain6JSON)
		}
	})
}

// runIncrementalDiscoveryE2E checks that editing a test file re-collects only
// that file. PTC_DISCOVERY_TRACE records each --collect-only: "full" or
// "partial <relpath>". A collection hook does not force a full re-collect.
// On 3.12+ a fixture-body edit in conftest.py does not re-collect; a pytest_*
// hook body does.
func runIncrementalDiscoveryE2E(t *testing.T, ptcBin, venvDir, userCfg string) {
	t.Helper()
	proj := t.TempDir()
	writeAgedFile(t, filepath.Join(proj, "pyproject.toml"), "[tool.pytest.ini_options]\ntestpaths = [\"tests\"]\n")
	writeAgedFile(t, filepath.Join(proj, "tests", "test_a.py"), "def test_a():\n    assert 1 == 1\n")
	writeAgedFile(t, filepath.Join(proj, "tests", "test_b.py"), "def test_b():\n    assert 2 == 2\n")

	cacheDir := t.TempDir()
	trace := filepath.Join(t.TempDir(), "collect.log")
	env := e2eEnv(venvDir, cacheDir, userCfg, map[string]string{"PTC_DISCOVERY_TRACE": trace})

	out1, code1 := runCmd(t, ptcBin, []string{"pytest"}, proj, env)
	if code1 != 0 {
		t.Fatalf("cold discovery run failed (%d):\n%s", code1, out1)
	}
	if got := readTrace(t, trace); len(got) != 1 || got[0] != "full" {
		t.Fatalf("cold collect = %v, want [full]", got)
	}

	// A test-body edit must not re-collect the tree. The collect step, when
	// it runs, names only the edited file.
	os.Remove(trace)
	writeAgedFile(t, filepath.Join(proj, "tests", "test_a.py"), "def test_a():\n    assert 1 == 1  # edited\n")
	out2, code2 := runCmd(t, ptcBin, []string{"pytest"}, proj, env)
	if code2 != 0 {
		t.Fatalf("edited-body run failed (%d):\n%s", code2, out2)
	}
	got := readTrace(t, trace)
	if len(got) != 1 || !strings.HasPrefix(got[0], "partial ") || !strings.Contains(got[0], "test_a.py") || strings.Contains(got[0], "test_b.py") {
		t.Fatalf("body edit collect = %v, want one partial collect of test_a.py", got)
	}
	if !strings.Contains(out2, "test_a.py") || !strings.Contains(out2, "test_b.py") {
		t.Fatalf("both files must still be selected:\n%s", out2)
	}

	// A new test file joins through the same partial collect.
	os.Remove(trace)
	writeAgedFile(t, filepath.Join(proj, "tests", "test_c.py"), "def test_c():\n    assert 3 == 3\n")
	out3, code3 := runCmd(t, ptcBin, []string{"pytest"}, proj, env)
	if code3 != 0 {
		t.Fatalf("new-file run failed (%d):\n%s", code3, out3)
	}
	got = readTrace(t, trace)
	if len(got) != 1 || !strings.Contains(got[0], "test_c.py") || strings.Contains(got[0], "test_a.py") {
		t.Fatalf("new file collect = %v, want one partial collect of test_c.py", got)
	}
	if !strings.Contains(out3, "test_c.py") {
		t.Fatalf("new file must be collected:\n%s", out3)
	}

	// Marking every test of a file deselected under -m drops that file.
	os.Remove(trace)
	writeAgedFile(t, filepath.Join(proj, "tests", "test_a.py"), "import pytest\n\n@pytest.mark.slow\ndef test_a():\n    assert 1 == 1\n")
	out4, code4 := runCmd(t, ptcBin, []string{"pytest", "-m", "not slow"}, proj, env)
	if code4 != 0 {
		t.Fatalf("deselect run failed (%d):\n%s", code4, out4)
	}
	beforeWarningsSummary := func(s string) string {
		if idx := strings.Index(s, "warnings summary"); idx >= 0 {
			return s[:idx]
		}
		return s
	}
	if strings.Contains(beforeWarningsSummary(out4), "test_a.py") {
		t.Fatalf("deselected file must leave the list:\n%s", out4)
	}
	got = readTrace(t, trace)
	if len(got) != 1 || got[0] != "full" {
		t.Fatalf("-m is a different discovery key, collect = %v, want [full]", got)
	}
	os.Remove(trace)
	writeAgedFile(t, filepath.Join(proj, "tests", "test_b.py"), "import pytest\n\n@pytest.mark.slow\ndef test_b():\n    assert 2 == 2\n")
	out5, code5 := runCmd(t, ptcBin, []string{"pytest", "-m", "not slow"}, proj, env)
	if code5 != 0 {
		t.Fatalf("second deselect run failed (%d):\n%s", code5, out5)
	}
	if strings.Contains(beforeWarningsSummary(out5), "test_b.py") {
		t.Fatalf("file whose tests are all deselected must leave the list:\n%s", out5)
	}
	got = readTrace(t, trace)
	if len(got) != 1 || !strings.Contains(got[0], "test_b.py") || strings.HasPrefix(got[0], "full") {
		t.Fatalf("deselect collect = %v, want a partial collect of test_b.py", got)
	}

	// A collection hook does not force a full re-collect: a child already runs
	// that hook over its own file. Adding the conftest changes the discovery
	// key, so that run collects in full. The next edit of a test file stays
	// a partial collect.
	writeAgedFile(t, filepath.Join(proj, "tests", "conftest.py"), "def pytest_collection_modifyitems(config, items):\n    return\n")
	os.Remove(trace)
	out6, code6 := runCmd(t, ptcBin, []string{"pytest", "-m", "not slow"}, proj, env)
	if code6 != 0 {
		t.Fatalf("modifyitems key run failed (%d):\n%s", code6, out6)
	}
	os.Remove(trace)
	writeAgedFile(t, filepath.Join(proj, "tests", "test_c.py"), "def test_c():\n    assert 3 == 4 - 1\n")
	out6b, code6b := runCmd(t, ptcBin, []string{"pytest", "-m", "not slow"}, proj, env)
	if code6b != 0 {
		t.Fatalf("modifyitems edit run failed (%d):\n%s", code6b, out6b)
	}
	got = readTrace(t, trace)
	if len(got) != 1 || !strings.Contains(got[0], "test_c.py") || strings.HasPrefix(got[0], "full") {
		t.Fatalf("modifyitems collect = %v, want a partial collect of test_c.py", got)
	}

	// A fixture body cannot change which items are collected. On 3.12+ the
	// discovery key hashes the skeleton and the pytest_* hook bodies, so
	// this edit does not re-collect. Older Pythons hash the whole file.
	os.Remove(trace)
	writeAgedFile(t, filepath.Join(proj, "tests", "conftest.py"), "import pytest\n\n@pytest.fixture\ndef fx():\n    return 1\n\ndef pytest_ignore_collect(collection_path, config):\n    return None\n")
	out7, code7 := runCmd(t, ptcBin, []string{"pytest", "-m", "not slow"}, proj, env)
	if code7 != 0 {
		t.Fatalf("conftest key run failed (%d):\n%s", code7, out7)
	}
	os.Remove(trace)
	writeAgedFile(t, filepath.Join(proj, "tests", "conftest.py"), "import pytest\n\n@pytest.fixture\ndef fx():\n    return 2\n\ndef pytest_ignore_collect(collection_path, config):\n    return None\n")
	out7b, code7b := runCmd(t, ptcBin, []string{"pytest", "-m", "not slow"}, proj, env)
	if code7b != 0 {
		t.Fatalf("fixture-body edit run failed (%d):\n%s", code7b, out7b)
	}
	got = readTrace(t, trace)
	if pyVerAtLeast(t, venvDir, 3, 12) {
		if len(got) != 0 {
			t.Fatalf("fixture body edit collect = %v, want no re-collect", got)
		}
	}

	// The body of a pytest_* hook can change collection. That edit re-collects.
	os.Remove(trace)
	writeAgedFile(t, filepath.Join(proj, "tests", "conftest.py"), "import pytest\n\n@pytest.fixture\ndef fx():\n    return 2\n\ndef pytest_ignore_collect(collection_path, config):\n    return False\n")
	out8, code8 := runCmd(t, ptcBin, []string{"pytest", "-m", "not slow"}, proj, env)
	if code8 != 0 {
		t.Fatalf("hook-body edit run failed (%d):\n%s", code8, out8)
	}
	got = readTrace(t, trace)
	if len(got) != 1 || got[0] != "full" {
		t.Fatalf("hook body edit collect = %v, want [full]", got)
	}
}

// runParallelDiscoveryE2E runs every discovery scenario with
// PTC_DISCOVERY_VERIFY=1. A mismatch exits 3. The scenarios are the ones
// pytest's own collection rules decide: testpaths, python_files,
// norecursedirs, a pytest_ignore_collect hook, -m deselecting a file, a
// syntax error, an import error, a package with nested conftests, both
// import modes, and xdist addopts.
func runParallelDiscoveryE2E(t *testing.T, ptcBin, venvDir, userCfg string, hasXdist bool) {
	t.Helper()
	verify := map[string]string{"PTC_DISCOVERY_VERIFY": "1"}

	run := func(name, proj string, args []string, want int) {
		t.Helper()
		cacheDir := t.TempDir()
		env := e2eEnv(venvDir, cacheDir, userCfg, verify)
		out, code := runCmd(t, ptcBin, args, proj, env)
		if code == 3 || strings.Contains(out, "discovery verify: mismatch") {
			t.Fatalf("%s: discovery mismatch (exit %d):\n%s", name, code, out)
		}
		if code != want {
			t.Fatalf("%s: exit %d, want %d:\n%s", name, code, want, out)
		}
	}

	// Default layout: tests/test_*.py. Verify runs both collects and compares
	// them; a serial collect in the trace means the parallel path fell back.
	proj := t.TempDir()
	writeAgedFile(t, filepath.Join(proj, "pyproject.toml"), "[tool.pytest.ini_options]\n")
	writeAgedFile(t, filepath.Join(proj, "tests", "test_a.py"), "def test_a():\n    assert True\n")
	writeAgedFile(t, filepath.Join(proj, "tests", "test_b.py"), "def test_b():\n    assert True\n")
	writeAgedFile(t, filepath.Join(proj, "not_a_test.py"), "def test_hidden():\n    assert True\n")
	trace := filepath.Join(t.TempDir(), "collect.log")
	cacheDir := t.TempDir()
	env := e2eEnv(venvDir, cacheDir, userCfg, map[string]string{
		"PTC_DISCOVERY_VERIFY": "1",
		"PTC_DISCOVERY_TRACE":  trace,
	})
	out, code := runCmd(t, ptcBin, []string{"pytest", "-q"}, proj, env)
	if code == 3 || strings.Contains(out, "discovery verify: mismatch") || strings.Contains(out, "discovery verify: parallel") {
		t.Fatalf("default: discovery mismatch (exit %d):\n%s", code, out)
	}
	if code != 0 {
		t.Fatalf("default: exit %d, want 0:\n%s", code, out)
	}
	if strings.Contains(out, "discovery fallback") {
		t.Fatalf("default: parallel discovery fell back:\n%s", out)
	}
	// One "full" is the parallel collect. A serial collect, including a
	// fallback, appends another line. Verify's comparison collect is not a
	// collect ptc chose, so it must not appear.
	if got := readTrace(t, trace); len(got) != 1 || got[0] != "full" {
		t.Fatalf("default verify collect = %v, want [full] from the parallel path only", got)
	}

	// testpaths limits the walk to tests/.
	proj = t.TempDir()
	writeAgedFile(t, filepath.Join(proj, "pyproject.toml"), "[tool.pytest.ini_options]\ntestpaths = [\"tests\"]\n")
	writeAgedFile(t, filepath.Join(proj, "tests", "test_a.py"), "def test_a():\n    assert True\n")
	writeAgedFile(t, filepath.Join(proj, "other", "test_other.py"), "def test_other():\n    assert True\n")
	run("testpaths", proj, []string{"pytest", "-q"}, 0)

	// python_files renames what counts as a test module.
	proj = t.TempDir()
	writeAgedFile(t, filepath.Join(proj, "pyproject.toml"), "[tool.pytest.ini_options]\npython_files = [\"check_*.py\"]\n")
	writeAgedFile(t, filepath.Join(proj, "check_a.py"), "def test_a():\n    assert True\n")
	writeAgedFile(t, filepath.Join(proj, "test_skip.py"), "def test_skip():\n    assert True\n")
	run("python_files", proj, []string{"pytest", "-q"}, 0)

	// norecursedirs skips a directory pytest would otherwise walk.
	proj = t.TempDir()
	writeAgedFile(t, filepath.Join(proj, "pyproject.toml"), "[tool.pytest.ini_options]\nnorecursedirs = [\"skipme\"]\n")
	writeAgedFile(t, filepath.Join(proj, "test_keep.py"), "def test_keep():\n    assert True\n")
	writeAgedFile(t, filepath.Join(proj, "skipme", "test_gone.py"), "def test_gone():\n    assert True\n")
	run("norecursedirs", proj, []string{"pytest", "-q"}, 0)

	// A conftest hook ignores one file. pytest decides; ptc must agree.
	proj = t.TempDir()
	writeAgedFile(t, filepath.Join(proj, "pyproject.toml"), "[tool.pytest.ini_options]\n")
	writeAgedFile(t, filepath.Join(proj, "conftest.py"), "def pytest_ignore_collect(collection_path, config):\n    return collection_path.name == \"test_skip.py\"\n")
	writeAgedFile(t, filepath.Join(proj, "test_keep.py"), "def test_keep():\n    assert True\n")
	writeAgedFile(t, filepath.Join(proj, "test_skip.py"), "def test_skip():\n    assert True\n")
	run("ignore_collect", proj, []string{"pytest", "-q"}, 0)

	// -m deselects a whole file. That file must not be selected.
	proj = t.TempDir()
	writeAgedFile(t, filepath.Join(proj, "pyproject.toml"), "[tool.pytest.ini_options]\n")
	writeAgedFile(t, filepath.Join(proj, "test_fast.py"), "def test_fast():\n    assert True\n")
	writeAgedFile(t, filepath.Join(proj, "test_slow.py"), "import pytest\n@pytest.mark.slow\ndef test_slow():\n    assert True\n")
	run("mark", proj, []string{"pytest", "-q", "-m", "not slow"}, 0)

	// A syntax error is a collection error. pytest exits 2; ptc must too,
	// and the verify mode must see the same error set.
	proj = t.TempDir()
	writeAgedFile(t, filepath.Join(proj, "pyproject.toml"), "[tool.pytest.ini_options]\n")
	writeAgedFile(t, filepath.Join(proj, "test_ok.py"), "def test_ok():\n    assert True\n")
	writeAgedFile(t, filepath.Join(proj, "test_bad.py"), "def test_bad(\n")
	run("syntax", proj, []string{"pytest", "-q"}, 2)

	// An import error during collection is the same class of failure.
	proj = t.TempDir()
	writeAgedFile(t, filepath.Join(proj, "pyproject.toml"), "[tool.pytest.ini_options]\n")
	writeAgedFile(t, filepath.Join(proj, "test_ok.py"), "def test_ok():\n    assert True\n")
	writeAgedFile(t, filepath.Join(proj, "test_imp.py"), "import this_module_does_not_exist\n\ndef test_imp():\n    assert True\n")
	run("import_error", proj, []string{"pytest", "-q"}, 2)

	// A package with __init__.py and a nested conftest.
	proj = t.TempDir()
	writeAgedFile(t, filepath.Join(proj, "pyproject.toml"), "[tool.pytest.ini_options]\n")
	writeAgedFile(t, filepath.Join(proj, "pkg", "__init__.py"), "")
	writeAgedFile(t, filepath.Join(proj, "pkg", "conftest.py"), "def pytest_configure(config):\n    return\n")
	writeAgedFile(t, filepath.Join(proj, "pkg", "test_in.py"), "def test_in():\n    assert True\n")
	run("package", proj, []string{"pytest", "-q"}, 0)

	// Both import modes. The default is prepend; importlib is the other.
	proj = t.TempDir()
	writeAgedFile(t, filepath.Join(proj, "pyproject.toml"), "[tool.pytest.ini_options]\n")
	writeAgedFile(t, filepath.Join(proj, "test_m.py"), "def test_m():\n    assert True\n")
	run("import-prepend", proj, []string{"pytest", "-q", "--import-mode=prepend"}, 0)
	run("import-importlib", proj, []string{"pytest", "-q", "--import-mode=importlib"}, 0)

	if hasXdist {
		proj = t.TempDir()
		writeAgedFile(t, filepath.Join(proj, "pyproject.toml"), "[tool.pytest.ini_options]\naddopts = \"-n 2 --dist loadfile\"\n")
		writeAgedFile(t, filepath.Join(proj, "test_x.py"), "def test_x():\n    assert True\n")
		run("xdist-addopts", proj, []string{"pytest", "-q"}, 0)
	}
}

// runLookupIndexE2E checks the compact index against the JSON store.
// Two concurrent ptc pytest runs must both land in the index, and a third
// run must hit what those runs stored. gc, clean and quarantine must leave
// the index consistent with the JSON it is an image of.
func runLookupIndexE2E(t *testing.T, ptcBin, venvDir, userCfg string) {
	t.Helper()
	proj := t.TempDir()
	writeAgedFile(t, filepath.Join(proj, "pyproject.toml"), "[tool.pytest.ini_options]\ntestpaths = [\"tests\"]\n")
	writeAgedFile(t, filepath.Join(proj, "ptc.json"), `{"maxConcurrentRuns": 2, "revalidateRate": 0}`)
	writeAgedFile(t, filepath.Join(proj, "tests", "test_a.py"), "def test_a():\n    assert 1 == 1\n")
	writeAgedFile(t, filepath.Join(proj, "tests", "test_b.py"), "def test_b():\n    assert 2 == 2\n")
	cacheDir := t.TempDir()
	env := e2eEnv(venvDir, cacheDir, userCfg, nil)

	// Two cold runs of different files, started together. Each writes its
	// own entry. The index merge under the lock must keep both.
	type result struct {
		out  string
		code int
	}
	ch := make(chan result, 2)
	for _, file := range []string{"tests/test_a.py", "tests/test_b.py"} {
		file := file
		go func() {
			out, code := runCmd(t, ptcBin, []string{"pytest", file}, proj, env)
			ch <- result{out, code}
		}()
	}
	for i := 0; i < 2; i++ {
		r := <-ch
		if r.code != 0 {
			t.Fatalf("concurrent run failed (%d):\n%s", r.code, r.out)
		}
	}

	out3, code3 := runCmd(t, ptcBin, []string{"pytest"}, proj, env)
	if code3 != 0 {
		t.Fatalf("third run failed (%d):\n%s", code3, out3)
	}
	assertCachedCounts(t, out3, 2, 0)

	// gc must not drop a live entry from the index: the next run still hits.
	outGC, codeGC := runCmd(t, ptcBin, []string{"gc"}, proj, env)
	if codeGC != 0 {
		t.Fatalf("gc failed (%d):\n%s", codeGC, outGC)
	}
	out4, code4 := runCmd(t, ptcBin, []string{"pytest"}, proj, env)
	if code4 != 0 {
		t.Fatalf("post-gc run failed (%d):\n%s", code4, out4)
	}
	assertCachedCounts(t, out4, 2, 0)

	// clean removes the repo cache, index included. The next run is a miss
	// and rebuilds.
	outClean, codeClean := runCmd(t, ptcBin, []string{"clean"}, proj, env)
	if codeClean != 0 {
		t.Fatalf("clean failed (%d):\n%s", codeClean, outClean)
	}
	out5, code5 := runCmd(t, ptcBin, []string{"pytest"}, proj, env)
	if code5 != 0 {
		t.Fatalf("post-clean run failed (%d):\n%s", code5, out5)
	}
	assertCachedCounts(t, out5, 0, 2)
	out6, code6 := runCmd(t, ptcBin, []string{"pytest"}, proj, env)
	if code6 != 0 {
		t.Fatalf("post-rebuild run failed (%d):\n%s", code6, out6)
	}
	assertCachedCounts(t, out6, 2, 0)
}

// runOutputParityE2E compares ptc's terminal output with plain pytest for the
// flag sets whose rendering a compact replay would have to match. Passing,
// failing, skipped and xfail tests are all in the fixture. --junit-xml is a
// passthrough today (pytest owns the file); the testcase sets are compared.
func runOutputParityE2E(t *testing.T, ptcBin, venvPy, venvDir, userCfg string) {
	t.Helper()
	proj := t.TempDir()
	writeAgedFile(t, filepath.Join(proj, "pyproject.toml"), "[tool.pytest.ini_options]\ntestpaths = [\"tests\"]\n")
	writeAgedFile(t, filepath.Join(proj, "tests", "test_mix.py"), `import pytest

def test_pass():
    assert 1 == 1

def test_fail():
    assert 1 == 2

@pytest.mark.skip(reason="not today")
def test_skip():
    assert False

@pytest.mark.xfail(reason="known")
def test_xfail():
    assert False
`)
	writeAgedFile(t, filepath.Join(proj, "tests", "test_other.py"), `def test_other():
    assert 2 == 2
`)
	// test_mix.py fails on purpose, so it is never cached. The full-hit junit
	// run selects only files whose tests pass, skip or xfail.
	writeAgedFile(t, filepath.Join(proj, "tests", "test_hit.py"), `import pytest

def test_pass():
    assert 1 == 1

@pytest.mark.skip(reason="not today")
def test_skip():
    assert False

@pytest.mark.xfail(reason="known")
def test_xfail():
    assert False
`)
	cacheDir := t.TempDir()
	env := e2eEnv(venvDir, cacheDir, userCfg, nil)
	cases := [][]string{
		{"pytest"},
		{"pytest", "-q"},
		{"pytest", "-v"},
		{"pytest", "-rA"},
		{"pytest", "--durations=5"},
	}
	for _, args := range cases {
		ptcOut, ptcCode := runCmd(t, ptcBin, args, proj, env)
		pyArgs := append([]string{"-m"}, args...)
		pyOut, pyCode := runCmd(t, venvPy, pyArgs, proj, env)
		if ptcCode != pyCode {
			t.Fatalf("%v: ptc exit %d, pytest exit %d\nptc:\n%s\npytest:\n%s", args, ptcCode, pyCode, ptcOut, pyOut)
		}
		if got, want := summaryNodeIDs(ptcOut), summaryNodeIDs(pyOut); got != want {
			t.Fatalf("%v: summary node ids diverge\nptc:\n%s\npytest:\n%s\nptc ids:\n%s\npytest ids:\n%s", args, ptcOut, pyOut, got, want)
		}
		// A failure's traceback is pytest's own text. Progress marks are compared
		// when the run has no failure: a traceback can contain a dot that is
		// not a progress mark. The node ids above cover the failing test.
		if !strings.Contains(pyOut, "FAILED") {
			if got, want := progressMarks(ptcOut), progressMarks(pyOut); got != want {
				t.Fatalf("%v: progress marks diverge: ptc %q pytest %q\nptc:\n%s\npytest:\n%s", args, got, want, ptcOut, pyOut)
			}
		}
	}

	// Warm one file so the junit run is mixed: cached tests and a run.
	warmOut, warmCode := runCmd(t, ptcBin, []string{"pytest", "tests/test_other.py"}, proj, env)
	if warmCode != 0 {
		t.Fatalf("junit warm run failed (%d):\n%s", warmCode, warmOut)
	}
	ptcXML := filepath.Join(t.TempDir(), "ptc.xml")
	pyXML := filepath.Join(t.TempDir(), "py.xml")
	ptcOut, ptcCode := runCmd(t, ptcBin, []string{"pytest", "--junit-xml=" + ptcXML}, proj, env)
	pyOut, pyCode := runCmd(t, venvPy, []string{"-m", "pytest", "--junit-xml=" + pyXML}, proj, env)
	if ptcCode != pyCode {
		t.Fatalf("junit-xml mixed: ptc exit %d, pytest exit %d\nptc:\n%s\npytest:\n%s", ptcCode, pyCode, ptcOut, pyOut)
	}
	if got, want := junitTestcases(t, ptcXML), junitTestcases(t, pyXML); got != want {
		t.Fatalf("junit-xml mixed testcases differ\nptc: %s\npytest: %s", got, want)
	}
	if n, want := junitTestcaseCount(t, ptcXML), junitTestcaseCount(t, pyXML); n != want {
		t.Fatalf("junit-xml mixed testcase count = %d, pytest = %d", n, want)
	}

	// A full hit writes the same testcase set. Nothing runs. test_mix.py fails,
	// so it is not part of this selection: both sides run the two files whose
	// tests pass, skip or xfail.
	hitFiles := []string{"tests/test_other.py", "tests/test_hit.py"}
	warmHit, warmHitCode := runCmd(t, ptcBin, append([]string{"pytest"}, hitFiles...), proj, env)
	if warmHitCode != 0 {
		t.Fatalf("junit full-hit warm run failed (%d):\n%s", warmHitCode, warmHit)
	}
	ptcHit := filepath.Join(t.TempDir(), "ptc-hit.xml")
	pyHit := filepath.Join(t.TempDir(), "py-hit.xml")
	hitOut, hitCode := runCmd(t, ptcBin, append([]string{"pytest", "--junit-xml=" + ptcHit}, hitFiles...), proj, env)
	pyHitOut, pyHitCode := runCmd(t, venvPy, append([]string{"-m", "pytest", "--junit-xml=" + pyHit}, hitFiles...), proj, env)
	if hitCode != pyHitCode {
		t.Fatalf("junit-xml hit: ptc exit %d, pytest exit %d\nptc:\n%s\npytest:\n%s", hitCode, pyHitCode, hitOut, pyHitOut)
	}
	if !strings.Contains(hitOut, "[ptc: 2 cached + 0 run]") {
		t.Fatalf("junit-xml hit was not a full hit:\n%s", hitOut)
	}
	if got, want := junitTestcases(t, ptcHit), junitTestcases(t, pyHit); got != want {
		t.Fatalf("junit-xml full-hit testcases differ\nptc: %s\npytest: %s", got, want)
	}
	if n, want := junitTestcaseCount(t, ptcHit), junitTestcaseCount(t, pyHit); n != want {
		t.Fatalf("junit-xml full-hit testcase count = %d, pytest = %d", n, want)
	}

	assertJUnitLogXMLFound(t, venvPy)
}

// outputParity reports whether ptc's stdout carries the same progress marks
// and the same short-summary node ids as plain pytest. ptc appends its own
// summary line and (cached) markers; those are not pytest's output.
func outputParity(ptcOut, pyOut string) bool {
	return progressMarks(ptcOut) == progressMarks(pyOut) && summaryNodeIDs(ptcOut) == summaryNodeIDs(pyOut)
}

func progressMarks(out string) string {
	var b strings.Builder
	for _, line := range strings.Split(out, "\n") {
		trim := strings.TrimSpace(line)
		if trim == "" || strings.HasPrefix(trim, "=") {
			continue
		}
		// A progress line is dots, F, s, x and nothing else.
		marks := trim
		if i := strings.IndexAny(marks, " \t"); i >= 0 {
			// "file.py F.sx" — the marks are the last field when the first
			// field looks like a path. A failure traceback is not marks.
			fields := strings.Fields(marks)
			if len(fields) == 2 && strings.Contains(fields[0], ".py") {
				marks = fields[1]
			} else {
				continue
			}
		}
		if marks == "" {
			continue
		}
		ok := true
		for _, r := range marks {
			if !strings.ContainsRune(".FsxX", r) {
				ok = false
				break
			}
		}
		if ok {
			b.WriteString(marks)
		}
	}
	return b.String()
}

func summaryNodeIDs(out string) string {
	var ids []string
	for _, line := range strings.Split(out, "\n") {
		trim := strings.TrimSpace(line)
		for _, prefix := range []string{"FAILED ", "PASSED ", "SKIPPED ", "XFAIL ", "ERROR "} {
			if strings.HasPrefix(trim, prefix) {
				rest := strings.TrimPrefix(trim, prefix)
				// SKIPPED [1] path:line: reason — keep the location.
				ids = append(ids, prefix+strings.Fields(rest)[0])
				break
			}
		}
	}
	sortStrings(ids)
	return strings.Join(ids, "\n")
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

func junitTestcaseCount(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read junit xml %s: %v", path, err)
	}
	return strings.Count(string(data), "<testcase ")
}

// assertJUnitLogXMLFound loads the plugin inside a real pytest session of the
// e2e venv and requires _junit_logxml to return the LogXML instance pytest
// registered for --junit-xml.
func assertJUnitLogXMLFound(t *testing.T, venvPy string) {
	t.Helper()
	plugin, err := filepath.Abs(filepath.Join("..", "..", "internal", "runner", "pytest", "assets", "ptc_plugin.py"))
	if err != nil {
		t.Fatal(err)
	}
	proj := t.TempDir()
	writeAgedFile(t, filepath.Join(proj, "tests", "test_one.py"), "def test_one():\n    assert True\n")
	xmlPath := filepath.Join(t.TempDir(), "lookup.xml")
	script := fmt.Sprintf(`
import importlib.util
import pytest

spec = importlib.util.spec_from_file_location("ptc_plugin", %q)
mod = importlib.util.module_from_spec(spec)
spec.loader.exec_module(mod)

found = []

def pytest_sessionstart(session):
    xml = mod._junit_logxml(session.config)
    found.append(type(xml).__module__ + "." + type(xml).__name__ if xml is not None else "None")

def pytest_sessionfinish(session, exitstatus):
    if not found or found[0] != "_pytest.junitxml.LogXML":
        raise SystemExit("junit lookup = %%s" %% (found or ["missing"]))

raise SystemExit(pytest.main(["--junit-xml", %q, "-p", "no:cacheprovider", "tests/test_one.py"], plugins=[type("p", (), {"pytest_sessionstart": staticmethod(pytest_sessionstart), "pytest_sessionfinish": staticmethod(pytest_sessionfinish)})()]))
`, plugin, xmlPath)
	cmd := exec.Command(venvPy, "-c", script)
	cmd.Dir = proj
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("_junit_logxml did not find LogXML: %v\n%s", err, out)
	}
}

func junitTestcases(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read junit xml %s: %v", path, err)
	}
	var cases []string
	var pending string
	for _, line := range strings.Split(string(data), "\n") {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "<testcase ") {
			if pending != "" {
				cases = append(cases, pending+" passed")
			}
			name := xmlAttr(trim, "name")
			class := xmlAttr(trim, "classname")
			pending = class + "::" + name
			if strings.Contains(trim, "/>") {
				cases = append(cases, pending+" passed")
				pending = ""
			}
			continue
		}
		if pending == "" {
			continue
		}
		switch {
		case strings.HasPrefix(trim, "<failure"):
			cases = append(cases, pending+" failed")
			pending = ""
		case strings.HasPrefix(trim, "<error"):
			cases = append(cases, pending+" error")
			pending = ""
		case strings.HasPrefix(trim, "<skipped"):
			if strings.Contains(trim, `type="pytest.xfail"`) || strings.Contains(line, `type="pytest.xfail"`) {
				cases = append(cases, pending+" xfailed")
			} else {
				cases = append(cases, pending+" skipped")
			}
			pending = ""
		case strings.HasPrefix(trim, "</testcase"):
			cases = append(cases, pending+" passed")
			pending = ""
		}
	}
	if pending != "" {
		cases = append(cases, pending+" passed")
	}
	sortStrings(cases)
	return strings.Join(cases, "\n")
}

func pyVerAtLeast(t *testing.T, venvDir string, major, minor int) bool {
	t.Helper()
	py := filepath.Join(venvDir, "bin", "python")
	out, err := exec.Command(py, "-c", "import sys; print('%d.%d' % sys.version_info[:2])").Output()
	if err != nil {
		t.Fatalf("python version: %v", err)
	}
	var gotMajor, gotMinor int
	if _, err := fmt.Sscanf(strings.TrimSpace(string(out)), "%d.%d", &gotMajor, &gotMinor); err != nil {
		t.Fatalf("python version %q: %v", out, err)
	}
	return gotMajor > major || (gotMajor == major && gotMinor >= minor)
}

func xmlAttr(tag, name string) string {
	key := name + `="`
	i := strings.Index(tag, key)
	if i < 0 {
		return ""
	}
	rest := tag[i+len(key):]
	j := strings.Index(rest, `"`)
	if j < 0 {
		return ""
	}
	return rest[:j]
}

func readTrace(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatal(err)
	}
	var lines []string
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

// runOffthreadResolveE2E is the regression for attributing audit events that
// fire off the main thread. asyncio getaddrinfo runs in an executor thread;
// a threading.Thread is the same class of event. A name that fails with
// EAI_NONAME is a negative input and is cached on the second run, in zygote
// mode and with isolate false.
func runOffthreadResolveE2E(t *testing.T, ptcBin, venvDir, userCfg string, isolateFalse bool) {
	t.Helper()
	proj := t.TempDir()
	writeAgedFile(t, filepath.Join(proj, "pyproject.toml"), "[tool.pytest.ini_options]\ntestpaths = [\"tests\"]\n")
	if isolateFalse {
		writeAgedFile(t, filepath.Join(proj, "ptc.json"), `{"isolate": false}`)
	}
	writeAgedFile(t, filepath.Join(proj, "tests", "test_asyncio_executor_resolve.py"), `import asyncio
import pytest

@pytest.fixture
def _skip_unresolved():
    async def _resolve():
        loop = asyncio.get_running_loop()
        await loop.getaddrinfo("nonexistent.invalid", 6379)
    try:
        asyncio.run(_resolve())
    except OSError:
        pytest.skip("no redis reachable")

def test_skips_when_name_unresolved(_skip_unresolved):
    pass
`)
	writeAgedFile(t, filepath.Join(proj, "tests", "test_thread_resolve.py"), `import socket
import threading
import pytest

def test_resolve_on_worker_thread():
    failed = []

    def _resolve():
        try:
            socket.getaddrinfo("nonexistent.invalid", 80)
        except OSError as exc:
            failed.append(exc)

    t = threading.Thread(target=_resolve)
    t.start()
    t.join(timeout=2.0)
    if failed:
        pytest.skip("name did not resolve")
    raise AssertionError("nonexistent.invalid resolved")
`)
	cacheDir := t.TempDir()
	env := e2eEnv(venvDir, cacheDir, userCfg, nil)
	args := []string{"pytest", "tests/test_asyncio_executor_resolve.py", "tests/test_thread_resolve.py"}

	out1, code1 := runCmd(t, ptcBin, args, proj, env)
	if code1 != 0 {
		t.Fatalf("isolate=%v cold off-thread resolve failed (%d):\n%s", isolateFalse, code1, out1)
	}
	assertCachedCounts(t, out1, 0, 2)

	out2, code2 := runCmd(t, ptcBin, args, proj, env)
	if code2 != 0 {
		t.Fatalf("isolate=%v warm off-thread resolve failed (%d):\n%s", isolateFalse, code2, out2)
	}
	assertCachedCounts(t, out2, 2, 0)
	assertCachedFileStatus(t, out2, "test_asyncio_executor_resolve.py", true)
	assertCachedFileStatus(t, out2, "test_thread_resolve.py", true)
}

// runOneshotServerE2E is the regression for a probe that connects while the
// test is running. The server accepts exactly one connection. ptc must let
// the test's own connect take it, and the outcome must match plain pytest.
func runOneshotServerE2E(t *testing.T, ptcBin, venvPy, venvDir, userCfg string) {
	t.Helper()
	proj := t.TempDir()
	writeAgedFile(t, filepath.Join(proj, "pyproject.toml"), "[tool.pytest.ini_options]\ntestpaths = [\"tests\"]\n")
	writeAgedFile(t, filepath.Join(proj, "tests", "test_oneshot.py"), `import socket
import threading

def test_oneshot_server():
    srv = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    srv.bind(("127.0.0.1", 0))
    srv.listen(1)
    port = srv.getsockname()[1]

    def accept_one():
        conn, _ = srv.accept()
        conn.sendall(b"pong")
        conn.close()

    t = threading.Thread(target=accept_one, daemon=True)
    t.start()
    cli = socket.create_connection(("127.0.0.1", port), timeout=2.0)
    data = cli.recv(16)
    cli.close()
    t.join(timeout=2.0)
    srv.close()
    assert data == b"pong"
`)
	cacheDir := t.TempDir()
	env := e2eEnv(venvDir, cacheDir, userCfg, nil)

	outPTC, codePTC := runCmd(t, ptcBin, []string{"pytest", "tests/test_oneshot.py"}, proj, env)
	outPy, codePy := runCmd(t, venvPy, []string{"-m", "pytest", "tests/test_oneshot.py"}, proj, env)
	if codePTC != 0 || codePTC != codePy {
		t.Fatalf("oneshot server: ptc=%d pytest=%d\nptc:\n%s\npytest:\n%s", codePTC, codePy, outPTC, outPy)
	}
	if strings.Contains(outPTC, "FAILED") || strings.Contains(outPTC, "TimeoutError") {
		t.Fatalf("oneshot server failed under ptc:\n%s", outPTC)
	}
	// The file binds a loopback socket, so it stays uncacheable.
	out2, code2 := runCmd(t, ptcBin, []string{"pytest", "tests/test_oneshot.py"}, proj, env)
	if code2 != 0 {
		t.Fatalf("second oneshot run failed (%d):\n%s", code2, out2)
	}
	assertCachedCounts(t, out2, 0, 1)
	assertCachedFileStatus(t, out2, "test_oneshot.py", false)
}

// countPassingMetas counts test-file metas with passed=true under cacheDir.
// An open-port run must not add one: the refused assertion fails, so the
// original closed-port entry is the only pass.
func countPassingMetas(t *testing.T, cacheDir string) int {
	t.Helper()
	n := 0
	err := filepath.WalkDir(cacheDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".json") || !strings.Contains(path, string(filepath.Separator)+"meta"+string(filepath.Separator)) {
			return nil
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		if strings.Contains(string(data), `"passed":true`) || strings.Contains(string(data), `"passed": true`) {
			n++
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func freeLoopbackPort(t *testing.T) int {
	t.Helper()
	return freeTCPPort(t, "tcp", "127.0.0.1:0")
}

func freeTCPPort(t *testing.T, network, addr string) int {
	t.Helper()
	ln, err := net.Listen(network, addr)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	_, portStr, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port <= 0 {
		t.Fatalf("free port %q", ln.Addr().String())
	}
	return port
}

func listenLoopback(t *testing.T, port int) net.Listener {
	t.Helper()
	return listenTCP(t, "tcp", "127.0.0.1:"+itoa(port))
}

func listenTCP(t *testing.T, network, addr string) net.Listener {
	t.Helper()
	ln, err := net.Listen(network, addr)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	return ln
}

func itoa(n int) string {
	return strconv.Itoa(n)
}

func runCoreE2ESuite(t *testing.T, ptcBin, venvDir, userCfg, addoptsLine string, isolateFalse bool) {
	t.Helper()
	proj := copyPyprojFixture(t)
	if addoptsLine != "" {
		setAddopts(t, proj, addoptsLine)
	}
	if isolateFalse {
		writeAgedFile(t, filepath.Join(proj, "ptc.json"), `{"isolate": false}`)
	}
	cacheDir := t.TempDir()
	env := e2eEnv(venvDir, cacheDir, userCfg, map[string]string{"MYAPP_MODE": "mode-alpha"})

	// 1. Cold run -> all 6 run.
	out1, code1 := runCmd(t, ptcBin, []string{"pytest"}, proj, env)
	if code1 != 0 {
		t.Fatalf("cold run failed (%d):\n%s", code1, out1)
	}
	assertCachedCounts(t, out1, 0, 6)

	// 2. Second run -> pure/reads/output/env (4) cached, process/socket (2) run.
	out2, code2 := runCmd(t, ptcBin, []string{"pytest"}, proj, env)
	if code2 != 0 {
		t.Fatalf("second run failed (%d):\n%s", code2, out2)
	}
	assertCachedCounts(t, out2, 4, 2)
	for _, f := range []string{"test_pure.py", "test_reads.py", "test_output.py", "test_env.py"} {
		if !strings.Contains(out2, f) || !strings.Contains(out2, "(cached)") {
			t.Fatalf("expected %s cached in output:\n%s", f, out2)
		}
	}
	if isolateFalse && !strings.Contains(out2, "[shared-process]") {
		t.Fatalf("expected [shared-process] marker when isolate=false:\n%s", out2)
	}

	// 3. Add a comment and blank line to package and test file -> still 4 cached, 2 run.
	writeAgedFile(t, filepath.Join(proj, "mypkg", "math_ops.py"), "# benign comment\n\ndef add(a: int, b: int) -> int:\n    # inside body\n    return a + b\n")
	writeAgedFile(t, filepath.Join(proj, "tests", "test_pure.py"), "# another comment\nfrom mypkg.math_ops import add\n\ndef test_pure_add():\n    assert add(2, 3) == 5\n")
	outComment, codeComment := runCmd(t, ptcBin, []string{"pytest"}, proj, env)
	if codeComment != 0 {
		t.Fatalf("comment-only edit run failed (%d):\n%s", codeComment, outComment)
	}
	assertCachedCounts(t, outComment, 4, 2)

	// 4. Edit data/input.txt -> only test_reads.py (+ process & socket = 3) reruns, 3 cached.
	writeAgedFile(t, filepath.Join(proj, "data", "input.txt"), "hello-2\n")
	outData, codeData := runCmd(t, ptcBin, []string{"pytest"}, proj, env)
	if codeData != 0 {
		t.Fatalf("data edit run failed (%d):\n%s", codeData, outData)
	}
	assertCachedCounts(t, outData, 3, 3)
	assertCachedFileStatus(t, outData, "test_reads.py", false)
	assertCachedFileStatus(t, outData, "test_pure.py", true)
	assertCachedFileStatus(t, outData, "test_output.py", true)
	assertCachedFileStatus(t, outData, "test_env.py", true)

	// 5. Edit a comment-free line in mypkg/math_ops.py -> every importer (test_pure.py & test_reads.py) reruns!
	//    test_output.py and test_env.py stay cached (2 cached + 4 run).
	writeAgedFile(t, filepath.Join(proj, "mypkg", "math_ops.py"), "def add(a: int, b: int) -> int:\n    return (a + b)\n")
	outPkg, codePkg := runCmd(t, ptcBin, []string{"pytest"}, proj, env)
	if codePkg != 0 {
		t.Fatalf("package edit run failed (%d):\n%s", codePkg, outPkg)
	}
	assertCachedCounts(t, outPkg, 2, 4)
	assertCachedFileStatus(t, outPkg, "test_pure.py", false)
	assertCachedFileStatus(t, outPkg, "test_reads.py", false)
	assertCachedFileStatus(t, outPkg, "test_output.py", true)
	assertCachedFileStatus(t, outPkg, "test_env.py", true)

	// 6. Change env var -> only its reader (test_env.py) + process + socket rerun (3 cached + 3 run).
	envChanged := e2eEnv(venvDir, cacheDir, userCfg, map[string]string{"MYAPP_MODE": "mode-beta"})
	outEnv, codeEnv := runCmd(t, ptcBin, []string{"pytest"}, proj, envChanged)
	if codeEnv != 0 {
		t.Fatalf("env change run failed (%d):\n%s", codeEnv, outEnv)
	}
	assertCachedCounts(t, outEnv, 3, 3)
	assertCachedFileStatus(t, outEnv, "test_env.py", false)
	assertCachedFileStatus(t, outEnv, "test_pure.py", true)
	assertCachedFileStatus(t, outEnv, "test_reads.py", true)
	assertCachedFileStatus(t, outEnv, "test_output.py", true)

	// 7. Full hit on cacheable subset -> 0 run, all cached.
	outFullHit, codeFullHit := runCmd(t, ptcBin, []string{"pytest", "tests/test_pure.py", "tests/test_reads.py"}, proj, envChanged)
	if codeFullHit != 0 {
		t.Fatalf("full hit run failed (%d):\n%s", codeFullHit, outFullHit)
	}
	assertCachedCounts(t, outFullHit, 2, 0)
	assertCachedFileStatus(t, outFullHit, "test_pure.py", true)
	assertCachedFileStatus(t, outFullHit, "test_reads.py", true)
}

// runChangedE2E checks ptc's own --changed selection on a git copy of the fixture.
// pytest has no equivalent, so an empty selection exits 5, the code pytest uses
// when no tests are collected.
func runChangedE2E(t *testing.T, ptcBin, venvDir, userCfg string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	proj := copyPyprojFixture(t)
	runGitIn(t, proj, "init", "-q")
	runGitIn(t, proj, "add", "-A")
	runGitIn(t, proj, "commit", "-qm", "base")

	cacheDir := t.TempDir()
	env := e2eEnv(venvDir, cacheDir, userCfg, nil)

	// Nothing changed since HEAD: pytest collects nothing, so the exit is 5.
	outNone, codeNone := runCmd(t, ptcBin, []string{"pytest", "--changed", "HEAD"}, proj, env)
	if codeNone != 5 {
		t.Fatalf("--changed with no changes: exit %d, want 5 (pytest's no-tests-collected)\n%s", codeNone, outNone)
	}
	if strings.Contains(outNone, "test_pure.py") || strings.Contains(outNone, " passed") {
		t.Fatalf("no changes must run nothing:\n%s", outNone)
	}

	writeAgedFile(t, filepath.Join(proj, "mypkg", "math_ops.py"), "def add(a: int, b: int) -> int:\n    return a + b + 0\n")
	out, code := runCmd(t, ptcBin, []string{"pytest", "--changed", "HEAD"}, proj, env)
	if code != 0 {
		t.Fatalf("--changed after math_ops edit failed (%d):\n%s", code, out)
	}
	if !strings.Contains(out, "test_pure.py") || !strings.Contains(out, "test_reads.py") {
		t.Fatalf("importers must run:\n%s", out)
	}
	for _, skipped := range []string{"test_output.py", "test_env.py", "test_process.py", "test_socket.py"} {
		if strings.Contains(out, skipped) {
			t.Fatalf("%s is not affected and must not appear:\n%s", skipped, out)
		}
	}
	if !strings.Contains(out, "not affected") {
		t.Fatalf("summary must count the files left out:\n%s", out)
	}

	explained, exCode := runCmd(t, ptcBin, []string{"explain", "--changed", "HEAD"}, proj, env)
	if exCode != 0 {
		t.Fatalf("explain --changed failed (%d):\n%s", exCode, explained)
	}
	if !strings.Contains(explained, "tests/test_pure.py: affected via mypkg/math_ops.py") {
		t.Fatalf("explain must name the changed dependency:\n%s", explained)
	}
	if !strings.Contains(explained, "tests/test_env.py: not affected") {
		t.Fatalf("explain must list an unaffected file:\n%s", explained)
	}
}

func runGitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=ptc",
		"GIT_AUTHOR_EMAIL=ptc@example.com",
		"GIT_COMMITTER_NAME=ptc",
		"GIT_COMMITTER_EMAIL=ptc@example.com",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func assertCachedCounts(t *testing.T, output string, wantCached, wantRun int) {
	t.Helper()
	want := fmt.Sprintf("[ptc: %d cached + %d run]", wantCached, wantRun)
	if !strings.Contains(output, want) {
		t.Fatalf("expected summary containing %q\nactual output:\n%s", want, output)
	}
}

func assertCachedFileStatus(t *testing.T, output, filename string, wantCached bool) {
	t.Helper()
	re := regexp.MustCompile(`(?m)^.*` + regexp.QuoteMeta(filename) + `.*\(cached\)`)
	gotCached := re.MatchString(output)
	if gotCached != wantCached {
		t.Fatalf("file %s cached=%v, want %v\noutput:\n%s", filename, gotCached, wantCached, output)
	}
}

func extractSummarySkippedLines(output string) []string {
	idx := strings.Index(output, "short test summary info")
	if idx < 0 {
		return nil
	}
	var skipped []string
	for _, line := range strings.Split(output[idx:], "\n") {
		if strings.HasPrefix(line, "SKIPPED ") {
			skipped = append(skipped, strings.TrimRight(line, "\r"))
		}
	}
	return skipped
}

func copyPyprojFixture(t *testing.T) string {
	t.Helper()
	src := filepath.Join("..", "..", "testdata", "pyproj")
	dst := t.TempDir()
	if err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if err := os.WriteFile(target, data, 0o644); err != nil {
			return err
		}
		old := time.Now().Add(-e2eFileAge)
		return os.Chtimes(target, old, old)
	}); err != nil {
		t.Fatalf("copy fixture: %v", err)
	}
	return dst
}

func setAddopts(t *testing.T, projDir, addoptsLine string) {
	t.Helper()
	p := filepath.Join(projDir, "pyproject.toml")
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	updated := strings.Replace(string(data), "[tool.pytest.ini_options]\n", "[tool.pytest.ini_options]\n"+addoptsLine+"\n", 1)
	writeAgedFile(t, p, updated)
}

func writeAgedFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-e2eFileAge)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
}

func TestE2EEnvKeepsTheRunLogInsideTheTempDir(t *testing.T) {
	cacheDir := t.TempDir()
	userCfg := t.TempDir()
	env := e2eEnv(t.TempDir(), cacheDir, userCfg, nil)
	gotDir, gotCfg := "", ""
	for _, entry := range env {
		k, v, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		switch k {
		case "PYTESTCACHE_DIR":
			gotDir = v
		case "PYTESTCACHE_CONFIG_DIR":
			gotCfg = v
		}
	}
	if gotDir != cacheDir {
		t.Fatalf("PYTESTCACHE_DIR = %q, want %q", gotDir, cacheDir)
	}
	if gotCfg != userCfg {
		t.Fatalf("PYTESTCACHE_CONFIG_DIR = %q, want %q", gotCfg, userCfg)
	}
	logPath := filepath.Join(gotDir, "runs.jsonl")
	rel, err := filepath.Rel(cacheDir, logPath)
	if err != nil || strings.HasPrefix(rel, "..") {
		t.Fatalf("run log %s is outside the test temp dir %s", logPath, cacheDir)
	}
}

var e2eCompatSeedDir string

func seedCompatCache(seedDir, dstCacheDir string) {
	if seedDir == "" || dstCacheDir == "" || seedDir == dstCacheDir {
		return
	}
	srcCompat := filepath.Join(seedDir, "compat")
	entries, err := os.ReadDir(srcCompat)
	if err != nil {
		return
	}
	dstCompat := filepath.Join(dstCacheDir, "compat")
	if err := os.MkdirAll(dstCompat, 0o755); err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".json" {
			continue
		}
		dstPath := filepath.Join(dstCompat, e.Name())
		if _, err := os.Stat(dstPath); err == nil {
			continue
		}
		data, err := os.ReadFile(filepath.Join(srcCompat, e.Name()))
		if err != nil {
			continue
		}
		_ = os.WriteFile(dstPath, data, 0o644)
	}
}

func e2eEnv(venvDir, cacheDir, userCfg string, extra map[string]string) []string {
	seedCompatCache(e2eCompatSeedDir, cacheDir)
	venvBin := filepath.Join(venvDir, "bin")
	var env []string
	for _, entry := range os.Environ() {
		k, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if k == "PATH" || k == "VIRTUAL_ENV" || k == "PYTESTCACHE_DIR" || k == "PYTESTCACHE_CONFIG_DIR" || k == "MYAPP_MODE" || k == "PTC_DISABLE" || k == "PTC_REVALIDATE_SEED" {
			continue
		}
		if _, overridden := extra[k]; overridden {
			continue
		}
		env = append(env, entry)
	}
	env = append(env,
		"PATH="+venvBin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"VIRTUAL_ENV="+venvDir,
		"PYTESTCACHE_DIR="+cacheDir,
		// Existing steps assert exact hit counts. Sampling would turn a hit into a run.
		"PYTESTCACHE_CONFIG_DIR="+userCfg,
	)
	for k, v := range extra {
		env = append(env, k+"="+v)
	}
	return env
}

// noRevalidateConfigDir is a user config with revalidateRate 0, so the existing
// steps see exact hit counts. Phase 2 steps opt in by writing ptc.json.
func noRevalidateConfigDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "usercfg")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"revalidateRate":0}`), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func runCmd(t *testing.T, bin string, args []string, dir string, env []string) (string, int) {
	t.Helper()
	return runCmdStdin(t, bin, args, dir, env, nil)
}

func runCmdStdin(t *testing.T, bin string, args []string, dir string, env []string, stdin *os.File) (string, int) {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stdin = stdin
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	if err == nil {
		return out.String(), 0
	}
	if ee, ok := err.(*exec.ExitError); ok {
		return out.String(), ee.ExitCode()
	}
	t.Fatalf("exec %s %v: %v\n%s", bin, args, err, out.String())
	return "", 1
}

// anomalyDetail returns the detail of the first runs.jsonl anomaly with code.
// Empty means the code is absent. The log lives under the e2e cache dir.
func anomalyDetail(t *testing.T, cacheDir, code string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(cacheDir, "runs.jsonl"))
	if err != nil {
		t.Fatalf("read run log: %v", err)
	}
	want := `"code":"` + code + `"`
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.Contains(line, want) {
			continue
		}
		mark := `"detail":"`
		i := strings.Index(line, mark)
		if i < 0 {
			return "(no detail)"
		}
		rest := line[i+len(mark):]
		end := strings.Index(rest, `"`)
		if end < 0 {
			return rest
		}
		return rest[:end]
	}
	return ""
}
