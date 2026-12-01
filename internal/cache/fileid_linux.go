//go:build linux

package cache

import (
	"syscall"
	"time"
)

func ctimeOf(st *syscall.Stat_t) time.Time {
	sec, nsec := st.Ctim.Unix()
	return time.Unix(sec, nsec)
}
