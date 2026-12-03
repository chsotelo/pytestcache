package pytest

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/chsotelo/pytestcache/internal/config"
	"github.com/chsotelo/pytestcache/internal/fingerprint"
)

// BypassDetail identifies the first unsupported option (or node id) that caused
// ptc to pass through to plain pytest, along with where that option came from.
type BypassDetail struct {
	Option string
	Source string
}

// ServeDiagnosis describes whether a pytest invocation in a project would be served by ptc.
type ServeDiagnosis struct {
	Served bool
	Reason string
}

// ParsedArgs captures parsed pytest CLI + addopts options and positional test targets.
type ParsedArgs struct {
	BypassCache    bool
	NoRevalidate   bool
	Workers        int
	HasWorkersFlag bool
	NoXdist        bool
	ImportMode     string
	ReportChars    string
	// JUnitXML is the path of --junit-xml / --junitxml. It is output only:
	// not part of the cache key. A full hit still has to write every cached
	// testcase into that file.
	JUnitXML string
	// Timeout and TimeoutMethod come from pytest-timeout. A timeout turns a
	// pass into a failure, so both join CacheableFlags. They are forwarded
	// only to processes that execute tests, never to a collect-only walk.
	Timeout        string
	TimeoutMethod  string
	Positionals    []string
	CacheableFlags []string
	DiscoveryFlags []string
	ZygoteFlags    []string
	SharedFlags    []string
	// Changed is ptc's own --changed <base>. Pytest has no equivalent, so the
	// flag and its value are stripped before pytest is called. ChangedMissing
	// is set when the flag was given with no value: that is a usage error.
	Changed        bool
	ChangedSince   string
	ChangedMissing bool
	BypassDetail   BypassDetail
}

// ParseArgs parses pytest options from config addopts followed by CLI args.
// Options not in the v1 allowlist, or node ids (containing "::"), set BypassCache=true.
func ParseArgs(addopts, cliArgs []string) ParsedArgs {
	return ParseArgsWithEnv(addopts, "", cliArgs)
}

// ParseArgsWithEnv parses config addopts, PYTEST_ADDOPTS from the environment, and CLI args.
func ParseArgsWithEnv(addopts []string, envAddopts string, cliArgs []string) ParsedArgs {
	return ParseArgsDetailed(addopts, "", envAddopts, cliArgs)
}

// ParseArgsDetailed parses config addopts (with an optional config source label),
// PYTEST_ADDOPTS, and CLI args, recording the first unsupported option and its source.
func ParseArgsDetailed(addopts []string, addoptsSource, envAddopts string, cliArgs []string) ParsedArgs {
	envTokens, envOK := splitShellWordsStrict(envAddopts)
	if addoptsSource == "" {
		addoptsSource = "addopts"
	}
	combined := make([]string, 0, len(addopts)+len(envTokens)+len(cliArgs))
	combined = append(combined, addopts...)
	combined = append(combined, envTokens...)
	combined = append(combined, cliArgs...)

	envStart := len(addopts)
	envEnd := envStart + len(envTokens)

	out := ParsedArgs{
		Workers:    maxInt(runtime.NumCPU(), 1),
		ImportMode: "prepend",
	}

	if !envOK {
		out.BypassCache = true
		out.BypassDetail = BypassDetail{
			Option: envAddopts,
			Source: "PYTEST_ADDOPTS (invalid quoting)",
		}
	}

	// BuildSharedFlags from cliArgs with ptc-only flags stripped (pytest reads addopts itself).
	out.SharedFlags = stripPTCFlags(cliArgs)

	sourceForIndex := func(idx int) string {
		switch {
		case idx < envStart:
			return addoptsSource
		case idx < envEnd:
			return "PYTEST_ADDOPTS"
		default:
			return "command line"
		}
	}
	recordBypass := func(opt, source string) {
		out.BypassCache = true
		if out.BypassDetail.Option == "" {
			out.BypassDetail = BypassDetail{Option: opt, Source: source}
		}
	}

	for i := 0; i < len(combined); i++ {
		arg := combined[i]
		fromEnv := i >= envStart && i < envEnd
		src := sourceForIndex(i)

		if arg == "--" {
			for j := i + 1; j < len(combined); j++ {
				pos := combined[j]
				if strings.Contains(pos, "::") {
					recordBypass(pos, sourceForIndex(j))
				}
				out.Positionals = append(out.Positionals, pos)
			}
			break
		}

		if !strings.HasPrefix(arg, "-") || arg == "-" {
			if strings.Contains(arg, "::") {
				recordBypass(arg, src)
			}
			out.Positionals = append(out.Positionals, arg)
			continue
		}

		var target ParsedArgs
		if !fromEnv {
			nextIdx, ok := parseOption(&out, combined, i)
			if !ok {
				recordBypass(formatRejectedOption(combined, i, nextIdx), src)
			}
			i = nextIdx
			continue
		}
		target = out
		target.CacheableFlags = nil
		target.DiscoveryFlags = nil
		target.ZygoteFlags = nil
		nextIdx, ok := parseOption(&target, combined, i)
		if !ok {
			recordBypass(formatRejectedOption(combined, i, nextIdx), src)
		} else {
			out.NoRevalidate = target.NoRevalidate
			out.Workers = target.Workers
			out.HasWorkersFlag = target.HasWorkersFlag
			out.NoXdist = target.NoXdist
			out.ImportMode = target.ImportMode
			out.ReportChars = target.ReportChars
			out.JUnitXML = target.JUnitXML
			out.Timeout = target.Timeout
			out.TimeoutMethod = target.TimeoutMethod
			out.CacheableFlags = append(out.CacheableFlags, target.CacheableFlags...)
			out.ZygoteFlags = append(out.ZygoteFlags, target.ZygoteFlags...)
			out.Changed = target.Changed
			out.ChangedSince = target.ChangedSince
			out.ChangedMissing = target.ChangedMissing
		}
		i = nextIdx
	}

	return out
}

func formatRejectedOption(args []string, start, end int) string {
	if end <= start || end >= len(args) {
		return args[start]
	}
	return strings.Join(args[start:end+1], " ")
}

// DiagnoseProjectServe reports whether a pytest run in workDir (with cliArgs)
// would be served by ptc, and if not, names the exact unsupported option and source.
func DiagnoseProjectServe(workDir string, pyCfg PytestConfig, pyEnv PythonEnv, compatOK bool, compatReason string, cliArgs []string) ServeDiagnosis {
	if config.IsDisabled() {
		return ServeDiagnosis{
			Served: false,
			Reason: fmt.Sprintf("disabled via %s=%s", config.EnvDisable, os.Getenv(config.EnvDisable)),
		}
	}
	if !compatOK {
		reason := compatReason
		if reason == "" {
			reason = "environment incompatible"
		}
		return ServeDiagnosis{
			Served: false,
			Reason: fmt.Sprintf("environment incompatible (%s)", reason),
		}
	}
	addoptsSrc := formatAddoptsSource(workDir, pyCfg.ConfigFile)
	parsed := ParseArgsDetailed(pyCfg.AddOpts, addoptsSrc, os.Getenv("PYTEST_ADDOPTS"), cliArgs)
	if parsed.BypassCache {
		if parsed.BypassDetail.Option != "" {
			return ServeDiagnosis{
				Served: false,
				Reason: fmt.Sprintf("unsupported option %q from %s", parsed.BypassDetail.Option, parsed.BypassDetail.Source),
			}
		}
		return ServeDiagnosis{
			Served: false,
			Reason: "unsupported pytest options",
		}
	}
	if opt, src := findMissingXdistOption(pyCfg.AddOpts, addoptsSrc, os.Getenv("PYTEST_ADDOPTS"), cliArgs, pyEnv); opt != "" {
		return ServeDiagnosis{
			Served: false,
			Reason: fmt.Sprintf("option %q from %s requires pytest-xdist (not installed)", opt, src),
		}
	}
	if opt, src := findMissingTimeoutOption(pyCfg.AddOpts, addoptsSrc, os.Getenv("PYTEST_ADDOPTS"), cliArgs, pyEnv); opt != "" {
		return ServeDiagnosis{
			Served: false,
			Reason: fmt.Sprintf("option %q from %s requires pytest-timeout (not installed)", opt, src),
		}
	}
	return ServeDiagnosis{
		Served: true,
		Reason: "served by ptc",
	}
}

func formatAddoptsSource(workDir, configFile string) string {
	if configFile == "" {
		return "addopts"
	}
	workAbs := resolveRealPath(workDir)
	cfgAbs := resolveRealPath(configFile)
	label := configFile
	if rel, err := filepath.Rel(workAbs, cfgAbs); err == nil && rel != "" && !strings.HasPrefix(rel, ".."+string(filepath.Separator)+"..") {
		label = filepath.ToSlash(rel)
	}
	return label + " addopts"
}

func findMissingXdistOption(addopts []string, addoptsSource, envAddopts string, cliArgs []string, pyEnv PythonEnv) (string, string) {
	if len(pyEnv.InstalledPackages) == 0 || hasInstalledPackage(pyEnv.InstalledPackages, "pytest_xdist-", "pytest-xdist-") {
		return "", ""
	}
	envTokens := splitShellWords(envAddopts)
	check := func(tokens []string, src string) (string, string) {
		for i := 0; i < len(tokens); i++ {
			arg := tokens[i]
			if arg == "--" {
				break
			}
			name, _, hasEq := strings.Cut(arg, "=")
			if name == "-n" || name == "--numprocesses" || name == "--dist" || (strings.HasPrefix(arg, "-n") && !hasEq && len(arg) > 2) {
				if !hasEq && !(strings.HasPrefix(arg, "-n") && len(arg) > 2) && i+1 < len(tokens) {
					return arg + " " + tokens[i+1], src
				}
				return arg, src
			}
		}
		return "", ""
	}
	if opt, src := check(addopts, addoptsSource); opt != "" {
		return opt, src
	}
	if opt, src := check(envTokens, "PYTEST_ADDOPTS"); opt != "" {
		return opt, src
	}
	return check(cliArgs, "command line")
}

func findMissingTimeoutOption(addopts []string, addoptsSource, envAddopts string, cliArgs []string, pyEnv PythonEnv) (string, string) {
	if len(pyEnv.InstalledPackages) == 0 || hasInstalledPackage(pyEnv.InstalledPackages, "pytest_timeout-", "pytest-timeout-") {
		return "", ""
	}
	envTokens := splitShellWords(envAddopts)
	check := func(tokens []string, src string) (string, string) {
		for i := 0; i < len(tokens); i++ {
			arg := tokens[i]
			if arg == "--" {
				break
			}
			name, _, hasEq := strings.Cut(arg, "=")
			if !isTimeoutOption(name) {
				continue
			}
			if !hasEq && i+1 < len(tokens) && !strings.HasPrefix(tokens[i+1], "-") {
				return arg + " " + tokens[i+1], src
			}
			return arg, src
		}
		return "", ""
	}
	if opt, src := check(addopts, addoptsSource); opt != "" {
		return opt, src
	}
	if opt, src := check(envTokens, "PYTEST_ADDOPTS"); opt != "" {
		return opt, src
	}
	return check(cliArgs, "command line")
}

// passthroughReason is the text DiagnoseProjectServe would give for this
// invocation. The run log stores it so `ptc log` can say why.
func passthroughReason(workDir string, cliArgs []string) string {
	repoRoot := fingerprint.FindRepoRoot(resolveRealPath(workDir))
	pyCfg := LoadPytestConfig(workDir, repoRoot)
	return DiagnoseProjectServe(workDir, pyCfg, PythonEnv{}, true, "", cliArgs).Reason
}

// findMissingPluginOption reports the first xdist or timeout option whose
// plugin is not installed. Empty InstalledPackages means the environment
// could not be listed; that case is not treated as missing.
func findMissingPluginOption(env *runEnv, cliArgs []string) (string, string) {
	if env == nil {
		return "", ""
	}
	pyCfg := env.proj.PytestCfg
	src := formatAddoptsSource(env.proj.ProjectRoot, pyCfg.ConfigFile)
	py := env.proj.Python
	if opt, from := findMissingXdistOption(pyCfg.AddOpts, src, os.Getenv("PYTEST_ADDOPTS"), cliArgs, py); opt != "" {
		return opt, from
	}
	return findMissingTimeoutOption(pyCfg.AddOpts, src, os.Getenv("PYTEST_ADDOPTS"), cliArgs, py)
}

func missingPluginFor(opt string) string {
	name, _, _ := strings.Cut(opt, "=")
	name, _, _ = strings.Cut(name, " ")
	if isTimeoutOption(name) {
		return "pytest-timeout"
	}
	return "pytest-xdist"
}

func isTimeoutOption(name string) bool {
	switch name {
	case "--timeout", "--timeout-method", "--timeout_method":
		return true
	}
	return false
}

func validTimeoutMethod(val string) bool {
	switch val {
	case "signal", "thread":
		return true
	}
	return false
}

func hasInstalledPackage(pkgs []string, prefixes ...string) bool {
	for _, pkg := range pkgs {
		low := strings.ToLower(pkg)
		for _, pref := range prefixes {
			if strings.HasPrefix(low, pref) {
				return true
			}
		}
	}
	return false
}

// stripPTCFlags drops flags ptc consumes and pytest must never see.
func stripPTCFlags(args []string) []string {
	if len(args) == 0 {
		return nil
	}
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--no-revalidate" {
			continue
		}
		name, _, hasEq := strings.Cut(a, "=")
		if name == "--changed" {
			if !hasEq && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				i++
			}
			continue
		}
		out = append(out, a)
	}
	return out
}

func parseOption(out *ParsedArgs, args []string, i int) (int, bool) {
	arg := args[i]
	name, eqVal, hasEq := strings.Cut(arg, "=")

	if arg == "--no-revalidate" {
		out.NoRevalidate = true
		return i, true
	}

	// --changed <base> is ptc's own selection. It is not a pytest flag and not
	// part of any cache key. A missing value is a usage error (ChangedMissing),
	// not a passthrough: returning false would also set BypassCache.
	if name == "--changed" {
		if hasEq {
			if eqVal == "" {
				out.ChangedMissing = true
				return i, true
			}
			out.Changed = true
			out.ChangedSince = eqVal
			return i, true
		}
		if i+1 >= len(args) || strings.HasPrefix(args[i+1], "-") {
			out.ChangedMissing = true
			return i, true
		}
		out.Changed = true
		out.ChangedSince = args[i+1]
		return i + 1, true
	}

	// Exact simple boolean flags (output/execution only; not part of cache key)
	switch arg {
	case "-q", "--quiet", "-qq", "-v", "--verbose", "-vv", "-x", "--exitfirst", "-s", "--no-header":
		out.ZygoteFlags = append(out.ZygoteFlags, arg)
		return i, true
	case "--strict-markers", "--strict-config":
		out.CacheableFlags = append(out.CacheableFlags, arg)
		out.DiscoveryFlags = append(out.DiscoveryFlags, arg)
		out.ZygoteFlags = append(out.ZygoteFlags, arg)
		return i, true
	}

	// --tb=* (output formatting only; not part of cache key)
	if name == "--tb" {
		val, nextI, ok := takeFlagValue(args, i, eqVal, hasEq)
		if !ok {
			return i, false
		}
		out.ZygoteFlags = append(out.ZygoteFlags, "--tb="+val)
		return nextI, true
	}

	// --color=* (output formatting only; not part of cache key)
	if name == "--color" {
		val, nextI, ok := takeFlagValue(args, i, eqVal, hasEq)
		if !ok {
			return i, false
		}
		out.ZygoteFlags = append(out.ZygoteFlags, "--color="+val)
		return nextI, true
	}

	// --import-mode=*
	if name == "--import-mode" {
		val, nextI, ok := takeFlagValue(args, i, eqVal, hasEq)
		if !ok {
			return i, false
		}
		out.ImportMode = val
		out.CacheableFlags = append(out.CacheableFlags, "--import-mode="+val)
		out.DiscoveryFlags = append(out.DiscoveryFlags, "--import-mode="+val)
		out.ZygoteFlags = append(out.ZygoteFlags, "--import-mode="+val)
		return nextI, true
	}

	// -m <expr>
	if name == "-m" || (strings.HasPrefix(arg, "-m") && !hasEq && len(arg) > 2) {
		val, nextI, ok := takeShortOrEqValue(args, i, "-m", eqVal, hasEq)
		if !ok {
			return i, false
		}
		out.CacheableFlags = append(out.CacheableFlags, "-m="+val)
		out.DiscoveryFlags = append(out.DiscoveryFlags, "-m", val)
		out.ZygoteFlags = append(out.ZygoteFlags, "-m", val)
		return nextI, true
	}

	// -r* (report chars, e.g. -ra, -rfE, -r a; output only, not part of cache key)
	if name == "-r" || (strings.HasPrefix(arg, "-r") && !hasEq && len(arg) > 2) {
		val, nextI, ok := takeShortOrEqValue(args, i, "-r", eqVal, hasEq)
		if !ok {
			return i, false
		}
		out.ReportChars = val
		out.ZygoteFlags = append(out.ZygoteFlags, "-r"+val)
		return nextI, true
	}

	// -p <plugin> (only no:cacheprovider and no:xdist supported; neither affects cache key)
	if name == "-p" || (strings.HasPrefix(arg, "-p") && !hasEq && len(arg) > 2) {
		val, nextI, ok := takeShortOrEqValue(args, i, "-p", eqVal, hasEq)
		if !ok {
			return i, false
		}
		switch val {
		case "no:cacheprovider":
			out.DiscoveryFlags = append(out.DiscoveryFlags, "-p", "no:cacheprovider")
			out.ZygoteFlags = append(out.ZygoteFlags, "-p", "no:cacheprovider")
			return nextI, true
		case "no:xdist":
			out.NoXdist = true
			return nextI, true
		default:
			if strings.HasPrefix(val, "no:") && len(val) > 3 {
				out.CacheableFlags = append(out.CacheableFlags, "-p="+val)
				out.DiscoveryFlags = append(out.DiscoveryFlags, "-p", val)
				out.ZygoteFlags = append(out.ZygoteFlags, "-p", val)
				return nextI, true
			}
			return nextI, false
		}
	}

	// -n <N|auto> / --numprocesses (xdist: not part of cache key)
	if name == "-n" || name == "--numprocesses" || (strings.HasPrefix(arg, "-n") && !hasEq && len(arg) > 2) {
		prefix := "-n"
		if name == "--numprocesses" {
			prefix = "--numprocesses"
		}
		val, nextI, ok := takeShortOrEqValue(args, i, prefix, eqVal, hasEq)
		if !ok {
			return i, false
		}
		workers, valid := parseWorkersValue(val)
		if !valid {
			return nextI, false
		}
		out.Workers = workers
		out.HasWorkersFlag = true
		return nextI, true
	}

	// --durations and --junit-xml write reports. They do not change which tests
	// run or what they assert, so they are not part of the cache key. pytest
	// still receives them.
	if name == "--durations" || name == "--durations-min" {
		val, nextI, ok := takeFlagValue(args, i, eqVal, hasEq)
		if !ok {
			return i, false
		}
		out.ZygoteFlags = append(out.ZygoteFlags, name+"="+val)
		return nextI, true
	}
	if name == "--junit-xml" || name == "--junitxml" {
		val, nextI, ok := takeFlagValue(args, i, eqVal, hasEq)
		if !ok {
			return i, false
		}
		out.JUnitXML = val
		out.ZygoteFlags = append(out.ZygoteFlags, name+"="+val)
		return nextI, true
	}

	// pytest-timeout. The value changes outcomes, so it joins the cache key.
	// DiscoveryFlags stay empty: a collect-only walk must not start timers.
	if name == "--timeout" {
		val, nextI, ok := takeFlagValue(args, i, eqVal, hasEq)
		if !ok || !validTimeoutValue(val) {
			return nextI, false
		}
		out.Timeout = val
		flag := "--timeout=" + val
		out.CacheableFlags = append(out.CacheableFlags, flag)
		out.ZygoteFlags = append(out.ZygoteFlags, flag)
		return nextI, true
	}
	if name == "--timeout-method" || name == "--timeout_method" {
		val, nextI, ok := takeFlagValue(args, i, eqVal, hasEq)
		if !ok || !validTimeoutMethod(val) {
			return nextI, false
		}
		out.TimeoutMethod = val
		flag := "--timeout-method=" + val
		out.CacheableFlags = append(out.CacheableFlags, flag)
		out.ZygoteFlags = append(out.ZygoteFlags, flag)
		return nextI, true
	}

	// --dist loadfile|load|loadscope (xdist: not part of cache key)
	if name == "--dist" {
		val, nextI, ok := takeFlagValue(args, i, eqVal, hasEq)
		if !ok {
			return i, false
		}
		switch val {
		case "loadfile", "load", "loadscope":
			return nextI, true
		default:
			return nextI, false
		}
	}

	return i, false
}

func takeFlagValue(args []string, i int, eqVal string, hasEq bool) (string, int, bool) {
	if hasEq {
		return eqVal, i, eqVal != ""
	}
	if i+1 >= len(args) {
		return "", i, false
	}
	return args[i+1], i + 1, true
}

func takeShortOrEqValue(args []string, i int, flag, eqVal string, hasEq bool) (string, int, bool) {
	if hasEq {
		return eqVal, i, eqVal != ""
	}
	if len(args[i]) > len(flag) && strings.HasPrefix(args[i], flag) {
		return args[i][len(flag):], i, true
	}
	if i+1 >= len(args) {
		return "", i, false
	}
	return args[i+1], i + 1, true
}

func validTimeoutValue(val string) bool {
	if val == "" {
		return false
	}
	for _, c := range val {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func parseWorkersValue(val string) (int, bool) {
	if val == "auto" || val == "logical" {
		return maxInt(runtime.NumCPU(), 1), true
	}
	n, err := strconv.Atoi(val)
	if err != nil || n < 0 {
		return 0, false
	}
	if n == 0 {
		return 1, true
	}
	return n, true
}
