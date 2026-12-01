package cache

import (
	"os"
	"syscall"
	"time"
)

// FileID is the validity key of one regular file. A stored digest may be
// reused only when the file now has this same key. Size and mtime alone are
// not enough: writeAgedFile, git checkout and rsync write new bytes and then
// set the mtime back, so two different contents can share both. ctime cannot
// be set back by those tools. Inode and device catch a replace that keeps
// the other fields.
type FileID struct {
	Size      int64
	MtimeNano int64
	CtimeNano int64
	Inode     uint64
	Device    uint64
}

// FileIDOf returns the validity key of the file info names. ok is false when
// info is nil or is not a regular file with a stat that carries ctime.
func FileIDOf(info os.FileInfo) (FileID, bool) {
	if info == nil || !info.Mode().IsRegular() {
		return FileID{}, false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return FileID{}, false
	}
	return FileID{
		Size:      info.Size(),
		MtimeNano: info.ModTime().UnixNano(),
		CtimeNano: ctimeOf(st).UnixNano(),
		Inode:     uint64(st.Ino),
		Device:    uint64(st.Dev),
	}, true
}

// Equal reports that id is the file info names. It does not apply the 2s
// window: a run that already read this path reuses those bytes while the
// key still matches, however new the file is.
func (id FileID) Equal(info os.FileInfo) bool {
	cur, ok := FileIDOf(info)
	return ok && cur == id
}

// Same reports that id is the file info names, and that both mtime and ctime
// are older than the stat-precision window. A file touched inside that
// window is never a match for a digest stored across runs: the stat may
// still be moving.
func (id FileID) Same(info os.FileInfo, now time.Time) bool {
	if !id.Equal(info) {
		return false
	}
	cur, ok := FileIDOf(info)
	if !ok {
		return false
	}
	if now.Sub(info.ModTime()) < StatModTimeCutoff {
		return false
	}
	if now.Sub(time.Unix(0, cur.CtimeNano)) < StatModTimeCutoff {
		return false
	}
	return true
}
