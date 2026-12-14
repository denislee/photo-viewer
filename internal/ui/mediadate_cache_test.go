package ui

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/dns/photo-viewer/internal/scan"
)

// TestFailedMediaDateReadsAreNotCached is the IM-3 regression: when the
// metadata read fails (exiftool not installed yet, a timeout), the prober's
// mtime fallback must not be persisted as the capture date, or the file keeps
// "no capture date" until a Rebuild even after exiftool works. Both callers,
// the idle backfill and the Re-file scan, must leave media_date unset.
func TestFailedMediaDateReadsAreNotCached(t *testing.T) {
	root := t.TempDir()
	dateDir := filepath.Join(root, "2024-03-05")
	if err := os.MkdirAll(dateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	failed := filepath.Join(dateDir, "failed.mov")
	read := filepath.Join(dateDir, "read.jpg")
	for _, p := range []string{failed, read} {
		if err := os.WriteFile(p, []byte(p), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Index the files with their real size and mtime, so a writer that
	// checks the row still matches the probed file (CI-2) accepts them.
	mtime := time.Date(2024, 3, 9, 10, 0, 0, 0, time.Local)
	want := time.Date(2024, 3, 5, 10, 0, 0, 0, time.Local)
	rows := make([]scan.Result, 0, 2)
	for _, p := range []string{failed, read} {
		if err := os.Chtimes(p, mtime, mtime); err != nil {
			t.Fatal(err)
		}
		typ := scan.TypePhoto
		if p == failed {
			typ = scan.TypeVideo
		}
		rows = append(rows, scan.Result{Path: p, Type: typ, Size: int64(len(p)), ModTime: mtime})
	}

	orig := mediaDateProber
	t.Cleanup(func() { mediaDateProber = orig })
	mediaDateProber = func(p string) (time.Time, bool) {
		if p == failed {
			return mtime, false
		}
		return want, true
	}

	t.Run("backfill", func(t *testing.T) {
		c := newTestController(t, root, filepath.Join(t.TempDir(), "cache"))
		c.index.ReconcileBatch(rows)
		c.backfill()
		if _, ok, err := c.index.ProbedMediaDate(failed); err != nil || ok {
			t.Errorf("failed read cached by the backfill: ok=%v err=%v", ok, err)
		}
		if got, ok, err := c.index.ProbedMediaDate(read); err != nil || !ok || !got.Equal(want) {
			t.Errorf("good read: ProbedMediaDate = %v, %v, %v; want %v cached", got, ok, err, want)
		}
	})

	t.Run("refile", func(t *testing.T) {
		idx := loadRefileIndex(t, rows)
		plan, _ := runRefileScan(t, idx, "")
		if _, ok, err := idx.ProbedMediaDate(failed); err != nil || ok {
			t.Errorf("failed read cached by the Re-file scan: ok=%v err=%v", ok, err)
		}
		if _, ok, err := idx.ProbedMediaDate(read); err != nil || !ok {
			t.Errorf("good read not cached by the Re-file scan: ok=%v err=%v", ok, err)
		}
		// Dated only by its file time, the failed file must not be moved.
		for _, g := range plan {
			for _, p := range g.Paths {
				if p == failed {
					t.Errorf("file with a failed date read was planned for a move to %s", g.DestDir)
				}
			}
		}
	})
}
