//go:build linux

package cache

import (
	"os"
	"syscall"
	"time"
)

// changeTime returns info's inode change time (ctime), which a rename and a
// create both move to "now" — unlike the mtime, which renditions carry as
// their source's stamp (TC-02).
func changeTime(info os.FileInfo) (time.Time, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return time.Time{}, false
	}
	return time.Unix(st.Ctim.Sec, st.Ctim.Nsec), true
}
