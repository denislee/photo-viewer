package ui

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/dns/photo-viewer/internal/cache"
)

// TestExistsMemoThrottlesRecount is the U-7 guard: repeated recounts reuse a
// recent existence check instead of stat'ing every favorite each time, a new
// favorite is checked at once, the listing (fresh) always re-checks, and a
// check older than the TTL is redone.
func TestExistsMemoThrottlesRecount(t *testing.T) {
	var stats atomic.Int64
	gone := map[string]bool{"/lib/b.jpg": true}
	orig := fileExists
	fileExists = func(p string) bool { stats.Add(1); return !gone[p] }
	t.Cleanup(func() { fileExists = orig })

	clock := time.Unix(1000, 0)
	m := &existsMemo{now: func() time.Time { return clock }}
	favs := func(paths ...string) []cache.Entry {
		var out []cache.Entry
		for _, p := range paths {
			out = append(out, cache.Entry{Path: p})
		}
		return out
	}

	for range 10 {
		if n := len(m.dropMissing(favs("/lib/a.jpg", "/lib/b.jpg"), false)); n != 1 {
			t.Fatalf("recount = %d, want 1 (b is missing)", n)
		}
	}
	if n := stats.Load(); n != 2 {
		t.Fatalf("10 recounts of 2 favorites cost %d stats, want 2", n)
	}

	// A new favorite is checked immediately.
	if n := len(m.dropMissing(favs("/lib/a.jpg", "/lib/b.jpg", "/lib/c.jpg"), false)); n != 2 || stats.Load() != 3 {
		t.Fatalf("with a new favorite: count=%d stats=%d, want 2 and 3", n, stats.Load())
	}

	// The listing re-checks everything.
	m.dropMissing(favs("/lib/a.jpg", "/lib/b.jpg", "/lib/c.jpg"), true)
	if n := stats.Load(); n != 6 {
		t.Fatalf("fresh listing: stats=%d, want 6", n)
	}

	// After the TTL, a deleted file drops out of the recount.
	gone["/lib/a.jpg"] = true
	clock = clock.Add(existsMemoTTL)
	if n := len(m.dropMissing(favs("/lib/a.jpg", "/lib/b.jpg", "/lib/c.jpg"), false)); n != 1 {
		t.Fatalf("after the TTL: count=%d, want 1", n)
	}
}
