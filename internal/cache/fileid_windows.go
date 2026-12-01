//go:build windows

package cache

import (
	"syscall"
	"time"
)

func ctimeOf(st *syscall.Stat_t) time.Time {
	return time.Unix(0, st.Ctim.Nanoseconds())
}
