package fingerprint

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/chsotelo/pytestcache/internal/cache"
	"github.com/chsotelo/pytestcache/internal/pyimports"
)

const (
	// NormalizeVersion versions the Python source normalization algorithm.
	NormalizeVersion = "py-v1"
	normCachePrefix  = "norm-" + NormalizeVersion
	normHashPrefix   = normCachePrefix + ":"
	rawHashPrefix    = "sha256:"
	hashMissing      = "missing"
)

// HasherOptions configures optional normalization and logging behavior on Hasher.
type HasherOptions struct {
	NormalizeHash bool
	VerboseLog    func(string, ...any)
}

// Hasher computes content hashes for files using git blob hashes when clean and
// a size/mtime-cached SHA-256 fallback for dirty or untracked files.
type Hasher struct {
	repoRoot   string
	git        *GitState
	files      *cache.FileHashCache
	srcCache   *SegmentCache
	normalize  bool
	verboseLog func(string, ...any)
}

// NewHasher constructs a Hasher for repoRoot.
func NewHasher(repoRoot string, git *GitState, fileCache *cache.FileHashCache) *Hasher {
	return &Hasher{
		repoRoot:  repoRoot,
		git:       git,
		files:     fileCache,
		normalize: true,
	}
}

// WithGitState returns a copy of h using git for clean blob lookups.
func (h *Hasher) WithGitState(git *GitState) *Hasher {
	return &Hasher{
		repoRoot:   h.repoRoot,
		git:        git,
		files:      h.files,
		srcCache:   h.srcCache,
		normalize:  h.normalize,
		verboseLog: h.verboseLog,
	}
}

// RepoRoot is the repository the hasher resolves relative paths against.
func (h *Hasher) RepoRoot() string {
	if h == nil {
		return ""
	}
	return h.repoRoot
}

// SetSourceCache shares file bytes with the per-function segmenter so a
// module hashed for many test files is read once.
func (h *Hasher) SetSourceCache(c *SegmentCache) {
	h.srcCache = c
}

// Configure updates normalization and verbose logging options on Hasher.
func (h *Hasher) Configure(opts HasherOptions) {
	h.normalize = opts.NormalizeHash
	h.verboseLog = opts.VerboseLog
}

// NormalizeEnabled reports whether .py/.pyi normalization is enabled on h.
func (h *Hasher) NormalizeEnabled() bool {
	return h != nil && h.normalize
}

// HashFile returns a tagged raw content hash ("sha256:<hex>", "dir:<hex>", or "missing").
func (h *Hasher) HashFile(absPath string) (string, error) {
	if tag, done, err := resolveNonRegularHash(absPath); done || err != nil {
		return tag, err
	}
	return h.hashRawFile(absPath)
}

// SourceFacts is the normalized hash, the segmentation and the parsed import
// list of one .py file, computed from a single read.
type SourceFacts struct {
	NormHash      string
	SkeletonHash  string
	Bodies        []FuncBody
	DuplicateQual bool
	Imports       []pyimports.ImportSpec
	Raw           string
	// Size, MtimeNano, CtimeNano, Inode and Device are the stat the facts
	// were computed from. A later lookup keyed by path reuses the facts
	// only when all five still match and both stamps are older than the
	// 2s cutoff. Size and mtime alone miss an edit that sets the mtime back.
	Size      int64
	MtimeNano int64
	CtimeNano int64
	Inode     uint64
	Device    uint64
	// BlobID is set when the facts came from a clean git blob. The blob id
	// is the content, so a checkout with fresh mtimes still matches.
	BlobID string
}

// HashDependency returns a comment/blank-line-normalized hash for .py/.pyi files when
// normalization is enabled, falling back to raw hash on unsupported extensions or lex doubts.
func (h *Hasher) HashDependency(absPath string) (string, error) {
	if tag, done, err := resolveNonRegularHash(absPath); done || err != nil {
		return tag, err
	}
	if !h.normalize || !IsNormalizableExt(absPath) {
		return h.hashRawFile(absPath)
	}
	return h.hashNormalizedFile(absPath)
}

// NonRegularHash reports the hash of a missing path, a directory, or a
// symlink to one. done is false for a regular file, which the caller hashes.
func NonRegularHash(absPath string) (string, bool, error) {
	return resolveNonRegularHash(absPath)
}

// HashNormalizedBytes hashes already-loaded Python source the same way
// HashDependency hashes a .py file when normalization is enabled.
func HashNormalizedBytes(absPath string, data []byte) string {
	return (&Hasher{normalize: true}).computeNormalizedDigest(absPath, data)
}

func resolveNonRegularHash(absPath string) (string, bool, error) {
	info, err := os.Lstat(absPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return hashMissing, true, nil
		}
		return "", false, fmt.Errorf("lstat %s: %w", absPath, err)
	}
	if info.IsDir() {
		tag, err := hashDirectory(absPath)
		return tag, true, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		targetInfo, statErr := os.Stat(absPath)
		if statErr != nil {
			if errors.Is(statErr, os.ErrNotExist) {
				return hashMissing, true, nil
			}
			return "", false, fmt.Errorf("stat %s: %w", absPath, statErr)
		}
		if targetInfo.IsDir() {
			tag, err := hashDirectory(absPath)
			return tag, true, err
		}
	}
	return "", false, nil
}

func (h *Hasher) hashRawFile(absPath string) (string, error) {
	if h.files == nil {
		data, err := os.ReadFile(absPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return hashMissing, nil
			}
			return "", fmt.Errorf("read %s: %w", absPath, err)
		}
		sum := sha256.Sum256(data)
		return rawHashPrefix + hex.EncodeToString(sum[:]), nil
	}
	blob, clean := h.cleanGitBlob(absPath)
	if clean {
		if digest, ok := h.files.LookupBlobDigest(blob); ok {
			return rawHashPrefix + digest, nil
		}
	}
	digest, err := h.files.HashFile(absPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return hashMissing, nil
		}
		return "", err
	}
	if clean {
		h.rememberBlobDigest(absPath, blob, digest)
	}
	return rawHashPrefix + digest, nil
}

func (h *Hasher) rememberBlobDigest(absPath, blob, digest string) {
	info, err := os.Stat(absPath)
	if err != nil || !h.git.SnapshotCovers(info.ModTime()) {
		return
	}
	h.files.StoreBlobDigest(blob, digest)
}

// LoadSourceFacts returns the three lookup results of a .py file. A warm
// file-hash cache that matches size and mtime (and is older than the stat
// cutoff) returns them without reading. A clean git blob is keyed by its
// blob SHA as well, so a checkout with fresh mtimes still hits. A miss reads
// the file once and computes the hash, the segments and the imports from
// that one buffer.
func (h *Hasher) LoadSourceFacts(absPath string) (SourceFacts, error) {
	var zero SourceFacts
	if tag, done, err := resolveNonRegularHash(absPath); done || err != nil {
		if err != nil {
			return zero, err
		}
		return SourceFacts{NormHash: tag, Raw: tag}, nil
	}
	info, err := os.Stat(absPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return SourceFacts{NormHash: hashMissing, Raw: hashMissing}, nil
		}
		return zero, err
	}
	blob, clean := h.cleanGitBlob(absPath)
	if clean && h.files != nil && h.git.SnapshotCovers(info.ModTime()) {
		if facts, ok := h.factsFromBlob(blob); ok {
			facts.Size = info.Size()
			facts.MtimeNano = info.ModTime().UnixNano()
			facts.BlobID = blob
			return facts, nil
		}
	}
	if h.files != nil {
		if stored, ok := h.files.LookupPyFacts(absPath, info); ok {
			facts := factsFromCache(stored)
			facts.Size = info.Size()
			facts.MtimeNano = info.ModTime().UnixNano()
			if id, ok := cache.FileIDOf(info); ok {
				facts.CtimeNano = id.CtimeNano
				facts.Inode = id.Inode
				facts.Device = id.Device
			}
			if clean {
				h.storeBlobFacts(absPath, blob, info.ModTime(), facts)
			}
			return facts, nil
		}
	}
	data, err := h.readSource(absPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return SourceFacts{NormHash: hashMissing, Raw: hashMissing}, nil
		}
		return zero, err
	}
	facts := ComputeSourceFacts(absPath, data)
	facts.Size = info.Size()
	facts.MtimeNano = info.ModTime().UnixNano()
	if id, ok := cache.FileIDOf(info); ok {
		facts.CtimeNano = id.CtimeNano
		facts.Inode = id.Inode
		facts.Device = id.Device
	}
	if h.files != nil {
		// StorePyFacts applies the same cutoff as the raw digest: a file
		// touched inside the window is not stored, so the next lookup reads.
		h.files.StorePyFacts(absPath, info, factsToCache(facts))
		if clean {
			facts.BlobID = blob
			h.storeBlobFacts(absPath, blob, info.ModTime(), facts)
		}
	}
	if h.srcCache != nil {
		h.srcCache.Remember(absPath, data)
	}
	return facts, nil
}

func (h *Hasher) factsFromBlob(blob string) (SourceFacts, bool) {
	stored, ok := h.files.LookupBlobPyFacts(blob)
	if !ok {
		return SourceFacts{}, false
	}
	return factsFromCache(stored), true
}

func (h *Hasher) storeBlobFacts(absPath, blob string, mtime time.Time, facts SourceFacts) {
	if h.git == nil || !h.git.SnapshotCovers(mtime) {
		return
	}
	h.files.StoreBlobPyFacts(blob, factsToCache(facts))
	_ = absPath
}

func factsToCache(f SourceFacts) cache.PyFileFacts {
	bodies := make([]string, len(f.Bodies))
	for i, b := range f.Bodies {
		bodies[i] = b.Qual + "\x00" + b.Hash
	}
	imports := make([]string, len(f.Imports))
	for i, spec := range f.Imports {
		imports[i] = encodeImport(spec)
	}
	return cache.PyFileFacts{
		NormHash:      f.NormHash,
		SkeletonHash:  f.SkeletonHash,
		BodyHash:      bodies,
		DuplicateQual: f.DuplicateQual,
		Imports:       imports,
	}
}

func factsFromCache(stored cache.PyFileFacts) SourceFacts {
	bodies := make([]FuncBody, 0, len(stored.BodyHash))
	for _, row := range stored.BodyHash {
		qual, hash, ok := strings.Cut(row, "\x00")
		if !ok {
			continue
		}
		bodies = append(bodies, FuncBody{Qual: qual, Hash: hash})
	}
	imports := make([]pyimports.ImportSpec, 0, len(stored.Imports))
	for _, row := range stored.Imports {
		imports = append(imports, decodeImport(row))
	}
	return SourceFacts{
		NormHash:      stored.NormHash,
		SkeletonHash:  stored.SkeletonHash,
		Bodies:        bodies,
		DuplicateQual: stored.DuplicateQual,
		Imports:       imports,
		Raw:           stored.NormHash,
	}
}

func encodeImport(spec pyimports.ImportSpec) string {
	return strconv.Itoa(spec.Level) + "\x00" + spec.Module + "\x00" + strings.Join(spec.Names, ",")
}

func decodeImport(row string) pyimports.ImportSpec {
	levelStr, rest, _ := strings.Cut(row, "\x00")
	mod, names, _ := strings.Cut(rest, "\x00")
	level, _ := strconv.Atoi(levelStr)
	var parsed []string
	if names != "" {
		parsed = strings.Split(names, ",")
	}
	return pyimports.ImportSpec{Level: level, Module: mod, Names: parsed}
}

// ComputeSourceFacts hashes, segments and parses imports from one buffer.
// A segment error sets DuplicateQual or leaves SkeletonHash empty so the
// caller falls back to the whole-file hash. The lexer runs twice at most:
// once for the normalized hash and the segments (they share tokenizePython
// when the source is normalizable), and the import scanner keeps its own
// lexer because it accepts a different token stream.
func ComputeSourceFacts(absPath string, data []byte) SourceFacts {
	norm := HashNormalizedBytes(absPath, data)
	sum := sha256.Sum256(data)
	raw := rawHashPrefix + hex.EncodeToString(sum[:])
	facts := SourceFacts{NormHash: norm, Raw: raw, Imports: pyimports.ParseImports(data)}
	if !IsNormalizableExt(absPath) {
		return facts
	}
	seg, err := SegmentPython(data)
	if err != nil {
		if strings.Contains(err.Error(), "duplicate qualname") {
			facts.DuplicateQual = true
		}
		return facts
	}
	facts.SkeletonHash = seg.SkeletonHash
	facts.Bodies = seg.Bodies
	return facts
}

func (h *Hasher) hashNormalizedFile(absPath string) (string, error) {
	if h.files != nil {
		digest, err := h.files.HashFileTransformed(absPath, normCachePrefix, func(data []byte) (string, error) {
			return h.computeNormalizedDigest(absPath, data), nil
		})
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return hashMissing, nil
			}
			return "", err
		}
		return digest, nil
	}
	data, err := h.readSource(absPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return hashMissing, nil
		}
		return "", fmt.Errorf("read %s: %w", absPath, err)
	}
	return h.computeNormalizedDigest(absPath, data), nil
}

func (h *Hasher) readSource(absPath string) ([]byte, error) {
	if h.srcCache != nil {
		return h.srcCache.ReadFile(absPath)
	}
	return os.ReadFile(absPath)
}

func (h *Hasher) computeNormalizedDigest(absPath string, data []byte) string {
	res := NormalizeSource(absPath, data)
	if res.OK {
		sum := sha256.Sum256(res.Data)
		return normHashPrefix + hex.EncodeToString(sum[:])
	}
	if h.verboseLog != nil {
		h.verboseLog("normalize fallback to raw hash for %s: %s", h.displayRelPath(absPath), res.Reason)
	}
	sum := sha256.Sum256(data)
	return rawHashPrefix + hex.EncodeToString(sum[:])
}

func (h *Hasher) displayRelPath(absPath string) string {
	if h.repoRoot == "" {
		return absPath
	}
	if rel, err := filepath.Rel(h.repoRoot, absPath); err == nil {
		return filepath.ToSlash(rel)
	}
	return absPath
}

func (h *Hasher) cleanGitBlob(absPath string) (string, bool) {
	if h.git == nil {
		return "", false
	}
	rel, err := filepath.Rel(h.repoRoot, absPath)
	if err != nil {
		return "", false
	}
	relSlash := filepath.ToSlash(rel)
	if strings.HasPrefix(relSlash, "..") {
		return "", false
	}
	return h.git.CleanBlobHash(relSlash)
}

func hashDirectory(absPath string) (string, error) {
	entries, err := os.ReadDir(absPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return hashMissing, nil
		}
		return "", fmt.Errorf("read dir %s: %w", absPath, err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		switch e.Name() {
		case "__pycache__", ".pytest_cache", ".git", ".venv", "venv", ".mypy_cache", ".ruff_cache":
			continue
		}
		names = append(names, e.Name())
	}
	sort.Strings(names)
	h := sha256.New()
	for _, name := range names {
		writeField(h, "entry", name)
	}
	return "dir:" + hex.EncodeToString(h.Sum(nil)), nil
}

// EnvPair captures an environment variable state.
type EnvPair struct {
	Key   string
	Value string
	Set   bool
}

// BaseKeyInputs holds all level-1 inputs for a test file's base key.
type BaseKeyInputs struct {
	FormatVersion     string
	NormalizeVersion  string
	PythonResolved    string
	PythonSize        int64
	PythonMtimeNano   int64
	PythonVersion     string
	PytestVersion     string
	InstalledPackages []string
	ConfigHash        string
	ProjectFiles      []cache.DepHash
	ConftestFiles     []cache.DepHash
	Args              []string
	TestFile          string
	TestFileHash      string
	Env               []EnvPair
	InvokerForm       string
}

// ComputeBaseKey produces the level-1 SHA-256 key identifying the test file, Python/pytest
// environment, configs, conftests, flags, and allowlisted env vars.
func ComputeBaseKey(in BaseKeyInputs) string {
	h := sha256.New()
	writeField(h, "fmt", in.FormatVersion)
	if in.NormalizeVersion != "" {
		writeField(h, "normVer", in.NormalizeVersion)
	}
	writeField(h, "pyPath", in.PythonResolved)
	writeField(h, "pyStat", fmt.Sprintf("%d:%d", in.PythonSize, in.PythonMtimeNano))
	writeField(h, "pyVer", in.PythonVersion)
	writeField(h, "pytestVer", in.PytestVersion)
	for _, pkg := range in.InstalledPackages {
		writeField(h, "pkg", pkg)
	}
	writeField(h, "ptcConfig", in.ConfigHash)

	proj := append([]cache.DepHash(nil), in.ProjectFiles...)
	sort.Slice(proj, func(i, j int) bool { return proj[i].Path < proj[j].Path })
	for _, pf := range proj {
		writeField(h, "projFile", pf.Path+"\x00"+pf.Hash)
	}

	confs := append([]cache.DepHash(nil), in.ConftestFiles...)
	sort.Slice(confs, func(i, j int) bool { return confs[i].Path < confs[j].Path })
	for _, cf := range confs {
		writeField(h, "conftest", cf.Path+"\x00"+cf.Hash)
	}

	for _, arg := range in.Args {
		writeField(h, "arg", arg)
	}
	writeField(h, "testFile", in.TestFile)
	writeField(h, "testFileHash", in.TestFileHash)

	envs := append([]EnvPair(nil), in.Env...)
	sort.Slice(envs, func(i, j int) bool { return envs[i].Key < envs[j].Key })
	for _, ep := range envs {
		if ep.Set {
			writeField(h, "env1", ep.Key+"="+ep.Value)
		} else {
			writeField(h, "env0", ep.Key)
		}
	}
	if in.InvokerForm != "" {
		writeField(h, "invokerForm", in.InvokerForm)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// FullKeyInputs holds all level-2 inputs for computing a test file's full cache key.
type FullKeyInputs struct {
	BaseKey    string
	Deps       []cache.DepHash
	Envs       []EnvPair
	StaticOnly bool
}

// ComputeFullKey combines baseKey, dependency hashes, and runtime env vars.
func ComputeFullKey(in FullKeyInputs) string {
	h := sha256.New()
	writeField(h, "base", in.BaseKey)
	if in.StaticOnly {
		writeField(h, "staticOnly", "1")
	}
	sortedDeps := in.Deps
	if !isSortedDepHashes(sortedDeps) {
		sortedDeps = append([]cache.DepHash(nil), in.Deps...)
		sort.Slice(sortedDeps, func(i, j int) bool { return sortedDeps[i].Path < sortedDeps[j].Path })
	}
	for _, d := range sortedDeps {
		writeFieldPair(h, "dep", d.Path, "\x00", d.Hash)
	}
	sortedEnvs := in.Envs
	if !isSortedEnvPairs(sortedEnvs) {
		sortedEnvs = append([]EnvPair(nil), in.Envs...)
		sort.Slice(sortedEnvs, func(i, j int) bool { return sortedEnvs[i].Key < sortedEnvs[j].Key })
	}
	for _, ep := range sortedEnvs {
		if ep.Set {
			writeFieldPair(h, "env1", ep.Key, "=", ep.Value)
		} else {
			writeField(h, "env0", ep.Key)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

func isSortedDepHashes(deps []cache.DepHash) bool {
	for i := 1; i < len(deps); i++ {
		if deps[i].Path < deps[i-1].Path {
			return false
		}
	}
	return true
}

func isSortedEnvPairs(envs []EnvPair) bool {
	for i := 1; i < len(envs); i++ {
		if envs[i].Key < envs[i-1].Key {
			return false
		}
	}
	return true
}

// LookupEnvPairs reads the current process environment values for keys, sorted by key.
func LookupEnvPairs(keys []string) []EnvPair {
	return LookupEnvPairsWithRuntime(keys, "")
}

// LookupEnvPairsWithRuntime reads the current process environment values for keys,
// stripping hook and runtime directories from PYTHONPATH, sorted by key.
func LookupEnvPairsWithRuntime(keys []string, runtimeDir string) []EnvPair {
	if len(keys) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(keys))
	pairs := make([]EnvPair, 0, len(keys))
	for _, k := range keys {
		if k == "" {
			continue
		}
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		v, ok := LookupEnvValueWithRuntime(k, runtimeDir)
		pairs = append(pairs, EnvPair{Key: k, Value: v, Set: ok})
	}
	sort.Slice(pairs, func(i, j int) bool { return pairs[i].Key < pairs[j].Key })
	return pairs
}

func writeField(h interface{ Write([]byte) (int, error) }, tag, val string) {
	var buf [64]byte
	b := append(buf[:0], tag...)
	b = append(b, ':')
	b = strconv.AppendInt(b, int64(len(val)), 10)
	b = append(b, ':')
	_, _ = h.Write(b)
	if len(val) > 0 {
		_, _ = h.Write([]byte(val))
	}
	_, _ = h.Write([]byte{'\n'})
}

func writeFieldPair(h interface{ Write([]byte) (int, error) }, tag, a, sep, c string) {
	var buf [64]byte
	totalLen := len(a) + len(sep) + len(c)
	b := append(buf[:0], tag...)
	b = append(b, ':')
	b = strconv.AppendInt(b, int64(totalLen), 10)
	b = append(b, ':')
	_, _ = h.Write(b)
	if len(a) > 0 {
		_, _ = h.Write([]byte(a))
	}
	if len(sep) > 0 {
		_, _ = h.Write([]byte(sep))
	}
	if len(c) > 0 {
		_, _ = h.Write([]byte(c))
	}
	_, _ = h.Write([]byte{'\n'})
}
