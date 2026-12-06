package ui

import (
	"os"
	"slices"

	"github.com/dns/photo-viewer/internal/cache"
)

// fileExists reports whether path is on disk. A var so tests can fake the
// filesystem.
var fileExists = func(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// dropMissing removes the entries whose file no longer exists, in place. The
// Favorites view lists rows straight from the index, which keeps a favorite's
// row after its file is moved or deleted outside the app (or its drive is
// unmounted); showing those would offer files that cannot be opened.
func dropMissing(entries []cache.Entry) []cache.Entry {
	return slices.DeleteFunc(entries, func(e cache.Entry) bool { return !fileExists(e.Path) })
}
