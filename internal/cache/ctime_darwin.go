//go:build darwin

package cache

import (
	"os"
	"syscall"
	"time"
)

// changeTime returns info's inode change time (ctime); see ctime_linux.go.
func changeTime(info os.FileInfo) (time.Time, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return time.Time{}, false
	}
	return time.Unix(st.Ctimespec.Sec, st.Ctimespec.Nsec), true
}
