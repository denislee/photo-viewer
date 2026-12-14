package ui

import (
	"container/list"
	"context"
	"image"
	"image/color"
	"image/jpeg"
	"os"
	"sync"
	"time"

	"gioui.org/layout"
	"gioui.org/op/clip"
	"gioui.org/op/paint"

	"github.com/dns/photo-viewer/internal/cache"
	"github.com/dns/photo-viewer/internal/face"
)

// avatarCache loads face-crop avatars (face.EnsureThumbs crops from the
// photo's grid thumbnail into <cacheDir>/faces/) off the UI goroutine and
// keeps the decoded ops in a small LRU keyed by face id. Face ids are never
// reused (AUTOINCREMENT), so a cached crop can't show the wrong face after a
// re-detection.
type avatarCache struct {
	idx        *cache.Index
	store      *cache.ThumbStore
	cacheDir   string
	invalidate func()

	mu      sync.Mutex
	items   map[int64]*list.Element
	lru     *list.List
	pending map[int64]bool
	// failed holds when a load last failed; it is retried after
	// avatarRetryAfter, since a miss is often transient (an entry not yet
	// re-indexed during a Rebuild, a thumbnail still being generated).
	failed map[int64]time.Time
	jobs   chan cache.Face

	// capacity is the LRU's size: avatarCacheCap, or more when a frame draws
	// more avatars than that (Review at 96 dp on a 4K screen shows ~750),
	// which would otherwise evict and reload on every frame (ML-18).
	// frameAt/frameDrawn count the avatars drawn in the current frame.
	capacity   int
	frameAt    time.Time
	frameDrawn int
}

type avatarItem struct {
	id   int64
	op   paint.ImageOp
	size image.Point
}

const (
	avatarCacheCap   = 600
	avatarWorkers    = 2
	avatarRetryAfter = 30 * time.Second
	// avatarFailedSweep is the failed-map size past which a new failure
	// sweeps out the entries whose retry delay has passed. Face ids are never
	// reused, so ids retired by a re-detection would otherwise stay for the
	// session (ML-18).
	avatarFailedSweep = 512
)

func newAvatarCache(idx *cache.Index, store *cache.ThumbStore, cacheDir string, invalidate func()) *avatarCache {
	a := &avatarCache{
		idx: idx, store: store, cacheDir: cacheDir, invalidate: invalidate,
		items: map[int64]*list.Element{}, lru: list.New(),
		pending: map[int64]bool{}, failed: map[int64]time.Time{},
		jobs:     make(chan cache.Face, 256),
		capacity: avatarCacheCap,
	}
	for range avatarWorkers {
		go a.worker()
	}
	return a
}

// Get returns the avatar for f, queueing a load when it isn't cached yet.
func (a *avatarCache) Get(f cache.Face) (paint.ImageOp, image.Point, bool) {
	if a == nil || f.ID == 0 {
		return paint.ImageOp{}, image.Point{}, false
	}
	a.mu.Lock()
	if el, ok := a.items[f.ID]; ok {
		a.lru.MoveToFront(el)
		it := el.Value.(*avatarItem)
		a.mu.Unlock()
		return it.op, it.size, true
	}
	if at, ok := a.failed[f.ID]; ok && time.Since(at) < avatarRetryAfter || a.pending[f.ID] {
		a.mu.Unlock()
		return paint.ImageOp{}, image.Point{}, false
	}
	delete(a.failed, f.ID)
	a.pending[f.ID] = true
	a.mu.Unlock()
	select {
	case a.jobs <- f:
	default: // queue full: retry on a later frame
		a.mu.Lock()
		delete(a.pending, f.ID)
		a.mu.Unlock()
	}
	return paint.ImageOp{}, image.Point{}, false
}

func (a *avatarCache) worker() {
	for f := range a.jobs {
		op, sz, ok := a.load(f)
		a.mu.Lock()
		delete(a.pending, f.ID)
		if ok {
			a.items[f.ID] = a.lru.PushFront(&avatarItem{id: f.ID, op: op, size: sz})
			a.evictLocked()
		} else {
			now := time.Now()
			if len(a.failed) >= avatarFailedSweep {
				a.sweepFailedLocked(now)
			}
			a.failed[f.ID] = now
		}
		a.mu.Unlock()
		if ok && a.invalidate != nil {
			a.invalidate()
		}
	}
}

// evictLocked drops the least recently drawn avatars until the LRU fits its
// capacity. It runs on insert and when noteDrawn lowers the capacity, so a
// 4K Review's ~1100-avatar high-water mark is not kept for the session
// (ML-46). The caller holds mu.
func (a *avatarCache) evictLocked() {
	for a.lru.Len() > a.capacity {
		old := a.lru.Back()
		a.lru.Remove(old)
		delete(a.items, old.Value.(*avatarItem).id)
	}
}

// sweepFailedLocked drops the failures whose retry delay has passed: a later
// Get retries them anyway. The caller holds mu.
func (a *avatarCache) sweepFailedLocked(now time.Time) {
	for id, at := range a.failed {
		if now.Sub(at) >= avatarRetryAfter {
			delete(a.failed, id)
		}
	}
}

// noteDrawn counts one avatar drawn in the frame at now and, on the first
// avatar of a new frame, sizes the LRU to hold the previous frame's avatars
// with headroom (never below avatarCacheCap), the way thumbCache.EnsureCapacity
// does for grid cells.
func (a *avatarCache) noteDrawn(now time.Time) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if !now.Equal(a.frameAt) {
		if a.frameDrawn > 0 {
			a.capacity = max(avatarCacheCap, a.frameDrawn+a.frameDrawn/2)
			a.evictLocked()
		}
		a.frameAt, a.frameDrawn = now, 0
	}
	a.frameDrawn++
}

func (a *avatarCache) load(f cache.Face) (paint.ImageOp, image.Point, bool) {
	path, err := face.Avatar(context.Background(), cache.PrioInteractive, a.cacheDir, a.idx, a.store, f)
	if err != nil {
		return paint.ImageOp{}, image.Point{}, false
	}
	fh, err := os.Open(path)
	if err != nil {
		return paint.ImageOp{}, image.Point{}, false
	}
	defer fh.Close()
	img, err := jpeg.Decode(fh)
	if err != nil {
		return paint.ImageOp{}, image.Point{}, false
	}
	return paint.NewImageOp(img), img.Bounds().Size(), true
}

// drawAvatar paints the avatar of f into a size×size square at the current
// offset, clipped to a circle when round, with a placeholder disc while it
// loads. Returns the square's dimensions.
func drawAvatar(gtx layout.Context, th *Theme, ac *avatarCache, f cache.Face, size int, round bool) layout.Dimensions {
	sq := image.Rectangle{Max: image.Pt(size, size)}
	var shape clip.Op
	if round {
		shape = clip.Ellipse(sq).Op(gtx.Ops)
	} else {
		shape = clip.Rect(sq).Op()
	}
	st := shape.Push(gtx.Ops)
	paint.ColorOp{Color: th.CellBG}.Add(gtx.Ops)
	paint.PaintOp{}.Add(gtx.Ops)
	ac.noteDrawn(gtx.Now)
	if op, sz, ok := ac.Get(f); ok {
		drawFitted(gtx, op, sz, sq)
	} else {
		pollWhileLoading(gtx, ac.pendingOrQueued(f.ID))
		// "?" placeholder disc tint.
		paint.ColorOp{Color: color.NRGBA{R: 0x3a, G: 0x3a, B: 0x44, A: 0xff}}.Add(gtx.Ops)
		paint.PaintOp{}.Add(gtx.Ops)
	}
	st.Pop()
	return layout.Dimensions{Size: sq.Max}
}

// pendingOrQueued reports whether face id's avatar is still being loaded
// (not cached, not failed), so the caller keeps asking for frames.
func (a *avatarCache) pendingOrQueued(id int64) bool {
	if a == nil || id == 0 {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	_, cached := a.items[id]
	_, failed := a.failed[id]
	return !cached && !failed
}
