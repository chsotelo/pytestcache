package fingerprint

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/chsotelo/pytestcache/internal/cache"
	"github.com/chsotelo/pytestcache/internal/integrate"
)

func TestHashDependencyPythonCommentInsensitive(t *testing.T) {
	dir := t.TempDir()
	p1 := filepath.Join(dir, "a.py")
	p2 := filepath.Join(dir, "b.py")
	if err := os.WriteFile(p1, []byte("# comment 1\n\ndef f():\n    return 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p2, []byte("def f():\n    return 1 # inline\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h := NewHasher(dir, nil, nil)
	d1, err := h.HashDependency(p1)
	if err != nil {
		t.Fatal(err)
	}
	d2, err := h.HashDependency(p2)
	if err != nil {
		t.Fatal(err)
	}
	if d1 != d2 {
		t.Fatalf("expected comment-only diff to yield identical hash: %s != %s", d1, d2)
	}

	// Non-py files are hashed raw.
	txt := filepath.Join(dir, "data.txt")
	if err := os.WriteFile(txt, []byte("# comment\nhello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dt, err := h.HashDependency(txt)
	if err != nil {
		t.Fatal(err)
	}
	if dt[:7] != "sha256:" {
		t.Fatalf("expected raw sha256 prefix for data.txt, got %s", dt)
	}

	// Missing path returns "missing".
	dm, err := h.HashDependency(filepath.Join(dir, "does_not_exist.py"))
	if err != nil || dm != "missing" {
		t.Fatalf("expected missing, got %q err=%v", dm, err)
	}

	// Directory hashes by sorted entries.
	sub := filepath.Join(dir, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(sub, "one.txt"), []byte("1"), 0o644)
	dd, err := h.HashDependency(sub)
	if err != nil || dd[:4] != "dir:" {
		t.Fatalf("expected dir: hash, got %q err=%v", dd, err)
	}
}

func TestCollectAllowlistedEnvStripsRuntimePYTHONPATH(t *testing.T) {
	rt := t.TempDir()
	t.Setenv("PYTHONPATH", rt+string(filepath.ListSeparator)+"/custom/lib")
	t.Setenv("PYTEST_CURRENT_TEST", "tests/test_a.py::test_1")
	t.Setenv("PYTEST_ADDOPTS", "-q")
	t.Setenv("CUSTOM_VAR", "val1")

	pairs := CollectAllowlistedEnv([]string{"CUSTOM_VAR"}, rt)
	found := map[string]EnvPair{}
	for _, p := range pairs {
		found[p.Key] = p
	}
	if got := found["PYTHONPATH"].Value; got != "/custom/lib" {
		t.Fatalf("expected runtime dir stripped from PYTHONPATH, got %q", got)
	}
	if _, has := found["PYTEST_CURRENT_TEST"]; has {
		t.Fatalf("PYTEST_CURRENT_TEST should not be in base allowlisted env")
	}
	if found["PYTEST_ADDOPTS"].Value != "-q" || found["CUSTOM_VAR"].Value != "val1" {
		t.Fatalf("unexpected env pairs: %+v", found)
	}
}

func TestBlobTableCache(t *testing.T) {
	dir := t.TempDir()
	fc, err := cache.LoadFileHashCache(filepath.Join(dir, "filehashes.json"))
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "mod.py")
	if err := os.WriteFile(file, []byte("x = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-10 * time.Second)
	_ = os.Chtimes(file, old, old)

	git := &GitState{
		RepoRoot:     dir,
		LoadedAt:     time.Now(),
		TrackedBlobs: map[string]string{"mod.py": "blob123"},
		DirtyExact:   map[string]struct{}{},
	}
	h := NewHasher(dir, git, fc)
	d1, err := h.HashFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := fc.LookupBlobDigest("blob123"); !ok {
		t.Fatalf("expected blob digest recorded")
	}
	if err := fc.Save(); err != nil {
		t.Fatal(err)
	}
	fc2, err := cache.LoadFileHashCache(filepath.Join(dir, "filehashes.json"))
	if err != nil {
		t.Fatal(err)
	}
	h2 := NewHasher(dir, git, fc2)
	d2, err := h2.HashFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if d1 != d2 {
		t.Fatalf("blob digest mismatch: %s != %s", d1, d2)
	}
}

func TestLookupEnvValueStripsHookPYTHONPATH(t *testing.T) {
	hookDir := t.TempDir()
	rtDir := t.TempDir()
	t.Setenv(integrate.EnvHookDir, hookDir)

	// Hook-only PYTHONPATH must resolve as unset and stay out of env-names, matching direct `ptc pytest`.
	t.Setenv("PYTHONPATH", hookDir)
	if v, ok := LookupEnvValue("PYTHONPATH"); ok || v != "" {
		t.Fatalf("hook-only PYTHONPATH = (%q, %v), want (\"\", false)", v, ok)
	}
	if names := ReadEnvNamesWithRuntime(rtDir); containsEnvToken(names, "PYTHONPATH") {
		t.Fatalf("hook-only PYTHONPATH unexpectedly exposed in ReadEnvNamesWithRuntime: %q", names)
	}

	// Hook + runtime + user dir keeps only user dir and preserves PYTHONPATH in env-names.
	t.Setenv("PYTHONPATH", hookDir+string(filepath.ListSeparator)+rtDir+string(filepath.ListSeparator)+"/user/lib")
	if v, ok := LookupEnvValueWithRuntime("PYTHONPATH", rtDir); !ok || v != "/user/lib" {
		t.Fatalf("LookupEnvValueWithRuntime(PYTHONPATH) = (%q, %v), want (\"/user/lib\", true)", v, ok)
	}
	if names := ReadEnvNamesWithRuntime(rtDir); !containsEnvToken(names, "PYTHONPATH") {
		t.Fatalf("user PYTHONPATH missing from ReadEnvNamesWithRuntime: %q", names)
	}

	// Shell's volatile `_` must not be exposed in ReadEnvNames.
	t.Setenv("_", "/usr/bin/pytest")
	if strings := ReadEnvNames(); strings == "_" || len(strings) > 0 && (strings == "_" || containsEnvToken(strings, "_")) {
		t.Fatalf("ReadEnvNames unexpectedly exposed volatile `_`: %q", strings)
	}
}

func TestEnvNamesFollowTestInterpreter(t *testing.T) {
	// t.Setenv cannot unset. Save and restore so a subtest can model the
	// C locale, where these names are absent.
	saved := map[string]string{}
	present := map[string]bool{}
	for _, k := range []string{"LANG", "LC_ALL", "LC_CTYPE", "PYTHONCOERCECLOCALE", "PYTHONUTF8", "__CF_USER_TEXT_ENCODING"} {
		v, ok := os.LookupEnv(k)
		saved[k] = v
		present[k] = ok
	}
	t.Cleanup(func() {
		for k, ok := range present {
			if ok {
				os.Setenv(k, saved[k])
			} else {
				os.Unsetenv(k)
			}
		}
	})
	clearLocale := func(t *testing.T) {
		t.Helper()
		for k := range present {
			os.Unsetenv(k)
		}
	}

	t.Run("c_locale_coerces_lc_ctype", func(t *testing.T) {
		clearLocale(t)
		if v, ok := LookupEnvValue("LC_CTYPE"); !ok || v != "C.UTF-8" {
			t.Fatalf("LookupEnvValue(LC_CTYPE) = (%q, %v), want (\"C.UTF-8\", true)", v, ok)
		}
		if names := ReadEnvNames(); !containsEnvToken(names, "LC_CTYPE") {
			t.Fatalf("C locale env-names missing coerced LC_CTYPE: %q", names)
		}
	})

	t.Run("exported_lc_ctype_kept", func(t *testing.T) {
		clearLocale(t)
		t.Setenv("LC_CTYPE", "en_GB.UTF-8")
		if v, ok := LookupEnvValue("LC_CTYPE"); !ok || v != "en_GB.UTF-8" {
			t.Fatalf("exported LC_CTYPE = (%q, %v), want (\"en_GB.UTF-8\", true)", v, ok)
		}
	})

	t.Run("lc_all_disables_coercion", func(t *testing.T) {
		clearLocale(t)
		t.Setenv("LC_ALL", "en_US.UTF-8")
		if v, ok := LookupEnvValue("LC_CTYPE"); ok || v != "" {
			t.Fatalf("LC_ALL set must leave LC_CTYPE unset, got (%q, %v)", v, ok)
		}
		if names := ReadEnvNames(); containsEnvToken(names, "LC_CTYPE") {
			t.Fatalf("LC_ALL set must not add LC_CTYPE to env-names: %q", names)
		}
	})

	t.Run("coerce_disabled", func(t *testing.T) {
		clearLocale(t)
		t.Setenv("PYTHONCOERCECLOCALE", "0")
		if v, ok := LookupEnvValue("LC_CTYPE"); ok || v != "" {
			t.Fatalf("PYTHONCOERCECLOCALE=0 must leave LC_CTYPE unset, got (%q, %v)", v, ok)
		}
	})

	t.Run("pythonutf8_does_not_change_coercion", func(t *testing.T) {
		clearLocale(t)
		t.Setenv("PYTHONUTF8", "1")
		if v, ok := LookupEnvValue("LC_CTYPE"); !ok || v != "C.UTF-8" {
			t.Fatalf("PYTHONUTF8=1 must still coerce LC_CTYPE, got (%q, %v)", v, ok)
		}
		if names := ReadEnvNames(); !containsEnvToken(names, "PYTHONUTF8") || !containsEnvToken(names, "LC_CTYPE") {
			t.Fatalf("PYTHONUTF8 must join the set and keep coerced LC_CTYPE: %q", names)
		}
	})

	t.Run("shell_bookkeeping_excluded_from_names_only", func(t *testing.T) {
		clearLocale(t)
		for _, name := range ShellBookkeepingNames() {
			t.Setenv(name, "shell-set")
			if names := ReadEnvNames(); containsEnvToken(names, name) {
				t.Fatalf("ReadEnvNames exposed shell bookkeeping %s: %q", name, names)
			}
			if v, ok := LookupEnvValue(name); !ok || v != "shell-set" {
				t.Fatalf("LookupEnvValue(%s) = (%q, %v), want (\"shell-set\", true)", name, v, ok)
			}
		}
	})

	t.Run("cf_user_text_encoding", func(t *testing.T) {
		clearLocale(t)
		os.Unsetenv("__CF_USER_TEXT_ENCODING")
		if runtime.GOOS == "darwin" {
			// The name is in the enumeration set. The value is not invented:
			// ptc does not link CoreFoundation and cannot know what the
			// interpreter will write. A direct read stays unset, so a stored
			// value misses and the file reruns.
			if v, ok := LookupEnvValue("__CF_USER_TEXT_ENCODING"); ok || v != "" {
				t.Fatalf("unset macOS read = (%q, %v), want (\"\", false)", v, ok)
			}
			if names := ReadEnvNames(); !containsEnvToken(names, "__CF_USER_TEXT_ENCODING") {
				t.Fatalf("macOS env-names missing __CF_USER_TEXT_ENCODING: %q", names)
			}
		} else if names := ReadEnvNames(); containsEnvToken(names, "__CF_USER_TEXT_ENCODING") {
			t.Fatalf("non-darwin env-names must not invent __CF_USER_TEXT_ENCODING: %q", names)
		}
		t.Setenv("__CF_USER_TEXT_ENCODING", "0x1F5:0:0")
		if v, ok := LookupEnvValue("__CF_USER_TEXT_ENCODING"); !ok || v != "0x1F5:0:0" {
			t.Fatalf("exported value = (%q, %v), want (\"0x1F5:0:0\", true)", v, ok)
		}
		if names := ReadEnvNames(); !containsEnvToken(names, "__CF_USER_TEXT_ENCODING") {
			t.Fatalf("exported name missing from env-names: %q", names)
		}
	})
}

func containsEnvToken(csv, name string) bool {
	for start := 0; start <= len(csv); {
		end := start
		for end < len(csv) && csv[end] != ',' {
			end++
		}
		if csv[start:end] == name {
			return true
		}
		start = end + 1
	}
	return false
}
