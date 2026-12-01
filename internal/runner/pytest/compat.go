package pytest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/chsotelo/pytestcache/internal/cache"
	"github.com/chsotelo/pytestcache/internal/fingerprint"
	"github.com/chsotelo/pytestcache/internal/integrate"
	"github.com/chsotelo/pytestcache/internal/lock"
)

// PTCVersion is set by cmd/ptc at startup so canary verdicts are keyed on the ptc version.
var PTCVersion = "dev"

const (
	compatSubdir           = "compat"
	incompatibleVerdictTTL = 24 * time.Hour
)

type canaryVerdict struct {
	Key           string `json:"key"`
	PytestVersion string `json:"pytestVersion"`
	PythonVersion string `json:"pythonVersion"`
	PluginsHash   string `json:"pluginsHash"`
	PluginCount   int    `json:"pluginCount"`
	PTCVersion    string `json:"ptcVersion"`
	PluginHash    string `json:"pluginHash"`
	EnvHash       string `json:"envHash,omitempty"`
	Compatible    bool   `json:"compatible"`
	Reason        string `json:"reason,omitempty"`
	DurationMs    int64  `json:"durationMs"`
	CheckedAt     string `json:"checkedAt"`
}

const pluginCompatProbeScript = `import os, sys
missing = []
if not hasattr(sys, "addaudithook"):
    missing.append("sys.addaudithook")
if os.name != "nt" and not hasattr(os, "waitstatus_to_exitcode"):
    missing.append("os.waitstatus_to_exitcode")
try:
    import pytest
except Exception as exc:
    print("import pytest failed: %s: %s" % (type(exc).__name__, exc))
    raise SystemExit(2)
for attr in ("Module", "TestReport", "hookimpl"):
    if not hasattr(pytest, attr):
        missing.append("pytest." + attr)
try:
    from _pytest.reports import CollectReport
except ImportError:
    CollectReport = getattr(pytest, "CollectReport", None)
if CollectReport is None:
    missing.append("CollectReport")
try:
    import _pytest.hookspec as hs
    for hname in ("pytest_report_to_serializable", "pytest_report_from_serializable", "pytest_make_collect_report"):
        if not hasattr(hs, hname):
            missing.append("hookspec." + hname)
except Exception as exc:
    missing.append("hookspec:" + type(exc).__name__)
if missing:
    print("missing pytest/python plugin APIs: " + ", ".join(missing))
    raise SystemExit(2)
`

var (
	pluginHashOnce  sync.Once
	pluginHashVal   string
	consoleHashOnce sync.Once
	consoleHashVal  string
)

func embeddedPluginHash() string {
	pluginHashOnce.Do(func() {
		data, err := embeddedAssets.ReadFile("assets/ptc_plugin.py")
		if err != nil {
			return
		}
		sum := sha256.Sum256(data)
		pluginHashVal = hex.EncodeToString(sum[:])
	})
	return pluginHashVal
}

func embeddedConsoleHash() string {
	consoleHashOnce.Do(func() {
		data, err := embeddedAssets.ReadFile("assets/ptc_console.py")
		if err != nil {
			return
		}
		sum := sha256.Sum256(data)
		consoleHashVal = hex.EncodeToString(sum[:])
	})
	return consoleHashVal
}

// checkCompatibility verifies minimum Python/pytest requirements and runs (or loads)
// the one-time behavioural canary for the (pytest, Python, sorted plugins) triple.
// A non-empty return means ptc must fall back to plain pytest uncached.
func checkCompatibility(ctx context.Context, env *runEnv) string {
	if env == nil {
		return ""
	}
	if reason := checkVersionSupport(env.proj.Python.PythonVersion, env.proj.Python.PytestVersion); reason != "" {
		if debugKeysEnabled() {
			env.canaryDebug = buildDebugCanaryInfo(env.proj.Python, "re-measured", "version support check failed", false, reason)
		}
		return reason
	}
	if env.proj.Python.PythonBin == "" || env.store == nil {
		if debugKeysEnabled() {
			env.canaryDebug = buildDebugCanaryInfo(env.proj.Python, "skipped", "missing python bin or store", true, "")
		}
		return ""
	}
	verdict, decision, decReason := ensureCanaryVerdictWithDebug(ctx, env.store.BaseDir, env.proj.ProjectRoot, env.proj.Python, false)
	if debugKeysEnabled() {
		env.canaryDebug = buildDebugCanaryInfo(env.proj.Python, decision, decReason, verdict.Compatible, verdict.Reason)
	}
	if verdict.Compatible {
		return ""
	}
	return verdict.Reason
}

// checkVersionSupport enforces real lower bounds (Python >= 3.9, pytest >= 7.4).
// Higher pytest versions are verified behaviourally by the canary rather than rejected.
func checkVersionSupport(pyVer, pytestVer string) string {
	if pyVer != "" {
		maj, min, ok := parseVersionMajorMinor(pyVer)
		if !ok {
			return fmt.Sprintf("unrecognized Python version %q", pyVer)
		}
		if maj < 3 || (maj == 3 && min < 9) {
			return fmt.Sprintf("Python %s is unsupported (requires >= 3.9)", pyVer)
		}
	}
	if pytestVer == "" || pytestVer == "unknown" {
		return "pytest not found or version unknown"
	}
	pMaj, pMin, ok := parseVersionMajorMinor(pytestVer)
	if !ok {
		return fmt.Sprintf("unrecognized pytest version %q", pytestVer)
	}
	if pMaj < 7 || (pMaj == 7 && pMin < 4) {
		return fmt.Sprintf("pytest %s is unsupported (requires >= 7.4)", pytestVer)
	}
	return ""
}

func parseVersionMajorMinor(ver string) (major, minor int, ok bool) {
	parts := strings.Split(strings.TrimSpace(ver), ".")
	if len(parts) < 2 {
		return 0, 0, false
	}
	maj, ok1 := parseLeadingDigits(parts[0])
	min, ok2 := parseLeadingDigits(parts[1])
	if !ok1 || !ok2 {
		return 0, 0, false
	}
	return maj, min, true
}

func parseLeadingDigits(s string) (int, bool) {
	end := 0
	for end < len(s) && s[end] >= '0' && s[end] <= '9' {
		end++
	}
	if end == 0 {
		return 0, false
	}
	n, err := strconv.Atoi(s[:end])
	if err != nil {
		return 0, false
	}
	return n, true
}

// canaryEnvHash hashes all interpreter/pytest environment variables that
// buildCanaryChildEnv preserves and that can alter Python or pytest behaviour
// (PYTHON* flags/filters, cleaned PYTHONPATH, locale, and plugin autoloading).
// Locale values are what the test interpreter sees, so a doctor started from
// the shell and a hook run share one verdict.
func canaryEnvVars() map[string]string {
	hookDirs := integrate.InstalledHookDirs()
	vars := make(map[string]string)
	for _, entry := range os.Environ() {
		name, val, ok := strings.Cut(entry, "=")
		if !ok || name == "" {
			continue
		}
		if fingerprint.IsShellBookkeeping(name) {
			continue
		}
		if strings.HasPrefix(name, "PYTHON") {
			if name == "PYTHONPATH" && len(hookDirs) > 0 {
				val = integrate.StripPythonPath(val, hookDirs...)
				if val == "" {
					continue
				}
			}
			vars[name] = val
			continue
		}
		switch name {
		case "LC_ALL", "LC_CTYPE", "LANG", "PYTEST_DISABLE_PLUGIN_AUTOLOAD":
			vars[name] = val
		}
	}
	if v, set := fingerprint.TestInterpreterEnvValue("LC_CTYPE"); set {
		vars["LC_CTYPE"] = v
	}
	// __CF_USER_TEXT_ENCODING is not hashed. CoreFoundation writes a
	// uid-dependent value the Go process cannot know, and the canary does
	// not read it. Hashing either the exported value or a blank would split
	// doctor from a hook run in a stripped environment.
	delete(vars, "__CF_USER_TEXT_ENCODING")
	return vars
}

func canaryEnvHash() string {
	vars := canaryEnvVars()
	keys := make([]string, 0, len(vars))
	for k := range vars {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	h := sha256.New()
	for _, k := range keys {
		h.Write([]byte(k))
		h.Write([]byte{'='})
		h.Write([]byte(vars[k]))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func computeCanaryKey(py PythonEnv) (key, pluginsHash string) {
	pluginsHash = hashStringList(py.InstalledPackages)
	pHash := embeddedPluginHash()
	cHash := embeddedConsoleHash()
	envHash := canaryEnvHash()
	h := sha256.New()
	for _, field := range []string{
		py.PytestVersion,
		py.PythonVersion,
		py.PythonResolved,
		strconv.FormatInt(py.PythonSize, 10),
		strconv.FormatInt(py.PythonMtimeNano, 10),
		pluginsHash,
		PTCVersion,
		pHash,
		cHash,
		envHash,
	} {
		h.Write([]byte(field))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)), pluginsHash
}

func ensureCanaryVerdict(ctx context.Context, baseCacheDir, projRoot string, py PythonEnv, forceRerun bool) canaryVerdict {
	v, _, _ := ensureCanaryVerdictWithDebug(ctx, baseCacheDir, projRoot, py, forceRerun)
	return v
}

func ensureCanaryVerdictWithDebug(ctx context.Context, baseCacheDir, projRoot string, py PythonEnv, forceRerun bool) (canaryVerdict, string, string) {
	key, pluginsHash := computeCanaryKey(py)
	verdictPath := filepath.Join(baseCacheDir, compatSubdir, key+".json")
	missReason := "no cached verdict"
	if forceRerun {
		missReason = "rerun forced"
	} else if baseCacheDir == "" {
		missReason = "no cache dir"
	} else {
		var v canaryVerdict
		var ok bool
		v, ok, missReason = readCanaryVerdictWithReason(verdictPath, key)
		if ok {
			decReason := "cached compatible verdict"
			if !v.Compatible {
				decReason = "cached incompatible verdict"
			}
			return v, "honoured", decReason
		}
	}

	var guard *lock.Guard
	if baseCacheDir != "" {
		lockPath := filepath.Join(baseCacheDir, compatSubdir, "locks", key+".lock")
		if g, err := lock.Acquire(lockPath, nil); err == nil {
			guard = g
			defer guard.Release()
		}
		if !forceRerun {
			if v, ok, r := readCanaryVerdictWithReason(verdictPath, key); ok {
				decReason := "cached compatible verdict"
				if !v.Compatible {
					decReason = "cached incompatible verdict"
				}
				return v, "honoured", decReason
			} else if r != "" {
				missReason = r
			}
		}
	}

	start := time.Now()
	reason := probePluginAPIs(ctx, py.PythonBin, projRoot)
	if reason == "" {
		reason = runBehaviouralCanary(ctx, py)
	}
	v := canaryVerdict{
		Key:           key,
		PytestVersion: py.PytestVersion,
		PythonVersion: py.PythonVersion,
		PluginsHash:   pluginsHash,
		PluginCount:   len(py.InstalledPackages),
		PTCVersion:    PTCVersion,
		PluginHash:    embeddedPluginHash(),
		EnvHash:       canaryEnvHash(),
		Compatible:    reason == "",
		Reason:        reason,
		DurationMs:    time.Since(start).Milliseconds(),
		CheckedAt:     time.Now().UTC().Format(time.RFC3339),
	}
	// Never persist a failed verdict produced under cancellation/timeout.
	if baseCacheDir != "" && (v.Compatible || ctx.Err() == nil) {
		_ = writeCanaryVerdict(verdictPath, v)
	}
	return v, "re-measured", missReason
}

func probePluginAPIs(ctx context.Context, pyBin, projRoot string) string {
	cmd := exec.CommandContext(ctx, pyBin, "-c", pluginCompatProbeScript)
	if tmpDir, err := os.MkdirTemp("", "ptc-probe-*"); err == nil {
		defer os.RemoveAll(tmpDir)
		cmd.Dir = tmpDir
	} else if projRoot != "" {
		cmd.Dir = projRoot
	}
	cmd.Env = buildCanaryChildEnv()
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	if err == nil {
		return ""
	}
	msg := strings.TrimSpace(out.String())
	if msg != "" {
		if idx := strings.IndexByte(msg, '\n'); idx >= 0 {
			msg = strings.TrimSpace(msg[:idx])
		}
		return msg
	}
	return fmt.Sprintf("pytest plugin compatibility probe failed: %v", err)
}

func hashStringList(items []string) string {
	h := sha256.New()
	for _, item := range items {
		h.Write([]byte(item))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func readCanaryVerdict(path, wantKey string) (canaryVerdict, bool) {
	v, ok, _ := readCanaryVerdictWithReason(path, wantKey)
	return v, ok
}

func readCanaryVerdictWithReason(path, wantKey string) (canaryVerdict, bool, string) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return canaryVerdict{}, false, "no cached verdict"
		}
		return canaryVerdict{}, false, "read cached verdict failed"
	}
	var v canaryVerdict
	if err := json.Unmarshal(data, &v); err != nil {
		return canaryVerdict{}, false, "corrupt cached verdict JSON"
	}
	if v.Key != wantKey || v.CheckedAt == "" {
		return canaryVerdict{}, false, "verdict key mismatch or missing timestamp"
	}
	if !v.Compatible {
		if v.Reason == "" {
			return canaryVerdict{}, false, "incompatible verdict missing reason"
		}
		checkedAt, err := time.Parse(time.RFC3339, v.CheckedAt)
		if err != nil {
			return canaryVerdict{}, false, "invalid verdict timestamp"
		}
		now := time.Now()
		if now.Sub(checkedAt) >= incompatibleVerdictTTL || checkedAt.After(now.Add(time.Minute)) {
			return canaryVerdict{}, false, "expired incompatible verdict"
		}
	}
	return v, true, ""
}

func writeCanaryVerdict(path string, v canaryVerdict) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return cache.WriteFileAtomic(path, data, 0o644)
}
