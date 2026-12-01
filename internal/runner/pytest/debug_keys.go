package pytest

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/chsotelo/pytestcache/internal/cache"
	"github.com/chsotelo/pytestcache/internal/fingerprint"
)

const envDebugKeys = "PTC_DEBUG_KEYS"

var debugKeysWriteMu sync.Mutex

func debugKeysPath() string {
	return os.Getenv(envDebugKeys)
}

func debugKeysEnabled() bool {
	return debugKeysPath() != ""
}

type debugEnvPair struct {
	Key    string `json:"key"`
	Set    bool   `json:"set"`
	Value  string `json:"value,omitempty"`
	SHA256 string `json:"sha256,omitempty"`
	Len    int    `json:"len,omitempty"`
}

type debugBaseKeyInputs struct {
	FormatVersion     string          `json:"formatVersion"`
	NormalizeVersion  string          `json:"normalizeVersion,omitempty"`
	PythonBin         string          `json:"pythonBin"`
	PythonResolved    string          `json:"pythonResolved"`
	PythonSize        int64           `json:"pythonSize"`
	PythonMtimeNano   int64           `json:"pythonMtimeNano"`
	PythonVersion     string          `json:"pythonVersion"`
	PytestVersion     string          `json:"pytestVersion"`
	PackagesCount     int             `json:"packagesCount"`
	PackagesHash      string          `json:"packagesHash"`
	ConfigHash        string          `json:"configHash"`
	ProjectFiles      []cache.DepHash `json:"projectFiles,omitempty"`
	Conftests         []cache.DepHash `json:"conftests,omitempty"`
	Args              []string        `json:"args,omitempty"`
	TestFile          string          `json:"testFile"`
	TestFileHash      string          `json:"testFileHash"`
	Env               []debugEnvPair  `json:"env,omitempty"`
	EnvNames          []string        `json:"envNames,omitempty"`
	InvokedForm       string          `json:"invokedForm"`
	InvokerEquivalent bool            `json:"invokerEquivalent"`
	InvokerReason     string          `json:"invokerReason,omitempty"`
	InvokerKeyForm    string          `json:"invokerKeyForm,omitempty"`
}

type debugZygoteInfo struct {
	Present           bool                 `json:"present"`
	Modules           []string             `json:"modules,omitempty"`
	Reads             []string             `json:"reads,omitempty"`
	EnvReads          []string             `json:"envReads,omitempty"`
	ExecutedFuncs     []cache.ExecutedFunc `json:"executedFuncs,omitempty"`
	ProbeMode         bool                 `json:"probeMode,omitempty"`
	InstrumentedFiles []string             `json:"instrumentedFiles,omitempty"`
	Threads           int                  `json:"threads,omitempty"`
	OpenSockets       int                  `json:"openSockets,omitempty"`
	FellBack          bool                 `json:"fellBack,omitempty"`
	FallbackReason    string               `json:"fallbackReason,omitempty"`
	SessionModules    []string             `json:"sessionModules,omitempty"`
	SessionReads      []string             `json:"sessionReads,omitempty"`
	SessionEnvReads   []string             `json:"sessionEnvReads,omitempty"`
}

type debugFullKeyInputs struct {
	Source            string               `json:"source"`
	BaseKey           string               `json:"baseKey"`
	StaticOnly        bool                 `json:"staticOnly,omitempty"`
	ProbeMode         bool                 `json:"probeMode,omitempty"`
	Deps              []cache.DepHash      `json:"deps,omitempty"`
	Envs              []debugEnvPair       `json:"envs,omitempty"`
	EnvNames          []string             `json:"envNames,omitempty"`
	ExecutedFuncs     []cache.ExecutedFunc `json:"executedFuncs,omitempty"`
	InstrumentedFiles []string             `json:"instrumentedFiles,omitempty"`
	WholeFileDeps     []string             `json:"wholeFileDeps,omitempty"`
	ZygoteRecord      *debugZygoteInfo     `json:"zygoteRecord,omitempty"`
}

type debugDiscoveryInputs struct {
	FormatVersion  string          `json:"formatVersion"`
	ProjectRoot    string          `json:"projectRoot"`
	PythonVersion  string          `json:"pythonVersion"`
	PytestVersion  string          `json:"pytestVersion"`
	ProjectFiles   []cache.DepHash `json:"projectFiles,omitempty"`
	Conftests      []cache.DepHash `json:"conftests,omitempty"`
	DiscoveryFlags []string        `json:"discoveryFlags,omitempty"`
	Positionals    []string        `json:"positionals,omitempty"`
	InvokerKeyForm string          `json:"invokerKeyForm,omitempty"`
	Incremental    bool            `json:"incremental"`
	CandidateCount int             `json:"candidateCount"`
	FromCache      bool            `json:"fromCache"`
}

type debugCanaryInfo struct {
	Key             string            `json:"key"`
	PluginsHash     string            `json:"pluginsHash"`
	PluginHash      string            `json:"pluginHash"`
	ConsoleHash     string            `json:"consoleHash"`
	EnvHash         string            `json:"envHash"`
	EnvVars         map[string]string `json:"envVars,omitempty"`
	PythonBin       string            `json:"pythonBin"`
	PythonResolved  string            `json:"pythonResolved"`
	PythonSize      int64             `json:"pythonSize"`
	PythonMtimeNano int64             `json:"pythonMtimeNano"`
	PythonVersion   string            `json:"pythonVersion"`
	PytestVersion   string            `json:"pytestVersion"`
	PTCVersion      string            `json:"ptcVersion"`
	Decision        string            `json:"decision"`
	DecisionReason  string            `json:"decisionReason,omitempty"`
	Compatible      bool              `json:"compatible"`
	Reason          string            `json:"reason,omitempty"`
}

type debugKeyLine struct {
	Timestamp          string                `json:"timestamp"`
	Command            string                `json:"command"`
	File               string                `json:"file,omitempty"`
	AbsPath            string                `json:"absPath,omitempty"`
	Hit                bool                  `json:"hit"`
	Reason             string                `json:"reason,omitempty"`
	RunPath            string                `json:"runPath"`
	BaseKey            string                `json:"baseKey,omitempty"`
	BaseKeyInputs      *debugBaseKeyInputs   `json:"baseKeyInputs,omitempty"`
	FullKey            string                `json:"fullKey,omitempty"`
	FullKeyInputs      *debugFullKeyInputs   `json:"fullKeyInputs,omitempty"`
	PersistedFullKey   string                `json:"persistedFullKey,omitempty"`
	PersistedInputs    *debugFullKeyInputs   `json:"persistedFullKeyInputs,omitempty"`
	DiscoveryKey       string                `json:"discoveryKey,omitempty"`
	DiscoveryKeyInputs *debugDiscoveryInputs `json:"discoveryKeyInputs,omitempty"`
	Canary             *debugCanaryInfo      `json:"canary,omitempty"`
}

func summarizeDebugValue(val string) (shown, hashHex string, length int) {
	if len(val) <= 128 {
		return val, "", len(val)
	}
	sum := sha256.Sum256([]byte(val))
	return "", hex.EncodeToString(sum[:]), len(val)
}

func toDebugEnvPairs(pairs []fingerprint.EnvPair) []debugEnvPair {
	if len(pairs) == 0 {
		return nil
	}
	out := make([]debugEnvPair, 0, len(pairs))
	for _, p := range pairs {
		dp := debugEnvPair{Key: p.Key, Set: p.Set}
		if p.Set {
			if p.Key == fingerprint.EnvNamesKey {
				// Keep the env-name list hash+length in Value/SHA256; full list is in envNames.
				shown, sum, ln := summarizeDebugValue(p.Value)
				dp.Value = shown
				dp.SHA256 = sum
				dp.Len = ln
			} else {
				shown, sum, ln := summarizeDebugValue(p.Value)
				dp.Value = shown
				dp.SHA256 = sum
				dp.Len = ln
			}
		}
		out = append(out, dp)
	}
	return out
}

func splitEnvNamesCSV(csv string) []string {
	if csv == "" {
		return nil
	}
	var out []string
	for _, s := range splitCSVNonEmpty(csv) {
		out = append(out, s)
	}
	return out
}

func splitCSVNonEmpty(csv string) []string {
	var out []string
	start := 0
	for i := 0; i <= len(csv); i++ {
		if i == len(csv) || csv[i] == ',' {
			if i > start {
				out = append(out, csv[start:i])
			}
			start = i + 1
		}
	}
	return out
}

func buildDebugBaseKeyInputs(env *runEnv, st *targetState) *debugBaseKeyInputs {
	if env == nil || st == nil {
		return nil
	}
	in := st.baseInputs
	envCSV := fingerprint.ReadEnvNamesWithRuntime(env.runtimeDir())
	return &debugBaseKeyInputs{
		FormatVersion:     in.FormatVersion,
		NormalizeVersion:  in.NormalizeVersion,
		PythonBin:         env.proj.Python.PythonBin,
		PythonResolved:    in.PythonResolved,
		PythonSize:        in.PythonSize,
		PythonMtimeNano:   in.PythonMtimeNano,
		PythonVersion:     in.PythonVersion,
		PytestVersion:     in.PytestVersion,
		PackagesCount:     len(in.InstalledPackages),
		PackagesHash:      hashStringList(in.InstalledPackages),
		ConfigHash:        in.ConfigHash,
		ProjectFiles:      in.ProjectFiles,
		Conftests:         in.ConftestFiles,
		Args:              in.Args,
		TestFile:          in.TestFile,
		TestFileHash:      in.TestFileHash,
		Env:               toDebugEnvPairs(in.Env),
		EnvNames:          splitEnvNamesCSV(envCSV),
		InvokedForm:       env.invokedForm,
		InvokerEquivalent: env.invokerEq.Equivalent,
		InvokerReason:     env.invokerEq.Reason,
		InvokerKeyForm:    in.InvokerForm,
	}
}

func buildDebugFullKeyInputs(source, baseKey string, variant cache.DepVariant, deps []cache.DepHash, envs []fingerprint.EnvPair, zygote *debugZygoteInfo) *debugFullKeyInputs {
	var envNames []string
	for _, ep := range envs {
		if ep.Key == fingerprint.EnvNamesKey && ep.Set {
			envNames = splitEnvNamesCSV(ep.Value)
			break
		}
	}
	return &debugFullKeyInputs{
		Source:            source,
		BaseKey:           baseKey,
		StaticOnly:        variant.StaticOnly,
		ProbeMode:         variant.ProbeMode,
		Deps:              deps,
		Envs:              toDebugEnvPairs(envs),
		EnvNames:          envNames,
		ExecutedFuncs:     variant.ExecutedFuncs,
		InstrumentedFiles: variant.InstrumentedFiles,
		WholeFileDeps:     variant.WholeFileDeps,
		ZygoteRecord:      zygote,
	}
}

func buildDebugCanaryInfo(py PythonEnv, decision, decisionReason string, compatible bool, reason string) *debugCanaryInfo {
	key, pluginsHash := computeCanaryKey(py)
	vars := canaryEnvVars()
	summarized := make(map[string]string, len(vars))
	keys := make([]string, 0, len(vars))
	for k := range vars {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		shown, sum, ln := summarizeDebugValue(vars[k])
		if shown != "" {
			summarized[k] = shown
		} else {
			summarized[k] = fmt.Sprintf("sha256:%s (len=%d)", sum, ln)
		}
	}
	return &debugCanaryInfo{
		Key:             key,
		PluginsHash:     pluginsHash,
		PluginHash:      embeddedPluginHash(),
		ConsoleHash:     embeddedConsoleHash(),
		EnvHash:         canaryEnvHash(),
		EnvVars:         summarized,
		PythonBin:       py.PythonBin,
		PythonResolved:  py.PythonResolved,
		PythonSize:      py.PythonSize,
		PythonMtimeNano: py.PythonMtimeNano,
		PythonVersion:   py.PythonVersion,
		PytestVersion:   py.PytestVersion,
		PTCVersion:      PTCVersion,
		Decision:        decision,
		DecisionReason:  decisionReason,
		Compatible:      compatible,
		Reason:          reason,
	}
}

func inspectCanaryForDebug(env *runEnv) *debugCanaryInfo {
	if env == nil {
		return nil
	}
	if env.canaryDebug != nil {
		return env.canaryDebug
	}
	py := env.proj.Python
	if reason := checkVersionSupport(py.PythonVersion, py.PytestVersion); reason != "" {
		return buildDebugCanaryInfo(py, "not-checked", "version check failed", false, reason)
	}
	key, _ := computeCanaryKey(py)
	if env.store != nil && env.store.BaseDir != "" {
		verdictPath := filepath.Join(env.store.BaseDir, compatSubdir, key+".json")
		if v, ok := readCanaryVerdict(verdictPath, key); ok {
			decReason := "cached compatible verdict"
			if !v.Compatible {
				decReason = "cached incompatible verdict"
			}
			return buildDebugCanaryInfo(py, "explain-not-checked", decReason, v.Compatible, v.Reason)
		}
	}
	return buildDebugCanaryInfo(py, "explain-not-checked", "no cached verdict", true, "")
}

func appendDebugKeyLines(lines []debugKeyLine) {
	path := debugKeysPath()
	if path == "" || len(lines) == 0 {
		return
	}
	debugKeysWriteMu.Lock()
	defer debugKeysWriteMu.Unlock()
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		_ = os.MkdirAll(dir, 0o755)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	for _, line := range lines {
		data, err := json.Marshal(line)
		if err != nil {
			continue
		}
		_, _ = f.Write(append(data, '\n'))
	}
}

func emitDebugKeysForTargets(command, runPath string, env *runEnv, states []*targetState, hits []*targetState) {
	if !debugKeysEnabled() || env == nil || len(states) == 0 {
		return
	}
	hitSet := make(map[*targetState]bool, len(hits))
	for _, st := range hits {
		hitSet[st] = true
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	canaryInfo := inspectCanaryForDebug(env)
	lines := make([]debugKeyLine, 0, len(states))
	for _, st := range states {
		if st == nil {
			continue
		}
		isHit := hitSet[st]
		if command == "explain" {
			isHit = st.debugHit
		}
		reason := st.debugReason
		if reason == "" {
			if isHit {
				reason = "cached"
			} else if st.revalidating {
				reason = "revalidating"
			} else if st.quarantined {
				reason = "quarantined"
			} else {
				reason = "miss"
			}
		}
		line := debugKeyLine{
			Timestamp:          now,
			Command:            command,
			File:               st.relPath,
			AbsPath:            st.absPath,
			Hit:                isHit,
			Reason:             reason,
			RunPath:            runPath,
			BaseKey:            st.baseKey,
			BaseKeyInputs:      buildDebugBaseKeyInputs(env, st),
			FullKey:            st.fullKey,
			FullKeyInputs:      st.debugFullInputs,
			PersistedFullKey:   st.debugPersistFullKey,
			PersistedInputs:    st.debugPersistFullInputs,
			DiscoveryKey:       env.discKeyDebug,
			DiscoveryKeyInputs: env.discInputsDebug,
			Canary:             canaryInfo,
		}
		lines = append(lines, line)
	}
	appendDebugKeyLines(lines)
}
