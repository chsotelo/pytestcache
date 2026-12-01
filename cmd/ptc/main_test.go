package main

import (
	"bytes"
	"strings"
	"testing"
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
