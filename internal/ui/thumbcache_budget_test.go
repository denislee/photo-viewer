package ui

import (
	"fmt"
	"image"
	"os"
	"path/filepath"
	"testing"
	"time"

	"gioui.org/op/paint"

	"github.com/dns/photo-viewer/internal/cache"
	"github.com/dns/photo-viewer/internal/scan"
)

// TestThumbCacheHalfTierForSmallCells covers TC-07: a cell of at most
// HalfThumbCellPx draws the 256 px thumbnail decoded at ½ scale, so a 96 px
// cell caches a 128×96 op instead of a 256×192 one.
func TestThumbCacheHalfTierForSmallCells(t *testing.T) {
	store, err := cache.NewThumbStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(t.TempDir(), "p.jpg")
	writeJPEGWithOrientation(t, src, 512, 384, 1)
	info, _ := os.Stat(src)
	e := cache.Entry{Path: src, Type: scan.TypePhoto, ThumbID: cache.ThumbIDFor(src), ModTime: info.ModTime()}

	tc := newThumbCache(store, func() {})
	want := map[int]image.Point{96: image.Pt(128, 96), 200: image.Pt(256, 192)}
	for cell, sz := range want {
		deadline := time.Now().Add(5 * time.Second)
		for {
			tc.BeginFrame()
			if _, got, ok := tc.GetForCell(e, cell); ok {
				// A 96 px cell may briefly show the resident full-size op
				// (GetHalf's placeholder); wait for its own tier.
				if got == sz {
					break
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("%d px cell never got a %v op", cell, sz)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
}

// fillFinished records n finished entries of tier at size sz.
func fillFinished(tc *thumbCache, n int, tier thumbTier, sz image.Point) {
	for i := range n {
		k := thumbKey{path: fmt.Sprintf("/x/%d-%d.jpg", tier, i), tier: tier}
		tc.finish(thumbJob{key: k}, paint.ImageOp{}, sz, true)
	}
}

func countReady(tc *thumbCache) int {
	n := 0
	for i := range tc.shards {
		sh := &tc.shards[i]
		sh.mu.Lock()
		for _, el := range sh.entries {
			if el.Value.(*thumbEntry).ready {
				n++
			}
		}
		sh.mu.Unlock()
	}
	return n
}

// TestThumbCacheByteBudget covers TC-07: the LRU is bounded by decoded bytes,
// so a 10 MB budget holds all 50 half-scale entries (~49 KB) but only about a
// dozen 512 px ones (~786 KB). Negative control: with a count cap alone the
// same cache keeps all 50 large entries, ~39 MB.
func TestThumbCacheByteBudget(t *testing.T) {
	const budget = 10 << 20
	small, large := image.Pt(128, 96), image.Pt(512, 384)

	tc := newBareThumbCache(1000)
	tc.budget.Store(budget)
	fillFinished(tc, 50, tierHalf, small)
	if n := countReady(tc); n != 50 {
		t.Fatalf("10 MB budget kept %d of 50 small entries, want 50", n)
	}

	tc = newBareThumbCache(1000)
	tc.budget.Store(budget)
	fillFinished(tc, 50, tierLarge, large)
	n := countReady(tc)
	per := int64(large.X * large.Y * 4)
	if n > budget/int(per)+thumbCacheShards || n < budget/int(per)-thumbCacheShards {
		t.Fatalf("10 MB budget kept %d large entries, want about %d", n, budget/per)
	}
	if r := tc.resident.Load(); r > budget+per*thumbCacheShards {
		t.Fatalf("resident %d bytes, over the %d budget", r, budget)
	}

	tc = newBareThumbCache(1000) // budget 0: count cap only
	fillFinished(tc, 50, tierLarge, large)
	if n := countReady(tc); n != 50 {
		t.Fatalf("negative control: a count-capped cache kept %d large entries, want all 50", n)
	}
}
