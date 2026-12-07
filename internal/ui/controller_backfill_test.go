package ui

import (
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dns/photo-viewer/internal/scan"
)

func TestBackfillFillsMediaDates(t *testing.T) {
	root := t.TempDir()
	dateDir := filepath.Join(root, "2024-03-05")
	if err := os.MkdirAll(dateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	a := filepath.Join(dateDir, "a.jpg")
	b := filepath.Join(dateDir, "b.jpg")
	if err := os.WriteFile(a, []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(b, []byte("b"), 0o644); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(root, "gone.jpg")

	c := newTestController(t, root, filepath.Join(t.TempDir(), "cache"))
	mtime := time.Unix(1_700_000_000, 0)
	c.index.ReconcileBatch([]scan.Result{
		{Path: a, Type: scan.TypePhoto, Size: 1, ModTime: mtime},
		{Path: b, Type: scan.TypePhoto, Size: 1, ModTime: mtime},
		{Path: missing, Type: scan.TypePhoto, Size: 1, ModTime: mtime},
	})

	want := time.Date(2024, 3, 5, 10, 0, 0, 0, time.Local)
	orig := mediaDateProber
	var calls atomic.Int64
	mediaDateProber = func(string) time.Time {
		calls.Add(1)
		return want
	}
	t.Cleanup(func() { mediaDateProber = orig })

	c.backfill()

	got, ok, err := c.index.ProbedMediaDate(a)
	if err != nil {
		t.Fatalf("ProbedMediaDate(%s): %v", a, err)
	}
	if !ok || !got.Equal(want) {
		t.Errorf("ProbedMediaDate(%s) = %v, %v; want %v, true", a, got, ok, want)
	}
	if _, ok, err := c.index.ProbedMediaDate(missing); err != nil {
		t.Fatalf("ProbedMediaDate(%s): %v", missing, err)
	} else if ok {
		t.Errorf("ProbedMediaDate(%s) reported ok=true for a vanished file", missing)
	}
	if n := calls.Load(); n != 2 {
		t.Errorf("mediaDateProber called %d times, want 2", n)
	}
}

func TestMaybeBackfillOffByDefault(t *testing.T) {
	root := t.TempDir()
	c := newTestController(t, root, filepath.Join(t.TempDir(), "cache"))
	c.maybeBackfill()
	if c.backfillRunning.Load() {
		t.Fatal("backfillRunning = true after maybeBackfill with backfill off")
	}
}
