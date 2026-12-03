package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/chsotelo/pytestcache/internal/config"
	"github.com/chsotelo/pytestcache/internal/runlog"
)

func TestCLIHelpVersionUnknown(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := runCLI(nil, t.TempDir(), &stdout, &stderr); code != 2 {
		t.Fatalf("expected usage exit 2 with no args, got %d", code)
	}

	stdout.Reset()
	stderr.Reset()
	if code := runCLI([]string{"version"}, t.TempDir(), &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), "ptc ") {
		t.Fatalf("unexpected version output: code=%d out=%q", code, stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := runCLI([]string{"help"}, t.TempDir(), &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), "ptc pytest") {
		t.Fatalf("unexpected help output: code=%d out=%q", code, stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := runCLI([]string{"bogus"}, t.TempDir(), &stdout, &stderr); code != 2 {
		t.Fatalf("expected exit 2 for unknown command, got %d", code)
	}

	stdout.Reset()
	stderr.Reset()
	if code := runCLI([]string{"pytest", "--changed"}, t.TempDir(), &stdout, &stderr); code != 2 {
		t.Fatalf("expected usage exit 2 for --changed with no value, got %d\n%s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "--changed requires a base") {
		t.Fatalf("missing usage message: %q", stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := runCLI([]string{"doctor", "--help"}, t.TempDir(), &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), "Usage: ptc doctor") {
		t.Fatalf("unexpected doctor --help: code=%d out=%q", code, stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := runCLI([]string{"doctor", "--bogus"}, t.TempDir(), &stdout, &stderr); code != 2 {
		t.Fatalf("expected exit 2 for unknown doctor flag, got %d", code)
	}
}

func TestLogPrintsPassthroughReason(t *testing.T) {
	base := t.TempDir()
	t.Setenv("PYTESTCACHE_DIR", base)
	dir, err := config.CacheBaseDir()
	if err != nil {
		t.Fatal(err)
	}
	log := runlog.OpenLog(dir)
	old := runlog.Record{
		Time: "2026-01-01T00:00:00Z", PTCVersion: "test", Command: "pytest",
		Mode: runlog.ModePassthrough, InvokedBy: runlog.InvokerDirect,
		RepoRoot: "/repo", Cwd: "/repo", Argv: []string{"ptc", "pytest"},
		Anomalies: []runlog.Anomaly{},
	}
	oldLine, err := runlog.EncodeLine(old)
	if err != nil {
		t.Fatal(err)
	}
	reason := `unsupported option "--cov=mypkg" from pytest.ini addopts`
	now := old
	now.Time = "2026-01-02T00:00:00Z"
	now.PassthroughReason = reason
	nowLine, err := runlog.EncodeLine(now)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, runlog.FileName), append(oldLine, nowLine...), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := log.ReadAll(); err != nil {
		t.Fatalf("old row must stay readable: %v", err)
	}

	var stdout, stderr bytes.Buffer
	if code := runCLI([]string{"log", "--json"}, t.TempDir(), &stdout, &stderr); code != 0 {
		t.Fatalf("ptc log --json exit=%d: %s", code, stderr.String())
	}
	// The reason contains double quotes, which JSON escapes.
	if !strings.Contains(stdout.String(), `"passthrough_reason":`+strconv.Quote(reason)) {
		t.Fatalf("json log missing reason:\n%s", stdout.String())
	}

	stdout.Reset()
	if code := runCLI([]string{"log"}, t.TempDir(), &stdout, &stderr); code != 0 {
		t.Fatalf("ptc log exit=%d: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), reason) {
		t.Fatalf("text log missing reason:\n%s", stdout.String())
	}
}
