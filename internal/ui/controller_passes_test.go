package ui

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dns/photo-viewer/internal/cache"
	"github.com/dns/photo-viewer/internal/face"
	"github.com/dns/photo-viewer/internal/scan"
)

// stubSink is a face pipeline that accepts nothing and is always enabled.
type stubSink struct{}

func (stubSink) Enabled() bool                                 { return true }
func (stubSink) SubmitBlocking(context.Context, face.Job) bool { return false }

// stubFacePass swaps the pass's pipeline and per-photo step for the test's
// duration, and counts the passes started.
func stubFacePass(t *testing.T, step func(ctx context.Context, e cache.Entry) (bool, bool)) *atomic.Int64 {
	t.Helper()
	var passes atomic.Int64
	origSink, origStep := facePassSink, faceSubmitEntry
	facePassSink = func(*Controller) faceSink { passes.Add(1); return stubSink{} }
	faceSubmitEntry = func(_ *Controller, ctx context.Context, _ faceSink, e cache.Entry) (bool, bool) {
		return step(ctx, e)
	}
	t.Cleanup(func() { facePassSink, faceSubmitEntry = origSink, origStep })
	return &passes
}

// waitFacePassIdle waits until no detection pass is registered.
func waitFacePassIdle(t *testing.T, c *Controller) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		c.faces.mu.Lock()
		busy := c.faces.pass != nil
		c.faces.mu.Unlock()
		if !busy {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("face pass still running")
}

// TestFacePassPagesCandidates is ML-47's face-pass test: the pass reads its
// candidates a page at a time instead of collecting every stale row first.
// Rows deleted while the pass works on its first photo are never visited, so
// at most one page (1000 rows) was held. Negative control: the pass that
// collected all candidates up front visited all 10k.
func TestFacePassPagesCandidates(t *testing.T) {
	root := t.TempDir()
	c := newTestController(t, root, t.TempDir())
	const n = 10000
	rows := make([]scan.Result, n)
	mtime := time.Unix(1_700_000_000, 0)
	for k := range rows {
		rows[k] = scan.Result{Path: filepath.Join(root, "p"+strconv.Itoa(100000+k)+".jpg"), Type: scan.TypePhoto, Size: 1, ModTime: mtime}
	}
	c.index.ReconcileBatch(rows)

	var visited atomic.Int64
	stubFacePass(t, func(context.Context, cache.Entry) (bool, bool) {
		if visited.Add(1) == 1 {
			// The library shrinks under the pass (a Rebuild's Clear, a
			// delete): a paged pass stops at the end of its current page.
			if err := c.index.Clear(); err != nil {
				t.Error(err)
			}
		}
		return false, false
	})
	if !c.detectFaces(context.Background()) {
		t.Fatal("detectFaces reported a cancelled pass")
	}
	if got := visited.Load(); got > 1000 {
		t.Fatalf("face pass visited %d rows after the index was emptied under it; want <= 1000 (one page)", got)
	}
}

// TestBackfillPagesMissingDates is ML-47's backfill test: the media-date
// backfill reads 500 paths at a time. Negative control: the whole list was
// read up front, so all 1200 rows were probed after the index was emptied.
func TestBackfillPagesMissingDates(t *testing.T) {
	root := t.TempDir()
	c := newTestController(t, root, t.TempDir())
	const n = 1200
	rows := make([]scan.Result, n)
	mtime := time.Unix(1_700_000_000, 0)
	for k := range rows {
		p := filepath.Join(root, "p"+strconv.Itoa(100000+k)+".jpg")
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		rows[k] = scan.Result{Path: p, Type: scan.TypePhoto, Size: 1, ModTime: mtime}
	}
	c.index.ReconcileBatch(rows)

	var calls atomic.Int64
	var once sync.Once
	orig := mediaDateProber
	mediaDateProber = func(string) (time.Time, bool) {
		calls.Add(1)
		once.Do(func() {
			if err := c.index.Clear(); err != nil {
				t.Error(err)
			}
		})
		return mtime, true
	}
	t.Cleanup(func() { mediaDateProber = orig })

	c.backfill()
	if got := calls.Load(); got > 500 {
		t.Fatalf("backfill probed %d paths after the index was emptied; want <= 500 (one page)", got)
	}
}

// TestDetectFacesCoalesces is B-3's regression test: a DetectFaces request
// (a completed SelectDir scan, a restore, an import) while a pass runs does
// not cancel and restart it; it is remembered and runs once after the pass.
// Negative control: each request cancelled the running pass and started a
// new one (4 passes, the first cancelled).
func TestDetectFacesCoalesces(t *testing.T) {
	root := t.TempDir()
	c := newTestController(t, root, t.TempDir())
	c.index.ReconcileBatch([]scan.Result{{Path: filepath.Join(root, "a.jpg"), Type: scan.TypePhoto, Size: 1, ModTime: time.Unix(1_700_000_000, 0)}})

	started := make(chan struct{}, 16)
	release := make(chan struct{})
	var cancelled atomic.Bool
	var first atomic.Bool
	first.Store(true)
	passes := stubFacePass(t, func(ctx context.Context, _ cache.Entry) (bool, bool) {
		started <- struct{}{}
		if first.CompareAndSwap(true, false) {
			select {
			case <-release:
			case <-ctx.Done():
				cancelled.Store(true)
			}
		}
		return false, false
	})

	c.DetectFaces()
	<-started
	for range 3 {
		c.DetectFaces()
	}
	time.Sleep(50 * time.Millisecond) // let a (wrong) restart land
	close(release)
	waitFacePassIdle(t, c)
	if cancelled.Load() {
		t.Error("a DetectFaces request cancelled the running pass")
	}
	if got := passes.Load(); got != 2 {
		t.Errorf("passes = %d, want 2 (the running one + one coalesced re-run)", got)
	}
}

// TestIndexImportedCoalesces is ML-57's regression test: flushes that arrive
// while an import's index scan runs are merged into one follow-up scan of
// every pending dir, instead of one concurrent scan each. Negative control:
// 5 concurrent scans.
func TestIndexImportedCoalesces(t *testing.T) {
	root := t.TempDir()
	c := newTestController(t, root, t.TempDir())
	var mu sync.Mutex
	var calls [][]string
	active, maxActive := 0, 0
	started := make(chan struct{}, 16)
	release := make(chan struct{})
	orig := importScan
	importScan = func(_ *Controller, ctx context.Context, dirs []string) {
		mu.Lock()
		calls = append(calls, slices.Clone(dirs))
		active++
		maxActive = max(maxActive, active)
		first := len(calls) == 1
		mu.Unlock()
		started <- struct{}{}
		if first {
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
		mu.Lock()
		active--
		mu.Unlock()
	}
	t.Cleanup(func() { importScan = orig })

	dir := func(k int) string { return filepath.Join(root, "Imported", "2024-03-0"+strconv.Itoa(k)) }
	c.IndexImported(root, []string{dir(1)}, nil, false)
	<-started
	for k := 2; k <= 5; k++ {
		c.IndexImported(root, []string{dir(k)}, nil, false)
	}
	time.Sleep(50 * time.Millisecond) // let (wrong) concurrent scans start
	close(release)
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		done := active == 0 && len(calls) >= 2
		mu.Unlock()
		if done || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if maxActive != 1 {
		t.Errorf("max concurrent import scans = %d, want 1", maxActive)
	}
	if len(calls) != 2 {
		t.Fatalf("import scans = %d (%v), want 2", len(calls), calls)
	}
	if want := []string{dir(2), dir(3), dir(4), dir(5)}; !slices.Equal(calls[1], want) {
		t.Errorf("coalesced scan dirs = %v, want %v", calls[1], want)
	}
}

// waitProcessesIdle waits for a Rebuild's rescan to leave the process bar,
// so it does not outlive the test's index.
func waitProcessesIdle(t *testing.T, reg *ProcessRegistry, sawScan *atomic.Bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for (!sawScan.Load() || reg.Count() > 0) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)
}

func scanRegistry(c *Controller) (*ProcessRegistry, *atomic.Bool) {
	var reg *ProcessRegistry
	var sawScan atomic.Bool
	reg = NewProcessRegistry(func() {
		for _, s := range reg.Snapshot() {
			if s.Kind == ProcScan {
				sawScan.Store(true)
			}
		}
	})
	c.SetProcessRegistry(reg)
	return reg, &sawScan
}

// TestRebuildStopsImportIndexing is B-4's (and ML-57's) import half: Rebuild
// cancels a running import index scan and waits for it before wiping the
// index. Negative control: the scan ran under context.Background, so it was
// still running when Rebuild returned.
func TestRebuildStopsImportIndexing(t *testing.T) {
	root := t.TempDir()
	c := newTestController(t, root, t.TempDir())
	reg, sawScan := scanRegistry(c)
	started := make(chan struct{}, 4)
	release := make(chan struct{})
	var exited atomic.Bool
	orig := importScan
	importScan = func(_ *Controller, ctx context.Context, _ []string) {
		started <- struct{}{}
		select {
		case <-ctx.Done():
			time.Sleep(20 * time.Millisecond) // a scan's last batch commits
		case <-release:
		}
		exited.Store(true)
	}
	t.Cleanup(func() { importScan = orig })

	c.IndexImported(root, []string{filepath.Join(root, "Imported", "2024-03-05")}, nil, false)
	<-started
	if err := c.Rebuild(); err != nil {
		t.Fatal(err)
	}
	if !exited.Load() {
		t.Error("Rebuild returned with an import index scan still running")
	}
	close(release)
	waitProcessesIdle(t, reg, sawScan)
}

// TestRebuildStopsRegroup is B-4's regroup half: Rebuild cancels a running
// Regroup and waits for it before wiping the index. Negative control: the
// regroup was not cancelled, so it was still running when Rebuild returned.
func TestRebuildStopsRegroup(t *testing.T) {
	root := t.TempDir()
	c := newTestController(t, root, t.TempDir())
	reg, sawScan := scanRegistry(c)
	started := make(chan struct{}, 4)
	release := make(chan struct{})
	var exited atomic.Bool
	var first atomic.Bool
	first.Store(true)
	orig := regroupRun
	regroupRun = func(_ *Controller, ctx context.Context, _ face.RegroupOptions) error {
		if !first.CompareAndSwap(true, false) {
			return nil // the Rebuild's own regroup, if any
		}
		started <- struct{}{}
		select {
		case <-ctx.Done():
			time.Sleep(20 * time.Millisecond) // ReplaceClusters commits
		case <-release:
		}
		exited.Store(true)
		return ctx.Err()
	}
	t.Cleanup(func() { regroupRun = orig })

	c.RegroupFaces()
	<-started
	if err := c.Rebuild(); err != nil {
		t.Fatal(err)
	}
	if !exited.Load() {
		t.Error("Rebuild returned with a regroup still running")
	}
	close(release)
	waitRegroupIdle(t, c)
	waitProcessesIdle(t, reg, sawScan)
}
