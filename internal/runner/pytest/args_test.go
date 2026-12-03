package pytest

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/chsotelo/pytestcache/internal/cache"
	"github.com/chsotelo/pytestcache/internal/integrate"
)

func TestParseArgsSupportedAndPassthrough(t *testing.T) {
	p := ParseArgs(
		[]string{"-n", "2", "--dist", "loadfile", "--import-mode=importlib"},
		[]string{"-q", "-m", "not slow", "--dist", "load", "tests/"},
	)
	if p.BypassCache {
		t.Fatalf("expected BypassCache=false, got true")
	}
	if p.Workers != 2 || p.ImportMode != "importlib" {
		t.Fatalf("unexpected workers/importMode: %+v", p)
	}
	wantCacheable := []string{"--import-mode=importlib", "-m=not slow"}
	if !reflect.DeepEqual(p.CacheableFlags, wantCacheable) {
		t.Fatalf("CacheableFlags = %v, want %v", p.CacheableFlags, wantCacheable)
	}
	wantPos := []string{"tests/"}
	if !reflect.DeepEqual(p.Positionals, wantPos) {
		t.Fatalf("Positionals = %v, want %v", p.Positionals, wantPos)
	}

	nr := ParseArgs(nil, []string{"--no-revalidate", "-q", "tests/test_a.py"})
	if !nr.NoRevalidate || nr.BypassCache {
		t.Fatalf("expected --no-revalidate consumed, got %+v", nr)
	}
	if len(nr.SharedFlags) != 2 || nr.SharedFlags[0] != "-q" || nr.SharedFlags[1] != "tests/test_a.py" {
		t.Fatalf("expected --no-revalidate stripped from SharedFlags: %+v", nr.SharedFlags)
	}

	// Unsupported flags / node ids must passthrough.
	for _, args := range [][]string{
		{"-k", "test_add"},
		{"tests/test_a.py::test_add"},
		{"--lf"},
		{"--ff"},
		{"--pdb"},
		{"--collect-only"},
		{"--co"},
		{"-p", "some_plugin"},
		{"--unknown-flag"},
		{"--dist", "each"},
	} {
		got := ParseArgs(nil, args)
		if !got.BypassCache {
			t.Errorf("ParseArgs(%v) expected BypassCache=true", args)
		}
	}
}

func TestParseArgsChangedIsStripped(t *testing.T) {
	p := ParseArgs(nil, []string{"--changed", "origin/main", "-q", "tests/"})
	if !p.Changed || p.ChangedSince != "origin/main" || p.ChangedMissing || p.BypassCache {
		t.Fatalf("unexpected parse: %+v", p)
	}
	if !reflect.DeepEqual(p.Positionals, []string{"tests/"}) {
		t.Fatalf("Positionals = %v", p.Positionals)
	}
	for _, f := range append(append([]string{}, p.CacheableFlags...), p.SharedFlags...) {
		if f == "--changed" || f == "origin/main" {
			t.Fatalf("--changed must be neither keyed nor forwarded: %+v", p)
		}
	}
	if !reflect.DeepEqual(p.SharedFlags, []string{"-q", "tests/"}) {
		t.Fatalf("SharedFlags = %v", p.SharedFlags)
	}

	eq := ParseArgs(nil, []string{"--changed=HEAD", "tests/test_a.py"})
	if !eq.Changed || eq.ChangedSince != "HEAD" {
		t.Fatalf("--changed=HEAD: %+v", eq)
	}

	for _, args := range [][]string{{"--changed"}, {"--changed="}, {"--changed", "-q"}} {
		got := ParseArgs(nil, args)
		if !got.ChangedMissing || got.BypassCache {
			t.Fatalf("ParseArgs(%v) must be a usage error, not a passthrough: %+v", args, got)
		}
	}
}

func TestParseArgsSchedulingDoesNotAffectCacheableFlags(t *testing.T) {
	a := ParseArgs([]string{"-n", "2", "--dist", "loadfile"}, []string{"-v"})
	b := ParseArgs([]string{"-n", "4", "--dist", "load"}, []string{"-v"})
	if !reflect.DeepEqual(a.CacheableFlags, b.CacheableFlags) {
		t.Fatalf("xdist flags must not change CacheableFlags: %v vs %v", a.CacheableFlags, b.CacheableFlags)
	}
}

func TestParseArgsOutputOnlyFlagsDoNotAffectCacheableFlags(t *testing.T) {
	base := ParseArgs(nil, []string{"tests/"})
	withOutput := ParseArgs(nil, []string{
		"-q", "-v", "-ra", "--tb=short", "--color=yes", "--no-header", "-p", "no:cacheprovider", "tests/",
	})
	if withOutput.BypassCache {
		t.Fatalf("expected BypassCache=false for output-only flags")
	}
	if !reflect.DeepEqual(base.CacheableFlags, withOutput.CacheableFlags) {
		t.Fatalf("output-only flags must not change CacheableFlags: %v vs %v", base.CacheableFlags, withOutput.CacheableFlags)
	}

	withSelection := ParseArgs(nil, []string{"-q", "-m", "fast", "--import-mode=importlib", "tests/"})
	wantSelection := []string{"-m=fast", "--import-mode=importlib"}
	if !reflect.DeepEqual(withSelection.CacheableFlags, wantSelection) {
		t.Fatalf("selection/import flags CacheableFlags = %v, want %v", withSelection.CacheableFlags, wantSelection)
	}
	if withOutput.ReportChars != "a" {
		t.Fatalf("ReportChars = %q, want %q", withOutput.ReportChars, "a")
	}
	override := ParseArgs([]string{"-ra"}, []string{"-rA"})
	if override.ReportChars != "A" {
		t.Fatalf("override ReportChars = %q, want %q", override.ReportChars, "A")
	}
}

func TestParseArgsStrictAndDisablePluginFlagsCacheable(t *testing.T) {
	p := ParseArgs([]string{"--strict-markers", "-p", "no:pytest-services"}, []string{"--strict-config", "tests/"})
	if p.BypassCache {
		t.Fatalf("expected BypassCache=false for --strict-markers/--strict-config/-p no:*, got %+v", p)
	}
	wantCacheable := []string{"--strict-markers", "-p=no:pytest-services", "--strict-config"}
	if !reflect.DeepEqual(p.CacheableFlags, wantCacheable) {
		t.Fatalf("CacheableFlags = %v, want %v", p.CacheableFlags, wantCacheable)
	}
}

func TestParseArgsTimeoutSpellings(t *testing.T) {
	cases := []struct {
		name    string
		addopts []string
		cli     []string
		want    []string
		timeout string
		method  string
	}{
		{"eq", nil, []string{"--timeout=30"}, []string{"--timeout=30"}, "30", ""},
		{"next", nil, []string{"--timeout", "5", "tests/"}, []string{"--timeout=5"}, "5", ""},
		{"method-eq", nil, []string{"--timeout-method=thread"}, []string{"--timeout-method=thread"}, "", "thread"},
		{"method-next", nil, []string{"--timeout-method", "signal"}, []string{"--timeout-method=signal"}, "", "signal"},
		{"old-spelling", nil, []string{"--timeout_method=thread"}, []string{"--timeout-method=thread"}, "", "thread"},
		{"ini-addopts", []string{"--timeout=30", "--timeout-method=signal"}, []string{"-q"}, []string{"--timeout=30", "--timeout-method=signal"}, "30", "signal"},
	}
	for _, tc := range cases {
		got := ParseArgs(tc.addopts, tc.cli)
		if got.BypassCache {
			t.Errorf("%s: expected served, got bypass %+v", tc.name, got.BypassDetail)
		}
		if !reflect.DeepEqual(got.CacheableFlags, tc.want) {
			t.Errorf("%s: CacheableFlags = %v, want %v", tc.name, got.CacheableFlags, tc.want)
		}
		if len(got.DiscoveryFlags) != 0 {
			t.Errorf("%s: timeout must not reach discovery flags: %v", tc.name, got.DiscoveryFlags)
		}
		if got.Timeout != tc.timeout || got.TimeoutMethod != tc.method {
			t.Errorf("%s: timeout=%q method=%q", tc.name, got.Timeout, got.TimeoutMethod)
		}
	}

	env := ParseArgsDetailed(nil, "pytest.ini addopts", "--timeout=30 --timeout_method=thread", nil)
	wantEnv := []string{"--timeout=30", "--timeout-method=thread"}
	if env.BypassCache || env.Timeout != "30" || env.TimeoutMethod != "thread" || !reflect.DeepEqual(env.CacheableFlags, wantEnv) || !reflect.DeepEqual(env.ZygoteFlags, wantEnv) {
		t.Fatalf("PYTEST_ADDOPTS timeout: %+v", env)
	}
	badEnv := ParseArgsDetailed(nil, "pytest.ini addopts", "--timeout=nope", nil)
	if !badEnv.BypassCache || badEnv.BypassDetail.Source != "PYTEST_ADDOPTS" {
		t.Fatalf("bad PYTEST_ADDOPTS source: %+v", badEnv.BypassDetail)
	}
	if env.BypassDetail.Source != "" && env.BypassDetail.Source != "PYTEST_ADDOPTS" {
		t.Fatalf("env source: %+v", env.BypassDetail)
	}

	for _, args := range [][]string{{"--timeout"}, {"--timeout="}, {"--timeout=1.5"}, {"--timeout-method=fork"}, {"--timeout_method", "process"}} {
		got := ParseArgs(nil, args)
		if !got.BypassCache {
			t.Errorf("ParseArgs(%v) expected passthrough", args)
		}
	}

	// The value is part of the key, so two timeouts do not share entries.
	a := ParseArgs(nil, []string{"--timeout=30"})
	b := ParseArgs(nil, []string{"--timeout=1"})
	if reflect.DeepEqual(a.CacheableFlags, b.CacheableFlags) {
		t.Fatal("different timeout values must not share CacheableFlags")
	}
}

func TestDiagnoseTimeoutRequiresPlugin(t *testing.T) {
	dir := t.TempDir()
	pyCfg := PytestConfig{ConfigFile: filepath.Join(dir, "pytest.ini"), RootDir: dir, AddOpts: []string{"--timeout=30"}}
	pyEnv := PythonEnv{PytestVersion: "8.4.2", InstalledPackages: []string{"pytest-8.4.2.dist-info"}}
	t.Setenv("PYTEST_ADDOPTS", "")
	t.Setenv("PTC_DISABLE", "")

	diag := DiagnoseProjectServe(dir, pyCfg, pyEnv, true, "", nil)
	if diag.Served || !strings.Contains(diag.Reason, `"--timeout=30"`) || !strings.Contains(diag.Reason, "pytest-timeout") || !strings.Contains(diag.Reason, "pytest.ini addopts") {
		t.Fatalf("missing timeout plugin: %+v", diag)
	}

	with := pyEnv
	with.InstalledPackages = append(with.InstalledPackages, "pytest_timeout-2.3.1.dist-info")
	served := DiagnoseProjectServe(dir, pyCfg, with, true, "", nil)
	if !served.Served {
		t.Fatalf("timeout with plugin installed must be served: %+v", served)
	}

	cli := DiagnoseProjectServe(dir, PytestConfig{RootDir: dir}, pyEnv, true, "", []string{"--timeout-method", "signal"})
	if cli.Served || !strings.Contains(cli.Reason, "command line") || !strings.Contains(cli.Reason, "pytest-timeout") {
		t.Fatalf("cli timeout without plugin: %+v", cli)
	}
}

func TestDiagnoseProjectServeSources(t *testing.T) {
	dir := t.TempDir()
	pyCfg := PytestConfig{
		ConfigFile: filepath.Join(dir, "pyproject.toml"),
		RootDir:    dir,
		AddOpts:    []string{"--cov=mypkg", "-q"},
	}
	pyEnv := PythonEnv{PytestVersion: "8.4.2", InstalledPackages: []string{"pytest-8.4.2.dist-info"}}

	t.Setenv("PYTEST_ADDOPTS", "")
	t.Setenv("PTC_DISABLE", "")

	diagIni := DiagnoseProjectServe(dir, pyCfg, pyEnv, true, "", nil)
	if diagIni.Served || !strings.Contains(diagIni.Reason, `"--cov=mypkg"`) || !strings.Contains(diagIni.Reason, "pyproject.toml addopts") {
		t.Fatalf("unexpected ini diagnosis: %+v", diagIni)
	}

	pyCfgClean := PytestConfig{ConfigFile: filepath.Join(dir, "pytest.ini"), RootDir: dir, AddOpts: []string{"-q"}}
	t.Setenv("PYTEST_ADDOPTS", "-k test_smoke")
	diagEnv := DiagnoseProjectServe(dir, pyCfgClean, pyEnv, true, "", nil)
	if diagEnv.Served || !strings.Contains(diagEnv.Reason, `"-k"`) || !strings.Contains(diagEnv.Reason, "PYTEST_ADDOPTS") {
		t.Fatalf("unexpected PYTEST_ADDOPTS diagnosis: %+v", diagEnv)
	}

	t.Setenv("PYTEST_ADDOPTS", "")
	diagCLI := DiagnoseProjectServe(dir, pyCfgClean, pyEnv, true, "", []string{"-o", "log_cli=true"})
	if diagCLI.Served || !strings.Contains(diagCLI.Reason, `"-o"`) || !strings.Contains(diagCLI.Reason, "command line") {
		t.Fatalf("unexpected CLI diagnosis: %+v", diagCLI)
	}

	pyCfgXdist := PytestConfig{ConfigFile: filepath.Join(dir, "tox.ini"), RootDir: dir, AddOpts: []string{"-n", "2"}}
	diagXdist := DiagnoseProjectServe(dir, pyCfgXdist, pyEnv, true, "", nil)
	if diagXdist.Served || !strings.Contains(diagXdist.Reason, `"-n 2"`) || !strings.Contains(diagXdist.Reason, "tox.ini addopts") {
		t.Fatalf("unexpected missing xdist diagnosis: %+v", diagXdist)
	}

	diagOK := DiagnoseProjectServe(dir, pyCfgClean, pyEnv, true, "", nil)
	if !diagOK.Served {
		t.Fatalf("expected clean project served, got %+v", diagOK)
	}
}

func TestAssessInvokerEquivalence(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "tests"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tests", "test_a.py"), []byte("def test_a(): pass\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Setenv("PYTHONPATH", "")
	eqClean := AssessInvokerEquivalence(dir, PytestConfig{RootDir: dir}, PythonEnv{}, "")
	if !eqClean.Equivalent {
		t.Fatalf("clean tests-only dir should be equivalent, got %+v", eqClean)
	}

	if err := os.WriteFile(filepath.Join(dir, "mymod.py"), []byte("X = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	eqMod := AssessInvokerEquivalence(dir, PytestConfig{RootDir: dir}, PythonEnv{}, "")
	if eqMod.Equivalent || !strings.Contains(eqMod.Reason, "mymod.py") {
		t.Fatalf("dir with top-level mymod.py should not be equivalent, got %+v", eqMod)
	}

	eqCfg := AssessInvokerEquivalence(dir, PytestConfig{RootDir: dir, PythonPath: []string{dir}}, PythonEnv{}, "")
	if !eqCfg.Equivalent {
		t.Fatalf("dir with pythonpath = . should be equivalent, got %+v", eqCfg)
	}

	t.Setenv("PYTHONPATH", ".")
	eqPP := AssessInvokerEquivalence(dir, PytestConfig{RootDir: dir}, PythonEnv{}, "")
	if !eqPP.Equivalent {
		t.Fatalf("dir with PYTHONPATH=. should be equivalent, got %+v", eqPP)
	}
	t.Setenv("PYTHONPATH", "")

	eqPth := AssessInvokerEquivalence(dir, PytestConfig{RootDir: dir}, PythonEnv{EditableSearchRoots: []string{dir}}, "")
	if !eqPth.Equivalent {
		t.Fatalf("dir in EditableSearchRoots should be equivalent, got %+v", eqPth)
	}
}

func TestExplainAndKeysShareInvokerDecisionAndKeyInputs(t *testing.T) {
	py := findMatrixPython(t, "3.13")
	if py == "" {
		py = findPython312PlusWithPytest(t)
	}
	if py == "" {
		t.Skip("skipping explain/key parity test: no python with pytest found")
	}

	repo := resolveRealPath(t.TempDir())
	for rel, body := range map[string]string{
		"pyproject.toml":    "[tool.pytest.ini_options]\npythonpath = [\".\"]\ntestpaths = [\"tests\"]\n",
		"app/__init__.py":   "NAME = 'demo'\n",
		"conftest.py":       "import app\n",
		"tests/test_one.py": "import app\ndef test_one(): assert app.NAME == 'demo'\n",
	} {
		p := filepath.Join(repo, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	cacheBase := t.TempDir()
	hookDir := t.TempDir()
	t.Setenv("PYTESTCACHE_DIR", cacheBase)
	t.Setenv("PYTESTCACHE_CONFIG_DIR", t.TempDir())
	t.Setenv("VIRTUAL_ENV", filepath.Dir(filepath.Dir(py)))

	args := []string{"-p", "no:cacheprovider", "-rfE"}
	pyCfg := LoadPytestConfig(repo, repo)
	parsed := ParseArgs(pyCfg.AddOpts, args)

	type formKeys struct {
		baseKey string
		discKey string
		warnKey string
		eq      InvokerEquivalence
	}
	measure := func(envMap map[string]string) formKeys {
		for _, k := range []string{integrate.EnvHookForm, integrate.EnvHookScript, integrate.EnvHookDir, integrate.EnvHookPython, "PYTHONPATH"} {
			t.Setenv(k, "")
			_ = os.Unsetenv(k)
		}
		for k, v := range envMap {
			t.Setenv(k, v)
		}
		env, err := prepareRunEnv(repo, nil)
		if err != nil {
			t.Fatal(err)
		}
		cands, err := discoverCandidateFiles(env.proj.ProjectRoot, repo, parsed.Positionals)
		if err != nil {
			t.Fatal(err)
		}
		states, err := buildTargetStates(env, parsed, []string{filepath.Join(repo, "tests", "test_one.py")})
		if err != nil {
			t.Fatal(err)
		}
		return formKeys{
			baseKey: states[0].baseKey,
			discKey: computeDiscoveryKey(env, parsed, cands, true),
			warnKey: computeSessionWarningsKey(env, parsed, states, nil),
			eq:      env.invokerEq,
		}
	}

	scriptK := measure(map[string]string{
		integrate.EnvHookDir:    hookDir,
		integrate.EnvHookForm:   integrate.HookFormScript,
		integrate.EnvHookScript: filepath.Join(filepath.Dir(py), "pytest"),
		integrate.EnvHookPython: py,
		"PYTHONPATH":            hookDir,
	})
	moduleK := measure(map[string]string{
		integrate.EnvHookDir:    hookDir,
		integrate.EnvHookForm:   integrate.HookFormModule,
		integrate.EnvHookPython: py,
		"PYTHONPATH":            hookDir,
	})
	directK := measure(nil)

	for _, pair := range []struct {
		name string
		got  formKeys
	}{
		{"script vs module", moduleK},
		{"script vs direct", directK},
	} {
		if !pair.got.eq.Equivalent || !scriptK.eq.Equivalent {
			t.Fatalf("%s expected Equivalent=true, got script=%+v other=%+v", pair.name, scriptK.eq, pair.got.eq)
		}
		if pair.got.baseKey != scriptK.baseKey {
			t.Fatalf("%s baseKey mismatch: %s != %s", pair.name, pair.got.baseKey, scriptK.baseKey)
		}
		if pair.got.discKey != scriptK.discKey {
			t.Fatalf("%s discKey mismatch: %s != %s", pair.name, pair.got.discKey, scriptK.discKey)
		}
		if pair.got.warnKey != scriptK.warnKey {
			t.Fatalf("%s sessionWarningsKey mismatch: %s != %s", pair.name, pair.got.warnKey, scriptK.warnKey)
		}
	}

	expReport, err := New().ExplainDetailed(context.Background(), ExplainOptions{
		WorkDir: repo,
		Args:    args,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !expReport.Invoker.Equivalent || expReport.Invoker != scriptK.eq {
		t.Fatalf("ExplainDetailed.Invoker (%+v) disagrees with run key decision (%+v)", expReport.Invoker, scriptK.eq)
	}
	if len(expReport.Entries) == 0 || !strings.Contains(expReport.Invoker.Reason, "pythonpath") {
		t.Fatalf("unexpected ExplainDetailed report: %+v", expReport)
	}
	_ = cache.FormatVersion
}
