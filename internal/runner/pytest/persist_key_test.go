package pytest

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chsotelo/pytestcache/internal/cache"
	"github.com/chsotelo/pytestcache/internal/config"
	"github.com/chsotelo/pytestcache/internal/fingerprint"
	"github.com/chsotelo/pytestcache/internal/runlog"
)

// TestPersistAndLookupShareFullKey stores a passing record and looks it up
// against the same tree. The fullKey written at persist time must equal the
// fullKey recomputed at lookup time, including the executed-function set.
func TestPersistAndLookupShareFullKey(t *testing.T) {
	repo := resolveRealPath(t.TempDir())
	cacheDir := resolveRealPath(t.TempDir())
	old := time.Now().Add(-time.Minute)
	write := func(rel, content string) string {
		t.Helper()
		abs := filepath.Join(repo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(abs, old, old); err != nil {
			t.Fatal(err)
		}
		return abs
	}

	write("pyproject.toml", "[tool.pytest.ini_options]\npythonpath = [\".\"]\ntestpaths = [\"tests\"]\n")
	write("pkg/__init__.py", "")
	write("pkg/other.py", "def unused():\n    return 1\n")
	write("pkg/boot.py", "def create_app():\n    return 1\n")
	write("conftest.py", "")
	modAbs := write("pkg/mod.py", "def a():\n    return 1\n\ndef b():\n    return 2\n")
	testAbs := write("tests/test_a.py", "from pkg.mod import a\n\ndef test_a():\n    assert a() == 1\n")

	store := cache.NewStore(cacheDir, repo)
	fileCache, err := cache.LoadFileHashCache(filepath.Join(store.RepoDir, "filehashes.json"))
	if err != nil {
		t.Fatal(err)
	}
	hasher := fingerprint.NewHasher(repo, nil, fileCache)
	hasher.Configure(fingerprint.HasherOptions{NormalizeHash: true})
	segs := fingerprint.NewSegmentCache()
	hasher.SetSourceCache(segs)
	cfg, _, err := config.Load(repo, repo)
	if err != nil {
		t.Fatal(err)
	}
	pyCfg := LoadPytestConfig(repo, repo)
	env := &runEnv{
		store:     store,
		fileCache: fileCache,
		hasher:    hasher,
		preMemo:   newHashMemo(),
		segments:  segs,
		cfg:       cfg,
		proj: ProjectInfo{
			ProjectRoot: repo,
			RepoRoot:    repo,
			PytestCfg:   pyCfg,
			Python: PythonEnv{
				PythonResolved: "/usr/bin/python3",
				PythonVersion:  "3.12.0",
				PytestVersion:  "8.0.0",
			},
		},
	}

	states, err := buildTargetStates(env, ParsedArgs{}, []string{testAbs})
	if err != nil {
		t.Fatal(err)
	}

	recDir := filepath.Join(cacheDir, "rec")
	if err := os.MkdirAll(recDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// The plugin records the executed function of the imported module.
	// Path form matches what ptc_plugin writes: repo-relative slash path.
	body, err := os.ReadFile(modAbs)
	if err != nil {
		t.Fatal(err)
	}
	seg, err := fingerprint.SegmentPython(body)
	if err != nil {
		t.Fatal(err)
	}
	if len(seg.Bodies) < 1 || seg.Bodies[0].Line != 1 {
		t.Fatalf("fixture segmentation: %+v", seg.Bodies)
	}
	nid := "tests/test_a.py::test_a"
	writePluginRecord(t, recDir, pluginFileRecord{
		File:              "tests/test_a.py",
		AbsFile:           testAbs,
		Tests:             map[string]string{nid: "passed"},
		ExpectedNodeids:   []string{nid},
		DurationMs:        5,
		Output:            "tests/test_a.py .",
		CollectionImports: []string{"pkg/__init__.py", "pkg/mod.py", "pkg/other.py", "pkg/boot.py"},
		ExecutedFuncs: []pluginExecutedFunc{
			{File: "pkg/mod.py", FirstLineno: seg.Bodies[0].Line, Qualname: seg.Bodies[0].Qual},
		},
	})
	// create_app ran in the zygote, before any child existed.
	writeZygoteRecord(t, recDir, zygoteRecord{
		Modules: []string{"pkg/boot.py"},
		ExecutedFuncs: []pluginExecutedFunc{
			{File: "pkg/boot.py", FirstLineno: 1, Qualname: "create_app"},
		},
	})

	window := openRunWindow(env, states)
	if _, err := persistRunResults(persistRequest{
		env:    env,
		misses: states,
		recDir: recDir,
		wallMs: 100,
		runCnt: 1,
		window: window,
		stderr: io.Discard,
	}); err != nil {
		t.Fatal(err)
	}

	saved := store.LoadTestMeta(relSlashPath(repo, testAbs))
	if saved == nil || saved.FullKey == "" {
		t.Fatal("persist did not store a fullKey")
	}

	// Lookup recomputes from the saved dep record against the unchanged tree.
	env.preMemo = newHashMemo()
	fresh, err := buildTargetStates(env, ParsedArgs{}, []string{testAbs})
	if err != nil {
		t.Fatal(err)
	}
	if !env.lookupCachedEntry(fresh[0]) {
		t.Fatal("lookup missed an unchanged tree")
	}
	if fresh[0].fullKey != saved.FullKey {
		t.Fatalf("persist fullKey %s != lookup fullKey %s", saved.FullKey, fresh[0].fullKey)
	}
	if fresh[0].hit == nil || fresh[0].hit.FullKey != saved.FullKey {
		t.Fatalf("loaded entry key = %+v, stored %s", fresh[0].hit, saved.FullKey)
	}

	rec, err := store.LoadDeps(states[0].baseKey)
	if err != nil || rec == nil {
		t.Fatalf("load deps: %v", err)
	}
	// Imported, nothing executed: stored skeleton is the segment hash, not
	// the whole-file hash. The zygote function is stored with the file's own.
	if !strings.HasPrefix(rec.Skeleton["pkg/other.py"], "seg-py-v1:") {
		t.Fatalf("unexecuted module skeleton = %q, want seg-py-v1:", rec.Skeleton["pkg/other.py"])
	}
	if !strings.HasPrefix(rec.Skeleton["pkg/boot.py"], "seg-py-v1:") {
		t.Fatalf("zygote module skeleton = %q, want seg-py-v1:", rec.Skeleton["pkg/boot.py"])
	}
	foundBoot := false
	for _, ef := range rec.ExecutedFuncs {
		if ef.File == "pkg/boot.py" && ef.Qualname == "create_app" {
			foundBoot = true
		}
	}
	if !foundBoot {
		t.Fatalf("zygote executed func missing from dep record: %+v", rec.ExecutedFuncs)
	}
}

func TestZygoteFallbackIsRecordedOnce(t *testing.T) {
	trace := runlog.NewTrace(runlog.Record{})
	env := &runEnv{trace: trace}
	noteZygoteFallback(env, &zygoteRecord{FellBack: true, FallbackReason: "sockets: fd 7 AF_INET peer ('127.0.0.1', 9)"})
	noteZygoteFallback(env, &zygoteRecord{FellBack: true, FallbackReason: "ignored"})
	noteZygoteFallback(env, &zygoteRecord{FellBack: false, FallbackReason: "not a fallback"})
	noteZygoteFallback(nil, &zygoteRecord{FellBack: true, FallbackReason: "no env"})
	rec := trace.CopyRecord()
	if len(rec.Anomalies) != 1 || rec.Anomalies[0].Code != runlog.AnomalyZygoteFallback {
		t.Fatalf("anomalies = %+v", rec.Anomalies)
	}
	if rec.Anomalies[0].Detail != "sockets: fd 7 AF_INET peer ('127.0.0.1', 9)" {
		t.Fatalf("detail = %q", rec.Anomalies[0].Detail)
	}

	bare := runlog.NewTrace(runlog.Record{})
	noteZygoteFallback(&runEnv{trace: bare}, &zygoteRecord{FellBack: true, Threads: 3, OpenSockets: 1})
	if got := bare.CopyRecord().Anomalies[0].Detail; got != "threads=3 sockets=1" {
		t.Fatalf("missing reason detail = %q", got)
	}
}

func writeZygoteRecord(t *testing.T, dir string, rec zygoteRecord) {
	t.Helper()
	data, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "zygote.json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func writePluginRecord(t *testing.T, dir string, rec pluginFileRecord) {
	t.Helper()
	data, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "rec.json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
}
