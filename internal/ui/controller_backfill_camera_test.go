package ui

import (
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dns/photo-viewer/internal/cache"
	"github.com/dns/photo-viewer/internal/scan"
)

// TestBackfillFillsCameraModels mirrors TestBackfillFillsMediaDates for the
// camera column: readable files get a model, unreadable and vanished ones stay
// NULL, and the camera view/counts reflect the result.
func TestBackfillFillsCameraModels(t *testing.T) {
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
	gone := filepath.Join(root, "gone.jpg")

	c := newTestController(t, root, filepath.Join(t.TempDir(), "cache"))
	mtime := time.Unix(1_700_000_000, 0)
	// Distinct sizes: the quick-hash step drops rows whose file is gone when
	// they share a size with another row, and gone.jpg must stay NULL here.
	c.index.ReconcileBatch([]scan.Result{
		{Path: a, Type: scan.TypePhoto, Size: 1, ModTime: mtime},
		{Path: b, Type: scan.TypePhoto, Size: 2, ModTime: mtime},
		{Path: gone, Type: scan.TypePhoto, Size: 3, ModTime: mtime},
	})

	origDate := mediaDateProber
	mediaDateProber = func(string) time.Time { return time.Date(2024, 3, 5, 10, 0, 0, 0, time.Local) }
	t.Cleanup(func() { mediaDateProber = origDate })

	origCam := cameraProber
	var calls atomic.Int64
	cameraProber = func(p string) (string, bool) {
		calls.Add(1)
		if p == a {
			return "Canon EOS R5", true
		}
		return "", false // b is unreadable
	}
	t.Cleanup(func() { cameraProber = origCam })

	c.backfill()
	// backfill's camera step schedules an async recount refresh; let it settle
	// so the explicit refresh below is deterministic (and can't outlive the
	// test's index).
	waitRefreshSettled(t, c)

	counts, err := c.index.CameraCounts("All", true)
	if err != nil {
		t.Fatalf("CameraCounts: %v", err)
	}
	want := []cache.CameraCount{{Model: "Canon EOS R5", Count: 1}}
	if !slices.Equal(counts, want) {
		t.Errorf("CameraCounts = %+v, want %+v", counts, want)
	}
	if n, err := c.index.CountMissingCamera(); err != nil {
		t.Fatalf("CountMissingCamera: %v", err)
	} else if n != 2 {
		t.Errorf("CountMissingCamera = %d, want 2 (b unreadable, gone.jpg vanished)", n)
	}
	if n := calls.Load(); n != 2 {
		t.Errorf("cameraProber called %d times, want 2", n)
	}

	// The camera view shows only the probed file, and the sidebar counts gain
	// one row for the model. refreshFromIndex publishes entries only for the
	// active directory.
	c.mu.Lock()
	c.currentDir = CameraDir("Canon EOS R5")
	c.mu.Unlock()
	c.refreshFromIndex(CameraDir("Canon EOS R5"), true)
	if _, _, entries, _ := c.Snapshot(); len(entries) != 1 || entries[0].Path != a {
		t.Errorf("camera view entries = %+v, want just %s", entries, a)
	}
	if got := dirCounts(c)[CameraDir("Canon EOS R5")]; got != 1 {
		t.Errorf("dirCounts[camera] = %d, want 1", got)
	}
}

// TestCameraProbeProgressDuringBackfill checks the seam the sidebar's Cameras
// header reads: while the camera step is blocked inside the prober,
// CameraProbeProgress reports running with the step's total; once the pass
// finishes the progress is cleared again.
func TestCameraProbeProgressDuringBackfill(t *testing.T) {
	root := t.TempDir()
	dateDir := filepath.Join(root, "2024-03-05")
	if err := os.MkdirAll(dateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dateDir, "a.jpg")
	if err := os.WriteFile(p, []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}

	c := newTestController(t, root, filepath.Join(t.TempDir(), "cache"))
	c.index.ReconcileBatch([]scan.Result{
		{Path: p, Type: scan.TypePhoto, Size: 1, ModTime: time.Unix(1_700_000_000, 0)},
	})

	origDate := mediaDateProber
	mediaDateProber = func(string) time.Time { return time.Date(2024, 3, 5, 10, 0, 0, 0, time.Local) }
	t.Cleanup(func() { mediaDateProber = origDate })

	// Block the camera step inside the prober until the test releases it, and
	// signal when it was entered so the progress assertion is race-free.
	entered := make(chan struct{})
	release := make(chan struct{})
	var enterOnce, releaseOnce sync.Once
	origCam := cameraProber
	cameraProber = func(string) (string, bool) {
		enterOnce.Do(func() { close(entered) })
		<-release
		return "Canon EOS R5", true
	}
	t.Cleanup(func() { cameraProber = origCam })

	result := make(chan bool, 1)
	finished := make(chan struct{})
	go func() {
		result <- c.backfill()
		close(finished)
	}()
	// Runs before the global restores above (cleanups are LIFO): unblock the
	// prober and wait for the pass so nothing outlives the test's index.
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(release) })
		select {
		case <-finished:
		case <-time.After(5 * time.Second):
		}
	})

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("backfill never reached the camera prober")
	}

	done, total, running := c.CameraProbeProgress()
	if !running {
		t.Errorf("CameraProbeProgress running = false while the camera step is blocked, want true")
	}
	if total != 1 {
		t.Errorf("CameraProbeProgress total = %d, want 1", total)
	}
	if done != 0 {
		t.Errorf("CameraProbeProgress done = %d before the prober returned, want 0", done)
	}

	releaseOnce.Do(func() { close(release) })

	select {
	case completed := <-result:
		if !completed {
			t.Errorf("backfill returned false, want a completed pass")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("backfill did not finish after the prober was released")
	}
	waitRefreshSettled(t, c)

	if _, _, running := c.CameraProbeProgress(); running {
		t.Errorf("CameraProbeProgress running = true after the camera step finished, want false")
	}
}
