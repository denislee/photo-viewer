package ui

import (
	"fmt"
	"image"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"gioui.org/op/paint"

	"github.com/dns/photo-viewer/internal/cache"
	"github.com/dns/photo-viewer/internal/scan"
	"github.com/dns/photo-viewer/internal/video"
)

// memEntries returns n photo entries with distinct paths.
func memEntries(n int) []cache.Entry {
	es := make([]cache.Entry, n)
	for i := range es {
		es[i] = cache.Entry{Path: fmt.Sprintf("/mem/%d.jpg", i), Type: scan.TypePhoto, ModTime: time.Unix(1700000000, 0)}
	}
	return es
}

// memDecode is a w×h decode.
func memDecode(w, h int) decodedImage {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	return decodedImage{op: paint.NewImageOp(img), sz: image.Pt(w, h)}
}

// recentBytes sums the recent cache's pixel bytes.
func recentBytes(v *Viewer) int {
	v.recentMu.Lock()
	defer v.recentMu.Unlock()
	n := 0
	for _, r := range v.recent {
		n += r.bytes()
	}
	return n
}

// TestViewerRecentByteBudget covers ML-06: the recent cache is capped by pixel
// bytes as well as by count, and never evicts the current image, even when it
// alone exceeds the budget.
func TestViewerRecentByteBudget(t *testing.T) {
	orig := viewerRecentBudget
	viewerRecentBudget = 3 * 100 * 100 * 4 // three 100x100 decodes
	t.Cleanup(func() { viewerRecentBudget = orig })

	es := memEntries(5)
	v := &Viewer{}
	v.entries = es
	v.Index = 0
	v.syncIndex()
	v.init()
	for i := range es {
		v.cachePut(es[i], memDecode(100, 100))
	}
	if got := recentBytes(v); got > viewerRecentBudget {
		t.Fatalf("recent cache holds %d bytes, budget %d", got, viewerRecentBudget)
	}
	if !v.cacheHas(es[0].Path) {
		t.Fatal("the current image was evicted")
	}

	// A current image larger than the whole budget stays; the rest go.
	big := memEntries(1)[0]
	big.Path = "/mem/big.jpg"
	v.entries = append(v.entries, big)
	v.Index = len(v.entries) - 1
	v.syncIndex()
	v.cachePut(big, memDecode(400, 400))
	if !v.cacheHas(big.Path) {
		t.Fatal("an over-budget current image was evicted")
	}
	v.recentMu.Lock()
	n := len(v.recent)
	v.recentMu.Unlock()
	if n != 1 {
		t.Fatalf("recent holds %d images next to an over-budget current one, want 1", n)
	}
}

// TestViewerRecentEvictionClearsTail covers ML-06 (MEM-UI-02): evicting past
// viewerRecentCap must not leave the evicted image reachable from the backing
// array's spare slot.
func TestViewerRecentEvictionClearsTail(t *testing.T) {
	es := memEntries(viewerRecentCap + 3)
	v := &Viewer{}
	v.init()
	for i := range es {
		v.cachePut(es[i], memDecode(2, 2))
	}
	v.recentMu.Lock()
	defer v.recentMu.Unlock()
	if len(v.recent) != viewerRecentCap {
		t.Fatalf("len(recent) = %d, want %d", len(v.recent), viewerRecentCap)
	}
	for i, r := range v.recent[len(v.recent):cap(v.recent)] {
		if r.path != "" || r.op != (paint.ImageOp{}) {
			t.Fatalf("spare slot %d still holds %q", len(v.recent)+i, r.path)
		}
	}
}

// TestViewerCloseTrimsRecentAndEntries covers ML-06 and ML-17: Close keeps
// only the current image's fit-size decode and lets go of the entries slice.
func TestViewerCloseTrimsRecentAndEntries(t *testing.T) {
	es := memEntries(4)
	v := &Viewer{}
	v.Show(es, 1)
	for i := range es {
		v.cachePut(es[i], memDecode(10, 10))
	}
	v.Close()
	if v.entries != nil || v.entriesOwned {
		t.Fatalf("Close kept %d entries (owned %v)", len(v.entries), v.entriesOwned)
	}
	v.recentMu.Lock()
	var paths []string
	for _, r := range v.recent {
		paths = append(paths, r.path)
	}
	v.recentMu.Unlock()
	if len(paths) != 1 || paths[0] != es[1].Path {
		t.Fatalf("recent after Close = %v, want only the current %s", paths, es[1].Path)
	}

	// A zoom-size decode of the current image is dropped too.
	v.Show(es, 2)
	v.cachePutZoom(es[2], memDecode(40, 40), true, false)
	v.Close()
	if v.cacheHas(es[2].Path) {
		t.Fatal("Close kept the zoom-size decode of the current image")
	}
}

// TestViewerZoomResetSwapsDecode covers ML-06: a zoom-size decode is replaced
// by the fit-size one once the zoom is reset, but a late prefetch still can't
// replace it.
func TestViewerZoomResetSwapsDecode(t *testing.T) {
	es := memEntries(1)
	e := es[0]
	v := &Viewer{}
	v.Show(es, 0)
	v.setTarget(image.Pt(100, 100))
	v.cachePutZoom(e, memDecode(400, 400), true, false)

	v.cachePut(e, memDecode(100, 100)) // a late prefetch
	if r, _ := v.cacheGet(e); r.sz != image.Pt(400, 400) {
		t.Fatalf("a prefetch replaced the zoom decode: %v", r.sz)
	}

	// Unzoomed, imageFor keeps showing the zoom decode and starts the fit one.
	v.ResetZoom()
	if _, sz, ok := v.imageFor(e, nil, image.Pt(100, 100)); !ok || sz != image.Pt(400, 400) {
		t.Fatalf("imageFor = %v, %v; want the cached 400x400", sz, ok)
	}
	if v.loadingPath != e.Path || v.loadingTarget != image.Pt(100, 100) {
		t.Fatalf("no fit-size decode started (loading %q at %v)", v.loadingPath, v.loadingTarget)
	}
	v.cancelLoading()

	v.cachePutZoom(e, memDecode(100, 100), false, true) // the fit decode lands
	r, _ := v.cacheGet(e)
	if r.sz != image.Pt(100, 100) || r.zoomed {
		t.Fatalf("after the fit decode: %v zoomed=%v, want 100x100 unzoomed", r.sz, r.zoomed)
	}
}

// TestPreloadSkippedAfterNavigation covers ML-09: a preload goroutine whose
// generation was retired by Close or a step to a photo must not Load.
func TestPreloadSkippedAfterNavigation(t *testing.T) {
	v := &Viewer{}
	clip := cache.Entry{Path: "/v/clip.mp4", Type: scan.TypeVideo}
	photo := cache.Entry{Path: "/v/a.jpg", Type: scan.TypePhoto}
	v.entries = []cache.Entry{clip, photo}

	gen := v.bumpVideoGen()
	if !v.loadIfCurrent(nil, clip.Path, gen) {
		t.Fatal("a current preload was refused")
	}
	v.Index = 1 // stepped onto the photo
	v.stopVideoIfRunning()
	if v.loadIfCurrent(nil, clip.Path, gen) {
		t.Fatal("a preload loaded after stepping to a photo")
	}
	gen = v.bumpVideoGen()
	v.Close()
	if v.loadIfCurrent(nil, clip.Path, gen) {
		t.Fatal("a preload loaded after Close")
	}
}

// TestIdleCloseRespectsGeneration covers ML-02 #2: the idle timer tears the
// player down only if the viewer wasn't reopened, and clears the "tried"
// state so the next video builds a fresh player.
func TestIdleCloseRespectsGeneration(t *testing.T) {
	v := &Viewer{}
	v.playerTried = true
	gen := v.bumpVideoGen()
	v.bumpVideoGen() // reopened
	v.closePlayerIf(gen)
	if !v.playerTried {
		t.Fatal("a stale idle timer reset the player")
	}
	v.closePlayerIf(v.bumpVideoGen())
	if v.playerTried {
		t.Fatal("the idle close did not reset the player")
	}
}

// slowRealPlayer makes newPlayer build a real libmpv player once release is
// closed; it skips without PV_CROP_VIDEO.
func slowRealPlayer(t *testing.T) (clip string, entered, release chan struct{}) {
	t.Helper()
	clip = os.Getenv("PV_CROP_VIDEO")
	if clip == "" {
		t.Skip("set PV_CROP_VIDEO to a video file (make test-video does)")
	}
	entered, release = make(chan struct{}), make(chan struct{})
	orig := newPlayer
	newPlayer = func(inv func()) (*video.Player, error) {
		close(entered)
		<-release
		return video.New(inv)
	}
	t.Cleanup(func() { newPlayer = orig })
	return clip, entered, release
}

// TestPreloadAfterCloseDoesNotPlay is ML-09 against a real player: Esc while
// the first player is still being built must not leave the clip playing.
func TestPreloadAfterCloseDoesNotPlay(t *testing.T) {
	clip, entered, release := slowRealPlayer(t)
	v := &Viewer{}
	v.Show([]cache.Entry{{Path: clip, Type: scan.TypeVideo}}, 0)
	<-entered
	v.Close()
	close(release)
	var p *video.Player
	for deadline := time.Now().Add(5 * time.Second); p == nil && time.Now().Before(deadline); {
		time.Sleep(5 * time.Millisecond)
		p = v.player.Load()
	}
	if p == nil {
		t.Skip("no libmpv player in this environment")
	}
	t.Cleanup(v.Shutdown)
	time.Sleep(50 * time.Millisecond) // let a late Load land, if any
	if cur := p.Current(); cur != "" {
		t.Fatalf("player loaded %q after the viewer closed", cur)
	}
}

// TestPlayerIdleCloseAndShutdown is ML-02 #2 / I-19 against a real player:
// the player is closed once the viewer stays closed, rebuilt on the next
// video, and Shutdown closes it for good.
func TestPlayerIdleCloseAndShutdown(t *testing.T) {
	clip, entered, release := slowRealPlayer(t)
	close(release)
	orig := viewerPlayerIdleClose
	viewerPlayerIdleClose = 20 * time.Millisecond
	t.Cleanup(func() { viewerPlayerIdleClose = orig })

	v := &Viewer{}
	es := []cache.Entry{{Path: clip, Type: scan.TypeVideo}}
	v.Show(es, 0)
	<-entered
	waitPlayer := func() *video.Player {
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
			if p := v.player.Load(); p != nil && p.Current() == clip {
				return p
			}
			time.Sleep(5 * time.Millisecond)
		}
		return nil
	}
	if waitPlayer() == nil {
		t.Skip("no libmpv player in this environment")
	}
	v.Close()
	for deadline := time.Now().Add(5 * time.Second); v.player.Load() != nil; {
		if time.Now().After(deadline) {
			t.Fatal("the idle player was never closed")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Reopening builds a new player (the constructor stub is spent, so
	// restore the real one).
	newPlayer = video.New
	v.Show(es, 0)
	p := waitPlayer()
	if p == nil {
		t.Fatal("no player after reopening on a video")
	}
	v.Shutdown()
	if v.player.Load() != nil {
		t.Fatal("Shutdown left the player in place")
	}
	if err := p.Load(clip); err == nil {
		t.Fatal("the player still loads files after Shutdown")
	}
}

// lockedRecentPaths lists the recent cache's paths, MRU first.
func lockedRecentPaths(v *Viewer) []string {
	v.recentMu.Lock()
	defer v.recentMu.Unlock()
	return recentPaths(v.recent)
}

// TestViewerWarmWhileClosedKeepsTwo covers ML-39: with the viewer closed,
// each grid selection's warm-up decode replaces the previous one instead of
// refilling the cache Close trimmed, so it holds at most the current image and
// the latest warm decode.
func TestViewerWarmWhileClosedKeepsTwo(t *testing.T) {
	es := memEntries(9)
	v := &Viewer{}
	v.Show(es[:2], 0)
	v.cachePut(es[0], memDecode(10, 10))
	v.Close()
	for _, e := range es[2:] {
		v.Warm(e)
		v.cachePut(e, memDecode(10, 10)) // its warm decode lands
	}
	paths := lockedRecentPaths(v)
	if len(paths) > 2 || !v.cacheHas(es[0].Path) || !v.cacheHas(es[8].Path) {
		t.Fatalf("recent after 7 warm-ups with the viewer closed = %v, want only %s and %s",
			paths, es[0].Path, es[8].Path)
	}

	// With the viewer open, Warm leaves the cache alone.
	v.Show(es, 0)
	v.cachePut(es[1], memDecode(10, 10))
	v.Warm(es[2])
	if !v.cacheHas(es[1].Path) || !v.cacheHas(es[8].Path) {
		t.Fatalf("Warm trimmed the cache of the open viewer: %v", lockedRecentPaths(v))
	}
}

// TestZoomDecodeFlaggedOnWideArea covers ML-43: a zoom decode larger than the
// fitted area is flagged zoomed even when it is not twice its size (zoom
// decodes are capped at viewerMaxPreviewSide, so on a 1440p window they never
// were), so Close drops it instead of keeping it.
func TestZoomDecodeFlaggedOnWideArea(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wide.jpg")
	writeJPEGWithOrientation(t, path, 1200, 800, 1)
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	e := cache.Entry{Path: path, Type: scan.TypePhoto, ModTime: fi.ModTime(), Size: fi.Size()}
	v := &Viewer{}
	v.Show([]cache.Entry{e}, 0)
	v.setTarget(image.Pt(600, 400))
	v.kickDecode(e, image.Pt(1200, 800), 0)
	for deadline := time.Now().Add(10 * time.Second); !v.cacheHas(path); {
		if time.Now().After(deadline) {
			t.Fatal("the zoom decode never landed")
		}
		time.Sleep(5 * time.Millisecond)
	}
	v.recentMu.Lock()
	r := v.recent[0]
	v.recentMu.Unlock()
	if r.sz != image.Pt(1200, 800) || !r.zoomed {
		t.Fatalf("zoom decode %v zoomed=%v, want 1200x800 flagged zoomed", r.sz, r.zoomed)
	}
	v.Close()
	if got, fit := recentBytes(v), 600*400*4; got > fit {
		t.Fatalf("Close kept %d bytes of zoom decode, more than a %d-byte fit decode", got, fit)
	}
}

// countingRealPlayer makes newPlayer count its calls and build a real libmpv
// player (no clip needed).
func countingRealPlayer(t *testing.T) *atomic.Int32 {
	t.Helper()
	var builds atomic.Int32
	orig := newPlayer
	newPlayer = func(inv func()) (*video.Player, error) {
		builds.Add(1)
		return video.New(inv)
	}
	t.Cleanup(func() { newPlayer = orig })
	return &builds
}

// TestCloseRacingPreloadClosesPlayer covers ML-44: Close landing before the
// preload goroutine has even started (Enter + Esc in one event batch) must
// still arm the idle timer, and no player may be left alive after it fires.
// GOMAXPROCS(1) keeps the goroutine from running until the test yields.
func TestCloseRacingPreloadClosesPlayer(t *testing.T) {
	countingRealPlayer(t)
	orig := viewerPlayerIdleClose
	viewerPlayerIdleClose = 20 * time.Millisecond
	t.Cleanup(func() { viewerPlayerIdleClose = orig })

	v := &Viewer{}
	t.Cleanup(v.Shutdown)
	prev := runtime.GOMAXPROCS(1)
	v.Show([]cache.Entry{{Path: "/v/clip.mp4", Type: scan.TypeVideo}}, 0)
	v.Close()
	armed := v.idleTimer != nil
	runtime.GOMAXPROCS(prev)

	time.Sleep(time.Second) // a libmpv init plus the idle close
	if !armed {
		t.Error("Close armed no idle timer while a preload was pending")
	}
	if v.player.Load() != nil {
		t.Fatal("a player built after Close is still alive after the idle close")
	}
}

// TestShutdownBeforePreloadBuildsNoPlayer covers B-17: a preload goroutine
// that had not started when Shutdown ran must not build a player during exit.
func TestShutdownBeforePreloadBuildsNoPlayer(t *testing.T) {
	builds := countingRealPlayer(t)
	v := &Viewer{}
	prev := runtime.GOMAXPROCS(1)
	v.Show([]cache.Entry{{Path: "/v/clip.mp4", Type: scan.TypeVideo}}, 0)
	v.Shutdown()
	runtime.GOMAXPROCS(prev)

	time.Sleep(500 * time.Millisecond)
	if p := v.player.Load(); p != nil {
		p.Close()
		t.Fatal("a player was built after Shutdown")
	}
	if n := builds.Load(); n != 0 {
		t.Fatalf("newPlayer ran %d times after Shutdown", n)
	}
}
