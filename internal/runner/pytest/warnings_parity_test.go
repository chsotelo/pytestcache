package pytest

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func extractWarningsSummarySection(out string) string {
	const startMarker = "=============================== warnings summary ==============================="
	const endMarker = "-- Docs: https://docs.pytest.org/en/stable/how-to/capture-warnings.html"
	start := strings.Index(out, startMarker)
	if start < 0 {
		return ""
	}
	end := strings.Index(out[start:], endMarker)
	if end < 0 {
		return strings.TrimSpace(out[start:])
	}
	return strings.TrimSpace(out[start : start+end+len(endMarker)])
}

func normalizeSummaryTimings(s string) string {
	reTime := regexp.MustCompile(`in [0-9]+\.[0-9]{2}s`)
	s = reTime.ReplaceAllString(s, "in 0.00s")
	return s
}

func TestWarningsCauseBreakdownAndParity(t *testing.T) {
	py := filepath.Join("..", "..", "..", "research", "matrix", "py3.13-pytest9.2.0", "bin", "python")
	if _, err := os.Stat(py); err != nil {
		py = findMatrixPython(t, "3.13")
	} else {
		py, _ = filepath.Abs(py)
	}
	if py == "" {
		py = findPython312PlusWithPytest(t)
	}
	if py == "" {
		t.Skip("skipping warnings parity test: no python with pytest found")
	}

	writeAged := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		past := time.Now().Add(-time.Minute)
		_ = os.Chtimes(path, past, past)
	}

	runSuite := func(t *testing.T, files map[string]string, args []string) (plainOut, coldOut, warmOut string, plainCode, coldCode, warmCode int) {
		t.Helper()
		repo := resolveRealPath(t.TempDir())
		for rel, content := range files {
			writeAged(filepath.Join(repo, rel), content)
		}
		plainArgs := append([]string{"-m", "pytest", "-p", "no:cacheprovider", "-rfE"}, args...)
		cmd := exec.Command(py, plainArgs...)
		cmd.Dir = repo
		plainBytes, plainErr := cmd.CombinedOutput()
		plainOut = string(plainBytes)
		if cmd.ProcessState != nil {
			plainCode = cmd.ProcessState.ExitCode()
		} else if plainErr != nil {
			plainCode = 1
		}

		cacheBase := t.TempDir()
		t.Setenv("PYTESTCACHE_DIR", cacheBase)
		t.Setenv("PYTESTCACHE_CONFIG_DIR", t.TempDir())
		t.Setenv("VIRTUAL_ENV", filepath.Dir(filepath.Dir(py)))

		ptcArgs := append([]string{"-p", "no:cacheprovider", "-rfE"}, args...)
		var coldBuf, warmBuf bytes.Buffer
		coldCode, err := New().RunTests(context.Background(), RunOptions{
			WorkDir:      repo,
			Args:         ptcArgs,
			NoRevalidate: true,
			Stdout:       &coldBuf,
			Stderr:       &bytes.Buffer{},
		})
		if err != nil {
			t.Fatalf("cold RunTests error: %v", err)
		}
		warmCode, err = New().RunTests(context.Background(), RunOptions{
			WorkDir:      repo,
			Args:         ptcArgs,
			NoRevalidate: true,
			Stdout:       &warmBuf,
			Stderr:       &bytes.Buffer{},
		})
		if err != nil {
			t.Fatalf("warm RunTests error: %v", err)
		}
		return plainOut, coldBuf.String(), warmBuf.String(), plainCode, coldCode, warmCode
	}

	t.Run("1_child_issue_config_time_and_sessionfinish_exact_parity", func(t *testing.T) {
		files := map[string]string{
			"pyproject.toml": "[tool.pytest.ini_options]\ntestpaths = [\"tests\"]\n",
			"tests/sub/conftest.py": `import warnings

def pytest_configure(config):
    config.issue_config_time_warning(UserWarning("subdir-config-time"), stacklevel=1)

def pytest_sessionfinish(session, exitstatus):
    warnings.warn("sessionfinish-warn", UserWarning)
`,
			"tests/sub/test_one.py": `import warnings
def test_one():
    warnings.warn("test-warn", UserWarning)
    assert True
`,
		}
		plainOut, coldOut, warmOut, _, _, _ := runSuite(t, files, nil)
		for _, want := range []string{"1 passed, 3 warnings", "subdir-config-time", "test-warn", "sessionfinish-warn"} {
			if !strings.Contains(plainOut, want) {
				t.Fatalf("plain missing %q:\n%s", want, plainOut)
			}
			if !strings.Contains(coldOut, want) {
				t.Fatalf("cold missing %q:\n%s", want, coldOut)
			}
			if !strings.Contains(warmOut, want) {
				t.Fatalf("warm missing %q:\n%s", want, warmOut)
			}
		}
		if extractWarningsSummarySection(plainOut) != extractWarningsSummarySection(warmOut) {
			t.Fatalf("warnings summary mismatch plain vs warm:\nPLAIN:\n%s\nWARM:\n%s",
				extractWarningsSummarySection(plainOut), extractWarningsSummarySection(warmOut))
		}
	})

	t.Run("2_root_conftest_no_dup_sessionfinish_deterministic", func(t *testing.T) {
		files := map[string]string{
			"pyproject.toml": "[tool.pytest.ini_options]\ntestpaths = [\"tests\"]\n",
			"conftest.py": `import warnings
warnings.warn("root-conftest-import", UserWarning)

def pytest_configure(config):
    config.issue_config_time_warning(UserWarning("root-issue-config-warn"), stacklevel=1)

def pytest_collection_modifyitems(session, config, items):
    if items:
        warnings.warn("root-modifyitems", UserWarning)

def pytest_sessionfinish(session, exitstatus):
    warnings.warn("root-sessionfinish", UserWarning)
`,
			"tests/test_a.py": "def test_a(): assert True\n",
			"tests/test_b.py": "def test_b(): assert True\n",
		}
		plainOut, coldOut, warmOut, _, _, _ := runSuite(t, files, nil)
		// root-sessionfinish must appear once, not once per forked child.
		if cnt := strings.Count(coldOut, "UserWarning: root-sessionfinish"); cnt != 1 {
			t.Fatalf("expected 1 root-sessionfinish on cold, got %d:\n%s", cnt, coldOut)
		}
		if cnt := strings.Count(warmOut, "UserWarning: root-sessionfinish"); cnt != 1 {
			t.Fatalf("expected 1 root-sessionfinish on warm, got %d:\n%s", cnt, warmOut)
		}
		// Per-file collection hook runs once per isolated file child -> 5 warnings deterministic cold == warm (vs 4 in single-process pytest).
		if !strings.Contains(plainOut, "2 passed, 4 warnings") || !strings.Contains(coldOut, "2 passed, 5 warnings") || !strings.Contains(warmOut, "2 passed, 5 warnings") {
			t.Fatalf("unexpected counts plain/cold/warm:\nPLAIN:\n%s\nCOLD:\n%s\nWARM:\n%s", plainOut, coldOut, warmOut)
		}
	})

	t.Run("3_collection_warning_empty_and_deselected_exact_parity", func(t *testing.T) {
		files := map[string]string{
			"pyproject.toml": "[tool.pytest.ini_options]\ntestpaths = [\"tests\"]\nmarkers = [\"fast: fast\"]\n",
			"tests/test_init_with_test.py": `import pytest
class TestNotCollected:
    def __init__(self):
        pass

@pytest.mark.fast
def test_ok():
    assert True
`,
			"tests/test_init_only.py": `class TestOnlyInit:
    def __init__(self):
        pass
`,
			"tests/test_deselected_import.py": `import warnings
warnings.warn("imported-before-deselect", UserWarning)
def test_slow():
    assert True
`,
		}
		plainOut, coldOut, warmOut, _, _, _ := runSuite(t, files, []string{"-m", "fast"})
		if !strings.Contains(plainOut, "3 warnings") || !strings.Contains(coldOut, "1 passed, 3 warnings") || !strings.Contains(warmOut, "1 passed, 3 warnings") {
			t.Fatalf("uncollected/deselected warning count mismatch:\nPLAIN:\n%s\nCOLD:\n%s\nWARM:\n%s", plainOut, coldOut, warmOut)
		}
		if extractWarningsSummarySection(plainOut) != extractWarningsSummarySection(warmOut) {
			t.Fatalf("uncollected/deselected summary mismatch:\nPLAIN:\n%s\nWARM:\n%s",
				extractWarningsSummarySection(plainOut), extractWarningsSummarySection(warmOut))
		}
	})

	t.Run("4_failing_and_errored_files_preserve_warnings_cold_and_mixed", func(t *testing.T) {
		files := map[string]string{
			"pyproject.toml": "[tool.pytest.ini_options]\ntestpaths = [\"tests\"]\n",
			"tests/test_pass.py": `import warnings
def test_pass():
    warnings.warn("from-passing-file", UserWarning)
    assert True
`,
			"tests/test_fail.py": `import warnings
def test_fail():
    warnings.warn("from-failing-file", UserWarning)
    assert False
`,
			"tests/test_err.py": `import warnings, pytest
@pytest.fixture
def bad():
    warnings.warn("from-setup-error-file", UserWarning)
    raise RuntimeError("boom")

def test_err(bad):
    assert True
`,
		}
		plainOut, coldOut, warmOut, plainCode, coldCode, warmCode := runSuite(t, files, nil)
		if plainCode != 1 || coldCode != 1 || warmCode != 1 {
			t.Fatalf("exit codes mismatch plain=%d cold=%d warm=%d", plainCode, coldCode, warmCode)
		}
		for _, tag := range []string{"1 failed, 1 passed, 3 warnings, 1 error", "from-passing-file", "from-failing-file", "from-setup-error-file"} {
			if !strings.Contains(plainOut, tag) || !strings.Contains(coldOut, tag) || !strings.Contains(warmOut, tag) {
				t.Fatalf("missing %q in plain/cold/warm:\nPLAIN:\n%s\nCOLD:\n%s\nWARM:\n%s", tag, plainOut, coldOut, warmOut)
			}
		}
		if !strings.Contains(warmOut, "[ptc: 1 cached + 2 run]") {
			t.Fatalf("expected 1 cached + 2 run on warm:\n%s", warmOut)
		}
	})

	t.Run("5_per_process_dedup_once_filter_deterministic", func(t *testing.T) {
		files := map[string]string{
			"pyproject.toml": "[tool.pytest.ini_options]\npythonpath = [\".\"]\ntestpaths = [\"tests\"]\nfilterwarnings = [\"once::DeprecationWarning\"]\n",
			"deprecated_mod.py": `import warnings
warnings.warn("mod-import-time", DeprecationWarning)
def fn():
    warnings.warn("fn-once-filter", DeprecationWarning)
`,
			"tests/test_1.py": "import deprecated_mod\ndef test_1(): deprecated_mod.fn()\n",
			"tests/test_2.py": "import deprecated_mod\ndef test_2(): deprecated_mod.fn()\n",
			"tests/test_3.py": "import deprecated_mod\ndef test_3(): deprecated_mod.fn()\n",
		}
		plainOut, coldOut, warmOut, _, _, _ := runSuite(t, files, nil)
		if !strings.Contains(plainOut, "3 passed, 4 warnings") {
			t.Fatalf("unexpected plain output:\n%s", plainOut)
		}
		// Under per-file process isolation, post-fork module import runs in each child -> 6 warnings deterministically cold == warm.
		if !strings.Contains(coldOut, "3 passed, 6 warnings") || !strings.Contains(warmOut, "3 passed, 6 warnings") {
			t.Fatalf("cold and warm must match deterministically:\nCOLD:\n%s\nWARM:\n%s", coldOut, warmOut)
		}
		if extractWarningsSummarySection(coldOut) != extractWarningsSummarySection(warmOut) {
			t.Fatalf("cold vs warm warnings summary mismatch:\nCOLD:\n%s\nWARM:\n%s",
				extractWarningsSummarySection(coldOut), extractWarningsSummarySection(warmOut))
		}
	})

	t.Run("6_collapsed_ge10_warnings_summary_text_parity_with_rw", func(t *testing.T) {
		files := map[string]string{
			"pyproject.toml": "[tool.pytest.ini_options]\npythonpath = [\".\"]\ntestpaths = [\"tests\"]\nfilterwarnings = [\"always\"]\n",
			"helper.py": `import warnings
def emit():
    warnings.warn("repeated-msg", UserWarning)
`,
			"tests/test_many_a.py": `from helper import emit
def test_a1(): emit()
def test_a2(): emit()
def test_a3(): emit()
def test_a4(): emit()
def test_a5(): emit()
def test_a6(): emit()
`,
			"tests/test_many_b.py": `from helper import emit
def test_b1(): emit()
def test_b2(): emit()
def test_b3(): emit()
def test_b4(): emit()
def test_b5(): emit()
def test_b6(): emit()
`,
		}
		plainOut, coldOut, warmOut, _, _, _ := runSuite(t, files, []string{"-r", "w"})
		for _, want := range []string{"12 passed, 12 warnings", "tests/test_many_a.py: 6 warnings", "tests/test_many_b.py: 6 warnings"} {
			if !strings.Contains(plainOut, want) || !strings.Contains(coldOut, want) || !strings.Contains(warmOut, want) {
				t.Fatalf("missing %q in collapsed warnings:\nPLAIN:\n%s\nCOLD:\n%s\nWARM:\n%s", want, plainOut, coldOut, warmOut)
			}
		}
		if extractWarningsSummarySection(plainOut) != extractWarningsSummarySection(warmOut) {
			t.Fatalf("collapsed >=10 warnings summary text mismatch plain vs warm:\nPLAIN:\n%s\nWARM:\n%s",
				extractWarningsSummarySection(plainOut), extractWarningsSummarySection(warmOut))
		}
	})

	t.Run("7_W_error_and_filterwarnings_error_outcome_parity", func(t *testing.T) {
		// 7a. filterwarnings = ["error"] in pyproject.toml (cached by ptc)
		filesCfg := map[string]string{
			"pyproject.toml": "[tool.pytest.ini_options]\ntestpaths = [\"tests\"]\nfilterwarnings = [\"error\"]\n",
			"tests/test_warn_err.py": `import warnings
def test_turns_into_error():
    warnings.warn("must fail under filterwarnings=error", UserWarning)
`,
			"tests/test_clean.py": "def test_clean(): assert True\n",
		}
		plainOut, coldOut, warmOut, plainCode, coldCode, warmCode := runSuite(t, filesCfg, nil)
		if plainCode != 1 || coldCode != 1 || warmCode != 1 {
			t.Fatalf("filterwarnings=error exit codes mismatch: plain=%d cold=%d warm=%d", plainCode, coldCode, warmCode)
		}
		for _, out := range []string{plainOut, coldOut, warmOut} {
			if !strings.Contains(out, "FAILED tests/test_warn_err.py::test_turns_into_error") || !strings.Contains(out, "1 failed, 1 passed") {
				t.Fatalf("filterwarnings=error outcome mismatch:\n%s", out)
			}
		}

		// 7b. CLI -W error without filterwarnings config (passthrough -> exact plain pytest outcomes)
		filesCLI := map[string]string{
			"pyproject.toml": "[tool.pytest.ini_options]\ntestpaths = [\"tests\"]\n",
			"tests/test_warn_err.py": `import warnings
def test_turns_into_error():
    warnings.warn("must fail under -W error", UserWarning)
`,
			"tests/test_clean.py": "def test_clean(): assert True\n",
		}
		plainW, coldW, warmW, plainWC, coldWC, warmWC := runSuite(t, filesCLI, []string{"-W", "error"})
		if plainWC != 1 || coldWC != 1 || warmWC != 1 {
			t.Fatalf("-W error exit codes mismatch: plain=%d cold=%d warm=%d", plainWC, coldWC, warmWC)
		}
		for _, out := range []string{plainW, coldW, warmW} {
			if !strings.Contains(out, "FAILED tests/test_warn_err.py::test_turns_into_error") || !strings.Contains(out, "1 failed, 1 passed") {
				t.Fatalf("-W error outcome mismatch:\n%s", out)
			}
		}
		_ = normalizeSummaryTimings(plainW)
	})
}
