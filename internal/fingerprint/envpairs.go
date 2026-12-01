package fingerprint

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"sort"
	"strings"

	"github.com/chsotelo/pytestcache/internal/integrate"
)

const (
	// SystemTimezoneKey carries the host timezone when TZ is unset.
	SystemTimezoneKey = "system:localtime"
	localtimePath     = "/etc/localtime"
	// EnvNamesKey is recorded when a test iterates over os.environ.
	EnvNamesKey       = "ptc:env-names"
	envNamesSeparator = ","
	internalEnvPrefix = "PYTESTCACHE_"
)

// ShellBookkeepingNames are set by the shell for itself. They are excluded
// from the enumeration set (ptc:env-names) and from the canary env hash.
// A test that reads one of them by name still gets a per-variable dependency.
func ShellBookkeepingNames() []string {
	return []string{
		shellBookkeepingUnderscore,
		shellBookkeepingOldPWD,
		shellBookkeepingPS1,
		shellBookkeepingPS2,
		shellBookkeepingPS4,
	}
}

// PTCOwnEnvKeys are set by ptc for itself and its plugin; excluded from child env listings.
func PTCOwnEnvKeys() []string {
	return []string{
		"PTC_DISABLE", "PTC_VERBOSE", "PTC_MODE", "PTC_FILES_FILE", "PTC_JOBS",
		"PTC_RECORD_DIR", "PTC_REPO_ROOT", "PTC_PROJECT_ROOT", "PTC_RUNTIME_DIR",
		"PTC_TMP_BASES", "PTC_CACHED_REPORTS_FILE", "PTC_REVALIDATE_SEED",
		"PTC_INVOKED_BY", "PTC_CLOSED_PORT",
		integrate.EnvHookActive, integrate.EnvHookDir, integrate.EnvHookPython, integrate.EnvHookBin,
		integrate.EnvHookForm, integrate.EnvHookScript,
	}
}

// ReadEnvNames returns sorted names of environment variables visible to tests.
func ReadEnvNames() string {
	return ReadEnvNamesWithRuntime("")
}

// ReadEnvNamesWithRuntime returns sorted names of environment variables visible to tests,
// omitting PYTHONPATH when it only holds transparent-hook or runtime directories.
// The set is what the test interpreter enumerates: PEP 538 adds LC_CTYPE in the
// C/POSIX locale, a macOS interpreter adds __CF_USER_TEXT_ENCODING, and shell
// bookkeeping names are left out.
func ReadEnvNamesWithRuntime(runtimeDir string) string {
	names := visibleTestEnvNames(runtimeDir)
	sort.Strings(names)
	return strings.Join(names, envNamesSeparator)
}

func cleanHookPythonPath(val, runtimeDir string) (string, bool) {
	if val == "" {
		return "", true
	}
	stripDirs := integrate.InstalledHookDirs()
	if runtimeDir != "" {
		stripDirs = append(stripDirs, runtimeDir)
	}
	if len(stripDirs) == 0 {
		return val, true
	}
	cleaned := integrate.StripPythonPath(val, stripDirs...)
	if cleaned == "" {
		// Hook/runtime-only PYTHONPATH would be unset in a plain run.
		return "", false
	}
	return cleaned, true
}

// LookupEnvValueWithRuntime reads one recorded key, stripping hook and runtime
// directories from PYTHONPATH so hook and direct invocations share keys.
func LookupEnvValueWithRuntime(key, runtimeDir string) (string, bool) {
	if key == EnvNamesKey {
		return ReadEnvNamesWithRuntime(runtimeDir), true
	}
	if v, set, added := interpreterAdded(key); added {
		return v, set
	}
	v, ok := os.LookupEnv(key)
	if key == "PYTHONPATH" && ok {
		return cleanHookPythonPath(v, runtimeDir)
	}
	return v, ok
}

// LookupEnvValue reads one recorded key: a real env var or EnvNamesKey.
func LookupEnvValue(key string) (string, bool) {
	return LookupEnvValueWithRuntime(key, "")
}

// DescribeEnvNamesChange lists the names added to and removed from a recorded EnvNamesKey value.
func DescribeEnvNamesChange(oldValue, curValue string) string {
	old := map[string]struct{}{}
	for _, n := range strings.Split(oldValue, envNamesSeparator) {
		if n != "" {
			old[n] = struct{}{}
		}
	}
	var parts []string
	for _, n := range strings.Split(curValue, envNamesSeparator) {
		if n == "" {
			continue
		}
		if _, ok := old[n]; !ok {
			parts = append(parts, "+"+n)
		}
		delete(old, n)
	}
	removed := make([]string, 0, len(old))
	for n := range old {
		removed = append(removed, "-"+n)
	}
	sort.Strings(removed)
	return strings.Join(append(parts, removed...), " ")
}

// CollectAllowlistedEnv reads the base-key env vars: CI, TZ, LANG, LC_ALL, PYTHONHASHSEED,
// PYTHON* (with runtimeDir stripped from PYTHONPATH), PYTEST_* (except worker/current test),
// keys from ptc.json env, and system:localtime.
func CollectAllowlistedEnv(extraKeys []string, runtimeDir string) []EnvPair {
	keys := map[string]struct{}{}
	for _, k := range []string{"CI", "TZ", "LANG", "LC_ALL", "PYTHONHASHSEED"} {
		keys[k] = struct{}{}
	}
	for _, k := range extraKeys {
		if k != "" {
			keys[k] = struct{}{}
		}
	}
	for _, entry := range os.Environ() {
		name, _, ok := strings.Cut(entry, "=")
		if !ok || name == "" {
			continue
		}
		if strings.HasPrefix(name, "PYTHON") {
			keys[name] = struct{}{}
		} else if strings.HasPrefix(name, "PYTEST_") && name != "PYTEST_CURRENT_TEST" && name != "PYTEST_XDIST_WORKER" {
			keys[name] = struct{}{}
		}
	}

	pairs := make([]EnvPair, 0, len(keys)+1)
	hookDirs := integrate.InstalledHookDirs()
	for k := range keys {
		v, ok := os.LookupEnv(k)
		if k == "PYTHONPATH" && ok {
			stripDirs := append([]string(nil), hookDirs...)
			if runtimeDir != "" {
				stripDirs = append(stripDirs, runtimeDir)
			}
			if len(stripDirs) > 0 && v != "" {
				v = integrate.StripPythonPath(v, stripDirs...)
				if v == "" {
					continue
				}
			}
		}
		pairs = append(pairs, EnvPair{Key: k, Value: v, Set: ok})
	}
	zone := ReadSystemTimezone(localtimePath)
	pairs = append(pairs, EnvPair{Key: SystemTimezoneKey, Value: zone, Set: zone != ""})
	sort.Slice(pairs, func(i, j int) bool { return pairs[i].Key < pairs[j].Key })
	return pairs
}

// ReadSystemTimezone identifies the zone behind a localtime file.
func ReadSystemTimezone(path string) string {
	if target, err := os.Readlink(path); err == nil {
		return target
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return rawHashPrefix + hex.EncodeToString(sum[:])
}
