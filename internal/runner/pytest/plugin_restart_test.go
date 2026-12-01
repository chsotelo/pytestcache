package pytest

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
)

// TestZygoteRestartOnceMatchesPerFileRestart compares executedFuncs of one
// child file with the per-file restart still enabled and with it disabled.
// A zygote child runs one file, so restarting after the fork is enough; the
// recorded functions must be the same set.
func TestZygoteRestartOnceMatchesPerFileRestart(t *testing.T) {
	py := pythonWithPytest(t)
	dir := t.TempDir()
	if err := materializePlugin(dir); err != nil {
		t.Fatal(err)
	}
	proj := t.TempDir()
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
	write("pkg/mod.py", "def used():\n    return 1\n\ndef unused():\n    return 2\n")
	write("tests/test_one.py", "from pkg.mod import used\n\ndef test_one():\n    assert used() == 1\n")

	once := collectExecuted(t, py, dir, proj, "")
	perFile := collectExecuted(t, py, dir, proj, "1")
	if !reflect.DeepEqual(once, perFile) {
		t.Fatalf("executedFuncs differ\nonce:    %#v\nperFile: %#v", once, perFile)
	}
	if len(once) == 0 {
		t.Fatal("expected at least the test function in executedFuncs")
	}
}

func collectExecuted(t *testing.T, py, pluginDir, proj, perFile string) []map[string]any {
	t.Helper()
	rec := t.TempDir()
	cmd := exec.Command(py, "-m", "pytest", "-p", "ptc_plugin", "-q", "tests/test_one.py")
	cmd.Dir = proj
	cmd.Env = append(os.Environ(),
		"PYTHONPATH="+pluginDir,
		"PTC_MODE=shared",
		"PTC_RECORD_DIR="+rec,
		"PTC_REPO_ROOT="+proj,
		"PTC_PROJECT_ROOT="+proj,
		"PTC_RESTART_PER_FILE="+perFile,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("pytest failed: %v\n%s", err, out)
	}
	entries, err := os.ReadDir(rec)
	if err != nil {
		t.Fatal(err)
	}
	var funcs []map[string]any
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".json" {
			continue
		}
		data, err := os.ReadFile(filepath.Join(rec, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		var rec map[string]any
		if err := json.Unmarshal(data, &rec); err != nil {
			continue
		}
		raw, _ := rec["executedFuncs"].([]any)
		for _, item := range raw {
			m, _ := item.(map[string]any)
			if m != nil {
				funcs = append(funcs, m)
			}
		}
	}
	return funcs
}
