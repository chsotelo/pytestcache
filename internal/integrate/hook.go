// Package integrate holds the transparent-mode Python hook and its path helpers.
package integrate

import (
	_ "embed"
	"os"
	"path/filepath"
	"strings"
)

const (
	// HookFile is the module name loaded via PYTHONPATH for transparent mode.
	HookFile = "sitecustomize.py"
	// EnvHookDir names the transparent hook directory exported by the shell integration.
	EnvHookDir = "PTC_HOOK_DIR"
	// EnvHookActive prevents recursive hand-overs in ptc-spawned Python processes and descendants.
	EnvHookActive = "PTC_HOOK_ACTIVE"
	// EnvHookPython carries the exact Python interpreter invoked before handing over to ptc.
	EnvHookPython = "PTC_PYTHON"
	// EnvHookBin overrides the ptc binary path used by the hook (primarily for tests).
	EnvHookBin = "PTC_BIN"
	// EnvHookForm identifies how the hook was invoked ("script" for console script, "module" for python -m pytest).
	EnvHookForm = "PTC_INVOKED_FORM"
	// EnvHookScript carries the resolved console script path when EnvHookForm is "script".
	EnvHookScript = "PTC_SCRIPT"

	// HookFormScript indicates invocation via a pytest/py.test console script.
	HookFormScript = "script"
	// HookFormModule indicates invocation via `python -m pytest`.
	HookFormModule = "module"

	hookLibDir = "lib"
	hookPkgDir = "pytestcache"
	hookSubDir = "hook"
)

//go:embed assets/sitecustomize.py
var hookSource []byte

// HookSource returns the transparent hook module embedded in this ptc binary.
func HookSource() []byte {
	return append([]byte(nil), hookSource...)
}

// HookDir returns <prefix>/lib/pytestcache/hook for a binary at <prefix>/bin/ptc.
func HookDir(ptcBinary string) string {
	if ptcBinary == "" {
		return ""
	}
	prefix := filepath.Dir(filepath.Dir(ptcBinary))
	return filepath.Join(prefix, hookLibDir, hookPkgDir, hookSubDir)
}

// HookPath returns <prefix>/lib/pytestcache/hook/sitecustomize.py for ptcBinary.
func HookPath(ptcBinary string) string {
	dir := HookDir(ptcBinary)
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, HookFile)
}

// ReadInstalledHook reads the installed hook module corresponding to ptcBinary.
func ReadInstalledHook(ptcBinary string) ([]byte, error) {
	return os.ReadFile(HookPath(ptcBinary))
}

// InstalledHookDirs returns any transparent hook directories known from PTC_HOOK_DIR
// and the running executable's prefix.
func InstalledHookDirs() []string {
	var dirs []string
	seen := make(map[string]struct{}, 2)
	add := func(d string) {
		if d == "" {
			return
		}
		clean := filepath.Clean(d)
		if _, ok := seen[clean]; ok {
			return
		}
		seen[clean] = struct{}{}
		dirs = append(dirs, clean)
		if real, err := filepath.EvalSymlinks(clean); err == nil {
			realClean := filepath.Clean(real)
			if _, ok := seen[realClean]; !ok {
				seen[realClean] = struct{}{}
				dirs = append(dirs, realClean)
			}
		}
	}
	add(os.Getenv(EnvHookDir))
	if exe, err := os.Executable(); err == nil && exe != "" {
		add(HookDir(exe))
		if real, rerr := filepath.EvalSymlinks(exe); rerr == nil && real != "" {
			add(HookDir(real))
		}
	}
	return dirs
}

// StripPythonPath removes any entry matching targetDirs (or inside them) from a
// path-list PYTHONPATH value.
func StripPythonPath(val string, targetDirs ...string) string {
	if val == "" || len(targetDirs) == 0 {
		return val
	}
	var cleans []string
	for _, d := range targetDirs {
		if d == "" {
			continue
		}
		c := filepath.Clean(d)
		cleans = append(cleans, c)
		if real, err := filepath.EvalSymlinks(c); err == nil {
			rc := filepath.Clean(real)
			if rc != c {
				cleans = append(cleans, rc)
			}
		}
	}
	if len(cleans) == 0 {
		return val
	}
	parts := filepath.SplitList(val)
	kept := make([]string, 0, len(parts))
	for _, p := range parts {
		if p == "" {
			continue
		}
		cleanP := filepath.Clean(p)
		realP := cleanP
		if rp, err := filepath.EvalSymlinks(cleanP); err == nil {
			realP = filepath.Clean(rp)
		}
		drop := false
		for _, target := range cleans {
			subPrefix := target + string(filepath.Separator)
			if cleanP == target || realP == target ||
				strings.HasPrefix(cleanP, subPrefix) || strings.HasPrefix(realP, subPrefix) {
				drop = true
				break
			}
		}
		if !drop {
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, string(filepath.ListSeparator))
}
