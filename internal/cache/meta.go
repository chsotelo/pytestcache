package cache

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

const latestPrefix = "latest-"

// DiscoveryCandidate is one candidate file stored with a discovery result.
// Hash is the content hash at the time that file was collected. Collected is
// true when that collect produced at least one selected item. A later edit
// re-collects only the candidates whose hash no longer matches.
type DiscoveryCandidate struct {
	Path      string          `json:"path"`
	Hash      string          `json:"hash"`
	Collected bool            `json:"collected"`
	Warnings  []CachedWarning `json:"warnings,omitempty"`
}

// DiscoveryRecord caches pytest's resolved test file list for a configuration and args.
// Candidates carries the content hash of every candidate seen, including ones
// that collected nothing. Files is the collected subset and stays the field
// callers read.
type DiscoveryRecord struct {
	FormatVersion string               `json:"formatVersion"`
	Key           string               `json:"key"`
	ProjectRoot   string               `json:"projectRoot"`
	Files         []string             `json:"files"`
	Candidates    []DiscoveryCandidate `json:"candidates,omitempty"`
	ExitCode      int                  `json:"exitCode,omitempty"`
	UpdatedAt     time.Time            `json:"updatedAt"`
}

// EnvSnapshot records the observed state of one environment variable.
type EnvSnapshot struct {
	Key   string `json:"key"`
	Value string `json:"value,omitempty"`
	Set   bool   `json:"set"`
}

// UncacheableEvidence records one concrete cause that made a passing test file uncacheable.
type UncacheableEvidence struct {
	Reason     string   `json:"reason"`
	NodeID     string   `json:"nodeid,omitempty"`
	Address    string   `json:"address,omitempty"`
	Loopback   *bool    `json:"loopback,omitempty"`
	Local      *bool    `json:"local,omitempty"`
	SelfBound  *bool    `json:"self_bound,omitempty"`
	Executable string   `json:"executable,omitempty"`
	Args       []string `json:"args,omitempty"`
	Detail     string   `json:"detail,omitempty"`
}

// TestFileMeta stores the last run's metadata and duration for slowest-first ordering.
type TestFileMeta struct {
	FormatVersion       string                `json:"formatVersion"`
	TestFile            string                `json:"testFile"`
	BaseKey             string                `json:"baseKey"`
	FullKey             string                `json:"fullKey,omitempty"`
	Passed              bool                  `json:"passed"`
	LastDurationMs      int64                 `json:"lastDurationMs,omitempty"`
	UncacheableReason   string                `json:"uncacheableReason,omitempty"`
	UncacheableEvidence []UncacheableEvidence `json:"uncacheableEvidence,omitempty"`
	UpdatedAt           time.Time             `json:"updatedAt"`
	LastPassFullKey     string                `json:"lastPassFullKey,omitempty"`
	LastPassDeps        []DepHash             `json:"lastPassDeps,omitempty"`
	LastPassEnv         []EnvSnapshot         `json:"lastPassEnv,omitempty"`
}

// LoadDiscovery loads a cached test file discovery list by key, returning nil if missing or corrupt.
func (s *Store) LoadDiscovery(key string) *DiscoveryRecord {
	p := s.discoveryPath(key)
	var rec DiscoveryRecord
	found, err := readJSON(p, &rec)
	if err != nil || (found && (rec.FormatVersion != FormatVersion || rec.Key != key || rec.ProjectRoot == "")) {
		_ = os.Remove(p)
		return nil
	}
	if !found {
		return nil
	}
	return &rec
}

// SaveDiscovery atomically writes a discovery record and updates the per-project latest snapshot.
func (s *Store) SaveDiscovery(rec DiscoveryRecord) error {
	rec.FormatVersion = FormatVersion
	if err := writeJSONAtomic(s.discoveryPath(rec.Key), rec); err != nil {
		return fmt.Errorf("save discovery %s: %w", rec.Key, err)
	}
	if rec.ProjectRoot != "" {
		_ = writeJSONAtomic(s.latestDiscoveryPath(rec.ProjectRoot), rec)
	}
	return nil
}

// TouchDiscovery updates the discovery record's last-used mtime if stale.
func (s *Store) TouchDiscovery(key string) {
	touchIfStale(s.discoveryPath(key), time.Now())
}

// LoadLatestDiscovery loads the most recent discovery list for projectRoot without running pytest.
func (s *Store) LoadLatestDiscovery(projectRoot string) *DiscoveryRecord {
	p := s.latestDiscoveryPath(projectRoot)
	var rec DiscoveryRecord
	found, err := readJSON(p, &rec)
	if err != nil || (found && (rec.FormatVersion != FormatVersion || rec.ProjectRoot != projectRoot)) {
		_ = os.Remove(p)
		return nil
	}
	if !found {
		return nil
	}
	return &rec
}

// LoadTestMeta loads the last run metadata for testFile.
func (s *Store) LoadTestMeta(testFile string) *TestFileMeta {
	p := s.metaPath(testFile)
	var meta TestFileMeta
	found, err := readJSON(p, &meta)
	if err != nil {
		_ = os.Remove(p)
		return nil
	}
	if !found {
		return nil
	}
	if meta.FormatVersion != FormatVersion || meta.TestFile == "" || meta.TestFile != testFile {
		_ = os.Remove(p)
		return nil
	}
	return &meta
}

// SaveTestMeta atomically saves the last run metadata for a test file.
func (s *Store) SaveTestMeta(meta TestFileMeta) error {
	meta.FormatVersion = FormatVersion
	p := s.metaPath(meta.TestFile)
	if err := writeJSONAtomicCache(p, meta); err != nil {
		return fmt.Errorf("save test meta %s: %w", meta.TestFile, err)
	}
	return nil
}

func (s *Store) discoveryPath(key string) string {
	return filepath.Join(s.RepoDir, string(subdirDiscovery), key+string(extJSON))
}

func (s *Store) latestDiscoveryPath(projectRoot string) string {
	return filepath.Join(s.RepoDir, string(subdirDiscovery), latestPrefix+shortHashHex(projectRoot)+string(extJSON))
}

func (s *Store) metaPath(testFile string) string {
	return filepath.Join(s.RepoDir, string(subdirMeta), shortHashHex(testFile)+string(extJSON))
}

// SessionWarningsRecord caches session-level warnings (e.g. PytestConfigWarning)
// observed for a specific environment/config/args key.
type SessionWarningsRecord struct {
	FormatVersion string          `json:"formatVersion"`
	Key           string          `json:"key"`
	Warnings      []CachedWarning `json:"warnings,omitempty"`
	UpdatedAt     time.Time       `json:"updatedAt"`
}

// LoadSessionWarnings loads a cached session warnings record by key, returning nil if absent or corrupt.
func (s *Store) LoadSessionWarnings(key string) *SessionWarningsRecord {
	if s == nil || key == "" {
		return nil
	}
	p := s.sessionWarningsPath(key)
	var rec SessionWarningsRecord
	found, err := readJSON(p, &rec)
	if err != nil || (found && (rec.FormatVersion != FormatVersion || rec.Key != key)) {
		_ = os.Remove(p)
		return nil
	}
	if !found {
		return nil
	}
	return &rec
}

// SaveSessionWarnings atomically writes a session warnings record.
func (s *Store) SaveSessionWarnings(rec SessionWarningsRecord) error {
	if s == nil || rec.Key == "" {
		return nil
	}
	rec.FormatVersion = FormatVersion
	rec.UpdatedAt = time.Now().UTC()
	if err := writeJSONAtomicCache(s.sessionWarningsPath(rec.Key), rec); err != nil {
		return fmt.Errorf("save session warnings %s: %w", rec.Key, err)
	}
	return nil
}

func (s *Store) sessionWarningsPath(key string) string {
	return filepath.Join(s.RepoDir, string(subdirDiscovery), "sw-"+key+string(extJSON))
}

func shortHashHex(val string) string {
	sum := sha256.Sum256([]byte(val))
	return hex.EncodeToString(sum[:12])
}
