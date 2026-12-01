package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/chsotelo/pytestcache/internal/runner/pytest"
)

func TestAwaitRunOrStopReturnsTheRunOutcome(t *testing.T) {
	out := awaitRunOrStop(context.Background(), func() runOutcome { return runOutcome{code: 3} })
	if out.code != 3 || out.err != nil {
		t.Fatalf("unexpected outcome: %+v", out)
	}
}

// A ptc blocked after the stop signal must still exit, even if the child ignores SIGTERM.
func TestAwaitRunOrStopGivesUpOnABlockedRunAfterStop(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })

	start := time.Now()
	out := awaitRunOrStop(ctx, func() runOutcome {
		<-release
		return runOutcome{}
	})
	elapsed := time.Since(start)
	if out.code != exitCodeInterrupted || out.err == nil {
		t.Fatalf("expected an interrupted outcome, got %+v", out)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("interrupted run returned after %s, want within ~2-3s", elapsed)
	}
}

func TestPanicReturnsInternalError(t *testing.T) {
	// executeLoggedRun appends to the per-user run log unless the cache root is redirected.
	t.Setenv("PYTESTCACHE_DIR", t.TempDir())
	t.Setenv("PYTESTCACHE_CONFIG_DIR", t.TempDir())
	var stderr bytes.Buffer
	code := executeLoggedRun(runInvocation{
		command: "pytest",
		label:   programName,
		args:    []string{"tests/test_a.py"},
		workDir: t.TempDir(),
		stderr:  &stderr,
		execute: func(context.Context, pytest.RunOptions) (int, error) {
			panic("boom")
		},
	})
	if code != exitCodeFailure {
		t.Fatalf("panic exit=%d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "internal error: boom") {
		t.Fatalf("stderr = %q, want internal error message", stderr.String())
	}
}
