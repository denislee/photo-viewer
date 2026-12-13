package ui

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/dns/photo-viewer/internal/scan"
)

// TestLibraryYearSentinel pins the library-year sentinel round-trip and the
// rejections that keep it distinct from the tree-scoped YearViewPrefix (and
// from camera sentinels).
func TestLibraryYearSentinel(t *testing.T) {
	dir := LibraryYearDir(2024)
	if y, ok := libraryYear(dir); !ok || y != 2024 {
		t.Errorf("libraryYear(%q) = (%d, %v), want (2024, true)", dir, y, ok)
	}
	if !isLibraryYearDir(dir) {
		t.Errorf("isLibraryYearDir(%q) = false, want true", dir)
	}

	if y, ok := libraryYear(CameraDir("x")); ok {
		t.Errorf("libraryYear(CameraDir(%q)) = (%d, true), want ok=false", "x", y)
	}
	if _, ok := libraryYear(LibraryYearViewPrefix + "abc"); ok {
		t.Errorf("libraryYear(%q) = ok=true, want ok=false", LibraryYearViewPrefix+"abc")
	}
	if isLibraryYearDir(YearViewPrefix + "2024") {
		t.Errorf("isLibraryYearDir(%q) = true, want false", YearViewPrefix+"2024")
	}
}

// TestRefreshLibraryYearView covers the library-wide year view end to end: the
// grid lists exactly that year's entries (whatever their folder), while the
// sidebar counts still carry one row per year, library-wide.
func TestRefreshLibraryYearView(t *testing.T) {
	tmp := t.TempDir()
	root := filepath.Join(tmp, "lib")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	c := newTestController(t, root, filepath.Join(tmp, "cache"))

	a := filepath.Join(root, "2023-05-01", "a.jpg")
	b := filepath.Join(root, "2023-05-01", "b.jpg")
	clip := filepath.Join(root, "2024-06-02", "c.mp4")
	c.index.ReconcileBatch([]scan.Result{
		{Path: a, Type: scan.TypePhoto, Size: 1, ModTime: time.Unix(1000, 0)},
		{Path: b, Type: scan.TypePhoto, Size: 2, ModTime: time.Unix(1000, 0)},
		{Path: clip, Type: scan.TypeVideo, Size: 3, ModTime: time.Unix(1000, 0)},
	})

	c.mu.Lock()
	c.currentDir = LibraryYearDir(2023)
	c.mu.Unlock()
	c.refreshFromIndex(LibraryYearDir(2023), true)

	_, _, entries, _ := c.Snapshot()
	got := make(map[string]bool, len(entries))
	for _, e := range entries {
		got[e.Path] = true
	}
	if len(entries) != 2 || !got[a] || !got[b] {
		t.Fatalf("year view 2023 entries = %+v, want exactly %q and %q", entries, a, b)
	}

	counts, _ := c.DirCountsWithVersion()
	if n := counts[LibraryYearDir(2023)]; n != 2 {
		t.Errorf("counts[%q] = %d, want 2", LibraryYearDir(2023), n)
	}
	if n := counts[LibraryYearDir(2024)]; n != 1 {
		t.Errorf("counts[%q] = %d, want 1", LibraryYearDir(2024), n)
	}

	if title := c.ViewTitle(LibraryYearDir(2023)); title != "Year 2023" {
		t.Errorf("ViewTitle(%q) = %q, want %q", LibraryYearDir(2023), title, "Year 2023")
	}
}
