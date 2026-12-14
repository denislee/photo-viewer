package ui

import "testing"

// TestEmptyTrashNeedsConfirmation is the UV-3 guard: Empty Trash only arms a
// confirmation; the irreversible empty runs on the confirming click, once,
// and repeated clicks while it is in flight start nothing.
func TestEmptyTrashNeedsConfirmation(t *testing.T) {
	var s storageSection
	calls := 0
	var pending func(int, int64, error)
	empty := func(done func(int, int64, error)) {
		calls++
		pending = done
	}
	stats := func() (int, int64) { return 3, 4096 }

	s.confirmEmpty(empty) // a confirm with nothing armed
	if calls != 0 {
		t.Fatalf("empty ran without an armed confirmation")
	}
	s.requestEmpty(stats)
	if calls != 0 || s.emptyConfirm == "" {
		t.Fatalf("first click: calls=%d prompt=%q, want an armed prompt and no empty", calls, s.emptyConfirm)
	}
	s.confirmEmpty(empty)
	s.confirmEmpty(empty) // double click on the confirm button
	if calls != 1 {
		t.Fatalf("confirm ran EmptyTrash %d times, want 1", calls)
	}
	// While the empty is in flight a new click arms nothing.
	s.requestEmpty(stats)
	s.confirmEmpty(empty)
	if calls != 1 || s.emptyConfirm != "" {
		t.Fatalf("click during an empty: calls=%d prompt=%q", calls, s.emptyConfirm)
	}
	pending(3, 4096, nil)
	if s.emptying || s.trashMsg == "" {
		t.Fatalf("finished empty: emptying=%v msg=%q", s.emptying, s.trashMsg)
	}
	// An empty trash arms no confirmation.
	s.requestEmpty(func() (int, int64) { return 0, 0 })
	if s.emptyConfirm != "" {
		t.Fatalf("empty trash armed %q", s.emptyConfirm)
	}
}
