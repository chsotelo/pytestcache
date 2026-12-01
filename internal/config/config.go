package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
)

type configFileName string

const (
	// DefaultMaxConcurrentRuns limits concurrent pytest runs per repo.
	DefaultMaxConcurrentRuns = 1
	// DefaultMaxCacheBytes caps repo cache size at 1 GiB by default.
	DefaultMaxCacheBytes int64 = 1 << 30
	// DefaultMaxAgeDays expires unused cache entries after 30 days by default.
	DefaultMaxAgeDays = 30
	// DefaultNormalizeHash enables comment- and blank-line-insensitive .py hashing by default.
	DefaultNormalizeHash = true
	// DefaultIsolate enables zygote per-file fork isolation on POSIX by default.
	DefaultIsolate = true
	// DefaultRevalidateRate is the probability that a cache hit is re-run.
	DefaultRevalidateRate = 0.02

	defaultConfigFile configFileName = "ptc.json"
	userConfigFile    configFileName = "config.json"

	// EnvDisable turns ptc into a direct pytest passthrough when set (except "" and "0").
	EnvDisable = "PTC_DISABLE"
)

// Config holds user and repository configuration for pytestcache.
type Config struct {
	Exclude           []string `json:"exclude"`
	Env               []string `json:"env"`
	Isolate           bool     `json:"isolate"`
	NormalizeHash     bool     `json:"normalizeHash"`
	MaxConcurrentRuns int      `json:"maxConcurrentRuns"`
	MaxCacheBytes     int64    `json:"maxCacheBytes"`
	MaxAgeDays        int      `json:"maxAgeDays"`
	RevalidateRate    float64  `json:"revalidateRate"`
}

type rawConfig struct {
	Exclude           []string `json:"exclude"`
	Env               []string `json:"env"`
	Isolate           *bool    `json:"isolate"`
	NormalizeHash     *bool    `json:"normalizeHash"`
	MaxConcurrentRuns int      `json:"maxConcurrentRuns"`
	MaxCacheBytes     int64    `json:"maxCacheBytes"`
	MaxAgeDays        int      `json:"maxAgeDays"`
	RevalidateRate    *float64 `json:"revalidateRate"`
}

// IsDisabled reports whether PTC_DISABLE asks ptc to step aside (any value except empty and "0").
func IsDisabled() bool {
	v := os.Getenv(EnvDisable)
	return v != "" && v != "0"
}

// Load reads and merges config files from user config dir, repo root, and project root.
// It also returns a deterministic hash of the effective configuration.
func Load(repoRoot, projectRoot string) (Config, string, error) {
	var paths []string
	if userDir, err := UserConfigDir(); err == nil && userDir != "" {
		paths = append(paths, filepath.Join(userDir, string(userConfigFile)))
		paths = append(paths, filepath.Join(userDir, string(defaultConfigFile)))
	}
	return loadRepoAndMerge(paths, repoRoot, projectRoot)
}

// LoadWithoutUserConfig reads and merges config files from repo root and project root only.
func LoadWithoutUserConfig(repoRoot, projectRoot string) (Config, string, error) {
	return loadRepoAndMerge(nil, repoRoot, projectRoot)
}

func loadRepoAndMerge(paths []string, repoRoot, projectRoot string) (Config, string, error) {
	cfg := Config{
		Isolate:           DefaultIsolate,
		NormalizeHash:     DefaultNormalizeHash,
		MaxConcurrentRuns: DefaultMaxConcurrentRuns,
		MaxCacheBytes:     DefaultMaxCacheBytes,
		MaxAgeDays:        DefaultMaxAgeDays,
		RevalidateRate:    DefaultRevalidateRate,
	}

	if repoRoot != "" {
		paths = append(paths, filepath.Join(repoRoot, string(defaultConfigFile)))
	}
	if projectRoot != "" && projectRoot != repoRoot {
		paths = append(paths, filepath.Join(projectRoot, string(defaultConfigFile)))
	}

	for _, p := range paths {
		loaded, err := readConfigFile(p)
		if err != nil {
			return Config{}, "", err
		}
		if loaded != nil {
			cfg = mergeConfigs(cfg, *loaded)
		}
	}

	cfg.Exclude = dedupSorted(cfg.Exclude)
	cfg.Env = dedupSorted(cfg.Env)
	return cfg, hashConfig(cfg), nil
}

// UserConfigDir returns ~/.config/pytestcache unless PYTESTCACHE_CONFIG_DIR is set.
func UserConfigDir() (string, error) {
	if v := os.Getenv("PYTESTCACHE_CONFIG_DIR"); v != "" {
		return v, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(home, ".config", "pytestcache"), nil
}

// CacheBaseDir returns ~/.cache/pytestcache unless PYTESTCACHE_DIR is set.
func CacheBaseDir() (string, error) {
	if v := os.Getenv("PYTESTCACHE_DIR"); v != "" {
		return v, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(home, ".cache", "pytestcache"), nil
}

func readConfigFile(path string) (*rawConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	var c rawConfig
	if err := json.Unmarshal(data, &c); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}
	return &c, nil
}

func mergeConfigs(base Config, over rawConfig) Config {
	out := base
	out.Exclude = append(append([]string(nil), base.Exclude...), over.Exclude...)
	out.Env = append(append([]string(nil), base.Env...), over.Env...)
	if over.Isolate != nil {
		out.Isolate = *over.Isolate
	}
	if over.NormalizeHash != nil {
		out.NormalizeHash = *over.NormalizeHash
	}
	if over.MaxConcurrentRuns > 0 {
		out.MaxConcurrentRuns = over.MaxConcurrentRuns
	}
	if over.MaxCacheBytes > 0 {
		out.MaxCacheBytes = over.MaxCacheBytes
	}
	if over.MaxAgeDays > 0 {
		out.MaxAgeDays = over.MaxAgeDays
	}
	if over.RevalidateRate != nil {
		out.RevalidateRate = clampRate(*over.RevalidateRate)
	}
	return out
}

func clampRate(rate float64) float64 {
	if rate < 0 {
		return 0
	}
	if rate > 1 {
		return 1
	}
	return rate
}

func dedupSorted(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, item := range items {
		if item == "" {
			continue
		}
		if _, ok := seen[item]; ok {
			continue
		}
		seen[item] = struct{}{}
		out = append(out, item)
	}
	sort.Strings(out)
	return out
}

func hashConfig(cfg Config) string {
	// GC bounds and revalidateRate do not change a result, so they stay out of the baseKey.
	keyCfg := struct {
		Exclude       []string `json:"exclude"`
		Env           []string `json:"env"`
		Isolate       bool     `json:"isolate"`
		NormalizeHash bool     `json:"normalizeHash"`
	}{
		Exclude:       cfg.Exclude,
		Env:           cfg.Env,
		Isolate:       cfg.Isolate,
		NormalizeHash: cfg.NormalizeHash,
	}
	b, _ := json.Marshal(keyCfg)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
