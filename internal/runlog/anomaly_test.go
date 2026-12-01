package runlog

import (
	"strings"
	"testing"
	"time"
)

const testRepoID = "repo-a"

func buildRun(runFiles int, duration time.Duration) Record {
	return Record{
		Mode: ModeCache, RepoID: testRepoID, DurationMs: duration.Milliseconds(),
		Files: FileCounts{Discovered: runFiles + 10, Run: runFiles, Cached: 10},
	}
}

func repeatRun(n int, rec Record) []Record {
	out := make([]Record, n)
	for i := range out {
		out[i] = rec
	}
	return out
}

func collectCodes(anomalies []Anomaly) string {
	codes := make([]string, len(anomalies))
	for i, a := range anomalies {
		codes[i] = string(a.Code)
	}
	return strings.Join(codes, ",")
}

func TestDetectAnomaliesSlowRun(t *testing.T) {
	history := repeatRun(slowRunMinSamples, buildRun(5, 10*time.Second))
	slow := buildRun(5, 200*time.Second)
	got := DetectAnomalies(slow, history)
	if collectCodes(got) != string(AnomalySlowRun) {
		t.Fatalf("expected slow_run, got %+v", got)
	}
	fast := buildRun(5, 20*time.Second)
	if codes := collectCodes(DetectAnomalies(fast, history)); codes != "" {
		t.Fatalf("a run near the median is not slow, got %s", codes)
	}
	shortHistory := repeatRun(slowRunMinSamples-1, buildRun(5, 10*time.Second))
	if codes := collectCodes(DetectAnomalies(slow, shortHistory)); codes != "" {
		t.Fatalf("fewer than %d samples must not raise slow_run, got %s", slowRunMinSamples, codes)
	}
}

func TestDetectAnomaliesHitPathAndLockWait(t *testing.T) {
	hit := buildRun(0, 8*time.Second)
	got := DetectAnomalies(hit, nil)
	if collectCodes(got) != string(AnomalySlowHitPath) {
		t.Fatalf("expected slow_hit_path, got %+v", got)
	}
	waiting := buildRun(0, 8*time.Second)
	waiting.PhasesMs.LockWait = (70 * time.Second).Milliseconds()
	waiting.DurationMs = (74 * time.Second).Milliseconds()
	codes := collectCodes(DetectAnomalies(waiting, nil))
	if !strings.Contains(codes, string(AnomalyLongLockWait)) {
		t.Fatalf("expected long_lock_wait, got %s", codes)
	}
	if strings.Contains(codes, string(AnomalySlowHitPath)) {
		t.Fatalf("lock wait must not count as a slow hit path, got %s", codes)
	}

	slowAfterWait := buildRun(0, 8*time.Second)
	slowAfterWait.PhasesMs.LockWait = (70 * time.Second).Milliseconds()
	slowAfterWait.DurationMs = (80 * time.Second).Milliseconds()
	both := collectCodes(DetectAnomalies(slowAfterWait, nil))
	if !strings.Contains(both, string(AnomalyLongLockWait)) || !strings.Contains(both, string(AnomalySlowHitPath)) {
		t.Fatalf("70s wait plus 10s of work must raise long_lock_wait and slow_hit_path, got %s", both)
	}
}

func TestDetectAnomaliesFiltersByMode(t *testing.T) {
	passthrough := buildRun(0, 30*time.Second)
	passthrough.Mode = ModePassthrough
	if codes := collectCodes(DetectAnomalies(passthrough, nil)); codes != "" {
		t.Fatalf("passthrough is not a slow hit path, got %s", codes)
	}
}
