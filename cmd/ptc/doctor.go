package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/chsotelo/pytestcache/internal/config"
	"github.com/chsotelo/pytestcache/internal/integrate"
	"github.com/chsotelo/pytestcache/internal/runner/pytest"
)

type doctorLevel string

const (
	doctorOK   doctorLevel = "ok"
	doctorWarn doctorLevel = "warn"
	doctorFail doctorLevel = "FAIL"
)

type doctorCheck struct {
	level  doctorLevel
	name   string
	detail string
	fix    string
}

type doctorScene struct {
	ptcBinary string
	getenv    func(string) string
	probeHook func(pyBin, hookDir string, active bool) (string, error)
}

func runDoctor(args []string, workDir string, stdout, stderr io.Writer) int {
	rerun := false
	for _, a := range args {
		switch a {
		case "--rerun", "--force":
			rerun = true
		case "--help", "-h":
			fmt.Fprintln(stdout, "Usage: ptc doctor [--rerun]")
			return 0
		default:
			fmt.Fprintf(stderr, "ptc doctor: unknown flag %q\n", a)
			return exitCodeUsage
		}
	}

	exe, err := os.Executable()
	if err != nil {
		exe = os.Args[0]
	} else if real, rerr := filepath.EvalSymlinks(exe); rerr == nil {
		exe = real
	}

	rep, err := pytest.New().Doctor(context.Background(), pytest.DoctorOptions{
		WorkDir: workDir,
		Rerun:   rerun,
	})
	if err != nil {
		fmt.Fprintf(stderr, "ptc doctor: %v\n", err)
		fmt.Fprintln(stderr, "fix: ensure python3 (>= 3.9) and pytest (>= 7.4) are installed in the project or active venv")
		return exitCodeFailure
	}

	scene := doctorScene{
		ptcBinary: exe,
		getenv:    os.Getenv,
		probeHook: probePythonHookImport,
	}
	installChecks := collectInstallDoctorChecks(scene, rep)

	fmt.Fprintf(stdout, "binary: %s (%s)\n", exe, version)
	for _, c := range installChecks {
		fmt.Fprintf(stdout, "%s: %s [%s]\n", c.name, c.detail, c.level)
	}

	status := "compatible"
	if !rep.Compatible {
		status = "incompatible"
	}
	source := "fresh"
	if rep.Cached {
		source = "cached"
	}
	hashShort := rep.PluginsHash
	if len(hashShort) > 12 {
		hashShort = hashShort[:12]
	}
	fmt.Fprintf(stdout, "python: %s (%s)\n", rep.PythonVersion, rep.PythonPath)
	fmt.Fprintf(stdout, "pytest: %s\n", rep.PytestVersion)
	fmt.Fprintf(stdout, "plugins: %d packages (%s)\n", rep.PluginCount, hashShort)
	fmt.Fprintf(stdout, "ptc: %s\n", rep.PTCVersion)
	fmt.Fprintf(stdout, "verdict: %s (%s, %dms)\n", status, source, rep.DurationMs)
	if !rep.Compatible && rep.Reason != "" {
		fmt.Fprintf(stdout, "reason: %s\n", rep.Reason)
	}
	if rep.BarePytest.Served {
		fmt.Fprintf(stdout, "bare pytest: served [%s]\n", doctorOK)
	} else {
		fmt.Fprintf(stdout, "bare pytest: not served (%s; passes through to plain pytest) [%s]\n", rep.BarePytest.Reason, doctorWarn)
	}

	var firstFix string
	for _, c := range installChecks {
		if c.level == doctorFail {
			firstFix = c.fix
			break
		}
	}
	if !rep.Compatible {
		if firstFix == "" {
			firstFix = compatFixHint(rep.Reason)
		}
	}
	if firstFix != "" {
		fmt.Fprintf(stdout, "fix: %s\n", firstFix)
		return exitCodeFailure
	}
	if !rep.Compatible {
		return exitCodeFailure
	}
	return 0
}

func collectInstallDoctorChecks(scene doctorScene, rep pytest.DoctorReport) []doctorCheck {
	hookCheck := checkHookFile(scene)
	transCheck := checkTransparentMode(scene)
	pyHookCheck := checkPythonHookImportable(scene, rep)
	return []doctorCheck{hookCheck, transCheck, pyHookCheck}
}

func checkHookFile(scene doctorScene) doctorCheck {
	const name = "hook"
	path := integrate.HookPath(scene.ptcBinary)
	if path == "" {
		return doctorCheck{doctorWarn, name, "hook path unknown", ""}
	}
	installed, err := os.ReadFile(path)
	if err != nil {
		return doctorCheck{doctorWarn, name, fmt.Sprintf("not installed (%s)", path), ""}
	}
	if !bytes.Equal(installed, integrate.HookSource()) {
		return doctorCheck{
			doctorFail,
			name,
			fmt.Sprintf("%s differs from this ptc", path),
			"run scripts/install.sh to update the transparent hook",
		}
	}
	return doctorCheck{doctorOK, name, path, ""}
}

func checkTransparentMode(scene doctorScene) doctorCheck {
	const name = "transparent"
	if v := scene.getenv(config.EnvDisable); v != "" && v != "0" {
		return doctorCheck{doctorWarn, name, fmt.Sprintf("disabled in this shell (%s=%s)", config.EnvDisable, v), ""}
	}
	expectedDir := integrate.HookDir(scene.ptcBinary)
	envHookDir := scene.getenv(integrate.EnvHookDir)
	activeDir := expectedDir
	if envHookDir != "" {
		activeDir = envHookDir
	}
	pyPath := scene.getenv("PYTHONPATH")
	inPyPath := activeDir != "" && pythonPathContains(pyPath, activeDir)
	if !inPyPath && expectedDir != "" && expectedDir != activeDir {
		if pythonPathContains(pyPath, expectedDir) {
			inPyPath = true
			activeDir = expectedDir
		}
	}

	if inPyPath {
		hookFile := filepath.Join(activeDir, integrate.HookFile)
		if _, err := os.Stat(hookFile); err != nil {
			return doctorCheck{
				doctorFail,
				name,
				fmt.Sprintf("PYTHONPATH includes %s, but %s is missing", activeDir, integrate.HookFile),
				"run scripts/install.sh to reinstall the transparent hook",
			}
		}
		return doctorCheck{doctorOK, name, fmt.Sprintf("active in this shell (PYTHONPATH includes %s)", activeDir), ""}
	}

	if envHookDir != "" {
		return doctorCheck{
			doctorFail,
			name,
			fmt.Sprintf("%s=%s is set, but missing from PYTHONPATH", integrate.EnvHookDir, envHookDir),
			"open a new shell or re-run scripts/install.sh",
		}
	}

	return doctorCheck{
		doctorWarn,
		name,
		fmt.Sprintf("inactive in this shell (PYTHONPATH does not include %s)", expectedDir),
		"",
	}
}

func checkPythonHookImportable(scene doctorScene, rep pytest.DoctorReport) doctorCheck {
	const name = "python hook"
	pyBin := rep.PythonBin
	if pyBin == "" {
		pyBin = rep.PythonPath
	}
	if pyBin == "" {
		return doctorCheck{
			doctorFail,
			name,
			"project Python interpreter not found",
			"activate your project venv or install python3",
		}
	}

	expectedDir := integrate.HookDir(scene.ptcBinary)
	envHookDir := scene.getenv(integrate.EnvHookDir)
	hookDir := expectedDir
	if envHookDir != "" {
		hookDir = envHookDir
	}
	pyPath := scene.getenv("PYTHONPATH")
	active := hookDir != "" && pythonPathContains(pyPath, hookDir)
	if !active && expectedDir != "" && pythonPathContains(pyPath, expectedDir) {
		active = true
		hookDir = expectedDir
	}

	hookFile := filepath.Join(hookDir, integrate.HookFile)
	if _, err := os.Stat(hookFile); err != nil {
		if active {
			return doctorCheck{
				doctorFail,
				name,
				fmt.Sprintf("missing hook file %s", hookFile),
				"run scripts/install.sh to reinstall the transparent hook",
			}
		}
		return doctorCheck{doctorWarn, name, "not checked (hook not installed)", ""}
	}

	if scene.probeHook == nil {
		return doctorCheck{doctorWarn, name, "probe unavailable", ""}
	}
	resolved, err := scene.probeHook(pyBin, hookDir, active)
	if err != nil {
		return doctorCheck{
			doctorFail,
			name,
			fmt.Sprintf("not importable by %s: %v", pyBin, err),
			"ensure Python >= 3.9 and re-run scripts/install.sh",
		}
	}
	wantReal := resolveRealPath(hookFile)
	gotReal := resolveRealPath(resolved)
	if resolved == "" {
		return doctorCheck{
			doctorFail,
			name,
			fmt.Sprintf("sitecustomize not found on sys.path for %s", pyBin),
			"ensure PYTHONPATH includes " + hookDir + " (open a new shell or run scripts/install.sh)",
		}
	}
	if gotReal != wantReal {
		return doctorCheck{
			doctorFail,
			name,
			fmt.Sprintf("shadowed by %s", resolved),
			fmt.Sprintf("put %s ahead of other PYTHONPATH entries or remove %s", hookDir, resolved),
		}
	}
	return doctorCheck{doctorOK, name, fmt.Sprintf("importable (%s)", resolved), ""}
}

func probePythonHookImport(pyBin, hookDir string, active bool) (string, error) {
	const script = `import importlib.machinery, os, sys
spec = importlib.machinery.PathFinder.find_spec("sitecustomize", sys.path)
if spec is None or not spec.origin:
    print("")
else:
    path = os.path.realpath(spec.origin)
    with open(path, "rb") as fh:
        compile(fh.read(), path, "exec")
    print(path)
`
	cmd := exec.Command(pyBin, "-c", script)
	env := os.Environ()
	var cleaned []string
	hasPyPath := false
	for _, e := range env {
		k, v, ok := strings.Cut(e, "=")
		if !ok || strings.HasPrefix(k, "PTC_") {
			continue
		}
		if k == "PYTHONPATH" {
			hasPyPath = true
			if !active && hookDir != "" && !pythonPathContains(v, hookDir) {
				if v != "" {
					v = hookDir + string(filepath.ListSeparator) + v
				} else {
					v = hookDir
				}
			}
			cleaned = append(cleaned, "PYTHONPATH="+v)
			continue
		}
		cleaned = append(cleaned, e)
	}
	if !active && !hasPyPath && hookDir != "" {
		cleaned = append(cleaned, "PYTHONPATH="+hookDir)
	}
	cleaned = append(cleaned, integrate.EnvHookActive+"=1")
	cmd.Env = cleaned

	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("%s", msg)
	}
	return strings.TrimSpace(string(out)), nil
}

func pythonPathContains(pyPath, targetDir string) bool {
	if pyPath == "" || targetDir == "" {
		return false
	}
	targetClean := filepath.Clean(targetDir)
	targetReal := resolveRealPath(targetClean)
	for _, entry := range filepath.SplitList(pyPath) {
		if entry == "" {
			continue
		}
		c := filepath.Clean(entry)
		if c == targetClean || resolveRealPath(c) == targetReal {
			return true
		}
	}
	return false
}

func compatFixHint(reason string) string {
	switch {
	case strings.Contains(reason, "Python ") && strings.Contains(reason, "unsupported"):
		return "use Python >= 3.9, or let ptc fall back to plain pytest automatically"
	case strings.Contains(reason, "pytest ") && strings.Contains(reason, "unsupported"):
		return "upgrade pytest to >= 7.4, or let ptc fall back to plain pytest automatically"
	case strings.Contains(reason, "pytest not found"):
		return "install pytest in your project venv and run 'ptc doctor --rerun'"
	default:
		return "run 'ptc doctor --rerun' or let ptc fall back to plain pytest automatically"
	}
}
