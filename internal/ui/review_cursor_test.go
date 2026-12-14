package ui

import (
	"slices"
	"testing"
	"time"
)

// TestReviewCursorFollowsFaceAcrossReload is the UV-4 guard: a reload that
// re-sorts the faces keeps the cursor on the same face, so a verdict typed
// right after it does not land on the face that slid under the old index.
func TestReviewCursorFollowsFaceAcrossReload(t *testing.T) {
	r := NewReviewView(nil, nil)
	r.setFacesForTest(reviewFaces(5), 3)
	r.cursor = 2 // face 3

	reordered := reviewFaces(5)
	slices.Reverse(reordered)                               // 5 4 3 2 1
	reordered[0], reordered[2] = reordered[2], reordered[0] // 3 4 5 2 1
	r.syncFaces(reordered)
	if got := r.targets(); len(got) != 1 || got[0] != 3 {
		t.Fatalf("after a re-sorting reload the cursor targets %v, want face [3]", got)
	}

	// A cursor face that left the set falls back to clamping.
	r.cursor = 2 // face 5
	r.syncFaces(reviewFaces(2))
	if r.cursor != 1 {
		t.Fatalf("cursor = %d after its face vanished, want clamped 1", r.cursor)
	}
}

// TestReviewReloadRateLimitedWhileDetecting covers UV-4's perf half: during a
// detection pass version-driven reloads are spaced reviewReloadEvery apart;
// outside a pass they are immediate.
func TestReviewReloadRateLimitedWhileDetecting(t *testing.T) {
	r := NewReviewView(nil, nil)
	now := time.Now()
	if w := r.reloadWait(now, true); w != 0 {
		t.Fatalf("first reload waits %v, want 0", w)
	}
	r.lastLoad = now
	if w := r.reloadWait(now.Add(500*time.Millisecond), true); w != reviewReloadEvery-500*time.Millisecond {
		t.Fatalf("reload 0.5 s later during a pass waits %v", w)
	}
	if w := r.reloadWait(now.Add(500*time.Millisecond), false); w != 0 {
		t.Fatalf("reload outside a pass waits %v, want 0", w)
	}
	if w := r.reloadWait(now.Add(3*time.Second), true); w != 0 {
		t.Fatalf("reload after the interval waits %v, want 0", w)
	}
}
