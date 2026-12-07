//go:build !linux

package fsutil

// DropCache is a no-op on platforms without a page-cache hint.
func DropCache(string) error { return nil }
