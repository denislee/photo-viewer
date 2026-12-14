package ui

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/dns/photo-viewer/internal/scan"
)

// waitBackfill polls cond every 10ms for up to 5s. It is the looser sibling of
// waitFor: the backfill is a background pass with its own worker pool and a
// post-pass refresh, so the assertions on it need more headroom.
func waitBackfill(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out after 5s waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// writeBackfillFixture creates a 2024-03-05 date folder under root with n real
// files of distinct sizes and returns their paths. The files must exist: the
// backfill skips rows whose os.Stat fails, and distinct sizes keep the
// quick-hash step out of the way.
func writeBackfillFixture(t *testing.T, root string, names ...string) []string {
	t.Helper()
	dateDir := filepath.Join(root, "2024-03-05")
	if err := os.MkdirAll(dateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	paths := make([]string, len(names))
	for i, name := range names {
		p := filepath.Join(dateDir, name)
		// Distinct sizes, one byte apart: nothing shares a size.
		if err := os.WriteFile(p, make([]byte, i+1), 0o644); err != nil {
			t.Fatal(err)
		}
		paths[i] = p
	}
	return paths
}

// TestCancelledRootScanStillBackfills is the regression guard for the trigger
// in scanDirs: a scan of the whole library root must ask for the backfill even
// when it was cancelled (SelectDir and PreviewDir cancel the startup scan, and
// requiring an uncancelled pass left large libraries without a Cameras group
// for the whole session). The cancelled scan writes no rows, so only the
// "whole library" half of the trigger can fire here.
func TestCancelledRootScanStillBackfills(t *testing.T) {
	root := t.TempDir()
	files := writeBackfillFixture(t, root, "a.jpg", "b.jpg", "c.jpg")

	c := newTestController(t, root, filepath.Join(t.TempDir(), "cache"))
	// One seeded row with camera NULL; the scan itself is cancelled and
	// contributes nothing, so this row is all the backfill can find.
	c.index.ReconcileBatch([]scan.Result{
		diskResult(t, files[0]),
	})

	origCam := cameraProber
	cameraProber = func(string) (string, bool) { return "Cam A", true }
	t.Cleanup(func() { cameraProber = origCam })

	origDate := mediaDateProber
	mediaDateProber = func(string) (time.Time, bool) { return time.Date(2024, 3, 5, 10, 0, 0, 0, time.Local), true }
	t.Cleanup(func() { mediaDateProber = origDate })

	c.EnableBackfill()

	// An already-cancelled context stands in for the user browsing away while
	// the startup scan runs: scanDirs' derived context is cancelled from the
	// first check onward.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c.scanDirs(ctx, []string{root}, true)

	waitBackfill(t, "the seeded row to be counted under Cam A", func() bool {
		counts, err := c.index.CameraCounts("All", true)
		if err != nil {
			t.Fatalf("CameraCounts: %v", err)
		}
		for _, cc := range counts {
			if cc.Model == "Cam A" && cc.Count >= 1 {
				return true
			}
		}
		return false
	})

	// No goroutine may outlive the test: the index and the stubbed probers are
	// torn down by t.Cleanup.
	waitBackfill(t, "the backfill pass to finish", func() bool { return !c.backfillRunning.Load() })
	waitRefreshSettled(t, c)
}

// TestMaybeBackfillQueuesRerun pins the queued-rerun contract: a request that
// arrives while a pass is running must not start a second concurrent pass, and
// must not be lost either — the row it saw (or a row added behind the running
// pass's keyset cursor) still gets probed by a re-run.
func TestMaybeBackfillQueuesRerun(t *testing.T) {
	root := t.TempDir()
	files := writeBackfillFixture(t, root, "a.jpg", "b.jpg")
	a, b := files[0], files[1]

	c := newTestController(t, root, filepath.Join(t.TempDir(), "cache"))
	c.index.ReconcileBatch([]scan.Result{
		diskResult(t, a),
	})

	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	origCam := cameraProber
	cameraProber = func(string) (string, bool) {
		// Block only the first call, so the re-run's probe returns at once.
		once.Do(func() {
			close(entered)
			<-release
		})
		return "Cam A", true
	}
	t.Cleanup(func() { cameraProber = origCam })

	origDate := mediaDateProber
	mediaDateProber = func(string) (time.Time, bool) { return time.Date(2024, 3, 5, 10, 0, 0, 0, time.Local), true }
	t.Cleanup(func() { mediaDateProber = origDate })

	c.EnableBackfill()
	c.maybeBackfill()

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the backfill's first camera probe")
	}

	// b arrives behind the running pass's keyset cursor; asking again must
	// queue a re-run rather than start a concurrent one.
	c.index.ReconcileBatch([]scan.Result{
		diskResult(t, b),
	})
	start := time.Now()
	c.maybeBackfill()
	if !c.backfillRunning.Load() {
		t.Fatal("backfillRunning = false after a request during a running pass")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("maybeBackfill blocked for %s during a running pass; want an immediate return", elapsed)
	}

	close(release)

	waitBackfill(t, "both rows to be probed", func() bool {
		n, err := c.index.CountMissingCamera()
		if err != nil {
			t.Fatalf("CountMissingCamera: %v", err)
		}
		return n == 0
	})
	waitBackfill(t, "the backfill pass(es) to finish", func() bool { return !c.backfillRunning.Load() })
	waitRefreshSettled(t, c)
}

// TestBackfillCameraStepRunsFirst pins the step order inside backfill: the
// camera model goes first because it is the only value the UI shows (the
// sidebar's Cameras group), while the quick hashes and capture dates only save
// work that their users otherwise do on demand.
func TestBackfillCameraStepRunsFirst(t *testing.T) {
	root := t.TempDir()
	files := writeBackfillFixture(t, root, "a.jpg")

	c := newTestController(t, root, filepath.Join(t.TempDir(), "cache"))
	c.index.ReconcileBatch([]scan.Result{
		diskResult(t, files[0]),
	})

	var mu sync.Mutex
	var calls []string
	record := func(what string) {
		mu.Lock()
		calls = append(calls, what)
		mu.Unlock()
	}

	origCam := cameraProber
	cameraProber = func(string) (string, bool) {
		record("camera")
		return "Cam A", true
	}
	t.Cleanup(func() { cameraProber = origCam })

	origDate := mediaDateProber
	mediaDateProber = func(string) (time.Time, bool) {
		record("date")
		return time.Date(2024, 3, 5, 10, 0, 0, 0, time.Local), true
	}
	t.Cleanup(func() { mediaDateProber = origDate })

	if completed := c.backfill(); !completed {
		t.Fatal("backfill reported it did not run to the end")
	}
	// The camera step's stored callback schedules a recount refresh; let it
	// settle before the test's index is closed.
	waitRefreshSettled(t, c)

	mu.Lock()
	got := slices.Clone(calls)
	mu.Unlock()
	if !slices.Contains(got, "date") {
		t.Fatalf("probe calls = %v; want both steps, camera then date", got)
	}
	if got[0] != "camera" {
		t.Errorf("first probe call = %q; want %q (the camera step runs first)", got[0], "camera")
	}
}

// diskResult is p's scan result from its real size and mtime: the backfill
// only stores a value on a row matching the file it probed (CI-2).
func diskResult(t *testing.T, p string) scan.Result {
	t.Helper()
	info, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return scan.Result{Path: p, Type: scan.DetectType(p), Size: info.Size(), ModTime: info.ModTime()}
}
