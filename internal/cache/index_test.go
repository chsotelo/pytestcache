package cache

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLookupIndexRoundTrip(t *testing.T) {
	store := NewStore(t.TempDir(), "/tmp/repo")
	meta := &TestFileMeta{TestFile: "tests/test_a.py", LastDurationMs: 40, BaseKey: "base1"}
	if err := store.SaveDeps(DepRecord{
		BaseKey:  "base1",
		TestFile: "tests/test_a.py",
		Deps:     []string{"pkg/a.py", "closed:127.0.0.1:9"},
		EnvVars:  []string{"TZ"},
		ExecutedFuncs: []ExecutedFunc{
			{File: "pkg/a.py", Qualname: "pkg.a.f", FirstLineno: 3},
		},
		StaticOnly: false,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveEntry(Entry{
		BaseKey: "base1", FullKey: "full1", TestFile: "tests/test_a.py",
		Passed: true, Runner: "pytest", DurationMs: 40,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveTestMeta(*meta); err != nil {
		t.Fatal(err)
	}
	if err := store.RebuildLookupIndex(); err != nil {
		t.Fatal(err)
	}
	idx, ok := store.LoadLookupIndex()
	if !ok || idx == nil {
		t.Fatal("index did not load")
	}
	base, found := idx.LookupBase("base1")
	if !found {
		t.Fatal("base1 missing")
	}
	if !base.HasMeta || base.Meta.LastDurationMs != 40 {
		t.Fatalf("meta: %+v", base.Meta)
	}
	variants, vok := idx.ToDepVariants(base)
	if !vok || len(variants) != 1 {
		t.Fatalf("variants: %+v ok=%v", variants, vok)
	}
	if len(variants[0].Deps) != 2 || variants[0].Deps[1] != "closed:127.0.0.1:9" {
		t.Fatalf("deps: %+v", variants[0].Deps)
	}
	if len(variants[0].ExecutedFuncs) != 1 || variants[0].ExecutedFuncs[0].Qualname != "pkg.a.f" {
		t.Fatalf("funcs: %+v", variants[0].ExecutedFuncs)
	}
	if len(base.FullKeys) != 1 || base.FullKeys[0].FullKey != "full1" {
		t.Fatalf("fullKeys: %+v", base.FullKeys)
	}
	// Module path and qualname share the intern table.
	if len(idx.Strings) < 2 {
		t.Fatalf("expected interned strings, got %v", idx.Strings)
	}
}

func TestLookupIndexCorruptFallsBack(t *testing.T) {
	store := NewStore(t.TempDir(), "/tmp/repo")
	if err := store.RebuildLookupIndex(); err != nil {
		t.Fatal(err)
	}
	path := store.IndexPath()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Truncate the body. The header length no longer matches.
	if err := os.WriteFile(path, data[:len(data)/2], 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok := store.LoadLookupIndex(); ok {
		t.Fatal("truncated index must not load")
	}
	// Flip a body byte. The checksum must reject it.
	if err := store.RebuildLookupIndex(); err != nil {
		t.Fatal(err)
	}
	data, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	data[len(data)-1] ^= 0xff
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok := store.LoadLookupIndex(); ok {
		t.Fatal("corrupt index must not load")
	}
}

func TestLookupIndexOldFormatIgnored(t *testing.T) {
	store := NewStore(t.TempDir(), "/tmp/repo")
	body := []byte("not a real body but long enough to checksum")
	hdr := EncodeIndexHeaderForTest(body, 1, "ptc/v2")
	if err := os.MkdirAll(filepath.Dir(store.IndexPath()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(store.IndexPath(), append(hdr, body...), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok := store.LoadLookupIndex(); ok {
		t.Fatal("older cache format must be ignored")
	}
	hdr = EncodeIndexHeaderForTest(body, 99, FormatVersion)
	if err := os.WriteFile(store.IndexPath(), append(hdr, body...), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok := store.LoadLookupIndex(); ok {
		t.Fatal("unknown index format must be ignored")
	}
}

func TestLookupIndexMergeKeepsBothWriters(t *testing.T) {
	store := NewStore(t.TempDir(), "/tmp/repo")
	if err := store.RebuildLookupIndex(); err != nil {
		t.Fatal(err)
	}
	write := func(base, full, file string) {
		t.Helper()
		if err := store.SaveDeps(DepRecord{BaseKey: base, TestFile: file, Deps: []string{"pkg/a.py"}}); err != nil {
			t.Fatal(err)
		}
		if err := store.SaveEntry(Entry{
			BaseKey: base, FullKey: full, TestFile: file, Passed: true, Runner: "pytest",
			CreatedAt: time.Now().UTC(),
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.UpdateLookupIndex(func(idx *LookupIndex) error {
			rec, err := store.LoadDeps(base)
			if err != nil || rec == nil {
				t.Fatalf("load deps %s: %v", base, err)
			}
			idx.PutBase(base, file, rec.Variants(), []string{full}, nil, false)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	write("baseA", "fullA", "tests/test_a.py")
	write("baseB", "fullB", "tests/test_b.py")
	idx, ok := store.LoadLookupIndex()
	if !ok {
		t.Fatal("index missing after merge")
	}
	if _, ok := idx.LookupBase("baseA"); !ok {
		t.Fatal("baseA lost")
	}
	if _, ok := idx.LookupBase("baseB"); !ok {
		t.Fatal("baseB lost")
	}
}
