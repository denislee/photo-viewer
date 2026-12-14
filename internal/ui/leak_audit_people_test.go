package ui

import (
	"strings"
	"testing"
	"time"

	"github.com/dns/photo-viewer/internal/cache"
)

// Regression tests for the 2026-12-09 memory-leak audit (round 2) items of
// the People UI: ML-48 and ML-53 (ML-46 is in avatars_test.go).

// TestPushUndoOversizedBecomesMarker is ML-53: a snapshot over maxUndoBytes
// is replaced by a row-less "too large to undo" marker, alone on the stack,
// and Ctrl+Z on it says so instead of applying anything. Negative control:
// the newest snapshot was always kept, whatever its size.
func TestPushUndoOversizedBecomesMarker(t *testing.T) {
	older := cache.NewUndo("older")
	huge := cache.NewUndo(strings.Repeat("x", maxUndoBytes+1))
	stack := pushUndo([]*cache.Undo{older}, huge)
	if len(stack) != 1 {
		t.Fatalf("stack = %d entries, want only the marker", len(stack))
	}
	m := stack[0]
	if m == huge || !m.TooLarge {
		t.Fatalf("stack keeps the oversized snapshot (TooLarge=%v), want a marker", m.TooLarge)
	}
	if m.Label != huge.Label {
		t.Errorf("marker label has %d bytes, want the op's label", len(m.Label))
	}

	c := newTestController(t, t.TempDir(), t.TempDir())
	c.faces.mu.Lock()
	c.faces.undo = []*cache.Undo{{Label: "Merge", TooLarge: true}}
	c.faces.mu.Unlock()
	c.UndoPeople()
	if msg, _ := c.Toast(); !strings.Contains(msg, "too large") {
		t.Errorf("toast = %q, want it to say the op was too large to undo", msg)
	}
	if c.CanUndoPeople() {
		t.Error("the marker stayed on the stack")
	}
}

// TestPeopleOpToastSaysTooLarge is ML-53's toast half: the op whose snapshot
// was too big says so in its own toast.
func TestPeopleOpToastSaysTooLarge(t *testing.T) {
	c := newTestController(t, t.TempDir(), t.TempDir())
	done := make(chan error, 1)
	c.PeopleOp(func(*cache.Index) (*cache.Undo, string, error) {
		return cache.NewUndo(strings.Repeat("x", maxUndoBytes+1)), "Merged", nil
	}, func(err error) { done <- err })
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("PeopleOp never finished")
	}
	if msg, _ := c.Toast(); msg != "Merged (too large to undo)" {
		t.Errorf("toast = %q, want %q", msg, "Merged (too large to undo)")
	}
}

// TestPeopleReleaseOnLeave is ML-48: once the window leaves People, the
// pane drops its snapshot, memo and clickables and the controller its
// full-tier snapshot; a load still in flight is discarded, not stored.
// Negative control: both sides kept everything for the session.
func TestPeopleReleaseOnLeave(t *testing.T) {
	c := newTestController(t, t.TempDir(), t.TempDir())
	if _, err := c.Index().CreatePerson("Ana"); err != nil {
		t.Fatal(err)
	}
	c.bumpPeople()
	snap := waitSnapshot(t, c, c.PeopleFull)
	if len(snap.People) != 1 {
		t.Fatalf("full snapshot = %+v, want Ana", snap.People)
	}

	p := NewPeoplePane(c, nil)
	p.setSnapshotForTest(snap, 4)
	p.active = true // as after a Layout
	cards := p.cards()
	p.ensureClicks(cards, []PersonSuggestion{{}})
	p.memo.blocks, p.memo.cardBlock = p.buildBlocks(cards)
	p.cardBlock = p.memo.cardBlock

	p.Release()
	if p.loaded || p.snap.People != nil || p.memo.cards != nil || p.memo.blocks != nil ||
		p.cardBlock != nil || p.cardClicks != nil || p.suggClicks != nil {
		t.Errorf("pane kept its data after Release: loaded=%v people=%d cards=%d blocks=%d clicks=%d/%d",
			p.loaded, len(p.snap.People), len(p.memo.cards), len(p.memo.blocks), len(p.cardClicks), len(p.suggClicks))
	}
	c.faces.mu.Lock()
	full := c.faces.full
	c.faces.mu.Unlock()
	if full.loaded || full.snap.People != nil || full.snap.All != nil {
		t.Errorf("controller kept the full-tier snapshot: loaded=%v people=%d", full.loaded, len(full.snap.People))
	}

	// A load that started before the release must not refill the cache.
	c.faces.mu.Lock()
	c.faces.full.loading = true
	gen := c.faces.full.gen
	c.faces.mu.Unlock()
	c.releasePeopleFull()
	c.loadPeople(&c.faces.full, c.faces.ver.Load(), c.faces.userVer.Load(), true, gen)
	c.faces.mu.Lock()
	full = c.faces.full
	c.faces.mu.Unlock()
	if full.loaded || full.loading || full.snap.People != nil {
		t.Errorf("a pre-release load refilled the cache: loaded=%v loading=%v people=%d", full.loaded, full.loading, len(full.snap.People))
	}
}
