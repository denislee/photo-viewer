//go:build unix

package fsutil

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// FreeSpace returns the bytes available to unprivileged users and the total
// bytes of the filesystem holding path. Missing parents are walked up until an
// existing directory is found.
func FreeSpace(path string) (avail, total uint64, err error) {
	dir := path
	for {
		if _, serr := os.Stat(dir); serr == nil {
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return 0, 0, err
	}
	avail = uint64(st.Bavail) * uint64(st.Bsize)
	total = uint64(st.Blocks) * uint64(st.Bsize)
	return avail, total, nil
}
