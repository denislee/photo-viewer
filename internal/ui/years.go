package ui

import (
	"strconv"
	"strings"
)

// LibraryYearViewPrefix marks the sentinel currentDir of one year's grid:
// every indexed entry whose year (its YYYY-MM-DD parent folder, else its
// mtime; see cache.Index.Years) is that year, library-wide. The suffix is the
// decimal year. The sidebar's collapsible Years group lists one such row per
// year. Unlike YearViewPrefix (the date-folder header preview, scoped to the
// sidebar's tree anchor) it ignores the tree anchor.
const LibraryYearViewPrefix = "\x00libyear:"

// LibraryYearDir builds the sentinel for one library-wide year.
func LibraryYearDir(year int) string { return LibraryYearViewPrefix + strconv.Itoa(year) }

// libraryYear returns the year of a library-year sentinel.
func libraryYear(dir string) (int, bool) {
	s, ok := strings.CutPrefix(dir, LibraryYearViewPrefix)
	if !ok {
		return 0, false
	}
	y, err := strconv.Atoi(s)
	return y, err == nil
}

// isLibraryYearDir reports whether dir is a library-year sentinel.
func isLibraryYearDir(dir string) bool { return strings.HasPrefix(dir, LibraryYearViewPrefix) }
