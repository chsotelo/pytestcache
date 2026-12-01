package pytest

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestLoadPytestConfigPyprojectTOML(t *testing.T) {
	dir := t.TempDir()
	toml := `[project]
name = "demo"

[tool.pytest.ini_options]
addopts = "-n 2 --dist loadfile --import-mode=importlib"
pythonpath = ["src", "."]
`
	if err := os.WriteFile(filepath.Join(dir, "pyproject.toml"), []byte(toml), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := LoadPytestConfig(dir, dir)
	wantAdd := []string{"-n", "2", "--dist", "loadfile", "--import-mode=importlib"}
	if !reflect.DeepEqual(cfg.AddOpts, wantAdd) {
		t.Fatalf("AddOpts = %v, want %v", cfg.AddOpts, wantAdd)
	}
	wantPy := []string{filepath.Join(resolveRealPath(dir), "src"), resolveRealPath(dir)}
	if !reflect.DeepEqual(cfg.PythonPath, wantPy) {
		t.Fatalf("PythonPath = %v, want %v", cfg.PythonPath, wantPy)
	}
}

func TestLoadPytestConfigINI(t *testing.T) {
	dir := t.TempDir()
	ini := `[pytest]
addopts = -q -m "unit"
pythonpath = lib
`
	if err := os.WriteFile(filepath.Join(dir, "pytest.ini"), []byte(ini), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := LoadPytestConfig(dir, dir)
	wantAdd := []string{"-q", "-m", "unit"}
	if !reflect.DeepEqual(cfg.AddOpts, wantAdd) {
		t.Fatalf("AddOpts = %v, want %v", cfg.AddOpts, wantAdd)
	}
	wantPy := []string{filepath.Join(resolveRealPath(dir), "lib")}
	if !reflect.DeepEqual(cfg.PythonPath, wantPy) {
		t.Fatalf("PythonPath = %v, want %v", cfg.PythonPath, wantPy)
	}
}
