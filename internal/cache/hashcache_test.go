package cache

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestHashFileSameSizeOldMtimeIsAMiss is the edit writeAgedFile performs:
// new bytes, same length, mtime set back. Size and mtime match the stored
// entry. ctime does not, because the write moved it. The stored digest must
// not be reused.
func TestHashFileSameSizeOldMtimeIsAMiss(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "input.txt")
	if err := os.WriteFile(path, []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Minute)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	c, err := LoadFileHashCache(filepath.Join(dir, "filehashes.json"))
	if err != nil {
		t.Fatal(err)
	}
	first, err := c.HashFile(path)
	if err != nil || first == "" {
		t.Fatalf("first hash: %q %v", first, err)
	}
	// Same length, different bytes, mtime set back to the stored one.
	if err := os.WriteFile(path, []byte("world\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	second, err := c.HashFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if second == first {
		t.Fatalf("same-size old-mtime edit reused digest %s", first)
	}
	// A second hash of the edited file, still old, reuses the new digest.
	// The validity key now matches what the miss just stored.
	third, err := c.HashFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if third != second {
		t.Fatalf("unchanged file rehashed: %s then %s", second, third)
	}
}
