package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/chsotelo/pytestcache/internal/cache"
	"github.com/chsotelo/pytestcache/internal/config"
	"github.com/chsotelo/pytestcache/internal/fingerprint"
	"github.com/chsotelo/pytestcache/internal/integrate"
	"github.com/chsotelo/pytestcache/internal/runner/pytest"
)

var version = "dev"

func init() {
	pytest.PTCVersion = version
}

const (
	programName     = "ptc"
	exitCodeFailure = 1
	exitCodeUsage   = 2
)

func main() {
	os.Exit(runProcess(os.Args))
}

func runProcess(argv []string) (code int) {
	wd, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: resolve working directory: %v\n", programName, err)
		return exitCodeFailure
	}
	return runCLI(argv[1:], wd, os.Stdout, os.Stderr)
}

func runCLI(args []string, workDir string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printUsage(stderr)
		return exitCodeUsage
	}

	switch args[0] {
	case "pytest":
		return runPytest(args[1:], workDir, stdout, stderr)
	case "explain":
		return runExplain(args[1:], workDir, stdout, stderr)
	case "verify":
		return runVerify(args[1:], workDir, stdout, stderr)
	case "quarantine":
		return runQuarantine(args[1:], workDir, stdout, stderr)
	case "log":
		return runLog(args[1:], workDir, stdout, stderr)
	case "gc":
		return runGC(args[1:], workDir, stdout, stderr)
	case "clean":
		return runClean(args[1:], workDir, stdout, stderr)
	case "stats":
		return runStats(args[1:], workDir, stdout, stderr)
	case "doctor":
		return runDoctor(args[1:], workDir, stdout, stderr)
	case "hook-source":
		_, _ = stdout.Write(integrate.HookSource())
		return 0
	case "version", "--version", "-v":
		fmt.Fprintf(stdout, "%s %s\n", programName, version)
		return 0
	case "help", "--help", "-h":
		printUsage(stdout)
		return 0
	default:
		fmt.Fprintf(stderr, "%s: unknown command %q (run 'ptc help' for usage)\n", programName, args[0])
		return exitCodeUsage
	}
}

func runClean(args []string, workDir string, stdout, stderr io.Writer) int {
	all := false
	for _, a := range args {
		switch a {
		case "--all":
			all = true
		case "--help", "-h":
			fmt.Fprintln(stdout, "Usage: ptc clean [--all]")
			return 0
		default:
			fmt.Fprintf(stderr, "ptc clean: unknown flag %q\n", a)
			return exitCodeUsage
		}
	}
	store, err := openStoreForWorkDir(workDir)
	if err != nil {
		fmt.Fprintf(stderr, "ptc clean: %v\n", err)
		return exitCodeFailure
	}
	if err := store.Clean(all); err != nil {
		fmt.Fprintf(stderr, "ptc clean: %v\n", err)
		return exitCodeFailure
	}
	if all {
		fmt.Fprintf(stdout, "ptc: cleaned all cached repos under %s\n", store.BaseDir)
	} else {
		fmt.Fprintf(stdout, "ptc: cleaned cache for repo %s (%s)\n", store.RepoID, store.RepoDir)
	}
	return 0
}

func runStats(args []string, workDir string, stdout, stderr io.Writer) int {
	for _, a := range args {
		if a == "--help" || a == "-h" {
			fmt.Fprintln(stdout, "Usage: ptc stats")
			return 0
		}
		fmt.Fprintf(stderr, "ptc stats: unknown flag %q\n", a)
		return exitCodeUsage
	}
	store, err := openStoreForWorkDir(workDir)
	if err != nil {
		fmt.Fprintf(stderr, "ptc stats: %v\n", err)
		return exitCodeFailure
	}
	st, count, totalBytes, err := store.Summary()
	if err != nil {
		fmt.Fprintf(stderr, "ptc stats: %v\n", err)
		return exitCodeFailure
	}
	fmt.Fprintf(stdout, "repo: %s\n", store.RepoID)
	fmt.Fprintf(stdout, "cache dir: %s\n", store.RepoDir)
	fmt.Fprintf(stdout, "hits: %d\n", st.Hits)
	fmt.Fprintf(stdout, "misses: %d\n", st.Misses)
	fmt.Fprintf(stdout, "time saved: %.2fs\n", float64(st.SavedMs)/1000.0)
	fmt.Fprintf(stdout, "entries: %d (%s)\n", count, formatBytes(totalBytes))
	return 0
}

func openStoreForWorkDir(workDir string) (*cache.Store, error) {
	baseDir, err := config.CacheBaseDir()
	if err != nil {
		return nil, err
	}
	abs, err := filepath.Abs(workDir)
	if err != nil {
		abs = workDir
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		abs = real
	}
	repoRoot := fingerprint.FindRepoRoot(abs)
	return cache.NewStore(baseDir, repoRoot), nil
}

func formatBytes(n int64) string {
	switch {
	case n >= 1024*1024*1024:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1024*1024*1024))
	case n >= 1024*1024:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1024*1024))
	case n >= 1024:
		return fmt.Sprintf("%.1f KiB", float64(n)/1024)
	default:
		return fmt.Sprintf("%d B", n)
	}
}

func printUsage(w io.Writer) {
	lines := []string{
		"ptc - content-addressed per-file test cache for pytest",
		"",
		"Usage:",
		"  ptc pytest [--no-revalidate] [--changed <base>] [pytest args] [paths...]",
		"  ptc explain [--json] [--changed <base>] [pytest args] [paths...]",
		"  ptc verify [pytest args] [paths...]",
		"  ptc quarantine [--clear <file>] [--clear --all]",
		"  ptc log [-n <runs>] [--anomalies] [--repo <path>] [--json]",
		"  ptc gc",
		"  ptc stats",
		"  ptc doctor [--rerun]",
		"  ptc clean [--all]",
		"  ptc version",
		"  ptc help",
	}
	fmt.Fprintln(w, strings.Join(lines, "\n"))
}
