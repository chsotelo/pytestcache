package cache

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
)

const (
	gitEntryName     = ".git"
	gitdirPrefix     = "gitdir:"
	gitCommonDirFile = "commondir"
	checkoutIDLength = 8
	// EnvRepoID names the repository explicitly across disposable checkouts.
	EnvRepoID       = "PYTESTCACHE_REPO_ID"
	envRepoIDPrefix = "env:"
)

// ResolveRepoIdentity returns what identifies a repository across checkouts/worktrees.
func ResolveRepoIdentity(repoRoot string) string {
	if id := strings.TrimSpace(os.Getenv(EnvRepoID)); id != "" {
		return envRepoIDPrefix + id
	}
	dotGit := filepath.Join(repoRoot, gitEntryName)
	info, err := os.Lstat(dotGit)
	if err != nil {
		return repoRoot
	}
	if info.IsDir() {
		return resolveDir(dotGit, repoRoot)
	}
	data, err := os.ReadFile(dotGit)
	if err != nil {
		return repoRoot
	}
	gitdir, ok := strings.CutPrefix(strings.TrimSpace(string(data)), gitdirPrefix)
	if !ok {
		return repoRoot
	}
	gitdir = absFrom(repoRoot, strings.TrimSpace(gitdir))
	common, err := os.ReadFile(filepath.Join(gitdir, gitCommonDirFile))
	if err != nil {
		return resolveDir(gitdir, repoRoot)
	}
	return resolveDir(absFrom(gitdir, strings.TrimSpace(string(common))), repoRoot)
}

func absFrom(base, path string) string {
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	return filepath.Join(base, path)
}

func resolveDir(dir, fallback string) string {
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return fallback
	}
	return real
}

// ComputeCheckoutID identifies one checkout inside a repository.
func ComputeCheckoutID(absRepoRoot string) string {
	sum := sha256.Sum256([]byte(absRepoRoot))
	return hex.EncodeToString(sum[:])[:checkoutIDLength]
}
