package ui

import (
	"testing"
	"time"

	"gioui.org/app"
	"gioui.org/io/key"

	"github.com/dns/photo-viewer/internal/cache"
)

// TestToastUndoHintOnlyWhenUndoable is the UR-3 guard for the hint: a plain
// status toast ("No faces detected", Settings' Recheck, "Nothing to undo")
// carries no "Ctrl+Z undo"; a people edit that pushed an undo does. And
// Ctrl+Z works in the viewer, where face tags are made.
func TestToastUndoHintOnlyWhenUndoable(t *testing.T) {
	c := newTestController(t, t.TempDir(), t.TempDir())

	c.setToast("No faces detected in this photo")
	if got, ok := c.ToastLine(); !ok || got != "No faces detected in this photo" {
		t.Fatalf("status toast = %q (ok=%v), want no undo hint", got, ok)
	}

	done := make(chan error, 1)
	c.PeopleOp(func(*cache.Index) (*cache.Undo, string, error) {
		return &cache.Undo{Label: "Tag"}, "Tagged Ana", nil
	}, func(err error) { done <- err })
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("people op never finished")
	}
	if got, _ := c.ToastLine(); got != "Tagged Ana"+toastUndoHint {
		t.Fatalf("undoable toast = %q, want the undo hint", got)
	}

	// Ctrl+Z in the viewer pops that undo ("Can't undo …" would mean the
	// stack was empty; the undo here holds no rows, so the toast is the
	// apply's own report).
	v := &Viewer{}
	handleViewerKey(key.Event{Name: "Z", Modifiers: key.ModCtrl}, v, nil, c, new(app.Window))
	deadline := time.Now().Add(5 * time.Second)
	for {
		c.faces.mu.Lock()
		n := len(c.faces.undo)
		c.faces.mu.Unlock()
		if n == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Ctrl+Z in the viewer did not undo the people edit")
		}
		time.Sleep(5 * time.Millisecond)
	}
	for {
		if got, _ := c.ToastLine(); got == "Undone: Tag" {
			break // "Undone" is a status: no undo hint
		}
		if time.Now().After(deadline) {
			got, _ := c.ToastLine()
			t.Fatalf("after Ctrl+Z the toast is %q, want %q", got, "Undone: Tag")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
