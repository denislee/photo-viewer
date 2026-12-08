package ui

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gioui.org/widget"

	"github.com/dns/photo-viewer/internal/cache"
	"github.com/dns/photo-viewer/internal/face"
	"github.com/dns/photo-viewer/internal/scan"
)

// Regression tests for the 2026-12-08 memory-leak audit items owned by the
// face side of the UI: ML-10, ML-11, U-5 and U-8 (Rebuild keeps favorites).

// TestPushUndoTrimDoesNotPinDropped is ML-11's regression test for the
// count cap: trimming must not leave dropped snapshots reachable from the
// backing array. Negative control: the old `undo[len-maxUndo:]` kept them.
func TestPushUndoTrimDoesNotPinDropped(t *testing.T) {
	var stack []*cache.Undo
	var backing []*cache.Undo
	for k := range maxUndo + 20 {
		stack = pushUndo(stack, cache.NewUndo("op"))
		if k == maxUndo-1 {
			backing = stack[:cap(stack)] // the array the next pushes grow from
		}
	}
	if len(stack) != maxUndo {
		t.Fatalf("stack = %d, want %d", len(stack), maxUndo)
	}
	if cap(stack) > 2*maxUndo {
		t.Errorf("cap = %d: the backing array keeps growing", cap(stack))
	}
	for k, u := range backing {
		if u != nil {
			t.Fatalf("old backing slot %d still pins a snapshot", k)
		}
	}
}

// TestPushUndoCapsBytes is ML-11's size cap: a few huge snapshots trim the
// stack below maxUndo, and the newest is kept even alone over the cap.
// Negative control: the count cap alone kept all three.
func TestPushUndoCapsBytes(t *testing.T) {
	big := func() *cache.Undo { return cache.NewUndo(strings.Repeat("x", maxUndoBytes/3+1)) }
	var stack []*cache.Undo
	for range 3 {
		stack = pushUndo(stack, big())
	}
	if len(stack) != 2 {
		t.Fatalf("stack = %d entries, want 2 under %d bytes", len(stack), maxUndoBytes)
	}
	huge := cache.NewUndo(strings.Repeat("x", maxUndoBytes+1))
	stack = pushUndo(stack, huge)
	if len(stack) != 1 || stack[0] != huge {
		t.Fatalf("stack = %d entries, want only the newest (oversized) one", len(stack))
	}
}

// TestUndoPeoplePopClearsSlot is ML-11's pop half, and the stack is emptied
// by RedetectFaces, after which its face ids are stale. Negative control:
// the popped pointer stayed in its slot and Redetect kept the stack.
func TestUndoPeoplePopClearsSlot(t *testing.T) {
	c := newTestController(t, t.TempDir(), t.TempDir())
	c.faces.mu.Lock()
	c.faces.undo = []*cache.Undo{cache.NewUndo("a"), cache.NewUndo("b")}
	backing := c.faces.undo[:2]
	c.faces.mu.Unlock()
	c.UndoPeople()
	c.faces.mu.Lock()
	popped := backing[1]
	c.faces.mu.Unlock()
	if popped != nil {
		t.Error("the popped undo still sits in the backing array")
	}

	c.RedetectFaces()
	deadline := time.Now().Add(5 * time.Second)
	for c.CanUndoPeople() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if c.CanUndoPeople() {
		t.Error("RedetectFaces kept the undo stack")
	}
}

// TestRegroupFacesDedupes is U-5's regression test: five requests while a
// regroup runs end in at most one more run, and that run happens after the
// last request. Negative control: every request queued a full regroup.
func TestRegroupFacesDedupes(t *testing.T) {
	c := newTestController(t, t.TempDir(), t.TempDir())
	var mu sync.Mutex
	runs := 0
	started := make(chan struct{}, 16)
	release := make(chan struct{})
	orig := regroupRun
	regroupRun = func(c *Controller, ctx context.Context, opt face.RegroupOptions) error {
		mu.Lock()
		runs++
		first := runs == 1
		mu.Unlock()
		started <- struct{}{}
		if first {
			select { // the first run is superseded: cancelled by the next request
			case <-ctx.Done():
			case <-release:
			}
			return ctx.Err()
		}
		return nil
	}
	t.Cleanup(func() { regroupRun = orig })

	c.RegroupFaces()
	<-started
	for range 5 {
		c.RegroupFaces()
	}
	close(release)
	waitRegroupIdle(t, c)
	mu.Lock()
	got := runs
	mu.Unlock()
	if got != 2 {
		t.Fatalf("regroup runs = %d, want 2 (the running one + one pending)", got)
	}
	// A later request starts a fresh run.
	c.RegroupFaces()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("a request after the queue drained did not run")
	}
	waitRegroupIdle(t, c)
}

// waitRegroupIdle waits for the RegroupFaces loop to finish, so no run
// outlives the test's seams and index.
func waitRegroupIdle(t *testing.T, c *Controller) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		c.faces.mu.Lock()
		running := c.faces.regroupRunning
		c.faces.mu.Unlock()
		if !running {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("regroup still running")
}

// TestPeopleSuggestionKeepsCounts is ML-10's snapshot half: the People
// snapshot keeps the suggestion counts, not the suggested faces.
func TestPeopleSuggestionKeepsCounts(t *testing.T) {
	c := newTestController(t, t.TempDir(), t.TempDir())
	pid, err := c.Index().CreatePerson("Ana")
	if err != nil {
		t.Fatal(err)
	}
	orig := peopleSuggestions
	peopleSuggestions = func(*cache.Index) (map[int64][]cache.FaceInfo, error) {
		fs := []cache.FaceInfo{{}, {}, {}}
		fs[0].Path, fs[1].Path, fs[2].Path = "/a.jpg", "/a.jpg", "/b.jpg"
		return map[int64][]cache.FaceInfo{pid: fs}, nil
	}
	t.Cleanup(func() { peopleSuggestions = orig })
	c.bumpPeople()
	s := waitSnapshot(t, c, c.PeopleFull)
	if len(s.Suggestions) != 1 {
		t.Fatalf("suggestions = %+v, want one for Ana", s.Suggestions)
	}
	if got := s.Suggestions[0]; got.FaceCount != 3 || got.Photos != 2 {
		t.Errorf("suggestion = %d faces / %d photos, want 3 / 2", got.FaceCount, got.Photos)
	}
}

// TestReviewCloseReleasesFaces is ML-10's Review half: Close drops the face
// lists and the per-cell clickables and invalidates an in-flight load.
// Negative control: the old Close only cleared the marks.
func TestReviewCloseReleasesFaces(t *testing.T) {
	r := NewReviewView(nil, nil)
	r.Show(ReviewTarget{PersonID: 1, Title: "Ana"})
	fs := make([]cache.FaceInfo, 3)
	r.setFacesForTest(fs, 3)
	r.clicks = make([]*widget.Clickable, 3)
	r.mu.Lock()
	r.loaded = fs
	gen := r.gen
	r.mu.Unlock()
	r.Close()
	r.mu.Lock()
	loaded, newGen := r.loaded, r.gen
	r.mu.Unlock()
	if r.faces != nil || loaded != nil || r.clicks != nil {
		t.Errorf("after Close: faces %d, loaded %d, clicks %d; want all nil", len(r.faces), len(loaded), len(r.clicks))
	}
	if newGen == gen {
		t.Error("Close did not bump gen: an in-flight load would republish")
	}
}

// TestRebuildKeepsFavorites is U-8's end-to-end test: the "Rebuild index"
// button keeps every favorite through the Clear and the rescan. Negative
// control: with Clear deleting every row the favorite was lost.
func TestRebuildKeepsFavorites(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "lib")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	c := newTestController(t, root, filepath.Join(dir, "cache"))
	var results []scan.Result
	for _, name := range []string{"a.jpg", "b.jpg"} {
		p := filepath.Join(root, name)
		writeJPEGWithOrientation(t, p, 16, 16, 1)
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		results = append(results, scan.Result{Path: p, Type: scan.TypePhoto, Size: info.Size(), ModTime: info.ModTime()})
	}
	c.Index().ReconcileBatch(results)
	fav := results[0].Path
	if err := c.Index().SetFavorite(fav, true); err != nil {
		t.Fatal(err)
	}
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
	if err := c.Rebuild(); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for (!sawScan.Load() || reg.Count() > 0 || c.Index().Count() < 2) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := c.Index().Count(); got != 2 {
		t.Fatalf("after Rebuild: Count = %d, want 2", got)
	}
	if !c.Index().IsFavorite(fav) {
		t.Error("Rebuild lost the favorite")
	}
	if c.Index().IsFavorite(results[1].Path) {
		t.Error("Rebuild made a non-favorite a favorite")
	}
}
