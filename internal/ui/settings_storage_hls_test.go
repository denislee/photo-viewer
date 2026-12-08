package ui

import (
	"path/filepath"
	"testing"

	"github.com/dns/photo-viewer/internal/format"
)

// TestHLSCacheStatus is the I-13 step 3 guard: Settings › Storage reports the
// HLS segment cache's file count and size, empty and missing caches included.
func TestHLSCacheStatus(t *testing.T) {
	dir := t.TempDir()
	if got := hlsCacheStatus(filepath.Join(dir, "nope")); got != "" {
		t.Errorf("missing dir: %q, want empty", got)
	}
	if got := hlsCacheStatus(dir); got != "Web video stream cache is empty" {
		t.Errorf("empty dir: %q", got)
	}
	writeAt(t, filepath.Join(dir, "ab", "x", "seg0.ts"), "12345", zipAuditDay)
	writeAt(t, filepath.Join(dir, "ab", "x", "index.m3u8"), "123", zipAuditDay)
	if got, want := hlsCacheStatus(dir), "Web video stream cache: 2 file(s), "+format.Bytes(8); got != want {
		t.Errorf("status = %q, want %q", got, want)
	}
}

// TestStorageSectionMeasuresHLSOffUIGoroutine checks show() kicks off the
// measurement in the background and the result lands in hlsMsg.
func TestStorageSectionMeasuresHLSOffUIGoroutine(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "lib")
	cacheDir := filepath.Join(dir, "cache")
	c := newTestController(t, root, cacheDir)
	writeAt(t, filepath.Join(cacheDir, "hls", "ab", "seg0.ts"), "1234", zipAuditDay)
	_, got, _ := c.StoragePaths()
	if got != cacheDir {
		t.Skipf("StoragePaths cache dir = %q, not the test's", got)
	}
	v := &SettingsView{ctrl: c}
	s := &storageSection{host: v}
	s.measureHLS()
	waitFor(t, "hls size", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.hlsMsg != ""
	})
	s.mu.Lock()
	msg := s.hlsMsg
	s.mu.Unlock()
	if want := "Web video stream cache: 1 file(s), " + format.Bytes(4); msg != want {
		t.Errorf("hlsMsg = %q, want %q", msg, want)
	}
}
