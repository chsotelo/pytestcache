package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/chsotelo/pytestcache/internal/cache"
	"github.com/chsotelo/pytestcache/internal/config"
	"github.com/chsotelo/pytestcache/internal/fingerprint"
	"github.com/chsotelo/pytestcache/internal/runlog"
	"github.com/chsotelo/pytestcache/internal/runner/pytest"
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

func TestExplainFormatAndHelp(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := runCLI([]string{"explain", "--help"}, t.TempDir(), &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), "--json") {
		t.Fatalf("unexpected explain --help: code=%d out=%q", code, stdout.String())
	}

	boolPtr := func(b bool) *bool { return &b }
	sockLine := formatExplainEvidence(cache.UncacheableEvidence{
		Reason:    "socket.connect",
		NodeID:    "tests/test_x.py::test_s",
		Address:   "127.0.0.1:5432",
		Loopback:  boolPtr(true),
		SelfBound: boolPtr(true),
	})
	if sockLine != "socket.connect 127.0.0.1:5432 (loopback, self-bound) in tests/test_x.py::test_s" {
		t.Fatalf("unexpected socket line: %q", sockLine)
	}

	unspecLine := formatExplainEvidence(cache.UncacheableEvidence{
		Reason:    "socket.connect",
		NodeID:    "tests/test_x.py::test_u",
		Address:   "0.0.0.0:8001",
		Loopback:  boolPtr(false),
		Local:     boolPtr(true),
		SelfBound: boolPtr(false),
	})
	if unspecLine != "socket.connect 0.0.0.0:8001 (non-loopback, local, not self-bound) in tests/test_x.py::test_u" {
		t.Fatalf("unexpected unspecified socket line: %q", unspecLine)
	}

	remoteLine := formatExplainEvidence(cache.UncacheableEvidence{
		Reason:    "socket.connect",
		NodeID:    "tests/test_x.py::test_r",
		Address:   "192.0.2.1:9",
		Loopback:  boolPtr(false),
		Local:     boolPtr(false),
		SelfBound: boolPtr(false),
	})
	if remoteLine != "socket.connect 192.0.2.1:9 (non-loopback, not self-bound) in tests/test_x.py::test_r" {
		t.Fatalf("unexpected remote socket line: %q", remoteLine)
	}

	subLine := formatExplainEvidence(cache.UncacheableEvidence{
		Reason:     "subprocess.Popen",
		NodeID:     "tests/test_p.py::test_p",
		Executable: "/bin/sh",
		Args:       []string{"-c", "echo hi"},
	})
	if subLine != `subprocess.Popen /bin/sh -c "echo hi" in tests/test_p.py::test_p` {
		t.Fatalf("unexpected subproc line: %q", subLine)
	}

	otherLine := formatExplainEvidence(cache.UncacheableEvidence{
		Reason: "os.system",
		NodeID: "tests/test_o.py::test_o",
		Detail: "echo hi",
	})
	if otherLine != "os.system echo hi in tests/test_o.py::test_o" {
		t.Fatalf("unexpected other line: %q", otherLine)
	}
}

func TestExplainCLIJSONAndLegacyRecords(t *testing.T) {
	venvDir, _, _ := findMatrixVenv(false)
	if venvDir == "" {
		py3, err := exec.LookPath("python3")
		if err != nil || exec.Command(py3, "-c", "import pytest").Run() != nil {
			t.Skip("no python with pytest available")
		}
	} else {
		t.Setenv("VIRTUAL_ENV", venvDir)
	}

	proj := t.TempDir()
	if real, err := filepath.EvalSymlinks(proj); err == nil {
		proj = real
	}
	write := func(rel, content string) {
		t.Helper()
		p := filepath.Join(proj, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		past := time.Now().Add(-time.Minute)
		_ = os.Chtimes(p, past, past)
	}
	write("pyproject.toml", "[tool.pytest.ini_options]\ntestpaths = [\"tests\"]\n")
	write("ptc.json", `{"isolate": true, "revalidateRate": 0}`)
	write("tests/test_cached.py", "def test_ok():\n    assert True\n")
	write("tests/test_failed.py", "def test_bad():\n    assert False\n")
	write("tests/test_sock.py", "def test_s():\n    assert True\n")
	write("tests/test_sub.py", "import shutil, subprocess\n\ndef test_p():\n    exe = shutil.which('echo') or '/bin/echo'\n    subprocess.run([exe, 'hello world'], check=True)\n")
	write("tests/test_old.py", "def test_o():\n    assert True\n")

	cacheDir := t.TempDir()
	t.Setenv("PYTESTCACHE_DIR", cacheDir)
	t.Setenv("PYTESTCACHE_CONFIG_DIR", t.TempDir())

	// Run pytest once on test_cached.py, test_failed.py, and test_sub.py so real cache entries/meta exist.
	var runOut, runErr bytes.Buffer
	_ = runCLI([]string{"pytest", "tests/test_cached.py"}, proj, &runOut, &runErr)
	_ = runCLI([]string{"pytest", "tests/test_failed.py"}, proj, &runOut, &runErr)
	if code := runCLI([]string{"pytest", "tests/test_sub.py"}, proj, &runOut, &runErr); code != 0 {
		t.Fatalf("pytest test_sub.py failed (%d): %s\n%s", code, runOut.String(), runErr.String())
	}

	// Prime discovery for all 5 files by running explain once, then write synthetic socket & legacy metas.
	runOut.Reset()
	runErr.Reset()
	if code := runCLI([]string{"explain"}, proj, &runOut, &runErr); code != 0 {
		t.Fatalf("explain prime failed (%d): %s\n%s", code, runOut.String(), runErr.String())
	}

	baseDir, err := config.CacheBaseDir()
	if err != nil {
		t.Fatal(err)
	}
	store := cache.NewStore(baseDir, fingerprint.FindRepoRoot(proj))
	boolPtr := func(b bool) *bool { return &b }
	if err := store.SaveTestMeta(cache.TestFileMeta{
		TestFile:          "tests/test_sock.py",
		Passed:            true,
		UncacheableReason: "socket.connect",
		UncacheableEvidence: []cache.UncacheableEvidence{{
			Reason:    "socket.connect",
			NodeID:    "tests/test_sock.py::test_s",
			Address:   "127.0.0.1:5432",
			Loopback:  boolPtr(true),
			SelfBound: boolPtr(false),
		}},
		UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveTestMeta(cache.TestFileMeta{
		TestFile:          "tests/test_old.py",
		Passed:            true,
		UncacheableReason: "socket.bind",
		UpdatedAt:         time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	// Text explain output.
	var stdout, stderr bytes.Buffer
	if code := runCLI([]string{"explain"}, proj, &stdout, &stderr); code != 0 {
		t.Fatalf("ptc explain exit=%d: %s", code, stderr.String())
	}
	text := stdout.String()
	for _, want := range []string{
		"tests/test_cached.py: cached\n",
		"tests/test_failed.py: not cached (failed last run)\n",
		"tests/test_old.py: not cached (socket.bind)\n",
		"tests/test_sock.py: not cached (socket.connect)\n  socket.connect 127.0.0.1:5432 (loopback, not self-bound) in tests/test_sock.py::test_s\n",
		"tests/test_sub.py: not cached (subprocess.Popen)\n  subprocess.Popen ",
		`"hello world" in tests/test_sub.py::test_p`,
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("explain text missing %q:\n%s", want, text)
		}
	}
	// Legacy test_old.py must not print any indented evidence line.
	if strings.Contains(text, "tests/test_old.py: not cached (socket.bind)\n  ") {
		t.Fatalf("legacy record must not print indented evidence:\n%s", text)
	}

	// JSON explain output.
	stdout.Reset()
	stderr.Reset()
	if code := runCLI([]string{"explain", "--json"}, proj, &stdout, &stderr); code != 0 {
		t.Fatalf("ptc explain --json exit=%d: %s", code, stderr.String())
	}
	var rep pytest.ExplainReport
	if err := json.Unmarshal(stdout.Bytes(), &rep); err != nil {
		t.Fatalf("decode explain --json: %v\n%s", err, stdout.String())
	}
	byPath := map[string]pytest.ExplainEntry{}
	for _, e := range rep.Entries {
		byPath[e.Path] = e
	}
	if e := byPath["tests/test_cached.py"]; !e.Cached || len(e.Evidence) != 0 {
		t.Fatalf("json cached mismatch: %+v", e)
	}
	if e := byPath["tests/test_failed.py"]; e.Cached || !strings.Contains(e.Reason, "failed last run") || len(e.Evidence) != 0 {
		t.Fatalf("json failed mismatch: %+v", e)
	}
	if e := byPath["tests/test_old.py"]; e.Cached || e.Reason != "socket.bind" || len(e.Evidence) != 0 {
		t.Fatalf("json legacy mismatch: %+v", e)
	}
	if e := byPath["tests/test_sock.py"]; len(e.Evidence) != 1 || e.Evidence[0].Address != "127.0.0.1:5432" || e.Evidence[0].Loopback == nil || !*e.Evidence[0].Loopback || e.Evidence[0].SelfBound == nil || *e.Evidence[0].SelfBound {
		t.Fatalf("json socket mismatch: %+v", e)
	}
	if e := byPath["tests/test_sub.py"]; len(e.Evidence) != 1 || e.Evidence[0].Reason != "subprocess.Popen" || len(e.Evidence[0].Args) != 1 || e.Evidence[0].Args[0] != "hello world" || e.Evidence[0].NodeID != "tests/test_sub.py::test_p" {
		t.Fatalf("json subprocess mismatch: %+v", e)
	}

	// Empty selection with --json still outputs valid JSON.
	stdout.Reset()
	stderr.Reset()
	if code := runCLI([]string{"explain", "--json", "-m", "nonexistent_marker"}, proj, &stdout, &stderr); code != 0 {
		t.Fatalf("ptc explain --json empty exit=%d: %s", code, stderr.String())
	}
	var emptyRep pytest.ExplainReport
	if err := json.Unmarshal(stdout.Bytes(), &emptyRep); err != nil {
		t.Fatalf("decode empty explain --json: %v\n%s", err, stdout.String())
	}
	if emptyRep.Entries == nil || len(emptyRep.Entries) != 0 {
		t.Fatalf("expected non-nil empty entries array, got %+v", emptyRep.Entries)
	}
}
