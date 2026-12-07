//go:build linux

package fsutil

import (
	"os"

	"golang.org/x/sys/unix"
)

// DropCache asks the kernel to drop path's pages from the page cache, so a
// later read comes from the device instead of caching hiding a bad copy.
func DropCache(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	err = unix.Fadvise(int(f.Fd()), 0, 0, unix.FADV_DONTNEED)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}
