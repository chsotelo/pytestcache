package pytest

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
)

const envLongTests = "PTC_LONG_TESTS"

var (
	sharedTestVenvMu  sync.Mutex
	sharedTestVenvDir string

	sharedPytestOnce sync.Once
	sharedPytestBin  string
	sharedPytestSkip string

	sharedPy312Once sync.Once
	sharedPy312Bin  string

	sharedMatrixMu    sync.Mutex
	sharedMatrixCache = map[string]string{}
)

func TestMain(m *testing.M) {
	code := m.Run()
	sharedTestVenvMu.Lock()
	dir := sharedTestVenvDir
	sharedTestVenvDir = ""
	sharedTestVenvMu.Unlock()
	if dir != "" {
		_ = os.RemoveAll(dir)
	}
	os.Exit(code)
}

func longTestsEnabled() bool {
	v := strings.TrimSpace(os.Getenv(envLongTests))
	return v == "1" || strings.EqualFold(v, "true")
}

func requireLongTests(t *testing.T) {
	t.Helper()
	if !longTestsEnabled() {
		t.Skipf("skipping long scenario test (set %s=1 to run)", envLongTests)
	}
}

func canImportPytest(pyBin string) bool {
	return pyBin != "" && exec.Command(pyBin, "-c", "import pytest").Run() == nil
}

func pythonMinorIf312Plus(pyBin string) bool {
	if pyBin == "" {
		return false
	}
	out, err := exec.Command(pyBin, "-c", "import sys, pytest; print('%d.%d' % sys.version_info[:2])").Output()
	if err != nil {
		return false
	}
	parts := strings.Split(strings.TrimSpace(string(out)), ".")
	if len(parts) != 2 {
		return false
	}
	maj, err1 := strconv.Atoi(parts[0])
	min, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil {
		return false
	}
	return maj > 3 || (maj == 3 && min >= 12)
}

func findMatrixPython(t *testing.T, majorMinor string) string {
	t.Helper()
	sharedMatrixMu.Lock()
	if cached, ok := sharedMatrixCache[majorMinor]; ok {
		sharedMatrixMu.Unlock()
		return cached
	}
	sharedMatrixMu.Unlock()

	pattern := filepath.Join("..", "..", "..", "research", "matrix", "py"+majorMinor+"-pytest*", "bin", "python")
	matches, err := filepath.Glob(pattern)
	found := ""
	if err == nil {
		for _, m := range matches {
			abs, aerr := filepath.Abs(m)
			if aerr != nil {
				abs = m
			}
			if canImportPytest(abs) {
				found = abs
				break
			}
		}
	}

	sharedMatrixMu.Lock()
	sharedMatrixCache[majorMinor] = found
	sharedMatrixMu.Unlock()
	return found
}

// ensureSharedPytestPython resolves or provisions one pytest-capable Python
// interpreter per test binary. It prefers PTC_E2E_VENV, research/matrix venvs,
// and python3 on PATH, falling back to a single shared venv cleaned up by TestMain.
func ensureSharedPytestPython() (string, string) {
	sharedPytestOnce.Do(func() {
		if ext := strings.TrimSpace(os.Getenv("PTC_E2E_VENV")); ext != "" {
			cand := filepath.Join(ext, "bin", "python")
			if canImportPytest(cand) {
				sharedPytestBin = cand
				return
			}
		}
		for _, mm := range []string{"3.13", "3.12", "3.14", "3.15", "3.11", "3.10", "3.9"} {
			pattern := filepath.Join("..", "..", "..", "research", "matrix", "py"+mm+"-pytest*", "bin", "python")
			if matches, err := filepath.Glob(pattern); err == nil {
				for _, m := range matches {
					abs, aerr := filepath.Abs(m)
					if aerr != nil {
						abs = m
					}
					if canImportPytest(abs) {
						sharedPytestBin = abs
						return
					}
				}
			}
		}
		py, err := exec.LookPath("python3")
		if err != nil {
			sharedPytestSkip = "python3 not on PATH: " + err.Error()
			return
		}
		if canImportPytest(py) {
			sharedPytestBin = py
			return
		}
		venvDir, err := os.MkdirTemp("", "ptc-pytest-test-venv-*")
		if err != nil {
			sharedPytestSkip = "create shared test venv dir: " + err.Error()
			return
		}
		sharedTestVenvMu.Lock()
		sharedTestVenvDir = venvDir
		sharedTestVenvMu.Unlock()

		if out, err := exec.Command(py, "-m", "venv", venvDir).CombinedOutput(); err != nil {
			sharedPytestSkip = "python3 has no pytest and venv failed: " + err.Error() + "\n" + string(out)
			return
		}
		venvPy := filepath.Join(venvDir, "bin", "python")
		pip := exec.Command(venvPy, "-m", "pip", "install", "--quiet", "pytest")
		if out, err := pip.CombinedOutput(); err != nil {
			sharedPytestSkip = "python3 has no pytest and pip install pytest failed: " + err.Error() + "\n" + string(out)
			return
		}
		if !canImportPytest(venvPy) {
			sharedPytestSkip = "python3 has no pytest and the shared venv interpreter still cannot import it"
			return
		}
		sharedPytestBin = venvPy
	})
	return sharedPytestBin, sharedPytestSkip
}

func pythonWithPytest(t *testing.T) string {
	t.Helper()
	py, skipReason := ensureSharedPytestPython()
	if py == "" {
		t.Skip(skipReason)
	}
	return py
}

func findPython312PlusWithPytest(t *testing.T) string {
	t.Helper()
	sharedPy312Once.Do(func() {
		if ext := strings.TrimSpace(os.Getenv("PTC_E2E_VENV")); ext != "" {
			cand := filepath.Join(ext, "bin", "python")
			if pythonMinorIf312Plus(cand) {
				sharedPy312Bin = cand
				return
			}
		}
		for _, mm := range []string{"3.13", "3.12", "3.14", "3.15"} {
			if p := findMatrixPython(t, mm); p != "" {
				sharedPy312Bin = p
				return
			}
		}
		for _, cand := range []string{"python3.14", "python3.13", "python3.12", "python3"} {
			bin, err := exec.LookPath(cand)
			if err != nil {
				continue
			}
			if pythonMinorIf312Plus(bin) {
				sharedPy312Bin = bin
				return
			}
		}
		if py, _ := ensureSharedPytestPython(); pythonMinorIf312Plus(py) {
			sharedPy312Bin = py
		}
	})
	return sharedPy312Bin
}

func TestSharedPytestPythonAndLongTestsGate(t *testing.T) {
	p1 := pythonWithPytest(t)
	p2 := pythonWithPytest(t)
	if p1 == "" || p1 != p2 {
		t.Fatalf("expected repeated pythonWithPytest calls to share one path, got %q and %q", p1, p2)
	}
	if sharedTestVenvDir != "" && !strings.HasPrefix(p1, sharedTestVenvDir) {
		t.Fatalf("expected shared venv path under %q, got %q", sharedTestVenvDir, p1)
	}

	t.Setenv(envLongTests, "")
	if longTestsEnabled() {
		t.Fatalf("expected longTestsEnabled()=false when %s is unset", envLongTests)
	}
	t.Setenv(envLongTests, "1")
	if !longTestsEnabled() {
		t.Fatalf("expected longTestsEnabled()=true when %s=1", envLongTests)
	}
}
