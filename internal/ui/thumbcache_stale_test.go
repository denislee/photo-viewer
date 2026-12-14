package ui

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/dns/photo-viewer/internal/cache"
	"github.com/dns/photo-viewer/internal/scan"
)

// TestThumbCacheNoticesChangedFile is the UR-1 guard: a ready thumbnail made
// from one version of a file is not served for a request carrying the file's
// new mtime/size (edited in place, or a different file under a reused name);
// the new picture is decoded instead.
func TestThumbCacheNoticesChangedFile(t *testing.T) {
	store, err := cache.NewThumbStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(t.TempDir(), "IMG_0001.jpg")
	entry := func() cache.Entry {
		info, err := os.Stat(src)
		if err != nil {
			t.Fatal(err)
		}
		return cache.Entry{Path: src, Type: scan.TypePhoto, ThumbID: cache.ThumbIDFor(src), Size: info.Size(), ModTime: info.ModTime()}
	}
	waitSize := func(tc *thumbCache, e cache.Entry, w, h int) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			tc.BeginFrame()
			if _, sz, ok := tc.Get(e); ok && sz.X == w && sz.Y == h {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		_, sz, ok := tc.Get(e)
		t.Fatalf("thumbnail is %v (ready=%v), want %dx%d", sz, ok, w, h)
	}

	writeJPEGWithOrientation(t, src, 64, 48, 1)
	tc := newThumbCache(store, func() {})
	waitSize(tc, entry(), 64, 48)

	// A different photo lands under the same name, with another mtime.
	writeJPEGWithOrientation(t, src, 40, 30, 1)
	later := time.Now().Add(time.Hour).Truncate(time.Second)
	if err := os.Chtimes(src, later, later); err != nil {
		t.Fatal(err)
	}
	waitSize(tc, entry(), 40, 30)
	if _, sz, ok := tc.peek(entry(), tierSmall); !ok || sz.X != 40 {
		t.Fatalf("peek = %v ready=%v, want the new 40x30 thumbnail", sz, ok)
	}
}

// TestViewerMetaMemoKeyedOnMtime is UR-1's viewer half: the dimensions and
// info memos are keyed on path + mtime, so a changed file is read again
// instead of showing the old file's values.
func TestViewerMetaMemoKeyedOnMtime(t *testing.T) {
	old := cache.Entry{Path: "/lib/2026-12-01/IMG_0001.jpg", Type: scan.TypePhoto, ModTime: time.Unix(1700000000, 0)}
	v := &Viewer{}
	v.info.set(viewerMetaKey(old), cachedInfo{Camera: "Old camera"})
	v.dims.set(viewerMetaKey(old), "10 × 10")
	if got := v.mediaInfoFor(old); got.Camera != "Old camera" {
		t.Fatalf("memo miss for the same version: %+v", got)
	}
	changed := old
	changed.ModTime = old.ModTime.Add(time.Minute)
	if got := v.mediaInfoFor(changed); got.Camera == "Old camera" {
		t.Fatal("info memo served the old file's values for a changed file")
	}
	if got := v.dimensionsFor(changed); got == "10 × 10" {
		t.Fatal("dimensions memo served the old file's size for a changed file")
	}
	if viewerMetaPath(viewerMetaKey(changed)) != changed.Path {
		t.Fatalf("viewerMetaPath(%q) lost the path", viewerMetaKey(changed))
	}
}
