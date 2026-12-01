package pyimports

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestParseImports(t *testing.T) {
	src := []byte(`
# import ignored_comment
doc = """
from fake import ignored_string
"""
import os, mypkg.sub as sub
from mypkg.core import (
    alpha,
    beta as b,
)
from . import sibling
from ..shared.utils import helper
`)
	got := ParseImports(src)
	want := []ImportSpec{
		{Level: 0, Module: "os"},
		{Level: 0, Module: "mypkg.sub"},
		{Level: 0, Module: "mypkg.core", Names: []string{"alpha", "beta"}},
		{Level: 1, Module: "", Names: []string{"sibling"}},
		{Level: 2, Module: "shared.utils", Names: []string{"helper"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ParseImports mismatch:\ngot:  %+v\nwant: %+v", got, want)
	}
}

func TestResolveClosure(t *testing.T) {
	repo := t.TempDir()
	files := map[string]string{
		"mypkg/__init__.py":    "from . import math_ops\n",
		"mypkg/math_ops.py":    "from mypkg.helpers import add\n",
		"mypkg/helpers.py":     "def add(a, b): return a + b\n",
		"mypkg/unused.py":      "x = 1\n",
		"src/extra_mod.py":     "VAL = 42\n",
		"tests/test_sample.py": "import mypkg.math_ops\nimport extra_mod\nimport sys\n",
	}
	for rel, content := range files {
		p := filepath.Join(repo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	got := ResolveClosure(Options{
		RepoRoot:    repo,
		SearchRoots: []string{repo, filepath.Join(repo, "src")},
	}, []string{filepath.Join(repo, "tests/test_sample.py")})

	want := []string{
		"mypkg/__init__.py",
		"mypkg/helpers.py",
		"mypkg/math_ops.py",
		"src/extra_mod.py",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ResolveClosure mismatch:\ngot:  %v\nwant: %v", got, want)
	}
}

func TestResolverMemoizesParsesAndMatchesResolveClosure(t *testing.T) {
	repo := t.TempDir()
	const numModules = 50
	for i := 0; i < numModules; i++ {
		var body string
		if i+1 < numModules {
			body = fmt.Sprintf("from pkg import mod_%03d\nVAL = %d\n", i+1, i)
		} else {
			body = fmt.Sprintf("VAL = %d\n", i)
		}
		p := filepath.Join(repo, "pkg", fmt.Sprintf("mod_%03d.py", i))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(repo, "pkg", "__init__.py"), []byte(""), 0o644); err != nil {
		t.Fatal(err)
	}

	var testFiles []string
	for i := 0; i < 20; i++ {
		p := filepath.Join(repo, "tests", fmt.Sprintf("test_%03d.py", i))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("from pkg import mod_000\ndef test_ok(): pass\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		testFiles = append(testFiles, p)
	}

	opts := Options{RepoRoot: repo, SearchRoots: []string{repo}}
	r := NewResolver(opts)
	want := ResolveClosure(opts, []string{testFiles[0]})
	for _, tf := range testFiles {
		got := r.ResolveClosure([]string{tf})
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("closure mismatch for %s:\ngot:  %v\nwant: %v", tf, got, want)
		}
	}
	// 50 modules + pkg/__init__.py + 20 test files = 71 unique files parsed at most once each.
	wantMaxParses := numModules + 1 + len(testFiles)
	if r.ParsedCount() != wantMaxParses {
		t.Fatalf("ParsedCount() = %d, want %d (each module parsed once)", r.ParsedCount(), wantMaxParses)
	}
}
