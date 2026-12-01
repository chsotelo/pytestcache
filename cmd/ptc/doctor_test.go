package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chsotelo/pytestcache/internal/config"
	"github.com/chsotelo/pytestcache/internal/integrate"
	"github.com/chsotelo/pytestcache/internal/runner/pytest"
)

func doctorSceneWithHook(t *testing.T, hookBytes []byte, env map[string]string) doctorScene {
	t.Helper()
	prefix := t.TempDir()
	ptcBin := filepath.Join(prefix, "bin", "ptc")
	if hookBytes != nil {
		hp := integrate.HookPath(ptcBin)
		if err := os.MkdirAll(filepath.Dir(hp), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(hp, hookBytes, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return doctorScene{
		ptcBinary: ptcBin,
		getenv:    func(k string) string { return env[k] },
		probeHook: func(pyBin, hookDir string, active bool) (string, error) {
			return filepath.Join(hookDir, integrate.HookFile), nil
		},
	}
}

func TestDoctorInstallChecks(t *testing.T) {
	// 1. Not installed -> warn only (e.g. --no-integrations or dev checkout), no FAIL.
	sUninstalled := doctorSceneWithHook(t, nil, map[string]string{})
	checks := collectInstallDoctorChecks(sUninstalled, pytest.DoctorReport{PythonBin: "/usr/bin/python3"})
	for _, c := range checks {
		if c.level == doctorFail {
			t.Fatalf("uninstalled scene should not fail, got %+v", c)
		}
	}

	// 2. Installed and active in PYTHONPATH -> all OK.
	envActive := map[string]string{}
	sActive := doctorSceneWithHook(t, integrate.HookSource(), envActive)
	hookDir := integrate.HookDir(sActive.ptcBinary)
	envActive["PYTHONPATH"] = hookDir
	envActive[integrate.EnvHookDir] = hookDir
	checks = collectInstallDoctorChecks(sActive, pytest.DoctorReport{PythonBin: "/usr/bin/python3"})
	for _, c := range checks {
		if c.level != doctorOK {
			t.Fatalf("expected all OK for active install, got %+v", c)
		}
	}

	// 3. Stale hook file -> FAIL with one-line fix.
	sStale := doctorSceneWithHook(t, []byte("# old\n"), map[string]string{"PYTHONPATH": hookDir})
	if c := checkHookFile(sStale); c.level != doctorFail || c.fix == "" {
		t.Fatalf("stale hook must fail with fix, got %+v", c)
	}

	// 4. PTC_HOOK_DIR set without PYTHONPATH -> FAIL with one-line fix.
	sMissingPP := doctorSceneWithHook(t, integrate.HookSource(), map[string]string{
		integrate.EnvHookDir: integrate.HookDir(sActive.ptcBinary),
	})
	if c := checkTransparentMode(sMissingPP); c.level != doctorFail || c.fix == "" {
		t.Fatalf("PTC_HOOK_DIR missing from PYTHONPATH must fail with fix, got %+v", c)
	}

	// 5. Shadowed sitecustomize.py -> FAIL with one-line fix.
	sShadow := doctorSceneWithHook(t, integrate.HookSource(), map[string]string{
		"PYTHONPATH": hookDir,
	})
	sShadow.probeHook = func(pyBin, hd string, active bool) (string, error) {
		return "/other/sitecustomize.py", nil
	}
	if c := checkPythonHookImportable(sShadow, pytest.DoctorReport{PythonBin: "/usr/bin/python3"}); c.level != doctorFail || !strings.Contains(c.detail, "shadowed") || c.fix == "" {
		t.Fatalf("shadowed hook must fail with fix, got %+v", c)
	}

	// 6. PTC_DISABLE=1 -> warn (not fail).
	sDisabled := doctorSceneWithHook(t, integrate.HookSource(), map[string]string{
		config.EnvDisable: "1",
		"PYTHONPATH":      hookDir,
	})
	if c := checkTransparentMode(sDisabled); c.level != doctorWarn {
		t.Fatalf("PTC_DISABLE=1 should be warn, got %+v", c)
	}
}

func TestDoctorCLIEndToEndWithInstalledHook(t *testing.T) {
	venvDir, venvPy, _ := findMatrixVenv(false)
	if venvDir == "" {
		py3, err := exec.LookPath("python3")
		if err != nil {
			t.Skip("no python3 available")
		}
		if exec.Command(py3, "-c", "import pytest").Run() != nil {
			t.Skip("no python3 with pytest available")
		}
		venvPy = py3
	}

	prefix := t.TempDir()
	ptcBin := filepath.Join(prefix, "bin", "ptc")
	if err := os.MkdirAll(filepath.Dir(ptcBin), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("go", "build", "-ldflags", "-X main.version=v9.9.9-test", "-o", ptcBin, ".").CombinedOutput(); err != nil {
		t.Fatalf("go build ptc: %v\n%s", err, out)
	}

	// Verify ptc version prints injected version.
	verOut, verCode := runCmd(t, ptcBin, []string{"version"}, prefix, nil)
	if verCode != 0 || strings.TrimSpace(verOut) != "ptc v9.9.9-test" {
		t.Fatalf("unexpected ptc version output: code=%d out=%q", verCode, verOut)
	}

	hookDir := integrate.HookDir(ptcBin)
	hookPath := integrate.HookPath(ptcBin)
	if err := os.MkdirAll(hookDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hookPath, integrate.HookSource(), 0o644); err != nil {
		t.Fatal(err)
	}

	proj := t.TempDir()
	if err := os.MkdirAll(filepath.Join(proj, "tests"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proj, "tests", "test_ok.py"), []byte("def test_ok():\n    assert True\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cacheDir := t.TempDir()
	env := append(os.Environ(),
		"PYTESTCACHE_DIR="+cacheDir,
		"PYTESTCACHE_CONFIG_DIR="+t.TempDir(),
		"PTC_HOOK_DIR="+hookDir,
		"PYTHONPATH="+hookDir,
	)
	if venvDir != "" {
		env = append(env, "VIRTUAL_ENV="+venvDir)
	} else {
		env = append(env, "PTC_PYTHON="+venvPy)
	}

	out, code := runCmd(t, ptcBin, []string{"doctor"}, proj, env)
	if code != 0 {
		t.Fatalf("ptc doctor failed (code=%d):\n%s", code, out)
	}
	for _, want := range []string{
		"v9.9.9-test",
		"transparent: active in this shell",
		"python hook: importable",
		"verdict: compatible",
		"bare pytest: served [ok]",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("doctor output missing %q:\n%s", want, out)
		}
	}

	// Verify ptc doctor explains why bare `pytest` is NOT served for each config source and PYTEST_ADDOPTS.
	unsupportedCases := []struct {
		name     string
		cfgFile  string
		cfgBody  string
		extraEnv string
		wantOpt  string
		wantSrc  string
	}{
		{
			name:    "pyproject_toml",
			cfgFile: "pyproject.toml",
			cfgBody: "[tool.pytest.ini_options]\naddopts = \"--cov=mypkg -q\"\n",
			wantOpt: `"--cov=mypkg"`,
			wantSrc: "pyproject.toml addopts",
		},
		{
			name:    "pytest_ini",
			cfgFile: "pytest.ini",
			cfgBody: "[pytest]\naddopts = -k test_ok\n",
			wantOpt: `"-k"`,
			wantSrc: "pytest.ini addopts",
		},
		{
			name:    "setup_cfg",
			cfgFile: "setup.cfg",
			cfgBody: "[tool:pytest]\naddopts = -o log_cli=true\n",
			wantOpt: `"-o"`,
			wantSrc: "setup.cfg addopts",
		},
		{
			name:    "tox_ini",
			cfgFile: "tox.ini",
			cfgBody: "[pytest]\naddopts = -p custom_plugin\n",
			wantOpt: `"-p custom_plugin"`,
			wantSrc: "tox.ini addopts",
		},
		{
			name:     "PYTEST_ADDOPTS",
			extraEnv: "PYTEST_ADDOPTS=-k smoke",
			wantOpt:  `"-k"`,
			wantSrc:  "PYTEST_ADDOPTS",
		},
	}
	for _, tc := range unsupportedCases {
		t.Run("bare_pytest_not_served_"+tc.name, func(t *testing.T) {
			subProj := t.TempDir()
			if err := os.MkdirAll(filepath.Join(subProj, "tests"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(subProj, "tests", "test_ok.py"), []byte("def test_ok():\n    assert True\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if tc.cfgFile != "" {
				if err := os.WriteFile(filepath.Join(subProj, tc.cfgFile), []byte(tc.cfgBody), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			subEnv := append([]string(nil), env...)
			if tc.extraEnv != "" {
				subEnv = append(subEnv, tc.extraEnv)
			}
			subOut, subCode := runCmd(t, ptcBin, []string{"doctor"}, subProj, subEnv)
			if subCode != 0 {
				t.Fatalf("ptc doctor failed (code=%d):\n%s", subCode, subOut)
			}
			if !strings.Contains(subOut, "bare pytest: not served") || !strings.Contains(subOut, tc.wantOpt) || !strings.Contains(subOut, tc.wantSrc) {
				t.Fatalf("doctor missing option/source (%q, %q):\n%s", tc.wantOpt, tc.wantSrc, subOut)
			}
		})
	}

	// Shadow sitecustomize.py with another dir earlier on PYTHONPATH -> doctor must exit non-zero with fix.
	shadowDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(shadowDir, "sitecustomize.py"), []byte("# shadow\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	shadowEnv := append(append([]string(nil), env...), "PYTHONPATH="+shadowDir+string(filepath.ListSeparator)+hookDir)
	outBad, codeBad := runCmd(t, ptcBin, []string{"doctor"}, proj, shadowEnv)
	if codeBad == 0 {
		t.Fatalf("expected non-zero exit when hook is shadowed, got 0:\n%s", outBad)
	}
	if !strings.Contains(outBad, "shadowed") || !strings.Contains(outBad, "fix:") {
		t.Fatalf("expected shadowed detail and one-line fix, got:\n%s", outBad)
	}
	var _ = bytes.Buffer{}
}
