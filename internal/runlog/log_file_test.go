package runlog

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func buildSampleRecord(repoID string, seq int) Record {
	return Record{
		Time: "2026-11-20T10:00:00Z", PTCVersion: "test", Command: "pytest", Mode: ModeCache,
		InvokedBy: InvokerDirect, RepoRoot: "/repo/" + repoID, RepoID: repoID, Cwd: "/repo/" + repoID,
		Argv:  []string{"ptc", "pytest", strconv.Itoa(seq)},
		Files: FileCounts{Discovered: 3, Cached: 2, Run: 1}, DurationMs: int64(seq),
	}
}

func TestEncodeLineHasTheDocumentedSchema(t *testing.T) {
	exit := 1
	rec := buildSampleRecord("r1", 7)
	rec.PytestExit = &exit
	rec.Anomalies = []Anomaly{{Code: AnomalySlowRun, Detail: "took long"}}
	rec.Error = "boom"

	line, err := EncodeLine(rec)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(string(line), "\n") || strings.Count(string(line), "\n") != 1 {
		t.Fatalf("a record must be exactly one line: %q", line)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(line, &top); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"time", "ptc_version", "command", "mode", "invoked_by", "repo_root", "repo_id", "cwd",
		"argv", "files", "phases_ms", "duration_ms", "pytest_exit", "ptc_exit", "saved_s", "anomalies", "error"} {
		if _, ok := top[key]; !ok {
			t.Errorf("missing top-level field %q in %s", key, line)
		}
	}
	assertObjectKeys(t, top["files"], []string{"discovered", "cached", "run", "uncacheable", "quarantined", "revalidated"})
	assertObjectKeys(t, top["phases_ms"], []string{"discover", "hashing", "lookup", "lock_wait", "run", "persist", "gc"})
	if got := string(top["anomalies"]); got != `[{"code":"slow_run","detail":"took long"}]` {
		t.Errorf("unexpected anomalies encoding: %s", got)
	}
}

func TestEncodeLineKeepsEmptyFieldsExplicit(t *testing.T) {
	line, err := EncodeLine(buildSampleRecord("r1", 1))
	if err != nil {
		t.Fatal(err)
	}
	text := string(line)
	if !strings.Contains(text, `"anomalies":[]`) || !strings.Contains(text, `"pytest_exit":null`) {
		t.Fatalf("expected empty anomalies list and null pytest_exit: %s", text)
	}
	if strings.Contains(text, `"error"`) {
		t.Fatalf("error must be omitted when ptc did not fail: %s", text)
	}
}

func TestEncodeLineTrimsHugeArgv(t *testing.T) {
	rec := buildSampleRecord("r1", 1)
	for i := 0; i < 5000; i++ {
		rec.Argv = append(rec.Argv, strings.Repeat("x", 300))
	}
	line, err := EncodeLine(rec)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(line), "\n") != 1 || !strings.Contains(string(line), "...(+") {
		t.Fatalf("huge argv must be trimmed to one line: %s", line)
	}
}

func TestLogRotateAndReadAll(t *testing.T) {
	dir := t.TempDir()
	log := OpenLog(dir)
	log.MaxBytes = 200

	var want []string
	for i := 0; i < 12; i++ {
		rec := buildSampleRecord("r1", i)
		rec.Files.Revalidated = i
		line, err := EncodeLine(rec)
		if err != nil {
			t.Fatal(err)
		}
		if err := log.AppendLine(line); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
		want = append(want, strings.TrimRight(string(line), "\n"))
	}
	info, err := os.Stat(log.livePath())
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() > log.MaxBytes*4 {
		t.Fatalf("live file grew without rotating: %d", info.Size())
	}
	if _, err := os.Stat(log.rotatedPath(1)); err != nil {
		t.Fatalf("expected rotated file: %v", err)
	}
	if _, err := os.Stat(log.rotatedPath(rotatedFiles + 1)); err == nil {
		t.Fatalf("rotation kept more than %d older files", rotatedFiles)
	}

	runs, err := log.ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) == 0 || len(runs) > len(want) {
		t.Fatalf("ReadAll returned %d runs", len(runs))
	}
	// Oldest surviving run is first; the newest is last and matches the last append.
	last := runs[len(runs)-1]
	if last.Record.DurationMs != 11 || last.Record.Files.Revalidated != 11 {
		t.Fatalf("newest record is %+v", last.Record)
	}
	if string(last.Raw) != want[len(want)-1] {
		t.Fatalf("raw line mismatch:\n got %s\nwant %s", last.Raw, want[len(want)-1])
	}

	history, err := log.ReadRepoHistory("r1")
	if err != nil || len(history) == 0 {
		t.Fatalf("ReadRepoHistory got %d err=%v", len(history), err)
	}
	if history[len(history)-1].DurationMs != 11 {
		t.Fatalf("history is not oldest-first ending at 11: %+v", history)
	}
	other, err := log.ReadRepoHistory("other")
	if err != nil || len(other) != 0 {
		t.Fatalf("other repo history = %+v err=%v", other, err)
	}
}

func TestParseLinesSkipsCorrupt(t *testing.T) {
	data := []byte("\nnot json\n" + `{"time":"t","repo_id":"r","anomalies":[{"code":"stale_entry"}]}` + "\n")
	got := parseLines(data)
	if len(got) != 1 || !got[0].Record.HasAnomaly(AnomalyStaleEntry) {
		t.Fatalf("parseLines = %+v", got)
	}
	if _, err := os.Stat(filepath.Join(t.TempDir(), "unused")); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

func assertObjectKeys(t *testing.T, raw json.RawMessage, keys []string) {
	t.Helper()
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatal(err)
	}
	for _, k := range keys {
		if _, ok := obj[k]; !ok {
			t.Errorf("missing key %q in %s", k, raw)
		}
	}
}
