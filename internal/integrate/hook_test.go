package integrate

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestHookPathsAndStripPythonPath(t *testing.T) {
	ptcBin := filepath.Join("/tmp", "prefix", "bin", "ptc")
	wantDir := filepath.Join("/tmp", "prefix", "lib", "pytestcache", "hook")
	wantFile := filepath.Join(wantDir, "sitecustomize.py")
	if got := HookDir(ptcBin); got != wantDir {
		t.Fatalf("HookDir = %q, want %q", got, wantDir)
	}
	if got := HookPath(ptcBin); got != wantFile {
		t.Fatalf("HookPath = %q, want %q", got, wantFile)
	}
	if len(HookSource()) == 0 {
		t.Fatal("HookSource is empty")
	}

	sep := string(filepath.ListSeparator)
	in := strings.Join([]string{wantDir, "/custom/a", wantFile, "/custom/b"}, sep)
	got := StripPythonPath(in, wantDir)
	want := strings.Join([]string{"/custom/a", "/custom/b"}, sep)
	if got != want {
		t.Fatalf("StripPythonPath = %q, want %q", got, want)
	}
	if gotOnly := StripPythonPath(wantDir, wantDir); gotOnly != "" {
		t.Fatalf("StripPythonPath single entry = %q, want empty", gotOnly)
	}
}

func TestHookSyntaxCompatibleWithOldPython3(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not found")
	}
	hookTmp := filepath.Join(t.TempDir(), "sitecustomize.py")
	if err := os.WriteFile(hookTmp, HookSource(), 0o644); err != nil {
		t.Fatal(err)
	}
	script := `import ast, sys
src = open(sys.argv[1], "r", encoding="utf-8").read()
compile(src, sys.argv[1], "exec")
if sys.version_info >= (3, 8):
    ast.parse(src, filename=sys.argv[1], feature_version=(3, 4))
`
	if out, err := exec.Command(py, "-c", script, hookTmp).CombinedOutput(); err != nil {
		t.Fatalf("hook syntax check failed: %v\n%s", err, out)
	}
}

func TestHookInertWhenPythonVersionBelow39(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not found")
	}
	tmp := t.TempDir()
	hookFile := filepath.Join(tmp, "sitecustomize.py")
	if err := os.WriteFile(hookFile, HookSource(), 0o644); err != nil {
		t.Fatal(err)
	}
	// If the hook tried to exec PTC_BIN on Python < 3.9, this fake ptc would fail the test.
	fakePTC := filepath.Join(tmp, "fake-ptc")
	if err := os.WriteFile(fakePTC, []byte("#!/bin/sh\necho SHOULD_NOT_RUN >&2\nexit 99\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	probe := `import sys
sys.version_info = (3, 8, 18, 'final', 0)
sys.argv = ['/usr/local/bin/pytest', '-q']
sys.orig_argv = [sys.executable, '/usr/local/bin/pytest', '-q']
ns = {'__file__': sys.argv[0]}
with open(sys.argv[1] if False else %q, 'r', encoding='utf-8') as fh:
    code = compile(fh.read(), 'sitecustomize.py', 'exec')
ns['__file__'] = %q
exec(code, ns)
print('INERT_OK')
`
	cmd := exec.Command(py, "-c", strings.ReplaceAll(strings.ReplaceAll(probe, "%q", `"`+filepath.ToSlash(hookFile)+`"`), "\\", "\\\\"))
	cmd.Env = append(os.Environ(), "PTC_BIN="+fakePTC)
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "INERT_OK") {
		t.Fatalf("hook was not inert on simulated Python 3.8: err=%v\n%s", err, out)
	}
}

func findPythonForMajorMinor(t *testing.T, wantMajor, wantMinor int, exact bool) string {
	t.Helper()
	candidates := []string{"/usr/bin/python3", "/opt/homebrew/bin/python3", "python3"}
	for _, cand := range candidates {
		path, err := exec.LookPath(cand)
		if err != nil {
			continue
		}
		out, err := exec.Command(path, "-c", "import sys; print(sys.version_info[0], sys.version_info[1])").Output()
		if err != nil {
			continue
		}
		var maj, min int
		if _, err := fmt.Sscanf(strings.TrimSpace(string(out)), "%d %d", &maj, &min); err != nil {
			continue
		}
		if exact && maj == wantMajor && min == wantMinor {
			return path
		}
		if !exact && (maj > wantMajor || (maj == wantMajor && min >= wantMinor)) {
			return path
		}
	}
	return ""
}

func TestHookEnvVarsAndCLIFlagsPython39And310Plus(t *testing.T) {
	py39 := findPythonForMajorMinor(t, 3, 9, true)
	py310 := findPythonForMajorMinor(t, 3, 10, false)
	if py39 == "" && py310 == "" {
		t.Skip("no suitable python3 found")
	}

	tmp := t.TempDir()
	hookDir := filepath.Join(tmp, "hook")
	if err := os.MkdirAll(hookDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hookDir, HookFile), HookSource(), 0o644); err != nil {
		t.Fatal(err)
	}

	// Fake ptc prints its args and PTC_INVOKED_FORM so tests see whether the hook fired.
	fakePTC := filepath.Join(tmp, "fake-ptc")
	fakePTCScript := "#!/bin/sh\necho \"PTC_CALLED form=$PTC_INVOKED_FORM args=$*\"\n"
	if err := os.WriteFile(fakePTC, []byte(fakePTCScript), 0o755); err != nil {
		t.Fatal(err)
	}

	// Dummy pytest package + console script on a separate dir so `-m pytest` and `pytest` work
	// without needing real pytest installed on /usr/bin/python3.
	pkgDir := filepath.Join(tmp, "pkg")
	if err := os.MkdirAll(filepath.Join(pkgDir, "pytest"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "pytest", "__init__.py"), []byte("def console_main():\n    print('PLAIN_PYTEST_OK')\n    return 0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "pytest", "__main__.py"), []byte("import sys\nfrom pytest import console_main\nsys.exit(console_main())\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	downstreamDir := filepath.Join(tmp, "downstream")
	if err := os.MkdirAll(downstreamDir, 0o755); err != nil {
		t.Fatal(err)
	}
	markerFile := filepath.Join(tmp, "downstream_ran.log")
	if err := os.WriteFile(filepath.Join(downstreamDir, "sitecustomize.py"), []byte(fmt.Sprintf("open(%q, 'a').write('RAN\\n')\n", markerFile)), 0o644); err != nil {
		t.Fatal(err)
	}

	makePytestScript := func(pyBin string) string {
		p := filepath.Join(tmp, "bin-"+filepath.Base(pyBin)+"-"+fmt.Sprintf("%d", os.Getpid()))
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		script := filepath.Join(p, "pytest")
		body := fmt.Sprintf("#!%s\nimport sys\nfrom pytest import console_main\nsys.exit(console_main())\n", pyBin)
		if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		return script
	}

	cleanBaseEnv := func(extra map[string]string) []string {
		var env []string
		for _, e := range os.Environ() {
			k, _, ok := strings.Cut(e, "=")
			if !ok || strings.HasPrefix(k, "PYTHON") || strings.HasPrefix(k, "LC_") || k == "LANG" || strings.HasPrefix(k, "PTC_") {
				continue
			}
			env = append(env, e)
		}
		env = append(env,
			"PYTHONPATH="+strings.Join([]string{hookDir, pkgDir, downstreamDir}, string(filepath.ListSeparator)),
			EnvHookDir+"="+hookDir,
			EnvHookBin+"="+fakePTC,
		)
		for k, v := range extra {
			env = append(env, k+"="+v)
		}
		return env
	}

	if py39 != "" {
		pytestScript := makePytestScript(py39)

		// Each env var alone (plus C/POSIX locale and combined Docker-like env) MUST still be served on 3.9.
		servedEnvs := []struct {
			name string
			env  map[string]string
		}{
			{"LC_ALL=C", map[string]string{"LC_ALL": "C"}},
			{"LC_ALL=POSIX", map[string]string{"LC_ALL": "POSIX"}},
			{"PYTHONUTF8=1", map[string]string{"PYTHONUTF8": "1"}},
			{"PYTHONDONTWRITEBYTECODE=1", map[string]string{"PYTHONDONTWRITEBYTECODE": "1"}},
			{"PYTHONOPTIMIZE=1", map[string]string{"PYTHONOPTIMIZE": "1"}},
			{"PYTHONOPTIMIZE=2", map[string]string{"PYTHONOPTIMIZE": "2"}},
			{"PYTHONWARNINGS=error", map[string]string{"PYTHONWARNINGS": "error"}},
			{"PYTHONDEVMODE=1", map[string]string{"PYTHONDEVMODE": "1"}},
			{"PYTHONVERBOSE=1", map[string]string{"PYTHONVERBOSE": "1"}},
			{"PYTHONNOUSERSITE=1", map[string]string{"PYTHONNOUSERSITE": "1"}},
			{"PYTHONHASHSEED=42", map[string]string{"PYTHONHASHSEED": "42"}},
			{"docker_combo", map[string]string{
				"LC_ALL":                  "C",
				"PYTHONDONTWRITEBYTECODE": "1",
				"PYTHONUTF8":              "1",
				"PYTHONOPTIMIZE":          "1",
				"PYTHONWARNINGS":          "error",
				"PYTHONDEVMODE":           "1",
				"PYTHONNOUSERSITE":        "1",
				"PYTHONHASHSEED":          "42",
			}},
		}
		for _, tc := range servedEnvs {
			t.Run("py39_served_"+tc.name, func(t *testing.T) {
				_ = os.Remove(markerFile)
				cmdMod := exec.Command(py39, "-m", "pytest", "-q")
				cmdMod.Env = cleanBaseEnv(tc.env)
				outMod, err := cmdMod.CombinedOutput()
				if err != nil || !strings.Contains(string(outMod), "PTC_CALLED form=module args=pytest -q") {
					t.Fatalf("py3.9 -m pytest with %s did not invoke ptc (err=%v):\n%s", tc.name, err, outMod)
				}
				if _, err := os.Stat(markerFile); err == nil {
					t.Fatalf("downstream sitecustomize must NOT run pre-exec on served py3.9 -m pytest (%s)", tc.name)
				}

				cmdCompact := exec.Command(py39, "-mpytest", "-q")
				cmdCompact.Env = cleanBaseEnv(tc.env)
				outCompact, err := cmdCompact.CombinedOutput()
				if err != nil || !strings.Contains(string(outCompact), "PTC_CALLED form=module args=pytest -q") {
					t.Fatalf("py3.9 -mpytest with %s did not invoke ptc (err=%v):\n%s", tc.name, err, outCompact)
				}
				if _, err := os.Stat(markerFile); err == nil {
					t.Fatalf("downstream sitecustomize must NOT run pre-exec on served py3.9 -mpytest (%s)", tc.name)
				}

				cmdScr := exec.Command(pytestScript, "-q")
				cmdScr.Env = cleanBaseEnv(tc.env)
				outScr, err := cmdScr.CombinedOutput()
				if err != nil || !strings.Contains(string(outScr), "PTC_CALLED form=script args=pytest -q") {
					t.Fatalf("py3.9 pytest script with %s did not invoke ptc (err=%v):\n%s", tc.name, err, outScr)
				}
				if _, err := os.Stat(markerFile); err == nil {
					t.Fatalf("downstream sitecustomize must NOT run pre-exec on served py3.9 pytest script (%s)", tc.name)
				}
			})
		}

		// Passthrough on 3.9 -m pytest (unsupported pytest flag -k) must chain downstream sitecustomize exactly once.
		t.Run("py39_passthrough_chains_once", func(t *testing.T) {
			_ = os.Remove(markerFile)
			cmd := exec.Command(py39, "-m", "pytest", "-k", "foo")
			cmd.Env = cleanBaseEnv(nil)
			out, err := cmd.CombinedOutput()
			if err != nil || !strings.Contains(string(out), "PLAIN_PYTEST_OK") || strings.Contains(string(out), "PTC_CALLED") {
				t.Fatalf("py3.9 -m pytest -k foo did not passthrough cleanly (err=%v):\n%s", err, out)
			}
			data, err := os.ReadFile(markerFile)
			if err != nil || strings.Count(string(data), "RAN") != 1 {
				t.Fatalf("downstream sitecustomize expected 1 RAN on passthrough, got err=%v content=%q", err, string(data))
			}
		})
	}

	// Real CLI flags on BOTH 3.9 and 3.10+ must pass through untouched.
	cliFlagCases := []struct {
		name string
		args []string
	}{
		{"-O", []string{"-O"}},
		{"-OO", []string{"-OO"}},
		{"-W_error", []string{"-W", "error"}},
		{"-X_utf8", []string{"-X", "utf8"}},
		{"-B", []string{"-B"}},
		{"-E", []string{"-E"}},
		{"-I", []string{"-I"}},
		{"-S", []string{"-S"}},
		{"-s", []string{"-s"}},
	}
	for _, pyInfo := range []struct {
		label string
		bin   string
	}{
		{"py39", py39},
		{"py310plus", py310},
	} {
		if pyInfo.bin == "" {
			continue
		}
		for _, fc := range cliFlagCases {
			t.Run(pyInfo.label+"_cli_flag_"+fc.name, func(t *testing.T) {
				// -E and -I ignore PYTHONPATH so pkgDir must be appended via -c or sys.path only if needed;
				// for -E/-I/-S without pkgDir, pytest won't be found unless we test console script with sys.path
				// or check that PTC_CALLED is absent! Even simpler: create a wrapper console script that inserts pkgDir.
				wrapDir := t.TempDir()
				wrapScript := filepath.Join(wrapDir, "pytest")
				wrapBody := fmt.Sprintf("#!%s\nimport sys\nsys.path.insert(0, %q)\nfrom pytest import console_main\nsys.exit(console_main())\n", pyInfo.bin, pkgDir)
				if err := os.WriteFile(wrapScript, []byte(wrapBody), 0o755); err != nil {
					t.Fatal(err)
				}
				// 1. python <flag> -m pytest (skip -E/-I/-S for -m unless PYTHONPATH isn't needed; check PTC_CALLED absent!)
				args := append(append([]string{}, fc.args...), "-m", "pytest")
				cmdMod := exec.Command(pyInfo.bin, args...)
				cmdMod.Env = cleanBaseEnv(nil)
				outMod, _ := cmdMod.CombinedOutput()
				if strings.Contains(string(outMod), "PTC_CALLED") {
					t.Fatalf("%s %v must pass through, but invoked ptc:\n%s", pyInfo.label, args, outMod)
				}
				// 2. python <flag> <pytest_script>
				argsScr := append(append([]string{}, fc.args...), wrapScript)
				cmdScr := exec.Command(pyInfo.bin, argsScr...)
				cmdScr.Env = cleanBaseEnv(nil)
				outScr, err := cmdScr.CombinedOutput()
				if err != nil || !strings.Contains(string(outScr), "PLAIN_PYTEST_OK") || strings.Contains(string(outScr), "PTC_CALLED") {
					t.Fatalf("%s %v script must pass through cleanly (err=%v):\n%s", pyInfo.label, argsScr, err, outScr)
				}
			})
		}
	}
}
