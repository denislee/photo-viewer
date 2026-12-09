package ui

import (
	"container/list"
	"path/filepath"
	"testing"
	"time"

	"github.com/dns/photo-viewer/internal/cache"
)

// newFailingAvatarCache returns an avatar cache over an empty index, so every
// load fails (the face's photo is not indexed).
func newFailingAvatarCache(t *testing.T) *avatarCache {
	t.Helper()
	dir := t.TempDir()
	idx, err := cache.Load(filepath.Join(dir, "index.db"))
	if err != nil {
		t.Fatalf("cache.Load: %v", err)
	}
	t.Cleanup(func() { idx.Close() })
	store, err := cache.NewThumbStore(filepath.Join(dir, "cache"))
	if err != nil {
		t.Fatalf("NewThumbStore: %v", err)
	}
	return newAvatarCache(idx, store, filepath.Join(dir, "cache"), nil)
}

// TestAvatarFailedMapIsSwept covers ML-18: failures whose retry delay has
// passed are swept once the map grows past avatarFailedSweep, instead of one
// entry per retired face id staying for the session.
func TestAvatarFailedMapIsSwept(t *testing.T) {
	a := newFailingAvatarCache(t)
	old := time.Now().Add(-2 * avatarRetryAfter)
	a.mu.Lock()
	for id := int64(1); id <= avatarFailedSweep; id++ {
		a.failed[id] = old
	}
	a.mu.Unlock()

	const fresh = int64(1 << 40)
	a.Get(cache.Face{ID: fresh, Path: "/nowhere/x.jpg"})
	for deadline := time.Now().Add(5 * time.Second); ; {
		a.mu.Lock()
		_, failed := a.failed[fresh]
		n := len(a.failed)
		a.mu.Unlock()
		if failed {
			if n != 1 {
				t.Fatalf("failed map holds %d entries after a sweep, want 1", n)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the load never failed")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestAvatarCapacityFollowsFrame covers ML-18: a frame that draws more
// avatars than avatarCacheCap grows the LRU to hold them, and the floor stays
// at avatarCacheCap.
func TestAvatarCapacityFollowsFrame(t *testing.T) {
	a := &avatarCache{capacity: avatarCacheCap, items: map[int64]*list.Element{}, lru: list.New()}
	t0 := time.Unix(1000, 0)
	for range 800 {
		a.noteDrawn(t0)
	}
	a.noteDrawn(t0.Add(time.Second)) // next frame
	if a.capacity < 800 {
		t.Fatalf("capacity = %d after an 800-avatar frame, want >= 800", a.capacity)
	}
	for range 10 {
		a.noteDrawn(t0.Add(2 * time.Second))
	}
	a.noteDrawn(t0.Add(3 * time.Second))
	if a.capacity != avatarCacheCap {
		t.Fatalf("capacity = %d after a 10-avatar frame, want the %d floor", a.capacity, avatarCacheCap)
	}
}

// TestAvatarLRUShrinksWithCapacity covers ML-46: when a frame draws few
// avatars after a big one (a 4K Review, then the grid), the LRU is trimmed
// to the lowered capacity at once, not left at its high-water size until
// enough inserts push the old avatars out. Negative control: eviction only
// on insert kept all 1000.
func TestAvatarLRUShrinksWithCapacity(t *testing.T) {
	a := &avatarCache{capacity: avatarCacheCap, items: map[int64]*list.Element{}, lru: list.New()}
	t0 := time.Unix(1000, 0)
	for range 1000 {
		a.noteDrawn(t0)
	}
	a.noteDrawn(t0.Add(time.Second)) // capacity grows to 1500
	a.mu.Lock()
	for id := int64(1); id <= 1000; id++ {
		a.items[id] = a.lru.PushFront(&avatarItem{id: id})
	}
	a.mu.Unlock()
	for range 10 {
		a.noteDrawn(t0.Add(time.Second))
	}
	a.noteDrawn(t0.Add(2 * time.Second)) // a 10-avatar frame ended
	a.mu.Lock()
	n, m := a.lru.Len(), len(a.items)
	_, newest := a.items[1000]
	a.mu.Unlock()
	if n > avatarCacheCap || m != n {
		t.Fatalf("LRU holds %d avatars (%d indexed) after a 10-avatar frame, want <= %d", n, m, avatarCacheCap)
	}
	if !newest {
		t.Error("the most recently drawn avatar was evicted")
	}
}
