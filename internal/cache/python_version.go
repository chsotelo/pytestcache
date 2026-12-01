package cache

import (
	"os"
	"path/filepath"
)

const pythonVersionsFile = "python-versions.json"

// PythonVersionEntry caches Python version and site-packages paths for one interpreter binary.
type PythonVersionEntry struct {
	Size         int64    `json:"size"`
	MtimeNano    int64    `json:"mtimeNano"`
	Pins         string   `json:"pins,omitempty"`
	Version      string   `json:"version"`
	SitePackages []string `json:"sitePackages,omitempty"`
}

// PythonBinary identifies the resolved interpreter executable and any shim pins.
type PythonBinary struct {
	ResolvedPath string
	Pins         string
}

// LookupPythonInfo returns the cached Python version (and optional site-packages) when the
// binary and its pins are unchanged, calling resolveFn on miss.
func LookupPythonInfo(baseDir string, bin PythonBinary, resolveFn func() (string, []string, error)) (PythonVersionEntry, error) {
	info, err := os.Stat(bin.ResolvedPath)
	if err != nil {
		ver, sp, rerr := resolveFn()
		return PythonVersionEntry{Version: ver, SitePackages: sp}, rerr
	}
	if entry, ok := LookupCachedPythonInfo(baseDir, bin); ok {
		return entry, nil
	}
	ver, sp, err := resolveFn()
	if err != nil {
		return PythonVersionEntry{}, err
	}
	entry := PythonVersionEntry{
		Size:         info.Size(),
		MtimeNano:    info.ModTime().UnixNano(),
		Pins:         bin.Pins,
		Version:      ver,
		SitePackages: sp,
	}
	cachePath := filepath.Join(baseDir, pythonVersionsFile)
	entries := readPythonVersions(cachePath)
	entries[bin.ResolvedPath] = entry
	_ = writeJSONAtomic(cachePath, entries)
	return entry, nil
}

// LookupCachedPythonInfo reads cached Python metadata without running Python.
func LookupCachedPythonInfo(baseDir string, bin PythonBinary) (PythonVersionEntry, bool) {
	info, err := os.Stat(bin.ResolvedPath)
	if err != nil {
		return PythonVersionEntry{}, false
	}
	entries := readPythonVersions(filepath.Join(baseDir, pythonVersionsFile))
	e, ok := entries[bin.ResolvedPath]
	if !ok || e.Size != info.Size() || e.MtimeNano != info.ModTime().UnixNano() || e.Pins != bin.Pins || e.Version == "" {
		return PythonVersionEntry{}, false
	}
	return e, true
}

func readPythonVersions(cachePath string) map[string]PythonVersionEntry {
	var loaded map[string]PythonVersionEntry
	found, err := readJSON(cachePath, &loaded)
	if err != nil || (found && loaded == nil) {
		_ = os.Remove(cachePath)
		return make(map[string]PythonVersionEntry)
	}
	if loaded == nil {
		return make(map[string]PythonVersionEntry)
	}
	return loaded
}
