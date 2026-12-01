package pytest

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/chsotelo/pytestcache/internal/cache"
	"github.com/chsotelo/pytestcache/internal/config"
	"github.com/chsotelo/pytestcache/internal/fingerprint"
)

func matrixOrPytestPython(t *testing.T) string {
	t.Helper()
	return pythonWithPytest(t)
}

func makeWalkTestEnv(t *testing.T, repo, pyBin string) *runEnv {
	t.Helper()
	cacheDir := resolveRealPath(t.TempDir())
	store := cache.NewStore(cacheDir, repo)
	fileCache, err := cache.LoadFileHashCache(filepath.Join(store.RepoDir, "filehashes.json"))
	if err != nil {
		t.Fatal(err)
	}
	hasher := fingerprint.NewHasher(repo, nil, fileCache)
	hasher.Configure(fingerprint.HasherOptions{NormalizeHash: true})
	segs := fingerprint.NewSegmentCache()
	segs.SetRepoRoot(repo)
	hasher.SetSourceCache(segs)
	pyEnv, err := inspectPythonEnv(pyBin, repo, cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	pyCfg := LoadPytestConfig(repo, repo)
	cfg, cfgHash, err := config.Load(repo, repo)
	if err != nil {
		t.Fatal(err)
	}
	return &runEnv{
		store:     store,
		fileCache: fileCache,
		hasher:    hasher,
		preMemo:   newHashMemo(),
		segments:  segs,
		cfg:       cfg,
		cfgHash:   cfgHash,
		proj: ProjectInfo{
			ProjectRoot: repo,
			RepoRoot:    repo,
			PytestCfg:   pyCfg,
			Python:      pyEnv,
		},
	}
}

func writeWalkFile(t *testing.T, root, rel, content string) {
	t.Helper()
	abs := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestDiscoverWalkSkipsSlowFixtureConftestsUnder2s(t *testing.T) {
	py := matrixOrPytestPython(t)
	repo := resolveRealPath(t.TempDir())

	writeWalkFile(t, repo, "pyproject.toml", "[tool.pytest.ini_options]\npythonpath = [\".\"]\ntestpaths = [\"tests\"]\n")
	writeWalkFile(t, repo, "app/__init__.py", "")
	writeWalkFile(t, repo, "tests/__init__.py", "")

	// 6 subdirectory conftests each importing a 1.5s module (9s serial walk if imported).
	for i := 0; i < 6; i++ {
		writeWalkFile(t, repo, fmt.Sprintf("app/heavy_%d.py", i), fmt.Sprintf("import time\ntime.sleep(1.5)\nVAL = %d\n", i))
		writeWalkFile(t, repo, fmt.Sprintf("tests/area_%d/__init__.py", i), "")
		writeWalkFile(t, repo, fmt.Sprintf("tests/area_%d/conftest.py", i),
			fmt.Sprintf("import pytest\nfrom app.heavy_%d import VAL\n@pytest.fixture\ndef val_%d():\n    return VAL\n", i, i))
		for j := 0; j < 5; j++ {
			writeWalkFile(t, repo, fmt.Sprintf("tests/area_%d/test_%d_%d.py", i, i, j),
				fmt.Sprintf("def test_ok(val_%d):\n    assert val_%d == %d\n", i, i, i))
		}
	}

	env := makeWalkTestEnv(t, repo, py)
	parsed := ParseArgs(env.proj.PytestCfg.AddOpts, []string{"-n", "6", "--import-mode=importlib"})

	start := time.Now()
	files, code, outB, errB, err := parallelCollect(context.Background(), env, repo, parsed, nil)
	elapsed := time.Since(start)
	if err != nil || code != 0 {
		t.Fatalf("parallelCollect failed (code=%d err=%v)\nstdout:\n%s\nstderr:\n%s", code, err, outB, errB)
	}
	if len(files) != 30 {
		t.Fatalf("discovered %d files, want 30: %v", len(files), files)
	}
	t.Logf("parallelCollect on 6x1.5s subdir-conftest suite: %s", elapsed)
	// One 1.5 s conftest import per chunk child is the floor. Importing them in the walk
	// would take 9 s; 4 s leaves room for a slow shared runner.
	if elapsed >= 4*time.Second {
		t.Fatalf("parallelCollect took %s, want < 4s", elapsed)
	}
}

func TestDiscoverWalkVerifyScenarios(t *testing.T) {
	py := matrixOrPytestPython(t)
	scenarios := []struct {
		name  string
		flags []string
		setup func(t *testing.T, repo string)
		want  int
	}{
		{
			name:  "fixture_conftest_and_packages_importlib",
			flags: []string{"--import-mode=importlib"},
			want:  4,
			setup: func(t *testing.T, repo string) {
				writeWalkFile(t, repo, "pyproject.toml", "[tool.pytest.ini_options]\npythonpath = [\".\"]\ntestpaths = [\"tests\"]\n")
				writeWalkFile(t, repo, "app/__init__.py", "")
				writeWalkFile(t, repo, "app/mod.py", "VAL = 7\n")
				writeWalkFile(t, repo, "tests/__init__.py", "")
				writeWalkFile(t, repo, "tests/pkg_a/__init__.py", "INIT_RAN = True\n")
				writeWalkFile(t, repo, "tests/pkg_a/conftest.py", "import pytest\nfrom app.mod import VAL\n@pytest.fixture\ndef v(): return VAL\n")
				writeWalkFile(t, repo, "tests/pkg_a/test_one.py", "def test_a(v): assert v == 7\n")
				writeWalkFile(t, repo, "tests/pkg_a/test_two.py", "def test_b(): assert True\n")
				writeWalkFile(t, repo, "tests/pkg_b/conftest.py", "def pytest_collection_modifyitems(items): pass\n")
				writeWalkFile(t, repo, "tests/pkg_b/test_three.py", "def test_c(): assert True\n")
				writeWalkFile(t, repo, "tests/pkg_b/sub/test_four.py", "def test_d(): assert True\n")
			},
		},
		{
			name:  "subdir_conftest_pytest_ignore_collect_and_collect_ignore",
			flags: []string{"--import-mode=prepend"},
			want:  2,
			setup: func(t *testing.T, repo string) {
				writeWalkFile(t, repo, "pyproject.toml", "[tool.pytest.ini_options]\ntestpaths = [\"tests\"]\n")
				writeWalkFile(t, repo, "tests/area_hook/conftest.py",
					"def pytest_ignore_collect(collection_path, config):\n    return collection_path.name == 'test_ignored.py'\n")
				writeWalkFile(t, repo, "tests/area_hook/test_kept.py", "def test_kept(): assert True\n")
				writeWalkFile(t, repo, "tests/area_hook/test_ignored.py", "def test_ignored(): assert False\n")
				writeWalkFile(t, repo, "tests/area_glob/conftest.py",
					"collect_ignore = ['test_skip_list.py']\ncollect_ignore_glob = ['*_skipglob.py']\n")
				writeWalkFile(t, repo, "tests/area_glob/test_ok.py", "def test_ok(): assert True\n")
				writeWalkFile(t, repo, "tests/area_glob/test_skip_list.py", "def test_no(): assert False\n")
				writeWalkFile(t, repo, "tests/area_glob/test_my_skipglob.py", "def test_no2(): assert False\n")
			},
		},
		{
			name:  "subdir_conftest_pytest_collect_file_and_markers",
			flags: []string{"-m", "fast"},
			want:  2,
			setup: func(t *testing.T, repo string) {
				writeWalkFile(t, repo, "pyproject.toml", "[tool.pytest.ini_options]\ntestpaths = [\"tests\"]\nmarkers = [\"fast\", \"slow\"]\n")
				writeWalkFile(t, repo, "tests/sub/conftest.py",
					"import pytest\ndef pytest_collect_file(file_path, parent):\n    if file_path.name == 'custom_check.py':\n        return pytest.Module.from_parent(parent, path=file_path)\n")
				writeWalkFile(t, repo, "tests/sub/custom_check.py", "import pytest\n@pytest.mark.fast\ndef test_custom(): assert True\n")
				writeWalkFile(t, repo, "tests/sub/test_fast.py", "import pytest\n@pytest.mark.fast\ndef test_f(): assert True\n")
				writeWalkFile(t, repo, "tests/sub/test_slow.py", "import pytest\n@pytest.mark.slow\ndef test_s(): assert True\n")
			},
		},
	}

	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			t.Setenv("PTC_DISCOVERY_VERIFY", "1")
			repo := resolveRealPath(t.TempDir())
			sc.setup(t, repo)
			env := makeWalkTestEnv(t, repo, py)
			parsed := ParseArgs(env.proj.PytestCfg.AddOpts, sc.flags)
			var outBuf, errBuf bytes.Buffer
			disc, err := DiscoverTargets(context.Background(), env, repo, parsed, &outBuf, &errBuf)
			if err != nil {
				t.Fatalf("DiscoverTargets failed: %v\nout:\n%s\nerr:\n%s", err, outBuf.String(), errBuf.String())
			}
			if disc.ExitCode != 0 {
				t.Fatalf("DiscoverTargets exit=%d\nout:\n%s\nerr:\n%s", disc.ExitCode, outBuf.String(), errBuf.String())
			}
			if len(disc.Cacheable) != sc.want {
				t.Fatalf("discovered %d files, want %d: %v", len(disc.Cacheable), sc.want, disc.Cacheable)
			}
		})
	}
}
