package cache

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"sync"
	"time"
)

// StatModTimeCutoff is how old an mtime and a ctime must be before a digest
// stored on disk is trusted by a later run. A file touched inside the window
// is not written to the file-hash cache: the stat may still be moving, and
// two writes in that window can share a size and an mtime. The cutoff
// applies to both stamps. ctime is the one a user tool cannot set back.
//
// It is a variable so a test can lower it and wait past it. Production
// leaves it at 2s. It does not apply inside one run: the per-run memo reads
// a path once regardless of how new the file is.
var StatModTimeCutoff = 2 * time.Second

// FileHashEntry records a cached SHA-256 digest for one validity key. Py,
// when set, is the normalized hash, the segmentation and the parsed imports
// of that same content. A lookup reuses them only when ID matches the file
// now: size, mtime, ctime, inode and device, each older than the 2s window.
// An entry written before ID existed has a zero ID and is a miss.
type FileHashEntry struct {
	Size      int64        `json:"size"`
	MtimeNano int64        `json:"mtimeNano"`
	SHA256    string       `json:"sha256"`
	Py        *PyFileFacts `json:"py,omitempty"`
	ID        FileID       `json:"id,omitempty"`
}

// PyFileFacts is what a .py lookup needs besides the raw digest: the
// comment-stripped hash, one body hash per qualname, and the import list.
// DuplicateQual is set when two functions share a qualname, which is the
// case the segmenter rejects so the caller keeps the whole-file hash.
type PyFileFacts struct {
	NormHash      string   `json:"normHash"`
	SkeletonHash  string   `json:"skeletonHash,omitempty"`
	BodyHash      []string `json:"bodyHash,omitempty"`
	DuplicateQual bool     `json:"duplicateQual,omitempty"`
	Imports       []string `json:"imports,omitempty"`
}

// FileHashCache accelerates repeated SHA-256 hashing of files by (path, size, mtime).
type FileHashCache struct {
	path    string
	mu      sync.Mutex
	entries map[string]FileHashEntry
	dirty   bool
}

// NewFileHashCache returns an empty cache that Save writes to path.
func NewFileHashCache(path string) *FileHashCache {
	return &FileHashCache{
		path:    path,
		entries: make(map[string]FileHashEntry),
	}
}

// LoadFileHashCache reads the persisted file-hash cache from path.
func LoadFileHashCache(path string) (*FileHashCache, error) {
	c := &FileHashCache{
		path:    path,
		entries: make(map[string]FileHashEntry),
	}
	var loaded map[string]FileHashEntry
	found, err := readJSON(path, &loaded)
	if err != nil || (found && loaded == nil) {
		_ = os.Remove(path)
		return c, nil
	}
	if found {
		for k, v := range loaded {
			if k == "" {
				continue
			}
			if v.SHA256 == "" && v.Py == nil {
				continue
			}
			c.entries[k] = v
		}
	}
	return c, nil
}

// HashFile returns the SHA-256 hex digest of absPath. A stored digest is
// reused only when its validity key matches the file now.
func (c *FileHashCache) HashFile(absPath string) (string, error) {
	return c.hashCached(absPath, absPath, func() (string, error) {
		return sha256File(absPath)
	})
}

// HashFileTransformed returns a cached digest for absPath under cacheKeyPrefix,
// computing the digest from file bytes via computeFn on cache miss.
func (c *FileHashCache) HashFileTransformed(absPath, cacheKeyPrefix string, computeFn func([]byte) (string, error)) (string, error) {
	key := cacheKeyPrefix + "\x00" + absPath
	return c.hashCached(absPath, key, func() (string, error) {
		data, err := os.ReadFile(absPath)
		if err != nil {
			return "", fmt.Errorf("read %s: %w", absPath, err)
		}
		return computeFn(data)
	})
}

func (c *FileHashCache) hashCached(absPath, cacheKey string, computeFn func() (string, error)) (string, error) {
	info, err := os.Stat(absPath)
	if err != nil {
		return "", fmt.Errorf("stat %s: %w", absPath, err)
	}
	id, idOK := FileIDOf(info)

	c.mu.Lock()
	cached, ok := c.entries[cacheKey]
	c.mu.Unlock()
	if ok && cached.SHA256 != "" && idOK && cached.ID.Same(info, time.Now()) {
		return cached.SHA256, nil
	}

	digest, err := computeFn()
	if err != nil {
		return "", err
	}

	if idOK && id.Same(info, time.Now()) {
		c.mu.Lock()
		prev := c.entries[cacheKey]
		prev.Size = id.Size
		prev.MtimeNano = id.MtimeNano
		prev.SHA256 = digest
		prev.ID = id
		c.entries[cacheKey] = prev
		c.dirty = true
		c.mu.Unlock()
	}
	return digest, nil
}

// LookupPyFacts returns the persisted Python facts for absPath when the
// stored validity key matches the file now. A file whose mtime or ctime is
// inside the 2s window is a miss: the caller reads it.
func (c *FileHashCache) LookupPyFacts(absPath string, info os.FileInfo) (PyFileFacts, bool) {
	if c == nil || info == nil {
		return PyFileFacts{}, false
	}
	id, ok := FileIDOf(info)
	if !ok || !id.Same(info, time.Now()) {
		return PyFileFacts{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	cached, found := c.entries[absPath]
	if !found || cached.Py == nil || cached.ID != id {
		return PyFileFacts{}, false
	}
	return *cached.Py, true
}

// StorePyFacts records facts next to the raw digest of absPath. A file whose
// mtime or ctime is inside the 2s window is not stored: the next stat may
// still be moving.
func (c *FileHashCache) StorePyFacts(absPath string, info os.FileInfo, facts PyFileFacts) {
	if c == nil || info == nil {
		return
	}
	id, ok := FileIDOf(info)
	if !ok || !id.Same(info, time.Now()) {
		return
	}
	stored := facts
	c.mu.Lock()
	defer c.mu.Unlock()
	prev := c.entries[absPath]
	prev.Size = id.Size
	prev.MtimeNano = id.MtimeNano
	prev.ID = id
	prev.Py = &stored
	c.entries[absPath] = prev
	c.dirty = true
}

// LookupBlobPyFacts returns facts recorded for a git blob id.
func (c *FileHashCache) LookupBlobPyFacts(blobID string) (PyFileFacts, bool) {
	if c == nil || blobID == "" {
		return PyFileFacts{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[blobKeyPrefix+blobID]
	if !ok || entry.Py == nil {
		return PyFileFacts{}, false
	}
	return *entry.Py, true
}

// StoreBlobPyFacts records facts for a git blob id. The blob id is the
// content, so size and mtime are not part of the key.
func (c *FileHashCache) StoreBlobPyFacts(blobID string, facts PyFileFacts) {
	if c == nil || blobID == "" {
		return
	}
	stored := facts
	c.mu.Lock()
	defer c.mu.Unlock()
	prev := c.entries[blobKeyPrefix+blobID]
	prev.Py = &stored
	c.entries[blobKeyPrefix+blobID] = prev
	c.dirty = true
}

const blobKeyPrefix = "blob\x00"

// LookupBlobDigest returns the digest recorded for a git blob id.
func (c *FileHashCache) LookupBlobDigest(blobID string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[blobKeyPrefix+blobID]
	return entry.SHA256, ok && entry.SHA256 != ""
}

// StoreBlobDigest records the digest of the content a git blob id stands for.
func (c *FileHashCache) StoreBlobDigest(blobID, digest string) {
	if blobID == "" || digest == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries[blobKeyPrefix+blobID] = FileHashEntry{SHA256: digest}
	c.dirty = true
}

// Save writes updated file-hash cache entries to disk if any changed.
func (c *FileHashCache) Save() error {
	c.mu.Lock()
	if !c.dirty {
		c.mu.Unlock()
		return nil
	}
	snapshot := make(map[string]FileHashEntry, len(c.entries))
	for k, v := range c.entries {
		snapshot[k] = v
	}
	c.dirty = false
	c.mu.Unlock()
	return writeJSONAtomic(c.path, snapshot)
}

func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", fmt.Errorf("read %s: %w", path, err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
