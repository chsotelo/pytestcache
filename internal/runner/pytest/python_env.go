package pytest

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/chsotelo/pytestcache/internal/cache"
	"github.com/chsotelo/pytestcache/internal/fingerprint"
	"github.com/chsotelo/pytestcache/internal/integrate"
)

// PythonEnv describes the resolved Python interpreter, pytest version, and installed packages.
type PythonEnv struct {
	PythonBin           string
	PythonResolved      string
	PythonSize          int64
	PythonMtimeNano     int64
	PythonVersion       string
	PytestVersion       string
	InstalledPackages   []string
	HasOrderRandomizer  bool
	OrderRandomizerName string
	EditableSearchRoots []string
	SitePackagesDirs    []string
}

// ProjectInfo describes the resolved pytest project layout and Python environment.
type ProjectInfo struct {
	ProjectRoot  string
	RepoRoot     string
	PytestCfg    PytestConfig
	Python       PythonEnv
	ProjectFiles []cache.DepHash
}

// InspectProject resolves the project root, repo root, pytest config, Python binary,
// installed packages, and pytest version.
func InspectProject(workDir, baseCacheDir string) (ProjectInfo, error) {
	workAbs := resolveRealPath(workDir)
	repoRoot := fingerprint.FindRepoRoot(workAbs)
	pyCfg := LoadPytestConfig(workAbs, repoRoot)
	projRoot := resolveRealPath(pyCfg.RootDir)

	pyBin, err := findPythonBin(projRoot, repoRoot)
	if err != nil {
		return ProjectInfo{}, err
	}
	pyEnv, err := inspectPythonEnv(pyBin, projRoot, baseCacheDir)
	if err != nil {
		return ProjectInfo{}, err
	}

	return ProjectInfo{
		ProjectRoot: projRoot,
		RepoRoot:    repoRoot,
		PytestCfg:   pyCfg,
		Python:      pyEnv,
	}, nil
}

func findPythonBin(projRoot, repoRoot string) (string, error) {
	// 0. Exact interpreter passed by transparent mode hook
	if py := os.Getenv(integrate.EnvHookPython); py != "" && fileExists(py) {
		return py, nil
	}
	// 1. Activated VIRTUAL_ENV
	if venv := os.Getenv("VIRTUAL_ENV"); venv != "" {
		for _, cand := range venvPythonCandidates(venv) {
			if fileExists(cand) {
				return cand, nil
			}
		}
	}
	// 2. PATH entry if it points inside a venv (pyvenv.cfg present)
	for _, name := range []string{"python3", "python"} {
		if p, err := exec.LookPath(name); err == nil {
			prefix := filepath.Dir(filepath.Dir(p))
			if fileExists(filepath.Join(prefix, "pyvenv.cfg")) {
				return p, nil
			}
		}
	}
	// 3. Local .venv / venv in projectRoot..repoRoot
	for _, dir := range ancestorDirs(projRoot, repoRoot) {
		for _, venvName := range []string{".venv", "venv"} {
			for _, cand := range venvPythonCandidates(filepath.Join(dir, venvName)) {
				if fileExists(cand) {
					return cand, nil
				}
			}
		}
	}
	// 4. Fallback to python3 / python on PATH
	for _, name := range []string{"python3", "python"} {
		if p, err := exec.LookPath(name); err == nil {
			return p, nil
		}
	}
	return "", fmt.Errorf("python3/python binary not found")
}

func venvPythonCandidates(venvDir string) []string {
	return []string{
		filepath.Join(venvDir, "bin", "python3"),
		filepath.Join(venvDir, "bin", "python"),
		filepath.Join(venvDir, "Scripts", "python.exe"),
	}
}

func inspectPythonEnv(pyBin, projRoot, baseCacheDir string) (PythonEnv, error) {
	resolved := resolveRealPath(pyBin)
	info, err := os.Stat(resolved)
	if err != nil {
		return PythonEnv{}, fmt.Errorf("stat python %s: %w", resolved, err)
	}
	resolved, info = canonicalizePythonResolved(resolved, info)

	binKey := cache.PythonBinary{ResolvedPath: resolved}
	if isPythonShim(resolved) {
		binKey.Pins = hashPythonVersionPins(projRoot)
	}

	// Try locating site-packages directly from pyBin's venv prefix without running Python.
	prefix := filepath.Dir(filepath.Dir(pyBin))
	staticSitePkgs := findVenvSitePackages(prefix)

	entry, err := cache.LookupPythonInfo(baseCacheDir, binKey, func() (string, []string, error) {
		return queryPythonVersionAndSitePackages(pyBin, projRoot, len(staticSitePkgs) == 0)
	})
	if err != nil {
		return PythonEnv{}, err
	}

	sitePkgs := staticSitePkgs
	if len(sitePkgs) == 0 {
		sitePkgs = entry.SitePackages
	}
	if len(sitePkgs) == 0 {
		// Rare case: binary cached earlier without sitePackages; query once now.
		_, queriedPkgs, qerr := queryPythonVersionAndSitePackages(pyBin, projRoot, true)
		if qerr == nil {
			sitePkgs = queriedPkgs
		}
	}

	pkgs, pytestVer, randPlugin, editableRoots := scanSitePackages(sitePkgs)
	if pytestVer == "" {
		// Fallback when pytest is installed outside scanned site-packages (e.g. PYTHONPATH).
		if v, verr := queryPytestVersionFallback(pyBin, projRoot); verr == nil && v != "" {
			pytestVer = v
		} else {
			pytestVer = "unknown"
		}
	}

	return PythonEnv{
		PythonBin:           pyBin,
		PythonResolved:      resolved,
		PythonSize:          info.Size(),
		PythonMtimeNano:     info.ModTime().UnixNano(),
		PythonVersion:       entry.Version,
		PytestVersion:       pytestVer,
		InstalledPackages:   pkgs,
		HasOrderRandomizer:  randPlugin != "",
		OrderRandomizerName: randPlugin,
		EditableSearchRoots: editableRoots,
		SitePackagesDirs:    sitePkgs,
	}, nil
}

func isVersionedPythonBase(base string) bool {
	if base == "python" || base == "python3" {
		return true
	}
	if !strings.HasPrefix(base, "python3.") {
		return false
	}
	suffix := base[len("python3."):]
	if suffix == "" {
		return false
	}
	for i := 0; i < len(suffix); i++ {
		if suffix[i] < '0' || suffix[i] > '9' {
			return false
		}
	}
	return true
}

func sameExecutableBinary(aResolved string, aInfo os.FileInfo, bResolved string, bInfo os.FileInfo) bool {
	if bResolved == aResolved {
		return true
	}
	if !bInfo.Mode().IsRegular() || bInfo.Size() != aInfo.Size() {
		return false
	}
	if os.SameFile(aInfo, bInfo) {
		return true
	}
	b1, err1 := os.ReadFile(aResolved)
	b2, err2 := os.ReadFile(bResolved)
	return err1 == nil && err2 == nil && bytes.Equal(b1, b2)
}

func canonicalizePythonResolved(resolved string, info os.FileInfo) (string, os.FileInfo) {
	base := filepath.Base(resolved)
	if !isVersionedPythonBase(base) {
		return resolved, info
	}
	dir := filepath.Dir(resolved)
	var cands []string
	// Prefer python3 first so existing caches and callers stay stable, then
	// versioned siblings (e.g. python3.13) when python3 differs or is absent.
	cands = append(cands, filepath.Join(dir, "python3"))
	if entries, err := os.ReadDir(dir); err == nil {
		var versioned []string
		for _, e := range entries {
			name := e.Name()
			if name != "python" && name != "python3" && isVersionedPythonBase(name) {
				versioned = append(versioned, filepath.Join(dir, name))
			}
		}
		sort.Strings(versioned)
		cands = append(cands, versioned...)
	}
	for _, cand := range cands {
		realCand := resolveRealPath(cand)
		candInfo, err := os.Stat(realCand)
		if err != nil {
			continue
		}
		if realCand == resolved {
			return realCand, candInfo
		}
		if sameExecutableBinary(resolved, info, realCand, candInfo) {
			return realCand, candInfo
		}
	}
	return resolved, info
}

func findVenvSitePackages(prefix string) []string {
	var patterns []string
	patterns = append(patterns,
		filepath.Join(prefix, "lib", "python*", "site-packages"),
		filepath.Join(prefix, "lib64", "python*", "site-packages"),
		filepath.Join(prefix, "Lib", "site-packages"),
	)
	seen := make(map[string]struct{})
	var dirs []string
	for _, pat := range patterns {
		matches, err := filepath.Glob(pat)
		if err != nil {
			continue
		}
		for _, m := range matches {
			if !dirExists(m) {
				continue
			}
			rp := resolveRealPath(m)
			if _, ok := seen[rp]; !ok {
				seen[rp] = struct{}{}
				dirs = append(dirs, rp)
			}
		}
	}
	sort.Strings(dirs)
	return dirs
}

func queryPythonVersionAndSitePackages(pyBin, projRoot string, needSite bool) (string, []string, error) {
	script := `import sys, json; print(json.dumps({"v": ".".join(map(str, sys.version_info[:3])), "s": []}))`
	if needSite {
		script = `import sys, site, json
sp = []
for fn in (getattr(site, "getsitepackages", None), getattr(site, "getusersitepackages", None)):
    if fn:
        res = fn()
        if isinstance(res, str): sp.append(res)
        elif isinstance(res, (list, tuple)): sp.extend(res)
print(json.dumps({"v": ".".join(map(str, sys.version_info[:3])), "s": sp}))`
	}
	cmd := exec.Command(pyBin, "-c", script)
	cmd.Dir = projRoot
	cmd.Env = buildCleanChildEnv()
	out, err := cmd.Output()
	if err != nil {
		return "", nil, fmt.Errorf("query python version (%s): %w", pyBin, err)
	}
	var parsed struct {
		V string   `json:"v"`
		S []string `json:"s"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		return "", nil, fmt.Errorf("parse python version output: %w", err)
	}
	var dirs []string
	seen := map[string]struct{}{}
	for _, d := range parsed.S {
		if d != "" && dirExists(d) {
			rp := resolveRealPath(d)
			if _, ok := seen[rp]; !ok {
				seen[rp] = struct{}{}
				dirs = append(dirs, rp)
			}
		}
	}
	return parsed.V, dirs, nil
}

func queryPytestVersionFallback(pyBin, projRoot string) (string, error) {
	cmd := exec.Command(pyBin, "-c", "import pytest; print(pytest.__version__)")
	cmd.Dir = projRoot
	cmd.Env = buildCleanChildEnv()
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func scanSitePackages(siteDirs []string) (pkgs []string, pytestVer, randPlugin string, editableRoots []string) {
	pkgSet := make(map[string]struct{})
	rootSet := make(map[string]struct{})

	for _, dir := range siteDirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			name := e.Name()
			if strings.HasSuffix(name, ".dist-info") || strings.HasSuffix(name, ".egg-info") {
				pkgSet[name] = struct{}{}
				low := strings.ToLower(name)
				if v, ok := strings.CutPrefix(low, "pytest-"); ok {
					ver := strings.TrimSuffix(strings.TrimSuffix(v, ".dist-info"), ".egg-info")
					if len(ver) > 0 && ver[0] >= '0' && ver[0] <= '9' {
						// Preserve original casing of version suffix from name.
						pytestVer = name[len("pytest-") : len("pytest-")+len(ver)]
					}
				}
				if strings.HasPrefix(low, "pytest_randomly-") || strings.HasPrefix(low, "pytest-randomly-") {
					randPlugin = "pytest-randomly"
				} else if strings.HasPrefix(low, "pytest_random_order-") || strings.HasPrefix(low, "pytest-random-order-") {
					randPlugin = "pytest-random-order"
				}
				continue
			}
			if strings.HasSuffix(name, ".pth") || strings.HasSuffix(name, ".egg-link") {
				data, err := os.ReadFile(filepath.Join(dir, name))
				if err != nil {
					continue
				}
				for _, line := range strings.Split(string(data), "\n") {
					line = strings.TrimSpace(line)
					if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "import ") {
						continue
					}
					if dirExists(line) {
						rootSet[resolveRealPath(line)] = struct{}{}
					}
				}
			}
		}
	}

	pkgs = make([]string, 0, len(pkgSet))
	for p := range pkgSet {
		pkgs = append(pkgs, p)
	}
	sort.Strings(pkgs)

	editableRoots = make([]string, 0, len(rootSet))
	for r := range rootSet {
		editableRoots = append(editableRoots, r)
	}
	sort.Strings(editableRoots)
	return pkgs, pytestVer, randPlugin, editableRoots
}

func isPythonShim(resolvedPath string) bool {
	base := filepath.Base(resolvedPath)
	if !strings.HasPrefix(base, "python") {
		return true
	}
	f, err := os.Open(resolvedPath)
	if err != nil {
		return false
	}
	defer f.Close()
	head := make([]byte, 2)
	n, _ := f.Read(head)
	return string(head[:n]) == "#!"
}

func hashPythonVersionPins(projRoot string) string {
	h := sha256.New()
	pinFiles := []string{".python-version", ".tool-versions", "mise.toml", ".mise.toml"}
	for _, dir := range ancestorDirs(projRoot, string(filepath.Separator)) {
		for _, name := range pinFiles {
			p := filepath.Join(dir, name)
			if data, err := os.ReadFile(p); err == nil {
				writeHashField(h, "pin", p)
				writeHashField(h, "content", string(data))
			}
		}
	}
	for _, key := range []string{"PYENV_VERSION", "ASDF_PYTHON_VERSION", "MISE_PYTHON_VERSION", "UV_PYTHON"} {
		writeHashField(h, key, os.Getenv(key))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// collectProjectFiles hashes project config, lockfiles, requirements, .python-version, and .env* files
// in projRoot and ancestors up to repoRoot.
func collectProjectFiles(proj ProjectInfo, hasher *fingerprint.Hasher) ([]cache.DepHash, error) {
	found := make(map[string]struct{})
	if proj.PytestCfg.ConfigFile != "" && fileExists(proj.PytestCfg.ConfigFile) {
		found[resolveRealPath(proj.PytestCfg.ConfigFile)] = struct{}{}
	}
	for _, dir := range ancestorDirs(proj.ProjectRoot, proj.RepoRoot) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			name := entry.Name()
			if isProjectInputFileName(name) {
				found[resolveRealPath(filepath.Join(dir, name))] = struct{}{}
			}
		}
	}

	out := make([]cache.DepHash, 0, len(found))
	for p := range found {
		var (
			digest string
			err    error
		)
		if fingerprint.IsNormalizableExt(p) {
			digest, err = hasher.HashDependency(p)
		} else {
			digest, err = hasher.HashFile(p)
		}
		if err != nil {
			return nil, fmt.Errorf("hash project file %s: %w", p, err)
		}
		out = append(out, cache.DepHash{Path: relSlashPath(proj.RepoRoot, p), Hash: digest})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

func isProjectInputFileName(name string) bool {
	switch name {
	case "pyproject.toml", "setup.cfg", "setup.py", "pytest.ini", ".pytest.ini", "tox.ini",
		"Pipfile.lock", ".python-version", ".env":
		return true
	}
	if strings.HasPrefix(name, ".env.") {
		return true
	}
	if strings.HasPrefix(name, "requirements") && (strings.HasSuffix(name, ".txt") || strings.HasSuffix(name, ".lock")) {
		return true
	}
	if strings.HasSuffix(name, ".lock") {
		return true
	}
	return false
}
