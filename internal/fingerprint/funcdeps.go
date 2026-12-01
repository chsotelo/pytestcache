package fingerprint

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/chsotelo/pytestcache/internal/cache"
)

// ExecutedRef is one repo function a test file executed. Qualname is
// CPython's co_qualname and is the body identity. FirstLineno is diagnostic.
type ExecutedRef struct {
	File        string
	FirstLineno int
	Qualname    string
}

// nonBodyQuals are code objects the plugin must not record and that the
// hasher ignores if an older record still contains them. Module and class
// bodies are in the skeleton; lambdas and comprehensions are in the
// enclosing function body or the skeleton.
// IsNonBodyQual reports code objects that are not function bodies.
func IsNonBodyQual(qual string) bool {
	return nonBodyQual(qual)
}

func nonBodyQual(qual string) bool {
	switch qual {
	case "", "<module>", "<lambda>", "<genexpr>", "<listcomp>", "<setcomp>", "<dictcomp>":
		return true
	}
	return false
}

// FuncDepHash is the per-function dependency digest of one module for one
// test file: skeleton hash plus the body hashes of the functions that file
// executed. WholeFile is set when segmentation failed or an executed function
// had no matching body, and Hash is then the whole-file dependency hash.
type FuncDepHash struct {
	Path      string
	Hash      string
	WholeFile bool
}

// SkeletonDepHash returns the per-function dependency digest for a segmented
// module with no executed functions.
func SkeletonDepHash(skeletonHash string) string {
	h := sha256.New()
	writeField(h, "skel", skeletonHash)
	return "fdep-py-v1:" + hex.EncodeToString(h.Sum(nil))
}

// FuncDepFromMap computes the per-function dependency digest using a
// prebuilt qualname->bodyHash map. ok is false when any executed qualname is
// missing or the module is unsegmented.
func FuncDepFromMap(relPath, skeletonHash string, byQual map[string]string, executed []string) (FuncDepHash, bool) {
	if skeletonHash == "" {
		return FuncDepHash{}, false
	}
	if len(executed) == 0 {
		return FuncDepHash{Path: relPath, Hash: SkeletonDepHash(skeletonHash)}, true
	}
	bodies := make([]string, 0, len(executed))
	seen := make(map[string]struct{}, len(executed))
	for _, qual := range executed {
		if nonBodyQual(qual) {
			continue
		}
		if _, dup := seen[qual]; dup {
			continue
		}
		seen[qual] = struct{}{}
		h, ok := byQual[qual]
		if !ok {
			return FuncDepHash{}, false
		}
		bodies = append(bodies, qual+" "+h)
	}
	if len(bodies) == 0 {
		return FuncDepHash{Path: relPath, Hash: SkeletonDepHash(skeletonHash)}, true
	}
	sort.Strings(bodies)
	h := sha256.New()
	writeField(h, "skel", skeletonHash)
	for _, b := range bodies {
		writeField(h, "body", b)
	}
	return FuncDepHash{
		Path: relPath,
		Hash: "fdep-py-v1:" + hex.EncodeToString(h.Sum(nil)),
	}, true
}

// FuncDepFromFacts is HashFuncDep when the skeleton and bodies are already
// known. A warm file-hash cache holds them, so lookup does not re-read or
// re-segment the module. ok is false when the facts were not segmented:
// the caller then uses the source path.
func FuncDepFromFacts(relPath string, facts SourceFacts, executed []string, wholeFile string) (FuncDepHash, bool) {
	if facts.DuplicateQual || facts.SkeletonHash == "" {
		return FuncDepHash{}, false
	}
	byQual := make(map[string]string, len(facts.Bodies))
	for _, b := range facts.Bodies {
		byQual[b.Qual] = b.Hash
	}
	bodies := make([]string, 0, len(executed))
	seen := make(map[string]struct{}, len(executed))
	for _, qual := range executed {
		if nonBodyQual(qual) {
			continue
		}
		if _, dup := seen[qual]; dup {
			continue
		}
		seen[qual] = struct{}{}
		h, ok := byQual[qual]
		if !ok {
			return FuncDepHash{}, false
		}
		bodies = append(bodies, qual+" "+h)
	}
	sort.Strings(bodies)
	h := sha256.New()
	writeField(h, "skel", facts.SkeletonHash)
	for _, b := range bodies {
		writeField(h, "body", b)
	}
	return FuncDepHash{
		Path: relPath,
		Hash: "fdep-py-v1:" + hex.EncodeToString(h.Sum(nil)),
	}, true
}

// HashFuncDep returns the dependency hash of a repo .py module given the
// qualnames of the functions of that module a test file executed.
// segCache may be nil.
//
// wholeFile is used when src cannot be segmented, when an executed function
// qualname has no matching body, or when normalize is false. A qualname that
// is not a function (<module>, <lambda>, comprehensions) is ignored: those
// are covered by the skeleton or by the enclosing body. A real function
// qualname is never silently dropped.
func HashFuncDep(relPath string, src []byte, executed []string, wholeFile string, normalize bool, segCache *SegmentCache) FuncDepHash {
	if !normalize || !IsNormalizableExt(relPath) {
		return FuncDepHash{Path: relPath, Hash: wholeFile, WholeFile: true}
	}
	var seg ModuleSegments
	var err error
	if segCache != nil {
		if facts, ok := segCache.Facts(relPath); ok {
			if cached, hit := segCache.SegmentFromFacts(relPath, nil, facts); hit {
				seg = cached
			}
		}
	}
	if seg.SkeletonHash == "" {
		if len(src) == 0 {
			return FuncDepHash{Path: relPath, Hash: wholeFile, WholeFile: true}
		}
		if segCache != nil {
			seg, err = segCache.Segment(relPath, src)
		} else {
			seg, err = SegmentPython(src)
		}
	}
	if err != nil {
		return FuncDepHash{Path: relPath, Hash: wholeFile, WholeFile: true}
	}
	byQual := seg.BodyByQual()
	bodies := make([]string, 0, len(executed))
	seen := make(map[string]struct{}, len(executed))
	for _, qual := range executed {
		if nonBodyQual(qual) {
			continue
		}
		if _, dup := seen[qual]; dup {
			continue
		}
		seen[qual] = struct{}{}
		b, ok := byQual[qual]
		if !ok {
			return FuncDepHash{Path: relPath, Hash: wholeFile, WholeFile: true}
		}
		bodies = append(bodies, qual+" "+b.Hash)
	}
	sort.Strings(bodies)
	h := sha256.New()
	writeField(h, "skel", seg.SkeletonHash)
	for _, b := range bodies {
		writeField(h, "body", b)
	}
	return FuncDepHash{
		Path: relPath,
		Hash: "fdep-py-v1:" + hex.EncodeToString(h.Sum(nil)),
	}
}

// IsTestFile reports a path whose hash must stay whole-file: the test file
// itself. conftest.py is a repo module on 3.12+: its skeleton joins baseKey
// and the bodies a file executed join the dependency hash. [static] records
// still hash conftest.py whole, through StaticOnly.
func IsTestFile(relPath string) bool {
	return false
}

// IsConftest reports a conftest.py path.
func IsConftest(relPath string) bool {
	return filepath.Base(filepath.FromSlash(relPath)) == "conftest.py"
}

// IsTestOrConftest reports paths older callers treated as whole-file. The
// test file is not in the dep list; conftest.py is, and on 3.12+ it is
// segmented like any other repo module.
func IsTestOrConftest(relPath string) bool {
	return IsConftest(relPath)
}

// DepHashInputs is everything persist and lookup need to hash one test
// file's dependencies the same way. Both call HashVariantDeps with it.
type DepHashInputs struct {
	// Paths are repo-relative slash paths, the test file excluded.
	Paths []string
	// Whole is the whole-file hash of each path, used for non-py deps,
	// conftest.py, [static] records, and segment fallbacks.
	Whole []cache.DepHash
	// Executed is the recorded (file, co_qualname) set. File must use the
	// same repo-relative slash form as Paths.
	Executed []ExecutedRef
	// StaticOnly keeps every hash whole-file (when neither sys.monitoring nor probes ran).
	StaticOnly bool
	Normalize  bool
	// ProbeMode restricts per-function hashing to modules in InstrumentedFiles.
	ProbeMode         bool
	InstrumentedFiles []string
	// WholeFileDeps forces whole-file hashes for specific paths (e.g. subprocess imports).
	WholeFileDeps []string
}

// HashVariantDeps is the single dependency-hash function. Persist stores its
// result in the entry; lookup recomputes it from the saved DepRecord and
// must get the same digests for an unchanged tree.
//
// A repo .py module (other than conftest.py) that segments cleanly always
// contributes its skeleton hash, plus the bodies whose co_qualname is in
// Executed. An empty executed set for that module is skeleton only: a body
// the file never ran does not affect its key. Whole-file hashes remain for
// the test file (not in Paths), conftest.py, [static] records, a segment
// error (including two functions sharing a qualname), a read error, and an
// executed qualname with no matching body. <module>, class bodies, lambdas
// and comprehensions are not looked up.
func HashVariantDeps(in DepHashInputs, readFile func(rel string) ([]byte, error), segCache *SegmentCache) []cache.DepHash {
	wholeByPath := make(map[string]string, len(in.Whole))
	for _, d := range in.Whole {
		wholeByPath[slashPath(d.Path)] = d.Hash
	}
	execByFile := map[string][]string{}
	for _, ef := range in.Executed {
		execByFile[slashPath(ef.File)] = append(execByFile[slashPath(ef.File)], ef.Qualname)
	}
	var instSet map[string]bool
	if in.ProbeMode {
		instSet = make(map[string]bool, len(in.InstrumentedFiles))
		for _, f := range in.InstrumentedFiles {
			instSet[slashPath(f)] = true
		}
	}
	var wholeSet map[string]bool
	if len(in.WholeFileDeps) > 0 {
		wholeSet = make(map[string]bool, len(in.WholeFileDeps))
		for _, f := range in.WholeFileDeps {
			wholeSet[slashPath(f)] = true
		}
	}
	out := make([]cache.DepHash, 0, len(in.Paths))
	for _, rel := range in.Paths {
		key := slashPath(rel)
		h := wholeByPath[key]
		if _, isClosed := ParseClosedPort(key); isClosed {
			out = append(out, cache.DepHash{Path: key, Hash: HashClosedPort(key)})
			continue
		}
		if _, unresolved := ParseUnresolvedHost(key); unresolved {
			out = append(out, cache.DepHash{Path: key, Hash: HashUnresolvedHost(key)})
			continue
		}
		if in.StaticOnly || !in.Normalize || !IsNormalizableExt(key) || IsTestFile(key) || h == "" || h == "missing" || strings.HasPrefix(h, "dir:") ||
			(in.ProbeMode && !instSet[key]) || (wholeSet != nil && wholeSet[key]) {
			out = append(out, cache.DepHash{Path: key, Hash: h})
			continue
		}
		// Facts a warm file-hash cache already holds answer the skeleton and
		// the bodies. Reading the file again would stat and hash bytes the
		// whole-file hash just proved unchanged.
		if segCache != nil {
			if facts, ok := segCache.Facts(key); ok {
				if fd, ok := FuncDepFromFacts(key, facts, execByFile[key], h); ok {
					out = append(out, cache.DepHash{Path: key, Hash: fd.Hash})
					continue
				}
			}
		}
		src, err := readFile(key)
		if err != nil {
			out = append(out, cache.DepHash{Path: key, Hash: h})
			continue
		}
		// execByFile[key] is nil when this file executed nothing in the
		// module. HashFuncDep then returns the skeleton hash alone.
		fd := HashFuncDep(key, src, execByFile[key], h, true, segCache)
		out = append(out, cache.DepHash{Path: key, Hash: fd.Hash})
	}
	return out
}

// SelectDepHashes is HashVariantDeps for callers that already hold the pieces.
func SelectDepHashes(relPaths []string, whole []cache.DepHash, executed []ExecutedRef, staticOnly bool, normalize bool, readFile func(rel string) ([]byte, error), segCache *SegmentCache) []cache.DepHash {
	return HashVariantDeps(DepHashInputs{
		Paths:      relPaths,
		Whole:      whole,
		Executed:   executed,
		StaticOnly: staticOnly,
		Normalize:  normalize,
	}, readFile, segCache)
}

func slashPath(p string) string {
	return filepath.ToSlash(p)
}

// SegmentCache memoizes SegmentPython by path plus content hash, and the
// raw file bytes / raw digest by path. A module imported by many test files
// is read and segmented once per run.
type SegmentCache struct {
	repoRoot    string
	forgetEpoch atomic.Uint64
	mu          sync.Mutex
	items       map[segmentKey]segmentHit
	srcMu       sync.Mutex
	srcBy       map[string]srcHit
	rawMu       sync.Mutex
	rawBy       map[string]string
	factMu      sync.Mutex
	facts       map[string]SourceFacts
	// freshMu memoizes one stat and one freshness verdict per path for the
	// life of this cache. A run treats the tree as a snapshot: the 2s rule
	// is applied on the first access, and the run window checks a file that
	// changes during the run. Later Facts and ReadFile calls do not stat.
	freshMu sync.Mutex
	fresh   map[string]freshHit
}

// ForgetEpoch returns a monotonically increasing counter bumped by ForgetPath.
func (c *SegmentCache) ForgetEpoch() uint64 {
	if c == nil {
		return 0
	}
	return c.forgetEpoch.Load()
}

// HasFacts reports whether absPath currently has noted facts in c without statting.
func (c *SegmentCache) HasFacts(absPath string) bool {
	if c == nil {
		return false
	}
	c.factMu.Lock()
	_, ok := c.facts[absPath]
	c.factMu.Unlock()
	return ok
}

// SetRepoRoot configures the root used to resolve relative paths when statting.
func (c *SegmentCache) SetRepoRoot(repoRoot string) {
	if c != nil {
		c.repoRoot = repoRoot
	}
}

// freshHit is the first stat of a path this run, and whether noted facts
// for that stamp are still the file. checked is false until Facts asks.
type freshHit struct {
	info    os.FileInfo
	statErr error
	checked bool
	match   bool
}

type segmentKey struct {
	path string
	sum  [32]byte
}

type segmentHit struct {
	seg ModuleSegments
	err error
}

type srcHit struct {
	data    []byte
	err     error
	id      cache.FileID
	stamped bool
}

// NewSegmentCache returns an empty cache safe for concurrent use.
func NewSegmentCache() *SegmentCache {
	return &SegmentCache{
		items: make(map[segmentKey]segmentHit),
		srcBy: make(map[string]srcHit),
		rawBy: make(map[string]string),
		facts: make(map[string]SourceFacts),
		fresh: make(map[string]freshHit),
	}
}

// ForgetPath drops the bytes, the noted facts and the raw digest cached for
// absPath. Segmentation of a content hash stays: it is keyed by content.
// Noted facts are keyed by path, so an edit of the same path must not keep
// the previous skeleton. Explain calls this before re-reading a dependency,
// because a file can change between the lookup and the diff.
func (c *SegmentCache) ForgetPath(absPath string) {
	if c == nil {
		return
	}
	c.forgetPathOne(absPath)
	if c.repoRoot != "" && filepath.IsAbs(absPath) {
		if rel, err := filepath.Rel(c.repoRoot, absPath); err == nil {
			c.forgetPathOne(rel)
			if slash := filepath.ToSlash(rel); slash != rel {
				c.forgetPathOne(slash)
			}
		}
	}
	c.forgetEpoch.Add(1)
}

func (c *SegmentCache) forgetPathOne(p string) {
	c.srcMu.Lock()
	delete(c.srcBy, p)
	c.srcMu.Unlock()
	c.factMu.Lock()
	delete(c.facts, p)
	c.factMu.Unlock()
	c.rawMu.Lock()
	delete(c.rawBy, p)
	c.rawMu.Unlock()
	c.freshMu.Lock()
	delete(c.fresh, p)
	c.freshMu.Unlock()
}

// NoteFacts keeps facts a hasher already computed for absPath in this run.
// The facts must carry the validity key of the stat that produced them.
// A later Segment or import walk reuses them instead of reading the file
// again. Facts whose key is zero are not noted: they were not read from
// the file this run, and a later Facts call must not treat them as fresh.
func (c *SegmentCache) NoteFacts(absPath string, facts SourceFacts) {
	if c == nil || absPath == "" {
		return
	}
	if facts.BlobID == "" && facts.CtimeNano == 0 && facts.Inode == 0 && facts.Device == 0 {
		return
	}
	c.factMu.Lock()
	if c.facts == nil {
		c.facts = make(map[string]SourceFacts)
	}
	c.facts[absPath] = facts
	c.factMu.Unlock()
}

// FactPaths lists every path NoteFacts recorded, absolute and relative.
func (c *SegmentCache) FactPaths() []string {
	if c == nil {
		return nil
	}
	c.factMu.Lock()
	defer c.factMu.Unlock()
	out := make([]string, 0, len(c.facts))
	for p := range c.facts {
		out = append(out, p)
	}
	return out
}

// Facts returns facts previously noted for absPath when they still describe
// the file. The first call this run stats the path and remembers the
// verdict. Later calls return that verdict and do not touch the filesystem.
// ForgetPath drops the memo, so an explain re-read sees the file again.
func (c *SegmentCache) Facts(absPath string) (SourceFacts, bool) {
	if c == nil {
		return SourceFacts{}, false
	}
	c.factMu.Lock()
	f, ok := c.facts[absPath]
	c.factMu.Unlock()
	if !ok {
		return SourceFacts{}, false
	}
	if !c.factsFresh(absPath, f) {
		return SourceFacts{}, false
	}
	return f, true
}

// factsFresh is the memoized freshness verdict of absPath. The first call
// stats once and applies the 2s rule. A later call returns that verdict.
func (c *SegmentCache) factsFresh(absPath string, facts SourceFacts) bool {
	c.freshMu.Lock()
	hit, ok := c.fresh[absPath]
	if ok && hit.checked {
		match := hit.match
		c.freshMu.Unlock()
		return match
	}
	c.freshMu.Unlock()

	info, err := c.pathStat(absPath)
	match := factsMatchStat(facts, info, err)

	c.freshMu.Lock()
	hit = c.fresh[absPath]
	hit.checked = true
	hit.match = match
	if c.fresh == nil {
		c.fresh = map[string]freshHit{}
	}
	c.fresh[absPath] = hit
	c.freshMu.Unlock()
	return match
}

// pathStat returns the first stat of absPath this run. A second call does
// not stat again. ForgetPath clears it.
func (c *SegmentCache) pathStat(absPath string) (os.FileInfo, error) {
	if c == nil {
		return os.Stat(absPath)
	}
	c.freshMu.Lock()
	hit, ok := c.fresh[absPath]
	if ok && (hit.info != nil || hit.statErr != nil) {
		info, err := hit.info, hit.statErr
		c.freshMu.Unlock()
		return info, err
	}
	c.freshMu.Unlock()

	statPath := absPath
	if !filepath.IsAbs(statPath) && c != nil && c.repoRoot != "" {
		statPath = filepath.Join(c.repoRoot, filepath.FromSlash(statPath))
	}
	info, err := os.Stat(statPath)

	c.freshMu.Lock()
	prev := c.fresh[absPath]
	if prev.info == nil && prev.statErr == nil {
		prev.info = info
		prev.statErr = err
		if c.fresh == nil {
			c.fresh = map[string]freshHit{}
		}
		c.fresh[absPath] = prev
	} else {
		info, err = prev.info, prev.statErr
	}
	c.freshMu.Unlock()
	return info, err
}

// factsStillMatch reports that noted facts were computed for the bytes now
// at absPath. A missing stamp, a size or mtime change, or an mtime inside
// the stat-precision window is a miss, the same cutoff the raw hash cache
// uses. A clean git blob stamped with its blob id still matches: the blob
// id is the content, and a checkout with fresh mtimes reuses it.
// factsMatchStat applies the file-hash cache rule to a stat already taken.
// A missing stamp, a size or mtime change, or an mtime inside the
// stat-precision window is a miss. A clean git blob stamped with its blob
// id still matches: the blob id is the content.
func factsMatchStat(facts SourceFacts, info os.FileInfo, statErr error) bool {
	if facts.Raw == "" || statErr != nil || info == nil {
		return false
	}
	if facts.BlobID != "" {
		return true
	}
	// Facts noted this run carry the validity key of the stat they were
	// computed from. A key of zeros is a stamp that never saw the file.
	id := cache.FileID{
		Size:      facts.Size,
		MtimeNano: facts.MtimeNano,
		CtimeNano: facts.CtimeNano,
		Inode:     facts.Inode,
		Device:    facts.Device,
	}
	if id == (cache.FileID{}) {
		return false
	}
	// Noted this run. The key match is enough: the 2s window guards a
	// digest stored for a later run, not a memo filled from this one.
	return id.Equal(info)
}

func factsStillMatch(absPath string, facts SourceFacts) bool {
	info, err := os.Stat(absPath)
	return factsMatchStat(facts, info, err)
}

// Remember stores bytes already read for absPath so a later ReadFile or
// Segment call does not read them again. The current size and mtime are
// stamped so an edit of the same path is not served these bytes.
func (c *SegmentCache) Remember(absPath string, data []byte) {
	if c == nil {
		return
	}
	hit := srcHit{data: data}
	if info, err := c.pathStat(absPath); err == nil {
		if id, ok := cache.FileIDOf(info); ok {
			hit.id = id
			hit.stamped = true
		}
	}
	c.srcMu.Lock()
	prev, ok := c.srcBy[absPath]
	// A previous stamp for a different validity key is an older version of
	// this path. Keep the bytes just read.
	if !ok || (hit.stamped && prev.stamped && prev.id != hit.id) {
		c.srcBy[absPath] = hit
	}
	c.srcMu.Unlock()
}

// ReadFile reads absPath, reusing the bytes already read for this path when
// the size and mtime still match. The stat is the one pathStat memoized, so
// a later read of the same path does not stat again. An edit of the same
// path is a miss on the first access; ForgetPath drops the memo.
func (c *SegmentCache) ReadFile(absPath string) ([]byte, error) {
	if c == nil {
		return os.ReadFile(absPath)
	}
	info, statErr := c.pathStat(absPath)
	id, idOK := cache.FileIDOf(info)
	c.srcMu.Lock()
	if hit, ok := c.srcBy[absPath]; ok && hit.stamped && statErr == nil && idOK && hit.id.Equal(info) {
		c.srcMu.Unlock()
		return hit.data, hit.err
	}
	c.srcMu.Unlock()

	data, err := os.ReadFile(absPath)
	hit := srcHit{data: data, err: err}
	// Stamp even when the file is inside the 2s window. This run reads the
	// path once; a later run refuses a digest stored from a fresh stamp.
	if err == nil && idOK {
		hit.id = id
		hit.stamped = true
	}

	c.srcMu.Lock()
	c.srcBy[absPath] = hit
	c.srcMu.Unlock()
	return data, err
}

// SourceStamp returns the validity key the cached bytes of absPath were
// read from. ok is false when the path was never read, or was stored by a
// caller that did not stamp it.
func (c *SegmentCache) SourceStamp(absPath string) (cache.FileID, bool) {
	if c == nil {
		return cache.FileID{}, false
	}
	c.srcMu.Lock()
	defer c.srcMu.Unlock()
	hit, found := c.srcBy[absPath]
	if !found || !hit.stamped {
		return cache.FileID{}, false
	}
	return hit.id, true
}

// RawHash returns sha256:<hex> of absPath, reading the file at most once.
func (c *SegmentCache) RawHash(absPath string) (string, error) {
	if c == nil {
		data, err := os.ReadFile(absPath)
		if err != nil {
			return "", err
		}
		sum := sha256.Sum256(data)
		return "sha256:" + hex.EncodeToString(sum[:]), nil
	}
	c.rawMu.Lock()
	if h, ok := c.rawBy[absPath]; ok {
		c.rawMu.Unlock()
		return h, nil
	}
	c.rawMu.Unlock()

	data, err := c.ReadFile(absPath)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	h := "sha256:" + hex.EncodeToString(sum[:])

	c.rawMu.Lock()
	c.rawBy[absPath] = h
	c.rawMu.Unlock()
	return h, nil
}

// SegmentFromFacts returns the segmentation recorded in facts when it was
// computed for this content. A duplicate qualname, or facts that were not
// segmented, returns ok false so the caller segments src itself.
func (c *SegmentCache) SegmentFromFacts(relPath string, src []byte, facts SourceFacts) (ModuleSegments, bool) {
	if facts.DuplicateQual || facts.SkeletonHash == "" {
		return ModuleSegments{}, false
	}
	seg := ModuleSegments{SkeletonHash: facts.SkeletonHash, Bodies: facts.Bodies}
	if c != nil && src != nil {
		key := segmentKey{path: relPath, sum: sha256.Sum256(src)}
		c.mu.Lock()
		c.items[key] = segmentHit{seg: seg}
		c.mu.Unlock()
	}
	return seg, true
}

// Segment returns the cached segmentation of src at relPath.
func (c *SegmentCache) Segment(relPath string, src []byte) (ModuleSegments, error) {
	if c == nil {
		return SegmentPython(src)
	}
	key := segmentKey{path: relPath, sum: sha256.Sum256(src)}
	c.mu.Lock()
	if hit, ok := c.items[key]; ok {
		c.mu.Unlock()
		return hit.seg, hit.err
	}
	c.mu.Unlock()

	seg, err := SegmentPython(src)

	c.mu.Lock()
	c.items[key] = segmentHit{seg: seg, err: err}
	c.mu.Unlock()
	return seg, err
}

// ReadRepoFile reads a repo-relative slash path. Missing files return a
// non-nil error so the caller keeps the whole-file hash ("missing").
// segCache may be nil; when set, the bytes are reused across callers.
// Bytes cached for a path whose size or mtime has since changed are dropped
// before the read: the cache is keyed by path, and an edit in the same
// process must not keep the previous content.
func ReadRepoFile(repoRoot, rel string, segCache *SegmentCache) ([]byte, error) {
	abs := filepath.Join(repoRoot, filepath.FromSlash(rel))
	if segCache != nil && segCache.bytesStale(abs) {
		segCache.ForgetPath(abs)
	}
	var data []byte
	var err error
	if segCache != nil {
		data, err = segCache.ReadFile(abs)
	} else {
		data, err = os.ReadFile(abs)
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", rel, err)
	}
	return data, nil
}

// bytesStale reports that bytes stored for absPath were read from a
// different size or mtime than the file has now. The stat is the one this
// run already took. A path with no stamp is left alone: older callers
// stored bytes without one.
func (c *SegmentCache) bytesStale(absPath string) bool {
	if c == nil {
		return false
	}
	id, ok := c.SourceStamp(absPath)
	if !ok {
		return false
	}
	info, err := c.pathStat(absPath)
	if err != nil || info == nil {
		return true
	}
	cur, curOK := cache.FileIDOf(info)
	return !curOK || cur != id
}
