package pytest

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/chsotelo/pytestcache/internal/cache"
	"github.com/chsotelo/pytestcache/internal/config"
	"github.com/chsotelo/pytestcache/internal/fingerprint"
	"github.com/chsotelo/pytestcache/internal/integrate"
)

// InvokerEquivalence describes whether console-script `pytest` and `python -m pytest`
// see an equivalent import path for a project and can safely share cache entries.
type InvokerEquivalence struct {
	Equivalent bool   `json:"equivalent"`
	Reason     string `json:"reason"`
}

// AssessInvokerEquivalence checks whether console-script `pytest` (which omits cwd
// from sys.path) and `python -m pytest` (which puts cwd on sys.path) are provably
// equivalent for workDir.
func AssessInvokerEquivalence(workDir string, pyCfg PytestConfig, pyEnv PythonEnv, runtimeDir string) InvokerEquivalence {
	cwd := resolveRealPath(workDir)

	for _, p := range pyCfg.PythonPath {
		if resolveRealPath(p) == cwd {
			return InvokerEquivalence{
				Equivalent: true,
				Reason:     "cwd is already on sys.path via pytest pythonpath config",
			}
		}
	}

	if pythonPathIncludesDir(cwd, runtimeDir) {
		return InvokerEquivalence{
			Equivalent: true,
			Reason:     "cwd is already on sys.path via PYTHONPATH",
		}
	}

	for _, root := range pyEnv.EditableSearchRoots {
		if resolveRealPath(root) == cwd {
			return InvokerEquivalence{
				Equivalent: true,
				Reason:     "cwd is already on sys.path via site-packages .pth",
			}
		}
	}

	if importables := findTopLevelImportables(cwd); len(importables) > 0 {
		shown := importables
		if len(shown) > 3 {
			shown = append(append([]string(nil), importables[:3]...), fmt.Sprintf("+%d more", len(importables)-3))
		}
		return InvokerEquivalence{
			Equivalent: false,
			Reason:     fmt.Sprintf("cwd has importable %s exposed on sys.path only by python -m pytest", strings.Join(shown, ", ")),
		}
	}

	return InvokerEquivalence{
		Equivalent: true,
		Reason:     "no importable modules or packages in cwd",
	}
}

// ExplainInvokerEquivalence returns whether `pytest` and `python -m pytest` share
// cache entries for workDir and why.
func ExplainInvokerEquivalence(workDir string) (InvokerEquivalence, error) {
	baseCacheDir, err := config.CacheBaseDir()
	if err != nil {
		return InvokerEquivalence{}, err
	}
	workAbs := resolveRealPath(workDir)
	proj, err := InspectProject(workAbs, baseCacheDir)
	if err != nil {
		repoRoot := fingerprint.FindRepoRoot(workAbs)
		pyCfg := LoadPytestConfig(workAbs, repoRoot)
		runtimeDir := ""
		if store := cache.NewStore(baseCacheDir, repoRoot); store != nil {
			runtimeDir = store.RuntimeDir()
		}
		return AssessInvokerEquivalence(workAbs, pyCfg, PythonEnv{}, runtimeDir), nil
	}
	runtimeDir := ""
	if store := cache.NewStore(baseCacheDir, proj.RepoRoot); store != nil {
		runtimeDir = store.RuntimeDir()
	}
	return AssessInvokerEquivalence(workAbs, proj.PytestCfg, proj.Python, runtimeDir), nil
}

func pythonPathIncludesDir(targetReal, runtimeDir string) bool {
	raw := os.Getenv("PYTHONPATH")
	if raw == "" {
		return false
	}
	stripDirs := integrate.InstalledHookDirs()
	if runtimeDir != "" {
		stripDirs = append(stripDirs, runtimeDir)
	}
	cleaned := integrate.StripPythonPath(raw, stripDirs...)
	if cleaned == "" {
		return false
	}
	for _, entry := range filepath.SplitList(cleaned) {
		if entry == "" {
			continue
		}
		p := entry
		if !filepath.IsAbs(p) {
			p = filepath.Join(targetReal, p)
		}
		if resolveRealPath(p) == targetReal {
			return true
		}
	}
	return false
}

func findTopLevelImportables(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var found []string
	for _, e := range entries {
		name := e.Name()
		if name == "" || strings.HasPrefix(name, ".") || name == "__pycache__" {
			continue
		}
		if !e.IsDir() {
			if strings.HasSuffix(name, ".py") {
				found = append(found, name)
			}
			continue
		}
		sub := filepath.Join(dir, name)
		if fileExists(filepath.Join(sub, "pyvenv.cfg")) {
			continue
		}
		if fileExists(filepath.Join(sub, "__init__.py")) {
			found = append(found, name+"/")
		}
	}
	sort.Strings(found)
	return found
}

func effectiveInvokerForm() string {
	if os.Getenv(integrate.EnvHookForm) == integrate.HookFormScript {
		return integrate.HookFormScript
	}
	return integrate.HookFormModule
}

func invokerKeyForm(eq InvokerEquivalence, form string) string {
	if eq.Equivalent {
		return ""
	}
	if form == "" {
		return integrate.HookFormModule
	}
	return form
}

func pytestEntryPrefix(env *runEnv) []string {
	if env != nil && env.invokedForm == integrate.HookFormScript && env.store != nil {
		return []string{filepath.Join(env.store.RuntimeDir(), "ptc_console.py")}
	}
	return []string{"-m", "pytest"}
}
