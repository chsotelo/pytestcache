package pytest

import (
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/chsotelo/pytestcache/internal/cache"
)

// replayHits prints each cached file's stored output with (cached) and returns saved milliseconds
// and test outcome counts.
func replayHits(w io.Writer, hits []*targetState) (savedMs int64, tally resultTally) {
	if len(hits) == 0 {
		return 0, tally
	}
	sorted := append([]*targetState(nil), hits...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].relPath < sorted[j].relPath })

	for _, st := range sorted {
		e := st.hit
		if e.WallShareMs > 0 {
			savedMs += e.WallShareMs
		} else {
			savedMs += e.DurationMs
		}
		tally.passed += e.TestsPassed
		tally.skipped += e.TestsSkipped
		tally.xfailed += e.TestsXFailed
		tally.xpassed += e.TestsXPassed
		fmt.Fprintln(w, formatCachedOutput(st.relPath, e))
	}
	return savedMs, tally
}

func formatCachedOutput(relPath string, e *cache.Entry) string {
	return decorateFileOutput(relPath, e.Output, e.StaticOnly, e.SharedProcess, false)
}

// markRevalidatedOutput prints one line naming a file that was re-run from a cache hit.
// The marker is its own line so it stays on the same line as the path even when pytest's
// chunk is multi-line, and it never carries (cached).
func markRevalidatedOutput(w io.Writer, st *targetState) {
	if w == nil || st == nil || !st.revalidating {
		return
	}
	fmt.Fprintln(w, decorateFileOutput(st.relPath, "", false, false, true))
}

func decorateFileOutput(relPath, output string, staticOnly, shared, revalidated bool) string {
	var tags []string
	if revalidated {
		tags = append(tags, "(revalidated)")
	} else {
		tags = append(tags, "(cached)")
	}
	if staticOnly {
		tags = append(tags, "[static]")
	}
	if shared {
		tags = append(tags, "[shared-process]")
	}
	suffix := " " + strings.Join(tags, " ")
	out := strings.TrimRight(output, "\n")
	if out == "" {
		return relPath + suffix
	}
	return out + suffix
}

func replayShortSummary(w io.Writer, hits []*targetState, reportChars string) {
	if len(hits) == 0 {
		return
	}
	if reportChars == "" {
		reportChars = "fE"
	}
	if strings.ContainsRune(reportChars, 'N') {
		return
	}
	showPassed := strings.ContainsAny(reportChars, "ApP")
	showSkipped := strings.ContainsAny(reportChars, "Asa")
	showXFailed := strings.ContainsAny(reportChars, "Axa")
	showXPassed := strings.ContainsAny(reportChars, "AXa")
	if !showPassed && !showSkipped && !showXFailed && !showXPassed {
		return
	}

	sorted := append([]*targetState(nil), hits...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].relPath < sorted[j].relPath })

	type skipGroupKey struct {
		path   string
		lineno int
		reason string
	}
	var skipOrder []skipGroupKey
	skipCounts := make(map[skipGroupKey]int)
	var xfailedLines []string
	var xpassedLines []string
	var passedLines []string

	for _, st := range sorted {
		if st.hit == nil {
			continue
		}
		for _, t := range st.hit.Tests {
			switch t.Outcome {
			case "passed":
				if showPassed {
					passedLines = append(passedLines, "PASSED "+t.NodeID)
				}
			case "skipped":
				if showSkipped {
					skipPath := t.SkipPath
					if skipPath == "" {
						skipPath, _, _ = strings.Cut(t.NodeID, "::")
					}
					reason := strings.TrimPrefix(t.Reason, "Skipped: ")
					key := skipGroupKey{
						path:   skipPath,
						lineno: t.Lineno,
						reason: reason,
					}
					if skipCounts[key] == 0 {
						skipOrder = append(skipOrder, key)
					}
					skipCounts[key]++
				}
			case "xfailed":
				if showXFailed {
					if t.Reason != "" {
						xfailedLines = append(xfailedLines, "XFAIL "+t.NodeID+" - "+t.Reason)
					} else {
						xfailedLines = append(xfailedLines, "XFAIL "+t.NodeID)
					}
				}
			case "xpassed":
				if showXPassed {
					if t.Reason != "" {
						xpassedLines = append(xpassedLines, "XPASS "+t.NodeID+" - "+t.Reason)
					} else {
						xpassedLines = append(xpassedLines, "XPASS "+t.NodeID)
					}
				}
			}
		}
	}

	var lines []string
	for _, g := range skipOrder {
		loc := g.path
		if g.lineno > 0 {
			loc = fmt.Sprintf("%s:%d", g.path, g.lineno)
		}
		if g.reason != "" {
			lines = append(lines, fmt.Sprintf("SKIPPED [%d] %s: %s", skipCounts[g], loc, g.reason))
		} else {
			lines = append(lines, fmt.Sprintf("SKIPPED [%d] %s", skipCounts[g], loc))
		}
	}
	lines = append(lines, xfailedLines...)
	lines = append(lines, xpassedLines...)
	lines = append(lines, passedLines...)
	if len(lines) == 0 {
		return
	}
	fmt.Fprintln(w, "=========================== short test summary info ============================")
	for _, line := range lines {
		fmt.Fprintln(w, line)
	}
}

func collectHitWarnings(hits []*targetState) []cache.CachedWarning {
	if len(hits) == 0 {
		return nil
	}
	sorted := append([]*targetState(nil), hits...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].relPath < sorted[j].relPath })
	var out []cache.CachedWarning
	for _, st := range sorted {
		if st.hit == nil || len(st.hit.Warnings) == 0 {
			continue
		}
		out = append(out, st.hit.Warnings...)
	}
	return out
}

func warningLocationForReplay(workDir string, w cache.CachedWarning) string {
	if w.Location != "" {
		return w.Location
	}
	if w.NodeID != "" {
		return w.NodeID
	}
	if w.Filename != "" && w.Lineno > 0 {
		if workDir != "" {
			if rel, err := filepath.Rel(workDir, w.Filename); err == nil && len(rel) < len(w.Filename) {
				return fmt.Sprintf("%s:%d", rel, w.Lineno)
			}
		}
		return fmt.Sprintf("%s:%d", w.Filename, w.Lineno)
	}
	return ""
}

func replayWarningsSummary(w io.Writer, workDir string, warnings []cache.CachedWarning) {
	if w == nil || len(warnings) == 0 {
		return
	}
	var order []string
	grouped := make(map[string][]cache.CachedWarning)
	for _, wr := range warnings {
		if _, seen := grouped[wr.Message]; !seen {
			order = append(order, wr.Message)
		}
		grouped[wr.Message] = append(grouped[wr.Message], wr)
	}

	fmt.Fprintln(w, "=============================== warnings summary ===============================")
	for _, msg := range order {
		group := grouped[msg]
		var locations []string
		for _, wr := range group {
			if loc := warningLocationForReplay(workDir, wr); loc != "" {
				locations = append(locations, loc)
			}
		}
		if len(locations) > 0 {
			if len(locations) < 10 {
				for _, loc := range locations {
					fmt.Fprintln(w, loc)
				}
			} else {
				var fileOrder []string
				counts := make(map[string]int)
				for _, loc := range locations {
					prefix, _, _ := strings.Cut(loc, "::")
					if counts[prefix] == 0 {
						fileOrder = append(fileOrder, prefix)
					}
					counts[prefix]++
				}
				for _, prefix := range fileOrder {
					n := counts[prefix]
					if n > 1 {
						fmt.Fprintf(w, "%s: %d warnings\n", prefix, n)
					} else {
						fmt.Fprintf(w, "%s: 1 warning\n", prefix)
					}
				}
			}
			rawLines := strings.Split(msg, "\n")
			indented := make([]string, len(rawLines))
			for i, line := range rawLines {
				indented[i] = "  " + line
			}
			fmt.Fprintln(w, strings.TrimRight(strings.Join(indented, "\n"), " \t\r\n"))
		} else {
			fmt.Fprintln(w, strings.TrimRight(msg, " \t\r\n"))
		}
		fmt.Fprintln(w)
	}
	fmt.Fprintln(w, "-- Docs: https://docs.pytest.org/en/stable/how-to/capture-warnings.html")
}

func printSummaryLine(w io.Writer, cached, ran resultTally, cachedFiles, runFiles, notAffected int, elapsed time.Duration) {
	total := resultTally{
		passed:   cached.passed + ran.passed,
		failed:   cached.failed + ran.failed,
		skipped:  cached.skipped + ran.skipped,
		xfailed:  cached.xfailed + ran.xfailed,
		xpassed:  cached.xpassed + ran.xpassed,
		warnings: cached.warnings + ran.warnings,
		errors:   cached.errors + ran.errors,
	}
	var parts []string
	if total.failed > 0 {
		parts = append(parts, fmt.Sprintf("%d failed", total.failed))
	}
	if total.passed > 0 || (len(parts) == 0 && total.skipped == 0 && total.xfailed == 0 && total.xpassed == 0 && total.warnings == 0 && total.errors == 0) {
		parts = append(parts, fmt.Sprintf("%d passed", total.passed))
	}
	if total.skipped > 0 {
		parts = append(parts, fmt.Sprintf("%d skipped", total.skipped))
	}
	if total.xfailed > 0 {
		parts = append(parts, fmt.Sprintf("%d xfailed", total.xfailed))
	}
	if total.xpassed > 0 {
		parts = append(parts, fmt.Sprintf("%d xpassed", total.xpassed))
	}
	if total.warnings > 0 {
		if total.warnings == 1 {
			parts = append(parts, "1 warning")
		} else {
			parts = append(parts, fmt.Sprintf("%d warnings", total.warnings))
		}
	}
	if total.errors > 0 {
		if total.errors == 1 {
			parts = append(parts, "1 error")
		} else {
			parts = append(parts, fmt.Sprintf("%d errors", total.errors))
		}
	}
	suffix := fmt.Sprintf("[ptc: %d cached + %d run]", cachedFiles, runFiles)
	if notAffected > 0 {
		suffix = fmt.Sprintf("[ptc: %d cached + %d run, %d not affected]", cachedFiles, runFiles, notAffected)
	}
	// An empty --changed selection collected nothing. pytest prints its own
	// "no tests ran" line and exits 5; ptc only adds the count.
	if cachedFiles == 0 && runFiles == 0 && notAffected > 0 && total.failed == 0 && total.errors == 0 {
		fmt.Fprintln(w, suffix)
		return
	}
	fmt.Fprintf(w, "%s in %.2fs %s\n",
		strings.Join(parts, ", "), elapsed.Seconds(), suffix)
}
