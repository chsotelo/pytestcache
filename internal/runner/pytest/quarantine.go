package pytest

import (
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/chsotelo/pytestcache/internal/cache"
	"github.com/chsotelo/pytestcache/internal/config"
	"github.com/chsotelo/pytestcache/internal/fingerprint"
	"github.com/chsotelo/pytestcache/internal/runlog"
)

// EnvRevalidateSeed forces the per-run sampler. Tests set it so a run revalidates
// the same files every time. Unset uses crypto/rand, once per run.
const EnvRevalidateSeed = "PTC_REVALIDATE_SEED"

type quarantineMsg string

const (
	quarantineReasonText quarantineMsg = "was cached as passing but failed on re-run with identical inputs; quarantined (likely flaky or depends on an untracked input)"
)

type quarantineIndex struct {
	mu     sync.RWMutex
	byFile map[string]cache.QuarantineEntry
}

func loadQuarantineIndex(store *cache.Store) *quarantineIndex {
	entries, err := store.LoadQuarantine()
	if err != nil || len(entries) == 0 {
		return &quarantineIndex{byFile: make(map[string]cache.QuarantineEntry)}
	}
	m := make(map[string]cache.QuarantineEntry, len(entries))
	for _, e := range entries {
		m[e.TestFile] = e
	}
	return &quarantineIndex{byFile: m}
}

func (idx *quarantineIndex) lookupEntry(relRepo string) (cache.QuarantineEntry, bool) {
	if idx == nil {
		return cache.QuarantineEntry{}, false
	}
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	e, ok := idx.byFile[relRepo]
	return e, ok
}

func (idx *quarantineIndex) recordEntry(entry cache.QuarantineEntry) {
	if idx == nil {
		return
	}
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if idx.byFile == nil {
		idx.byFile = make(map[string]cache.QuarantineEntry)
	}
	idx.byFile[entry.TestFile] = entry
}

func shouldRevalidate(rate float64, randFn func() float64) bool {
	if rate <= 0 {
		return false
	}
	if rate >= 1 {
		return true
	}
	if randFn != nil {
		return randFn() < rate
	}
	v, err := cryptoRandFloat64()
	if err != nil {
		return false
	}
	return v < rate
}

func cryptoRandFloat64() (float64, error) {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return 0, err
	}
	// Use top 53 bits to produce a uniform float64 in [0.0, 1.0).
	n := binary.BigEndian.Uint64(buf[:]) >> 11
	return float64(n) / float64(uint64(1)<<53), nil
}

// newRevalidateSampler returns one rng for the run. PTC_REVALIDATE_SEED pins it so a
// test can force the same files to be revalidated; otherwise the seed comes from
// crypto/rand, once per run, so two runs do not share a sequence.
func newRevalidateSampler() func() float64 {
	var seed int64
	if raw := strings.TrimSpace(os.Getenv(EnvRevalidateSeed)); raw != "" {
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
			seed = n
		} else {
			seed = int64(binary.BigEndian.Uint64(hashSeed(raw)))
		}
	} else if n, err := rand.Int(rand.Reader, big.NewInt(1<<62)); err == nil {
		seed = n.Int64()
	} else {
		seed = time.Now().UnixNano()
	}
	rng := newSplitMix64(uint64(seed))
	return rng.float64
}

// splitMix64 is a tiny deterministic generator. math/rand's global source is shared
// with the rest of the process, so a seeded sampler cannot use it.
type splitMix64 struct{ state uint64 }

func newSplitMix64(seed uint64) *splitMix64 {
	if seed == 0 {
		seed = 0x9e3779b97f4a7c15
	}
	return &splitMix64{state: seed}
}

func (s *splitMix64) next() uint64 {
	s.state += 0x9e3779b97f4a7c15
	z := s.state
	z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
	z = (z ^ (z >> 27)) * 0x94d049bb133111eb
	return z ^ (z >> 31)
}

func (s *splitMix64) float64() float64 {
	return float64(s.next()>>11) / float64(uint64(1)<<53)
}

func hashSeed(s string) []byte {
	sum := make([]byte, 8)
	for i := 0; i < len(s); i++ {
		sum[i%8] ^= s[i]
		sum[i%8] = sum[i%8]<<1 | sum[i%8]>>7
	}
	return sum
}

type quarantineRequest struct {
	env         *runEnv
	st          *targetState
	failedTests []string
	stderr      io.Writer
}

func quarantineStaleTest(req quarantineRequest) error {
	if req.st.fullKey != "" {
		_ = req.env.store.DeleteEntry(req.st.fullKey)
	}
	failed := append([]string(nil), req.failedTests...)
	if len(failed) == 0 && req.st.relPath != "" {
		failed = []string{req.st.relPath}
	}
	relRepo := relSlashPath(req.env.proj.RepoRoot, req.st.absPath)
	entry := cache.QuarantineEntry{
		TestFile:    relRepo,
		Date:        time.Now().UTC().Format(time.RFC3339),
		FailedTests: failed,
		Reason:      string(quarantineReasonText),
	}
	if err := req.env.store.AddQuarantine(entry); err != nil {
		return err
	}
	// The flag joins the single end-of-run index write. A run that
	// quarantines many files still rewrites the index once.
	req.env.noteQuarantineIndex(relRepo, true)
	req.env.quarantine.recordEntry(entry)
	req.env.trace.AddAnomaly(runlog.AnomalyStaleEntry, relRepo+" was cached as passing and failed with identical inputs")
	if req.stderr != nil {
		fmt.Fprintf(req.stderr, "ptc: %s %s\n", req.st.relPath, quarantineReasonText)
	}
	return nil
}

func formatQuarantineExplainReason(entry cache.QuarantineEntry) string {
	base := "quarantined: " + string(quarantineReasonText)
	if len(entry.FailedTests) > 0 {
		return fmt.Sprintf("%s (failing tests: %s)", base, strings.Join(entry.FailedTests, ", "))
	}
	return base
}

// ListQuarantine returns all quarantined test files for the repository containing workDir.
func (r *Runner) ListQuarantine(workDir string) ([]cache.QuarantineEntry, error) {
	resolved := resolveRealPath(workDir)
	repoRoot := fingerprint.FindRepoRoot(resolved)
	baseDir, err := config.CacheBaseDir()
	if err != nil {
		return nil, err
	}
	store := cache.NewStore(baseDir, repoRoot)
	entries, err := store.LoadQuarantine()
	if err != nil {
		return nil, err
	}
	for i := range entries {
		entries[i].TestFile = displayQuarantinePath(repoRoot, resolved, entries[i].TestFile)
	}
	return entries, nil
}

// ClearQuarantine removes target from quarantine for the repository containing workDir.
func (r *Runner) ClearQuarantine(workDir, target string) (string, bool, error) {
	resolved := resolveRealPath(workDir)
	repoRoot := fingerprint.FindRepoRoot(resolved)
	baseDir, err := config.CacheBaseDir()
	if err != nil {
		return "", false, err
	}
	store := cache.NewStore(baseDir, repoRoot)

	for _, cand := range quarantineTargetCandidates(repoRoot, resolved, target) {
		removed, err := store.RemoveQuarantine(cand)
		if err != nil {
			return "", false, err
		}
		if removed {
			syncQuarantineIndex(store, cand, false)
			return displayQuarantinePath(repoRoot, resolved, cand), true, nil
		}
	}
	return filepath.ToSlash(filepath.Clean(target)), false, nil
}

// ClearAllQuarantine removes every quarantined file for the repository containing workDir.
func (r *Runner) ClearAllQuarantine(workDir string) (bool, error) {
	resolved := resolveRealPath(workDir)
	repoRoot := fingerprint.FindRepoRoot(resolved)
	baseDir, err := config.CacheBaseDir()
	if err != nil {
		return false, err
	}
	store := cache.NewStore(baseDir, repoRoot)
	cleared, err := store.ClearQuarantine()
	if err != nil || !cleared {
		return cleared, err
	}
	if idxErr := store.UpdateLookupIndex(func(idx *cache.LookupIndex) error {
		for bk, base := range idx.Bases {
			base.Meta.Quarantined = false
			idx.Bases[bk] = base
		}
		return nil
	}); idxErr != nil {
		store.InvalidateLookupIndex()
	}
	return true, nil
}

// syncQuarantineIndex updates the compact index after a quarantine command.
// The JSON quarantine file is already written. A failed merge drops the index.
func syncQuarantineIndex(store *cache.Store, testFile string, quarantined bool) {
	if store == nil {
		return
	}
	if err := store.UpdateLookupIndex(func(idx *cache.LookupIndex) error {
		idx.SetQuarantined(testFile, quarantined)
		return nil
	}); err != nil {
		store.InvalidateLookupIndex()
	}
}

func displayQuarantinePath(repoRoot, workDir, relRepo string) string {
	abs := filepath.Join(repoRoot, filepath.FromSlash(relRepo))
	rel := relSlashPath(workDir, abs)
	if !strings.HasPrefix(rel, "..") && rel != "." {
		return rel
	}
	return relRepo
}

func quarantineTargetCandidates(repoRoot, workDir, target string) []string {
	absTarget := target
	if !filepath.IsAbs(absTarget) {
		absTarget = filepath.Join(workDir, target)
	}
	cands := []string{
		relSlashPath(repoRoot, resolveRealPath(absTarget)),
		relSlashPath(repoRoot, filepath.Clean(absTarget)),
		filepath.ToSlash(filepath.Clean(target)),
	}
	seen := make(map[string]struct{}, len(cands))
	out := make([]string, 0, len(cands))
	for _, c := range cands {
		if c == "" {
			continue
		}
		if _, ok := seen[c]; !ok {
			seen[c] = struct{}{}
			out = append(out, c)
		}
	}
	return out
}
