//go:build darwin || dragonfly || freebsd || netbsd || openbsd

package cache

import (
	"syscall"
	"time"
)

func ctimeOf(st *syscall.Stat_t) time.Time {
	sec, nsec := st.Ctimespec.Unix()
	return time.Unix(sec, nsec)
}
