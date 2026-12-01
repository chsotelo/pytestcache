package pytest

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/chsotelo/pytestcache/internal/cache"
	"github.com/chsotelo/pytestcache/internal/config"
	"github.com/chsotelo/pytestcache/internal/fingerprint"
)

func TestSelectAffectedStaticClosureStoredDepsAndProjectFile(t *testing.T) {
	repo := resolveRealPath(t.TempDir())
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
	pyproject := write("pyproject.toml", "[tool.pytest.ini_options]\npythonpath = [\".\"]\n")
	write("pkg/__init__.py", "")
	mathAbs := write("pkg/math_ops.py", "def add(a, b):\n    return a + b\n")
	write("pkg/other.py", "def unused():\n    return 1\n")
	dataAbs := write("data/input.txt", "hello\n")
	pure := write("tests/test_pure.py", "from pkg.math_ops import add\n\ndef test_pure():\n    assert add(1, 2) == 3\n")
	reads := write("tests/test_reads.py", "from pkg.math_ops import add\n\ndef test_reads():\n    assert add(1, 1) == 2\n")
	envFile := write("tests/test_env.py", "def test_env():\n    assert True\n")

	env := affectedTestEnv(t, repo)
	parsed := ParsedArgs{}
	files := []string{pure, reads, envFile}

	// Static closure: editing the imported module selects its importers only.
	kept, reasons, skipped := selectAffected(env, parsed, files, []string{mathAbs})
	if skipped != 1 || !samePaths(kept, pure, reads) {
		t.Fatalf("static closure: kept %v skipped %d", rels(repo, kept), skipped)
	}
	for _, reason := range reasons {
		if reason.via != "pkg/math_ops.py" {
			t.Fatalf("via = %q, want pkg/math_ops.py", reason.via)
		}
	}

	// A file that imports nothing is unaffected.
	if _, _, n := selectAffected(env, parsed, files, []string{write("notes.txt", "x")}); n != 3 {
		t.Fatalf("an unrelated file must affect nothing, skipped %d", n)
	}

	// Stored deps: a read file is not in the static closure. Once the record
	// exists it selects the reader.
	states, err := buildTargetStates(env, parsed, []string{reads})
	if err != nil {
		t.Fatal(err)
	}
	if err := env.store.SaveDeps(cache.DepRecord{
		BaseKey:  states[0].baseKey,
		TestFile: "tests/test_reads.py",
		Deps:     []string{"pkg/math_ops.py", "data/input.txt"},
	}); err != nil {
		t.Fatal(err)
	}
	kept, reasons, skipped = selectAffected(env, parsed, files, []string{dataAbs})
	if skipped != 2 || !samePaths(kept, reads) {
		t.Fatalf("stored read: kept %v skipped %d", rels(repo, kept), skipped)
	}
	if reasons[0].via != "data/input.txt" {
		t.Fatalf("via = %q, want data/input.txt", reasons[0].via)
	}

	// A project file that joins the baseKey affects every discovered file.
	kept, reasons, skipped = selectAffected(env, parsed, files, []string{pyproject})
	if skipped != 0 || !samePaths(kept, pure, reads, envFile) {
		t.Fatalf("project file: kept %v skipped %d", rels(repo, kept), skipped)
	}
	for _, reason := range reasons {
		if reason.via != "pyproject.toml" {
			t.Fatalf("via = %q, want pyproject.toml", reason.via)
		}
	}
}

func affectedTestEnv(t *testing.T, repo string) *runEnv {
	t.Helper()
	store := cache.NewStore(t.TempDir(), repo)
	fileCache, err := cache.LoadFileHashCache(filepath.Join(store.RepoDir, "filehashes.json"))
	if err != nil {
		t.Fatal(err)
	}
	hasher := fingerprint.NewHasher(repo, nil, fileCache)
	hasher.Configure(fingerprint.HasherOptions{NormalizeHash: true})
	cfg, _, err := config.Load(repo, repo)
	if err != nil {
		t.Fatal(err)
	}
	proj := ProjectInfo{
		ProjectRoot: repo,
		RepoRoot:    repo,
		PytestCfg:   LoadPytestConfig(repo, repo),
	}
	projFiles, err := collectProjectFiles(proj, hasher)
	if err != nil {
		t.Fatal(err)
	}
	proj.ProjectFiles = projFiles
	return &runEnv{
		store:     store,
		fileCache: fileCache,
		hasher:    hasher,
		preMemo:   newHashMemo(),
		segments:  fingerprint.NewSegmentCache(),
		cfg:       cfg,
		proj:      proj,
	}
}

func samePaths(got []string, want ...string) bool {
	if len(got) != len(want) {
		return false
	}
	seen := map[string]int{}
	for _, p := range got {
		seen[p]++
	}
	for _, p := range want {
		seen[p]--
		if seen[p] < 0 {
			return false
		}
	}
	return true
}

func rels(root string, abs []string) []string {
	out := make([]string, len(abs))
	for i, p := range abs {
		out[i] = relSlashPath(root, p)
	}
	return out
}
