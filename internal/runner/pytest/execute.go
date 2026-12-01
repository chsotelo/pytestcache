package pytest

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/chsotelo/pytestcache/internal/cache"
	"github.com/chsotelo/pytestcache/internal/lock"
)

//go:embed assets/ptc_plugin.py assets/ptc_console.py assets/sitecustomize.py
var embeddedAssets embed.FS

type missedRunResult struct {
	exitCode int
	wallMs   int64
	tally    resultTally
	// junitIncomplete is set when --junit-xml was requested and the plugin
	// could not find pytest's LogXML instance. The caller reruns with plain
	// pytest so the XML is not missing the cached tests.
	junitIncomplete bool
	usedZygote      bool
}

func sortMissesSlowestFirst(env *runEnv, misses []*targetState) []*targetState {
	sorted := append([]*targetState(nil), misses...)
	durations := make(map[*targetState]int64, len(sorted))
	for _, st := range sorted {
		if ms, ok := lookupDuration(env, st); ok && ms > 0 {
			durations[st] = ms
		} else {
			// Unknown duration = first (largest effective priority).
			durations[st] = -1
		}
	}
	sort.SliceStable(sorted, func(i, j int) bool {
		di, dj := durations[sorted[i]], durations[sorted[j]]
		if di < 0 && dj >= 0 {
			return true
		}
		if dj < 0 && di >= 0 {
			return false
		}
		if di != dj {
			return di > dj
		}
		return sorted[i].relPath < sorted[j].relPath
	})
	return sorted
}

func (r *Runner) runMissed(ctx context.Context, env *runEnv, parsed ParsedArgs, hits, misses []*targetState, excluded []string, extraWarnings []cache.CachedWarning, stdout, stderr interface{ Write([]byte) (int, error) }) (missedRunResult, error) {
	orderedMisses := sortMissesSlowestFirst(env, misses)
	orderedPaths := make([]string, 0, len(orderedMisses)+len(excluded))
	for _, st := range orderedMisses {
		orderedPaths = append(orderedPaths, st.absPath)
	}
	orderedPaths = append(orderedPaths, excluded...)

	window := openRunWindow(env, orderedMisses)

	if err := materializePlugin(env.store.RuntimeDir()); err != nil {
		return missedRunResult{exitCode: 1}, err
	}

	semGuard, err := lock.AcquireSlot(env.store.LocksDir(), "pytest-"+env.store.CheckoutID, env.cfg.MaxConcurrentRuns, func() {
		fmt.Fprintf(stderr, "ptc: queued (another pytest run is active for this repo)\n")
	})
	if err != nil {
		return missedRunResult{exitCode: 1}, fmt.Errorf("acquire pytest semaphore: %w", err)
	}
	defer semGuard.Release()

	runDir, recDir, err := createRunTempDirs(env.store.RuntimeDir())
	if err != nil {
		return missedRunResult{exitCode: 1}, err
	}
	defer os.RemoveAll(runDir)

	useZygote := runtime.GOOS != "windows" && env.cfg.Isolate
	// A full hit has no file to fork. Shared mode still loads pytest and the
	// junitxml plugin, which is all a report-only run needs.
	if len(orderedPaths) == 0 {
		useZygote = false
	}
	var captured bytes.Buffer
	cmd, err := buildPytestCmd(env, parsed, runDir, recDir, orderedPaths, hits, extraWarnings, useZygote, &teeWriter{dst: stdout, copy: &captured}, &teeWriter{dst: stderr, copy: &captured})
	if err != nil {
		return missedRunResult{exitCode: 1}, err
	}

	start := time.Now()
	runErr := runInProcessGroup(ctx, cmd)
	wallMs := time.Since(start).Milliseconds()
	exitCode, err := readExitCode(runErr)
	if err != nil {
		return missedRunResult{exitCode: exitCode, wallMs: wallMs}, fmt.Errorf("execute pytest: %w", err)
	}
	if ctx.Err() != nil {
		return missedRunResult{exitCode: exitCodeInterrupted, wallMs: wallMs}, errRunInterrupted
	}

	junitIncomplete := parsed.JUnitXML != "" && bytes.Contains(captured.Bytes(), []byte("junitxml plugin instance was not found"))

	tally, err := persistRunResults(persistRequest{
		env:            env,
		misses:         orderedMisses,
		recDir:         recDir,
		wallMs:         wallMs,
		runCnt:         len(orderedPaths),
		window:         window,
		sessionWarnKey: computeSessionWarningsKey(env, parsed, hits, misses),
		stdout:         stdout,
		stderr:         stderr,
	})
	if err != nil {
		fmt.Fprintf(stderr, "ptc: warning: failed to save cache entries: %v\n", err)
	}
	if exitCode != 0 && exitCode != 5 && tally.failed == 0 && tally.errors == 0 {
		tally.errors = 1
	}
	if tally.errors > 0 && exitCode == 0 {
		exitCode = 2
	}

	return missedRunResult{exitCode: exitCode, wallMs: wallMs, tally: tally, junitIncomplete: junitIncomplete, usedZygote: useZygote}, nil
}

// teeWriter copies writes to copy and forwards them to dst. dst may be nil.
type teeWriter struct {
	dst  interface{ Write([]byte) (int, error) }
	copy *bytes.Buffer
}

func (w *teeWriter) Write(p []byte) (int, error) {
	if w.copy != nil {
		_, _ = w.copy.Write(p)
	}
	if w.dst == nil {
		return len(p), nil
	}
	return w.dst.Write(p)
}

func buildPytestCmd(env *runEnv, parsed ParsedArgs, runDir, recDir string, files []string, hits []*targetState, extraWarnings []cache.CachedWarning, useZygote bool, stdout, stderr interface{ Write([]byte) (int, error) }) (*exec.Cmd, error) {
	var args []string
	mode := "shared"
	var filesFile string

	if useZygote {
		mode = "zygote"
		filesFile = filepath.Join(runDir, "files.txt")
		if err := os.WriteFile(filesFile, []byte(strings.Join(files, "\n")+"\n"), 0o644); err != nil {
			return nil, fmt.Errorf("write zygote files list: %w", err)
		}
		args = append(args, pytestEntryPrefix(env)...)
		args = append(args, "-o", "addopts=", "-p", "ptc_plugin")
		args = append(args, parsed.ZygoteFlags...)
	} else {
		args = append(args, pytestEntryPrefix(env)...)
		args = append(args, "-p", "ptc_plugin")
		args = append(args, parsed.SharedFlags...)
		for _, abs := range files {
			args = append(args, relSlashPath(env.proj.ProjectRoot, abs))
		}
	}

	cachedReportsFile, err := writeCachedReportsFile(runDir, hits, extraWarnings)
	if err != nil {
		return nil, err
	}

	cmd := exec.Command(env.proj.Python.PythonBin, args...)
	cmd.Dir = env.proj.ProjectRoot
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.Stdin = os.Stdin

	childEnv := buildCleanChildEnv()
	if env != nil && env.inCanary {
		childEnv = buildCanaryChildEnv()
	}
	pyPath := prependPythonPath(env.store.RuntimeDir(), cleanPythonPath())
	pyPath = prependPythonPath(filepath.Join(env.store.RuntimeDir(), "subproc_boot"), pyPath)
	childEnv = setEnvVar(childEnv, "PYTHONPATH", pyPath)
	childEnv = append(childEnv,
		"PTC_MODE="+mode,
		"PTC_RECORD_DIR="+recDir,
		"PTC_REPO_ROOT="+env.proj.RepoRoot,
		"PTC_PROJECT_ROOT="+env.proj.ProjectRoot,
		"PTC_RUNTIME_DIR="+env.store.RuntimeDir(),
		"PTC_JOBS="+strconv.Itoa(maxInt(parsed.Workers, 1)),
	)
	if filesFile != "" {
		childEnv = append(childEnv, "PTC_FILES_FILE="+filesFile)
	}
	if cachedReportsFile != "" {
		childEnv = append(childEnv, "PTC_CACHED_REPORTS_FILE="+cachedReportsFile)
	}
	if parsed.JUnitXML != "" {
		childEnv = append(childEnv, "PTC_JUNIT_XML=1")
	}
	// A full hit has nothing to run. Pytest starts only so the junitxml
	// plugin can record the cached reports. Its terminal output would be a
	// second session start next to the replay ptc already prints.
	if len(files) == 0 && cachedReportsFile != "" {
		childEnv = append(childEnv, "PTC_REPORT_ONLY=1")
	}
	if runtime.GOOS == "darwin" {
		childEnv = setEnvVar(childEnv, "OBJC_DISABLE_INITIALIZE_FORK_SAFETY", "YES")
	}
	cmd.Env = childEnv
	return cmd, nil
}

type cachedReportEntry struct {
	File       string                `json:"file"`
	DurationMs int64                 `json:"durationMs"`
	Tests      []cache.CachedTest    `json:"tests"`
	Warnings   []cache.CachedWarning `json:"warnings,omitempty"`
}

func writeCachedReportsFile(runDir string, hits []*targetState, extraWarnings []cache.CachedWarning) (string, error) {
	if len(hits) == 0 && len(extraWarnings) == 0 {
		return "", nil
	}
	sorted := append([]*targetState(nil), hits...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].relPath < sorted[j].relPath })
	var payload []cachedReportEntry
	for _, st := range sorted {
		if st.hit == nil || (len(st.hit.Tests) == 0 && len(st.hit.Warnings) == 0) {
			continue
		}
		payload = append(payload, cachedReportEntry{
			File:       st.relPath,
			DurationMs: st.hit.DurationMs,
			Tests:      st.hit.Tests,
			Warnings:   st.hit.Warnings,
		})
	}
	if len(extraWarnings) > 0 {
		payload = append(payload, cachedReportEntry{
			File:     "__ptc_uncollected__",
			Warnings: extraWarnings,
		})
	}
	if len(payload) == 0 {
		return "", nil
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("marshal cached reports: %w", err)
	}
	p := filepath.Join(runDir, "cached_reports.json")
	if err := os.WriteFile(p, data, 0o644); err != nil {
		return "", fmt.Errorf("write cached reports: %w", err)
	}
	return p, nil
}

func prependPythonPath(dir, existing string) string {
	if existing == "" {
		return dir
	}
	return dir + string(filepath.ListSeparator) + existing
}

func setEnvVar(envList []string, key, val string) []string {
	prefix := key + "="
	out := make([]string, 0, len(envList)+1)
	replaced := false
	for _, entry := range envList {
		if strings.HasPrefix(entry, prefix) {
			if !replaced {
				out = append(out, prefix+val)
				replaced = true
			}
			continue
		}
		out = append(out, entry)
	}
	if !replaced {
		out = append(out, prefix+val)
	}
	return out
}

func materializePlugin(runtimeDir string) error {
	if err := os.MkdirAll(runtimeDir, 0o755); err != nil {
		return fmt.Errorf("create runtime dir: %w", err)
	}
	if err := writeEmbeddedAsset("assets/ptc_plugin.py", filepath.Join(runtimeDir, "ptc_plugin.py")); err != nil {
		return err
	}
	if err := writeEmbeddedAsset("assets/ptc_console.py", filepath.Join(runtimeDir, "ptc_console.py")); err != nil {
		return err
	}
	bootDir := filepath.Join(runtimeDir, "subproc_boot")
	if err := os.MkdirAll(bootDir, 0o755); err != nil {
		return fmt.Errorf("create subproc_boot dir: %w", err)
	}
	return writeEmbeddedAsset("assets/sitecustomize.py", filepath.Join(bootDir, "sitecustomize.py"))
}

func writeEmbeddedAsset(assetPath, dst string) error {
	data, err := embeddedAssets.ReadFile(assetPath)
	if err != nil {
		return fmt.Errorf("read embedded %s: %w", assetPath, err)
	}
	if existing, err := os.ReadFile(dst); err != nil || !bytes.Equal(existing, data) {
		if err := cache.WriteFileAtomic(dst, data, 0o644); err != nil {
			return fmt.Errorf("write %s: %w", dst, err)
		}
	}
	return nil
}

func createRunTempDirs(runtimeDir string) (runDir, recDir string, err error) {
	runDir, err = os.MkdirTemp(runtimeDir, "run-*")
	if err != nil {
		return "", "", fmt.Errorf("create run temp dir: %w", err)
	}
	recDir = filepath.Join(runDir, "records")
	if err := os.MkdirAll(recDir, 0o755); err != nil {
		_ = os.RemoveAll(runDir)
		return "", "", fmt.Errorf("create records dir: %w", err)
	}
	return runDir, recDir, nil
}
