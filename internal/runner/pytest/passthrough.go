package pytest

import (
	"context"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"

	"github.com/chsotelo/pytestcache/internal/integrate"
)

// finishPassthrough runs plain pytest and records its exit on the run log.
// Every path that hands the run off calls this, so the stored row always has
// both the reason (set by the caller) and the pytest exit code.
func finishPassthrough(ctx context.Context, opts RunOptions) (int, error) {
	code, err := runPytestPassthrough(ctx, opts.WorkDir, stripPTCFlags(opts.Args), opts.Stdout, opts.Stderr)
	if opts.Trace != nil {
		opts.Trace.SetPytestExit(code)
	}
	return code, err
}

func runPytestPassthrough(ctx context.Context, workDir string, args []string, stdout, stderr io.Writer) (int, error) {
	workAbs := resolveRealPath(workDir)
	repoRoot := findRepoRootSafe(workAbs)
	pyCfg := LoadPytestConfig(workAbs, repoRoot)
	pyBin, err := findPythonBin(resolveRealPath(pyCfg.RootDir), repoRoot)
	if err != nil {
		return 1, err
	}
	cmdArgs := append([]string{"-m", "pytest"}, args...)
	if os.Getenv(integrate.EnvHookForm) == integrate.HookFormScript {
		if script := os.Getenv(integrate.EnvHookScript); script != "" && fileExists(script) {
			cmdArgs = append([]string{script}, args...)
		}
	}
	cmd := exec.CommandContext(ctx, pyBin, cmdArgs...)
	cmd.Dir = workDir
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.Stdin = os.Stdin
	cmd.Env = buildCleanChildEnv()
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = groupStopGrace
	return readExitCode(cmd.Run())
}

func findRepoRootSafe(workAbs string) string {
	cur := workAbs
	for {
		if _, err := os.Stat(cur + string(os.PathSeparator) + ".git"); err == nil {
			return cur
		}
		parent := dirName(cur)
		if parent == cur {
			return workAbs
		}
		cur = parent
	}
}

func dirName(p string) string {
	idx := strings.LastIndexByte(p, os.PathSeparator)
	if idx <= 0 {
		if idx == 0 {
			return string(os.PathSeparator)
		}
		return p
	}
	return p[:idx]
}

func buildCleanChildEnv() []string {
	return filterChildEnv(false)
}

func buildCanaryChildEnv() []string {
	return filterChildEnv(true)
}

func cleanPythonPath() string {
	val := os.Getenv("PYTHONPATH")
	if val == "" {
		return ""
	}
	hookDirs := integrate.InstalledHookDirs()
	if len(hookDirs) == 0 {
		return val
	}
	return integrate.StripPythonPath(val, hookDirs...)
}

func filterChildEnv(canary bool) []string {
	hookDirs := integrate.InstalledHookDirs()
	var out []string
	for _, entry := range os.Environ() {
		name, val, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if strings.HasPrefix(name, "PTC_") || strings.HasPrefix(name, "PYTESTCACHE_") {
			continue
		}
		if name == "PYTHONPATH" && len(hookDirs) > 0 {
			cleaned := integrate.StripPythonPath(val, hookDirs...)
			if cleaned == "" {
				continue
			}
			out = append(out, "PYTHONPATH="+cleaned)
			continue
		}
		if canary {
			switch name {
			case "PYTEST_ADDOPTS", "PYTEST_PLUGINS", "PYTEST_DEBUG",
				"PYTEST_THEME", "PYTEST_THEME_MODE",
				"PYTEST_CURRENT_TEST", "PYTEST_XDIST_WORKER",
				"FORCE_COLOR", "CLICOLOR_FORCE", "PY_COLORS", "NO_COLOR":
				continue
			}
		}
		out = append(out, entry)
	}
	out = append(out, integrate.EnvHookActive+"=1")
	return out
}

func readExitCode(err error) (int, error) {
	if err == nil {
		return 0, nil
	}
	if exitErr, ok := err.(*exec.ExitError); ok {
		code := exitErr.ExitCode()
		if code >= 0 {
			return code, nil
		}
		if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal()), nil
		}
		return 1, nil
	}
	return 1, err
}
