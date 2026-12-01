package cache

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/gob"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"sort"

	"github.com/chsotelo/pytestcache/internal/lock"
)

// Lookup index. JSON under deps/, entries/ and meta/ is the source of truth.
// The index is a single file lookup reads once. A bad header, a missing
// record or a decode error falls back to JSON for that record (or for the
// whole index when the header is bad). A hit still loads its entry JSON
// before replay: the index only answers "which fullKeys exist".

const (
	indexFileName   = "lookup.idx"
	indexLockName   = "index.lock"
	indexMagic      = "PTCIDX1\n"
	indexFormatV1   = uint32(2)
	indexHeaderSize = 32
)

// IndexFullKey is one stored entry of a baseKey. The entry JSON is still
// loaded before a replay; this record only says the file exists.
type IndexFullKey struct {
	FullKey string
}

// IndexDepVariant is the lookup-facing slice of one DepVariant. Skeleton and
// body hashes stay in the JSON: lookup recomputes them from source.
type IndexDepVariant struct {
	Deps          []string
	EnvVars       []string
	ExecutedFuncs []IndexExecutedFunc
	// ClosedInputs and UnresolvedInputs are the negative inputs of Deps,
	// copied out so a reader does not scan the path list twice. They are a
	// subset of Deps, never a replacement.
	ClosedInputs      []string
	UnresolvedInputs  []string
	StaticOnly        bool
	ProbeMode         bool
	InstrumentedFiles []uint32
	WholeFileDeps     []string
}

// IndexExecutedFunc is one executed function. File and Qualname are intern
// ids into LookupIndex.Strings.
type IndexExecutedFunc struct {
	File     uint32
	Qualname uint32
}

// IndexMeta is the per-file fields lookup and scheduling read.
type IndexMeta struct {
	LastDurationMs int64
	Quarantined    bool
}

// IndexPendingBase is one baseKey this run wrote, held in memory until the
// single end-of-run index write. Drop removes the base. Meta may be nil.
type IndexPendingBase struct {
	TestFile    string
	Variants    []DepVariant
	FullKeys    []string
	Meta        *TestFileMeta
	Quarantined bool
	Drop        bool
}

// IndexBase is one baseKey's lookup record.
type IndexBase struct {
	TestFile uint32
	Variants []IndexDepVariant
	FullKeys []IndexFullKey
	Meta     IndexMeta
	// HasMeta is false when no meta JSON was readable. A zero duration then
	// means "unknown", which scheduling treats as first.
	HasMeta bool
}

// LookupIndex is the decoded index. Strings interns module paths and qualnames.
// A run loads it once and shares the map across targets. Readers do not take
// the index lock: writers replace the file with temp + fsync + rename, so a
// reader either sees the previous file or the new one.
type LookupIndex struct {
	FormatVersion string
	Strings       []string
	Bases         map[string]IndexBase
	// internAt maps a string to its id. PutBase interns every module path
	// and qualname; a linear scan of Strings is quadratic in a 500-module
	// graph written once per file.
	internAt map[string]uint32
}

type indexFile struct {
	FormatVersion string
	Strings       []string
	Bases         map[string]IndexBase
}

// IndexPath is the per-repo index file.
func (s *Store) IndexPath() string {
	return filepath.Join(s.RepoDir, indexFileName)
}

func (s *Store) indexLockPath() string {
	return filepath.Join(s.LocksDir(), indexLockName)
}

// LoadLookupIndex reads and validates the index. ok is false when the file
// is missing, the header does not match, or the body does not decode. The
// caller then uses the JSON store. A false ok never means "empty cache".
func (s *Store) LoadLookupIndex() (idx *LookupIndex, ok bool) {
	data, err := os.ReadFile(s.IndexPath())
	if err != nil || len(data) < indexHeaderSize {
		return nil, false
	}
	body, ok := validateIndexHeader(data)
	if !ok {
		return nil, false
	}
	var decoded indexFile
	if err := gob.NewDecoder(bytes.NewReader(body)).Decode(&decoded); err != nil {
		return nil, false
	}
	if decoded.FormatVersion != FormatVersion || decoded.Bases == nil {
		return nil, false
	}
	return &LookupIndex{
		FormatVersion: decoded.FormatVersion,
		Strings:       decoded.Strings,
		Bases:         decoded.Bases,
	}, true
}

// LookupBase returns the index record for baseKey. ok is false when the
// record is absent or fails its own checks. The caller loads JSON for that
// baseKey and does not trust the rest of the index less for it.
func (idx *LookupIndex) LookupBase(baseKey string) (IndexBase, bool) {
	if idx == nil || idx.Bases == nil || idx.FormatVersion != FormatVersion {
		return IndexBase{}, false
	}
	base, ok := idx.Bases[baseKey]
	if !ok || !idx.validBase(base) {
		return IndexBase{}, false
	}
	return base, true
}

func (idx *LookupIndex) validBase(base IndexBase) bool {
	if int(base.TestFile) >= len(idx.Strings) {
		return false
	}
	for _, v := range base.Variants {
		for _, ef := range v.ExecutedFuncs {
			if int(ef.File) >= len(idx.Strings) || int(ef.Qualname) >= len(idx.Strings) {
				return false
			}
		}
	}
	return true
}

// String resolves an intern id. An out-of-range id is empty, which the
// caller treats as a miss for that record.
func (idx *LookupIndex) String(id uint32) (string, bool) {
	if idx == nil || int(id) >= len(idx.Strings) {
		return "", false
	}
	return idx.Strings[id], true
}

// UpdateLookupIndex re-reads the index under the repo index lock, merges
// changes, and writes it with temp + fsync + rename. A reader never sees a
// torn file: rename is atomic and the header checksum covers the body.
// Missing or invalid current index is rebuilt from JSON first, so a merge
// cannot drop a record another run stored.
func (s *Store) UpdateLookupIndex(mut func(idx *LookupIndex) error) error {
	guard, err := lock.Acquire(s.indexLockPath(), nil)
	if err != nil {
		return fmt.Errorf("lock lookup index: %w", err)
	}
	defer guard.Release()
	return s.updateLookupIndexLocked(mut)
}

func (s *Store) updateLookupIndexLocked(mut func(idx *LookupIndex) error) error {
	idx, ok := s.LoadLookupIndex()
	if !ok {
		var err error
		idx, err = s.rebuildLookupIndexFromJSON()
		if err != nil {
			return err
		}
	}
	if idx.Bases == nil {
		idx.Bases = map[string]IndexBase{}
	}
	if mut != nil {
		if err := mut(idx); err != nil {
			return err
		}
	}
	idx.FormatVersion = FormatVersion
	return s.writeLookupIndex(idx)
}

// RebuildLookupIndexInMemory scans the JSON store without taking the index
// lock and without writing. The caller holds the lock and writes once.
func (s *Store) RebuildLookupIndexInMemory() (*LookupIndex, error) {
	return s.rebuildLookupIndexFromJSON()
}

// RebuildLookupIndex replaces the index with a full scan of the JSON store.
func (s *Store) RebuildLookupIndex() error {
	guard, err := lock.Acquire(s.indexLockPath(), nil)
	if err != nil {
		return fmt.Errorf("lock lookup index: %w", err)
	}
	defer guard.Release()
	idx, err := s.rebuildLookupIndexFromJSON()
	if err != nil {
		return err
	}
	return s.writeLookupIndex(idx)
}

// InvalidateLookupIndex removes the index so the next lookup uses JSON and
// the next run rebuilds it. Used when a write cannot be merged safely.
func (s *Store) InvalidateLookupIndex() {
	_ = os.Remove(s.IndexPath())
}

func (s *Store) writeLookupIndex(idx *LookupIndex) error {
	if idx == nil {
		return errors.New("nil lookup index")
	}
	payload := indexFile{
		FormatVersion: FormatVersion,
		Strings:       idx.Strings,
		Bases:         idx.Bases,
	}
	var body bytes.Buffer
	if err := gob.NewEncoder(&body).Encode(&payload); err != nil {
		return fmt.Errorf("encode lookup index: %w", err)
	}
	header := encodeIndexHeader(body.Bytes())
	data := append(header, body.Bytes()...)
	if err := WriteFileAtomic(s.IndexPath(), data, 0o644); err != nil {
		return fmt.Errorf("write lookup index: %w", err)
	}
	return nil
}

func encodeIndexHeader(body []byte) []byte {
	hdr := make([]byte, indexHeaderSize)
	copy(hdr, indexMagic)
	binary.LittleEndian.PutUint32(hdr[8:12], indexFormatV1)
	sum := sha256.Sum256([]byte(FormatVersion))
	copy(hdr[12:20], sum[:8])
	binary.LittleEndian.PutUint32(hdr[20:24], uint32(len(body)))
	binary.LittleEndian.PutUint32(hdr[24:28], crc32.ChecksumIEEE(body))
	// Bytes 28:32 stay zero. A future format can use them; v1 requires zero
	// so a torn or extended header is not accepted as v1.
	return hdr
}

func validateIndexHeader(data []byte) ([]byte, bool) {
	if len(data) < indexHeaderSize {
		return nil, false
	}
	if string(data[:8]) != indexMagic {
		return nil, false
	}
	if binary.LittleEndian.Uint32(data[8:12]) != indexFormatV1 {
		return nil, false
	}
	sum := sha256.Sum256([]byte(FormatVersion))
	if !bytes.Equal(data[12:20], sum[:8]) {
		return nil, false
	}
	if binary.LittleEndian.Uint32(data[28:32]) != 0 {
		return nil, false
	}
	n := binary.LittleEndian.Uint32(data[20:24])
	if int(n) != len(data)-indexHeaderSize {
		return nil, false
	}
	body := data[indexHeaderSize:]
	if crc32.ChecksumIEEE(body) != binary.LittleEndian.Uint32(data[24:28]) {
		return nil, false
	}
	return body, true
}

// PutBase replaces one baseKey's record. testFile is the repo-relative path.
func (idx *LookupIndex) PutBase(baseKey, testFile string, variants []DepVariant, fullKeys []string, meta *TestFileMeta, quarantined bool) {
	if idx.Bases == nil {
		idx.Bases = map[string]IndexBase{}
	}
	base := IndexBase{TestFile: idx.intern(testFile)}
	for _, v := range variants {
		base.Variants = append(base.Variants, idx.variantFrom(v))
	}
	for _, fk := range fullKeys {
		if fk == "" {
			continue
		}
		base.FullKeys = append(base.FullKeys, IndexFullKey{FullKey: fk})
	}
	if meta != nil {
		base.HasMeta = true
		base.Meta.LastDurationMs = meta.LastDurationMs
	}
	base.Meta.Quarantined = quarantined
	idx.Bases[baseKey] = base
}

// DropBase removes one baseKey. A missing key is a no-op.
func (idx *LookupIndex) DropBase(baseKey string) {
	if idx == nil || idx.Bases == nil {
		return
	}
	delete(idx.Bases, baseKey)
}

// DropFullKey removes one entry from every base that names it.
func (idx *LookupIndex) DropFullKey(fullKey string) {
	if idx == nil || fullKey == "" {
		return
	}
	for bk, base := range idx.Bases {
		kept := base.FullKeys[:0]
		for _, fk := range base.FullKeys {
			if fk.FullKey == fullKey {
				continue
			}
			kept = append(kept, fk)
		}
		base.FullKeys = kept
		idx.Bases[bk] = base
	}
}

// SetQuarantined sets the quarantine flag of every base whose test file matches.
func (idx *LookupIndex) SetQuarantined(testFile string, quarantined bool) int {
	if idx == nil {
		return 0
	}
	n := 0
	for bk, base := range idx.Bases {
		got, ok := idx.String(base.TestFile)
		if !ok || got != testFile {
			continue
		}
		base.Meta.Quarantined = quarantined
		idx.Bases[bk] = base
		n++
	}
	return n
}

func (idx *LookupIndex) variantFrom(v DepVariant) IndexDepVariant {
	out := IndexDepVariant{
		Deps:          append([]string(nil), v.Deps...),
		EnvVars:       append([]string(nil), v.EnvVars...),
		StaticOnly:    v.StaticOnly,
		ProbeMode:     v.ProbeMode,
		WholeFileDeps: append([]string(nil), v.WholeFileDeps...),
	}
	for _, f := range v.InstrumentedFiles {
		out.InstrumentedFiles = append(out.InstrumentedFiles, idx.intern(f))
	}
	for _, d := range v.Deps {
		if len(d) >= 7 && d[:7] == "closed:" {
			out.ClosedInputs = append(out.ClosedInputs, d)
		} else if len(d) >= 11 && d[:11] == "unresolved:" {
			out.UnresolvedInputs = append(out.UnresolvedInputs, d)
		}
	}
	for _, ef := range v.ExecutedFuncs {
		out.ExecutedFuncs = append(out.ExecutedFuncs, IndexExecutedFunc{
			File:     idx.intern(ef.File),
			Qualname: idx.intern(ef.Qualname),
		})
	}
	return out
}

func (idx *LookupIndex) intern(s string) uint32 {
	if idx.internAt == nil {
		idx.internAt = make(map[string]uint32, len(idx.Strings)+1)
		for i, existing := range idx.Strings {
			idx.internAt[existing] = uint32(i)
		}
	}
	if id, ok := idx.internAt[s]; ok {
		return id
	}
	id := uint32(len(idx.Strings))
	idx.Strings = append(idx.Strings, s)
	idx.internAt[s] = id
	return id
}

// ToDepVariants expands index variants back into DepVariant values lookup
// already knows how to hash. Skeleton and bodies stay nil: lookup recomputes
// them, matching a JSON variant whose maps were not consulted at hash time.
func (idx *LookupIndex) ToDepVariants(base IndexBase) ([]DepVariant, bool) {
	out := make([]DepVariant, 0, len(base.Variants))
	for _, v := range base.Variants {
		dv := DepVariant{
			Deps:          v.Deps,
			EnvVars:       v.EnvVars,
			StaticOnly:    v.StaticOnly,
			ProbeMode:     v.ProbeMode,
			WholeFileDeps: v.WholeFileDeps,
		}
		for _, id := range v.InstrumentedFiles {
			f, ok := idx.String(id)
			if !ok {
				return nil, false
			}
			dv.InstrumentedFiles = append(dv.InstrumentedFiles, f)
		}
		for _, ef := range v.ExecutedFuncs {
			file, okF := idx.String(ef.File)
			qual, okQ := idx.String(ef.Qualname)
			if !okF || !okQ {
				return nil, false
			}
			dv.ExecutedFuncs = append(dv.ExecutedFuncs, ExecutedFunc{File: file, Qualname: qual})
		}
		out = append(out, dv)
	}
	return out, true
}

func (s *Store) rebuildLookupIndexFromJSON() (*LookupIndex, error) {
	idx := &LookupIndex{
		FormatVersion: FormatVersion,
		Bases:         map[string]IndexBase{},
	}
	quarantined := map[string]struct{}{}
	entries, err := s.LoadQuarantine()
	if err == nil {
		for _, e := range entries {
			quarantined[e.TestFile] = struct{}{}
		}
	}

	depsDir := filepath.Join(s.RepoDir, string(subdirDeps))
	depItems, err := os.ReadDir(depsDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	// baseKey -> fullKeys found by scanning entries/. The entry file name is
	// the fullKey, so a scan is enough; the entry JSON is not decoded here.
	fullByBase := s.fullKeysByBaseFromEntries()

	names := make([]string, 0, len(depItems))
	for _, item := range depItems {
		if item.IsDir() || filepath.Ext(item.Name()) != string(extJSON) {
			continue
		}
		names = append(names, item.Name())
	}
	sort.Strings(names)
	for _, name := range names {
		baseKey := name[:len(name)-len(extJSON)]
		rec, err := s.LoadDeps(baseKey)
		if err != nil || rec == nil {
			continue
		}
		var meta *TestFileMeta
		if rec.TestFile != "" {
			meta = s.LoadTestMeta(rec.TestFile)
		}
		_, q := quarantined[rec.TestFile]
		var keys []string
		if set := fullByBase[baseKey]; len(set) > 0 {
			keys = make([]string, 0, len(set))
			for fk := range set {
				keys = append(keys, fk)
			}
			sort.Strings(keys)
		}
		idx.PutBase(baseKey, rec.TestFile, rec.Variants(), keys, meta, q)
	}
	return idx, nil
}

// EncodeIndexHeaderForTest builds a header tests can corrupt or retarget at
// an older cache format. Production writes go through writeLookupIndex.
func EncodeIndexHeaderForTest(body []byte, format uint32, cacheVersion string) []byte {
	hdr := make([]byte, indexHeaderSize)
	copy(hdr, indexMagic)
	binary.LittleEndian.PutUint32(hdr[8:12], format)
	sum := sha256.Sum256([]byte(cacheVersion))
	copy(hdr[12:20], sum[:8])
	binary.LittleEndian.PutUint32(hdr[20:24], uint32(len(body)))
	binary.LittleEndian.PutUint32(hdr[24:28], crc32.ChecksumIEEE(body))
	return hdr
}

// entryBaseKey is the BaseKey field of an entry file. The index only needs
// that field to know which fullKeys a base owns; decoding the whole entry
// (tests, output, dep hashes) is what lookup does on a hit, not what a
// rebuild does for every file.
type entryBaseKey struct {
	BaseKey       string `json:"baseKey"`
	FormatVersion string `json:"formatVersion"`
	FullKey       string `json:"fullKey"`
	Passed        bool   `json:"passed"`
}

func (s *Store) fullKeysByBaseFromEntries() map[string]map[string]struct{} {
	out := map[string]map[string]struct{}{}
	dir := filepath.Join(s.RepoDir, string(subdirEntries))
	items, err := os.ReadDir(dir)
	if err != nil {
		return out
	}
	for _, item := range items {
		if item.IsDir() || filepath.Ext(item.Name()) != string(extJSON) {
			continue
		}
		fullKey := item.Name()[:len(item.Name())-len(extJSON)]
		baseKey := readEntryBaseKey(s.entryPath(fullKey), fullKey)
		if baseKey == "" {
			continue
		}
		set := out[baseKey]
		if set == nil {
			set = map[string]struct{}{}
			out[baseKey] = set
		}
		set[fullKey] = struct{}{}
	}
	return out
}

// readEntryBaseKey reads the identity fields of one entry. A file whose
// fullKey or format does not match is not advertised: lookup would reject
// it, and the index must not name a hit the JSON store will not confirm.
func readEntryBaseKey(path, wantFullKey string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	var peek entryBaseKey
	if err := json.NewDecoder(f).Decode(&peek); err != nil {
		return ""
	}
	if peek.FullKey != wantFullKey || peek.FormatVersion != FormatVersion || !peek.Passed || peek.BaseKey == "" {
		return ""
	}
	return peek.BaseKey
}
