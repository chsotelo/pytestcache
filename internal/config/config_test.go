package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMatchGlob(t *testing.T) {
	cases := []struct {
		pattern string
		path    string
		want    bool
	}{
		{"**/*.integration.py", "tests/api.integration.py", true},
		{"**/*.integration.py", "api.integration.py", true},
		{"**/*.integration.py", "tests/unit/test_math.py", false},
		{"tests/e2e/**", "tests/e2e/login/test_flow.py", true},
		{"tests/e2e/**", "tests/unit/test_login.py", false},
		{"test_*.py", "test_a.py", true},
		{"test_*.py", "dir/test_a.py", false},
		{"tests/?/test_a.py", "tests/x/test_a.py", true},
		{"tests/?/test_a.py", "tests/xy/test_a.py", false},
	}
	for _, tc := range cases {
		if got := MatchGlob(tc.pattern, tc.path); got != tc.want {
			t.Errorf("MatchGlob(%q, %q) = %v, want %v", tc.pattern, tc.path, got, tc.want)
		}
	}
}

func TestLoadAndMerge(t *testing.T) {
	tmp := t.TempDir()
	userDir := filepath.Join(tmp, "usercfg")
	repoDir := filepath.Join(tmp, "repo")
	projDir := filepath.Join(repoDir, "services", "api")
	for _, d := range []string{userDir, repoDir, projDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	t.Setenv("PYTESTCACHE_CONFIG_DIR", userDir)

	if err := os.WriteFile(filepath.Join(userDir, "config.json"), []byte(`{
		"maxCacheBytes": 536870912,
		"maxAgeDays": 14
	}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(userDir, "ptc.json"), []byte(`{
		"exclude": ["**/*.e2e.py"],
		"env": ["GLOBAL_FLAG"],
		"maxConcurrentRuns": 2
	}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "ptc.json"), []byte(`{
		"exclude": ["**/*.integration.py"],
		"env": ["API_URL"],
		"maxConcurrentRuns": 1
	}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "ptc.json"), []byte(`{
		"env": ["WEB_MODE"],
		"isolate": false
	}`), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, hash, err := Load(repoDir, projDir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if hash == "" {
		t.Fatalf("expected non-empty hash")
	}
	if cfg.MaxConcurrentRuns != 1 || cfg.Isolate {
		t.Fatalf("unexpected cfg: %+v", cfg)
	}
	if len(cfg.Exclude) != 2 || len(cfg.Env) != 3 {
		t.Fatalf("unexpected merged slices: exclude=%v env=%v", cfg.Exclude, cfg.Env)
	}
	if cfg.MaxCacheBytes != 536870912 || cfg.MaxAgeDays != 14 {
		t.Fatalf("unexpected GC bounds: %+v", cfg)
	}

	// Changing GC bounds must not invalidate cache keys.
	if err := os.WriteFile(filepath.Join(repoDir, "ptc.json"), []byte(`{
		"exclude": ["**/*.integration.py"],
		"env": ["API_URL"],
		"maxConcurrentRuns": 1,
		"maxCacheBytes": 1024,
		"maxAgeDays": 7
	}`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg2, hash2, err := Load(repoDir, projDir)
	if err != nil {
		t.Fatalf("Load 2: %v", err)
	}
	if cfg2.MaxCacheBytes != 1024 || cfg2.MaxAgeDays != 7 {
		t.Fatalf("expected GC override in repo ptc.json, got %+v", cfg2)
	}
	if hash2 != hash {
		t.Fatalf("expected GC bounds not to change config hash: %s != %s", hash2, hash)
	}
	if !cfg2.NormalizeHash {
		t.Fatalf("expected NormalizeHash to default to true")
	}
	if cfg.RevalidateRate != DefaultRevalidateRate {
		t.Fatalf("expected default revalidateRate %v, got %v", DefaultRevalidateRate, cfg.RevalidateRate)
	}

	if err := os.WriteFile(filepath.Join(repoDir, "ptc.json"), []byte(`{
		"exclude": ["**/*.integration.py"],
		"env": ["API_URL"],
		"maxConcurrentRuns": 1,
		"revalidateRate": 0
	}`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg3, hash3, err := Load(repoDir, projDir)
	if err != nil {
		t.Fatalf("Load 3: %v", err)
	}
	if cfg3.RevalidateRate != 0 {
		t.Fatalf("expected revalidateRate 0, got %v", cfg3.RevalidateRate)
	}
	if hash3 != hash {
		t.Fatalf("expected revalidateRate not to invalidate config hash")
	}
	if err := os.WriteFile(filepath.Join(repoDir, "ptc.json"), []byte(`{"revalidateRate":1.5}`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg4, _, err := Load(repoDir, projDir)
	if err != nil {
		t.Fatalf("Load 4: %v", err)
	}
	if cfg4.RevalidateRate != 1 {
		t.Fatalf("expected revalidateRate clamped to 1, got %v", cfg4.RevalidateRate)
	}
}
