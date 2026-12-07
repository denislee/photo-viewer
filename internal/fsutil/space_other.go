//go:build !unix

package fsutil

import "errors"

// FreeSpace is unsupported on platforms without statfs.
func FreeSpace(string) (uint64, uint64, error) { return 0, 0, errors.ErrUnsupported }
