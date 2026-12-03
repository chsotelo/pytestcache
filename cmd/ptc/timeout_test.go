package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// pytest-timeout is not in the matrix venvs. Install it in the interpreter
// this test selects (PTC_E2E_VENV, else the first matrix venv that imports
// pytest) before running it. The missing-plugin case builds its own venv.
func TestTimeoutOptionServed(t *testing.T) {
	venvDir, venvPy := timeoutVenv(t)
	if out, err := exec.Command(venvPy, "-c", "import pytest_timeout").CombinedOutput(); err != nil {
		t.Skipf("skipping timeout e2e: pytest-timeout is not importable in %s (%v)\n%s\ninstall it there and rerun", venvPy, err, out)
	}
	_, ptcBin, _ := installTransparentLayout(t)
	userCfg := noRevalidateConfigDir(t)

	writeProj := func(t *testing.T, ini, testSrc string) string {
		t.Helper()
		proj := t.TempDir()
		writeAgedFile(t, filepath.Join(proj, "pytest.ini"), ini)
		writeAgedFile(t, filepath.Join(proj, "tests", "test_t.py"), testSrc)
		return proj
	}
	fast := "import time\ndef test_fast():\n    time.sleep(0.05)\n    assert True\n"
	envFor := func(cacheDir string) []string {
		return e2eEnv(venvDir, cacheDir, userCfg, nil)
	}

	t.Run("ini_addopts_cached_and_doctor_served", func(t *testing.T) {
		proj := writeProj(t, "[pytest]\naddopts = -m \"not live\" --timeout=30\n", "def test_ok():\n    assert True\n")
		env := envFor(t.TempDir())
		out1, code1 := runCmd(t, ptcBin, []string{"pytest"}, proj, env)
		if code1 != 0 || !strings.Contains(out1, "[ptc: 0 cached + 1 run]") {
			t.Fatalf("first run (code=%d):\n%s", code1, out1)
		}
		out2, code2 := runCmd(t, ptcBin, []string{"pytest"}, proj, env)
		if code2 != 0 || !strings.Contains(out2, "[ptc: 1 cached + 0 run]") {
			t.Fatalf("second run (code=%d):\n%s", code2, out2)
		}
		doc, docCode := runCmd(t, ptcBin, []string{"doctor"}, proj, env)
		if docCode != 0 || !strings.Contains(doc, "bare pytest: served [ok]") {
			t.Fatalf("doctor (code=%d):\n%s", docCode, doc)
		}
	})

	t.Run("sleep_past_timeout_matches_plain_and_is_not_cached", func(t *testing.T) {
		src := "import time\ndef test_hangs():\n    time.sleep(5)\n"
		proj := writeProj(t, "[pytest]\n", src)
		plainEnv := envFor(t.TempDir())
		plainOut, plainCode := runCmd(t, venvPy, []string{"-m", "pytest", "--timeout=1"}, proj, plainEnv)
		ptcEnv := envFor(t.TempDir())
		ptcOut, ptcCode := runCmd(t, ptcBin, []string{"pytest", "--timeout=1"}, proj, ptcEnv)
		if ptcCode != plainCode || ptcCode == 0 {
			t.Fatalf("exit ptc=%d plain=%d\nptc:\n%s\nplain:\n%s", ptcCode, plainCode, ptcOut, plainOut)
		}
		if !strings.Contains(ptcOut, "Failed") && !strings.Contains(ptcOut, "failed") {
			t.Fatalf("ptc output has no failure:\n%s", ptcOut)
		}
		again, againCode := runCmd(t, ptcBin, []string{"pytest", "--timeout=1"}, proj, ptcEnv)
		if againCode != ptcCode || strings.Contains(again, "(cached)") {
			t.Fatalf("timed-out file must rerun (code=%d):\n%s", againCode, again)
		}
	})

	t.Run("changing_timeout_reruns_and_back_hits", func(t *testing.T) {
		proj := writeProj(t, "[pytest]\n", fast)
		env := envFor(t.TempDir())
		if out, code := runCmd(t, ptcBin, []string{"pytest", "--timeout=30"}, proj, env); code != 0 || !strings.Contains(out, "[ptc: 0 cached + 1 run]") {
			t.Fatalf("warm 30 (code=%d):\n%s", code, out)
		}
		if out, code := runCmd(t, ptcBin, []string{"pytest", "--timeout=5"}, proj, env); code != 0 || !strings.Contains(out, "[ptc: 0 cached + 1 run]") {
			t.Fatalf("timeout 5 must rerun (code=%d):\n%s", code, out)
		}
		if out, code := runCmd(t, ptcBin, []string{"pytest", "--timeout=30"}, proj, env); code != 0 || !strings.Contains(out, "[ptc: 1 cached + 0 run]") {
			t.Fatalf("back to 30 must hit (code=%d):\n%s", code, out)
		}
	})
}

func TestTimeoutWithoutPluginPassesThrough(t *testing.T) {
	py3, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not found")
	}
	venvDir := filepath.Join(t.TempDir(), "venv")
	if out, err := exec.Command(py3, "-m", "venv", venvDir).CombinedOutput(); err != nil {
		t.Skipf("venv failed: %v\n%s", err, out)
	}
	venvPy := filepath.Join(venvDir, "bin", "python")
	if out, err := exec.Command(venvPy, "-m", "pip", "install", "--quiet", "pytest").CombinedOutput(); err != nil {
		t.Skipf("pip install pytest failed: %v\n%s", err, out)
	}
	if exec.Command(venvPy, "-c", "import pytest_timeout").Run() == nil {
		t.Skip("fresh venv imported pytest-timeout; cannot test the missing-plugin case")
	}
	_, ptcBin, _ := installTransparentLayout(t)
	userCfg := noRevalidateConfigDir(t)
	proj := t.TempDir()
	writeAgedFile(t, filepath.Join(proj, "pytest.ini"), "[pytest]\naddopts = --timeout=30\n")
	writeAgedFile(t, filepath.Join(proj, "tests", "test_ok.py"), "def test_ok():\n    assert True\n")
	cacheDir := t.TempDir()
	env := e2eEnv(venvDir, cacheDir, userCfg, nil)

	plainOut, plainCode := runCmd(t, venvPy, []string{"-m", "pytest"}, proj, env)
	out, code := runCmd(t, ptcBin, []string{"pytest"}, proj, env)
	if code != plainCode || code != 4 {
		t.Fatalf("exit ptc=%d plain=%d\nptc:\n%s\nplain:\n%s", code, plainCode, out, plainOut)
	}
	if !strings.Contains(out, "unrecognized arguments: --timeout=30") || !strings.Contains(plainOut, "unrecognized arguments: --timeout=30") {
		t.Fatalf("usage error must match plain pytest\nptc:\n%s\nplain:\n%s", out, plainOut)
	}
	if strings.Contains(out, "[ptc:") {
		t.Fatalf("passthrough must not cache:\n%s", out)
	}
	logData, err := os.ReadFile(filepath.Join(cacheDir, "runs.jsonl"))
	if err != nil {
		t.Fatalf("read run log: %v", err)
	}
	var row string
	for _, line := range strings.Split(string(logData), "\n") {
		if strings.Contains(line, `"mode":"passthrough"`) {
			row = line
		}
	}
	if row == "" || !strings.Contains(row, "pytest-timeout") || !strings.Contains(row, `"passthrough_reason"`) {
		t.Fatalf("run log row must be a passthrough naming pytest-timeout:\n%s", logData)
	}
	doc, docCode := runCmd(t, ptcBin, []string{"doctor"}, proj, env)
	if docCode != 0 || !strings.Contains(doc, "requires pytest-timeout (not installed)") {
		t.Fatalf("doctor reason (code=%d):\n%s", docCode, doc)
	}

	// Unsupported option: the runner decides before it inspects the environment,
	// and that decision must land in the same field.
	covProj := t.TempDir()
	writeAgedFile(t, filepath.Join(covProj, "pytest.ini"), "[pytest]\naddopts = --cov=mypkg\n")
	writeAgedFile(t, filepath.Join(covProj, "tests", "test_ok.py"), "def test_ok():\n    assert True\n")
	covCache := t.TempDir()
	if _, covCode := runCmd(t, ptcBin, []string{"pytest"}, covProj, e2eEnv(venvDir, covCache, userCfg, nil)); covCode == 0 {
		t.Fatal("unsupported --cov must not be served")
	}
	covLog, err := os.ReadFile(filepath.Join(covCache, "runs.jsonl"))
	if err != nil {
		t.Fatalf("read cov run log: %v", err)
	}
	covRow := ""
	for _, line := range strings.Split(string(covLog), "\n") {
		if strings.Contains(line, `"mode":"passthrough"`) {
			covRow = line
		}
	}
	if !strings.Contains(covRow, `"passthrough_reason"`) || !strings.Contains(covRow, "--cov=mypkg") || !strings.Contains(covRow, "pytest.ini addopts") {
		t.Fatalf("unsupported-option row:\n%s", covLog)
	}
}

func timeoutVenv(t *testing.T) (string, string) {
	t.Helper()
	if ext := strings.TrimSpace(os.Getenv("PTC_E2E_VENV")); ext != "" {
		abs, err := filepath.Abs(ext)
		if err != nil {
			t.Fatal(err)
		}
		return abs, filepath.Join(abs, "bin", "python")
	}
	dir, py, _ := findMatrixVenv(false)
	if dir == "" {
		t.Skip("no matrix venv with pytest")
	}
	return dir, py
}
