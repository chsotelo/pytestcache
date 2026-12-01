package pytest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"

	"github.com/chsotelo/pytestcache/internal/cache"
	"github.com/chsotelo/pytestcache/internal/runlog"
)

func parallelCollect(ctx context.Context, env *runEnv, workDir string, parsed ParsedArgs, only []string) (files []string, exitCode int, stdoutBytes, stderrBytes []byte, err error) {
	files, _, exitCode, stdoutBytes, stderrBytes, err = parallelCollectWithWarnings(ctx, env, workDir, parsed, only)
	return files, exitCode, stdoutBytes, stderrBytes, err
}

// parallelCollectWithWarnings runs the plugin's discover walk and merges the children's
// per-path results plus collection warnings for 0-selected candidates.
func parallelCollectWithWarnings(ctx context.Context, env *runEnv, workDir string, parsed ParsedArgs, only []string) (files []string, uncollectedWarnings map[string][]cache.CachedWarning, exitCode int, stdoutBytes, stderrBytes []byte, err error) {
	reason := parallelCollectBlocked(env)
	if reason != "" {
		return nil, nil, 0, nil, nil, fmt.Errorf("%s", reason)
	}
	if err := materializePlugin(env.store.RuntimeDir()); err != nil {
		return nil, nil, 0, nil, nil, fmt.Errorf("materialize plugin: %w", err)
	}
	work, err := os.MkdirTemp(env.store.RuntimeDir(), "discover-*")
	if err != nil {
		return nil, nil, 0, nil, nil, fmt.Errorf("discover temp dir: %w", err)
	}
	defer os.RemoveAll(work)
	outPath := filepath.Join(work, "result.json")

	args := append(pytestEntryPrefix(env), "-o", "addopts=", "--collect-only", "-q", "-p", "ptc_plugin")
	args = append(args, parsed.DiscoveryFlags...)
	if len(only) > 0 {
		args = append(args, only...)
	} else {
		args = append(args, parsed.Positionals...)
	}
	if env == nil || !env.inCanary {
		noteCollectInvocation(only)
	}

	cmd := exec.Command(env.proj.Python.PythonBin, args...)
	cmd.Dir = workDir
	if env != nil && env.inCanary {
		cmd.Env = buildCanaryChildEnv()
	} else {
		cmd.Env = buildCleanChildEnv()
	}
	cmd.Env = setEnvVar(cmd.Env, "PYTHONPATH", prependPythonPath(env.store.RuntimeDir(), cleanPythonPath()))
	if env == nil || !env.inCanary {
		if trace := os.Getenv("PTC_DISCOVERY_TRACE"); trace != "" {
			cmd.Env = append(cmd.Env, "PTC_DISCOVERY_TRACE="+trace)
		}
	}
	jobs := parsed.Workers
	if jobs < 1 {
		jobs = 1
	}
	cmd.Env = append(cmd.Env,
		"PTC_DISCOVER_MODE=walk",
		"PTC_DISCOVER_OUT="+outPath,
		"PTC_DISCOVER_PATHS_OUT="+filepath.Join(work, "paths.json"),
		"PTC_DISCOVER_JOBS="+strconv.Itoa(jobs),
		"PTC_MODE=discover",
		"PTC_REPO_ROOT="+env.proj.RepoRoot,
		"PTC_PROJECT_ROOT="+env.proj.ProjectRoot,
		"PTC_RUNTIME_DIR="+env.store.RuntimeDir(),
	)
	if runtime.GOOS == "darwin" {
		cmd.Env = setEnvVar(cmd.Env, "OBJC_DISABLE_INITIALIZE_FORK_SAFETY", "YES")
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := runInProcessGroup(ctx, cmd)
	code, waitErr := readExitCode(runErr)
	if waitErr != nil {
		return nil, nil, 0, stdout.Bytes(), stderr.Bytes(), fmt.Errorf("discover process: %w", waitErr)
	}
	rec, readErr := readDiscoverResult(outPath)
	if readErr != nil {
		return nil, nil, 0, stdout.Bytes(), stderr.Bytes(), fmt.Errorf("discover result: %w", readErr)
	}
	if !rec.OK {
		msg := rec.Error
		if msg == "" {
			msg = "discover reported not ok"
		}
		return nil, nil, 0, stdout.Bytes(), stderr.Bytes(), fmt.Errorf("%s", msg)
	}
	// Exit 0 is the walk finishing after the children os._exit and the parent
	// os._exit(0). Exit 5 is pytest's "nothing collected" when the walk
	// itself collected nothing and the plugin did not exit first. A per-path
	// collection error is a finished collect (exit 2, captured report). Any
	// other code is a doubt: the serial collect prints the canonical report.
	outBytes := append([]byte(nil), rec.Stdout...)
	errBytes := append([]byte(nil), rec.Stderr...)
	// The walk process's own stderr (a plugin warning, a conftest print
	// during the walk) joins the children's. Collection errors are in
	// rec.Stderr, which is what a serial collect would have printed.
	if extra := stderr.Bytes(); len(extra) > 0 {
		errBytes = append(errBytes, extra...)
	}
	if rec.hasError() {
		// pytest exits 2 on a collection error. The captured bytes are the
		// chunk's pytest report, the same text a serial --collect-only
		// prints. collectionError tells the caller to print that report and
		// the "N error in" summary, and not to fall back.
		n := rec.errorCount()
		if n < 1 {
			n = 1
		}
		return nil, nil, 2, outBytes, errBytes, &collectionError{n: n, warnings: rec.Warnings}
	}
	if code != 0 && code != 5 {
		return nil, nil, code, outBytes, errBytes, fmt.Errorf("discover process exited %d", code)
	}
	uncollected := rec.uncollectedWarningsByFile()
	selected, _ := rec.partition()
	if len(selected) == 0 {
		return nil, uncollected, 5, outBytes, errBytes, nil
	}
	sort.Strings(selected)
	return selected, uncollected, 0, outBytes, errBytes, nil
}

type discoverFile struct {
	Path           string                `json:"path"`
	Selected       int                   `json:"selected"`
	Error          bool                  `json:"error"`
	CollectSkipped bool                  `json:"collect_skipped,omitempty"`
	Warnings       []cache.CachedWarning `json:"warnings,omitempty"`
}

func (r discoverResult) uncollectedWarningsByFile() map[string][]cache.CachedWarning {
	var out map[string][]cache.CachedWarning
	for _, f := range r.Files {
		if f.Path == "" || f.Error || f.CollectSkipped || f.Selected > 0 || len(f.Warnings) == 0 {
			continue
		}
		if out == nil {
			out = make(map[string][]cache.CachedWarning)
		}
		rp := resolveRealPath(f.Path)
		out[rp] = append(out[rp], f.Warnings...)
	}
	return out
}

type discoverResult struct {
	OK       bool           `json:"ok"`
	Error    string         `json:"error"`
	Files    []discoverFile `json:"files"`
	Stdout   string         `json:"stdout"`
	Stderr   string         `json:"stderr"`
	Warnings int            `json:"warnings,omitempty"`
}

func (r discoverResult) hasError() bool {
	return r.errorCount() > 0
}

func (r discoverResult) errorCount() int {
	n := 0
	for _, f := range r.Files {
		if f.Error {
			n++
		}
	}
	return n
}

// collectionError is a finished collect whose pytest exited 2. It is not a
// doubt: the caller prints the captured report and does not fall back.
type collectionError struct {
	n        int
	warnings int
}

func (e *collectionError) Error() string {
	if e == nil || e.n <= 1 {
		return "1 error during collection"
	}
	return fmt.Sprintf("%d errors during collection", e.n)
}

func (r discoverResult) partition() (selected, errored []string) {
	for _, f := range r.Files {
		if f.Path == "" {
			continue
		}
		if f.Error {
			errored = append(errored, f.Path)
			continue
		}
		if f.Selected > 0 || f.CollectSkipped {
			selected = append(selected, f.Path)
		}
	}
	return selected, errored
}

func readDiscoverResult(path string) (discoverResult, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return discoverResult{}, err
	}
	var rec discoverResult
	if err := json.Unmarshal(data, &rec); err != nil {
		return discoverResult{}, err
	}
	return rec, nil
}

// parallelCollectBlocked is the reason the walk cannot be used. Empty means
// it can. Threads and sockets are checked in the plugin, after conftest load,
// with the same predicate the run zygote uses.
func parallelCollectBlocked(env *runEnv) string {
	if runtime.GOOS == "windows" {
		return "windows"
	}
	if env == nil || !env.cfg.Isolate {
		return "isolate: false"
	}
	if env.proj.Python.PythonBin == "" {
		return "no python"
	}
	return ""
}

func discoverSetsEqual(parallel, serial []string) bool {
	a := append([]string(nil), parallel...)
	b := append([]string(nil), serial...)
	sort.Strings(a)
	sort.Strings(b)
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func formatDiscoverDiff(parallel, serial []string) string {
	ps := map[string]struct{}{}
	ss := map[string]struct{}{}
	for _, p := range parallel {
		ps[p] = struct{}{}
	}
	for _, p := range serial {
		ss[p] = struct{}{}
	}
	var onlyP, onlyS []string
	for p := range ps {
		if _, ok := ss[p]; !ok {
			onlyP = append(onlyP, p)
		}
	}
	for p := range ss {
		if _, ok := ps[p]; !ok {
			onlyS = append(onlyS, p)
		}
	}
	sort.Strings(onlyP)
	sort.Strings(onlyS)
	var b strings.Builder
	if len(onlyP) > 0 {
		fmt.Fprintf(&b, "only in parallel discovery:\n")
		for _, p := range onlyP {
			fmt.Fprintf(&b, "  %s\n", p)
		}
	}
	if len(onlyS) > 0 {
		fmt.Fprintf(&b, "only in serial discovery:\n")
		for _, p := range onlyS {
			fmt.Fprintf(&b, "  %s\n", p)
		}
	}
	return b.String()
}

func noteDiscoveryFallback(env *runEnv, stderr io.Writer, reason string) {
	if reason == "" {
		reason = "unknown"
	}
	// One line per process. A run that falls back on the full collect and
	// again on a partial collect prints once; the anomaly keeps the first reason.
	if env != nil {
		env.indexMu.Lock()
		already := env.discoveryFellBack
		env.discoveryFellBack = true
		env.indexMu.Unlock()
		if already {
			return
		}
	}
	if stderr != nil {
		fmt.Fprintf(stderr, "ptc: discovery fallback: %s\n", reason)
	}
	if env != nil && env.trace != nil {
		env.trace.AddAnomaly(runlog.AnomalyDiscoveryFallback, reason)
	}
}

// queryPytestCollectVerified runs the parallel walk and the serial collect
// and fails the process with exit 3 when the selected sets differ. Collection
// errors are compared too: a path that errors on one side and collects on
// the other is a mismatch. When both sides error, the serial report is what
// the user sees, because that is the report ptc prints today.
func queryPytestCollectVerified(ctx context.Context, env *runEnv, workDir string, parsed ParsedArgs, only []string) (files []string, exitCode int, stdoutBytes, stderrBytes []byte, err error) {
	files, _, exitCode, stdoutBytes, stderrBytes, err = queryPytestCollectVerifiedWithWarnings(ctx, env, workDir, parsed, only)
	return files, exitCode, stdoutBytes, stderrBytes, err
}

func queryPytestCollectVerifiedWithWarnings(ctx context.Context, env *runEnv, workDir string, parsed ParsedArgs, only []string) (files []string, uncollected map[string][]cache.CachedWarning, exitCode int, stdoutBytes, stderrBytes []byte, err error) {
	pFiles, pUncol, pCode, pOut, pErr, pErrGo := parallelCollectWithWarnings(ctx, env, workDir, parsed, only)
	sFiles, sCode, sOut, sErr, sErrGo := queryPytestCollectSerial(ctx, env, workDir, parsed, only)
	if sErrGo != nil {
		return nil, nil, 1, sOut, sErr, sErrGo
	}
	// A collection error is a finished collect on that side, not a crash.
	// Both sides must refuse the same files and exit 2. The serial report
	// is what the user sees: it is the text the e2e compares.
	pCol := isCollectionError(pErrGo)
	if pErrGo != nil && !pCol {
		msg := fmt.Sprintf("ptc: discovery verify: parallel collect failed (%s) while serial exited %d\n", pErrGo.Error(), sCode)
		return nil, nil, 3, pOut, joinCollectOutput(pErr, sErr, []byte(msg)), errDiscoveryMismatch
	}
	if pCode != sCode || !discoverSetsEqual(pFiles, sFiles) {
		diff := formatDiscoverDiff(pFiles, sFiles)
		msg := fmt.Sprintf("ptc: discovery verify: mismatch (parallel exit %d, serial exit %d)\n%s", pCode, sCode, diff)
		return nil, nil, 3, pOut, joinCollectOutput(pErr, sErr, []byte(msg)), errDiscoveryMismatch
	}
	if pCode == 2 && !collectReportsMatch(pOut, pErr, sOut, sErr) {
		msg := "ptc: discovery verify: collection error output mismatch\n"
		return nil, nil, 3, sOut, joinCollectOutput(sErr, []byte(msg), []byte("parallel:\n"), pOut, pErr), errDiscoveryMismatch
	}
	// Match: the serial report is what the caller prints. A collection
	// error keeps the parallel count so the summary says "N error in".
	if pCol {
		return sFiles, nil, sCode, sOut, sErr, pErrGo
	}
	return sFiles, pUncol, sCode, sOut, sErr, nil
}

// collectReportsMatch is true when both collects refused collection and
// named the same failing files. The wording differs (a chunk's capture
// versus one serial session); the files and the exit code do not.
func collectReportsMatch(pOut, pErr, sOut, sErr []byte) bool {
	pFiles := collectErrorFiles(append(append([]byte(nil), pOut...), pErr...))
	sFiles := collectErrorFiles(append(append([]byte(nil), sOut...), sErr...))
	if len(pFiles) == 0 || len(sFiles) == 0 {
		// One side printed a report the parser does not recognise. The
		// exit codes already matched; do not fail a collect on wording.
		return true
	}
	return discoverSetsEqual(pFiles, sFiles)
}

func collectErrorFiles(report []byte) []string {
	var out []string
	seen := map[string]struct{}{}
	for _, raw := range strings.Split(string(report), "\n") {
		line := strings.TrimSpace(raw)
		path := ""
		switch {
		case strings.HasPrefix(line, "ERROR collecting "):
			path = strings.TrimSpace(strings.TrimPrefix(line, "ERROR collecting "))
			path = strings.Trim(path, "_ ")
		case strings.HasPrefix(line, "ERROR "):
			rest := strings.TrimSpace(strings.TrimPrefix(line, "ERROR "))
			path, _, _ = strings.Cut(rest, " ")
			path = strings.TrimSuffix(path, ":")
		}
		if path == "" || strings.Contains(path, " ") {
			continue
		}
		if _, ok := seen[path]; ok {
			continue
		}
		seen[path] = struct{}{}
		out = append(out, path)
	}
	return out
}

func joinCollectOutput(parts ...[]byte) []byte {
	var out []byte
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

// errDiscoveryMismatch stops the run. The exit code is 3, which pytest does
// not use for collection, so a mismatch is not mistaken for a test failure.
var errDiscoveryMismatch = fmt.Errorf("discovery verify mismatch")

func discoveryVerifyEnabled() bool {
	v := strings.TrimSpace(os.Getenv("PTC_DISCOVERY_VERIFY"))
	return v == "1" || strings.EqualFold(v, "true")
}
