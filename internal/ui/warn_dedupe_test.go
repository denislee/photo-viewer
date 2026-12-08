package ui

import (
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// blockingWarnings swaps warnUser for one that counts calls and blocks until
// release is closed, like a zenity dialog nobody dismisses.
func blockingWarnings(t *testing.T) (calls *atomic.Int64, release func()) {
	t.Helper()
	calls = new(atomic.Int64)
	gate := make(chan struct{})
	var once sync.Once
	orig := warnUser
	warnUser = func(string, string) { calls.Add(1); <-gate }
	release = func() { once.Do(func() { close(gate) }) }
	t.Cleanup(func() {
		// Dismiss every dialog and wait for their goroutines to clear the
		// in-flight set, so no later test finds a key still taken.
		release()
		deadline := time.Now().Add(5 * time.Second)
		for {
			warnInFlightMu.Lock()
			n := len(warnInFlight)
			warnInFlightMu.Unlock()
			if n == 0 || time.Now().After(deadline) {
				break
			}
			time.Sleep(time.Millisecond)
		}
		warnUser = orig
	})
	return calls, release
}

// waitInFlight waits until no dialog for key is open.
func waitInFlight(t *testing.T, key string, want bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		warnInFlightMu.Lock()
		got := warnInFlight[key]
		warnInFlightMu.Unlock()
		if got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("in-flight[%q] = %v, want %v", key, got, want)
		}
		time.Sleep(time.Millisecond)
	}
}

// TestSurfaceErrorOneDialogPerLabel is the ML-28 guard: a burst of the same
// failure opens one dialog while it is up, a different label gets its own, and
// once the dialog is dismissed the next failure shows again.
func TestSurfaceErrorOneDialogPerLabel(t *testing.T) {
	calls, release := blockingWarnings(t)
	c := &Controller{}
	for range 30 {
		c.surfaceError("rebuild index", errors.New("readonly database"))
	}
	c.surfaceError("Undo", errors.New("boom"))
	deadline := time.Now().Add(5 * time.Second)
	for calls.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond) // let any extra dialog goroutine land
	if n := calls.Load(); n != 2 {
		t.Fatalf("dialogs = %d for 30 identical + 1 other failure, want 2", n)
	}
	release()
	waitInFlight(t, "error:rebuild index", false)
	waitInFlight(t, "error:Undo", false)
	c.surfaceError("rebuild index", errors.New("again"))
	deadline = time.Now().Add(5 * time.Second)
	for calls.Load() < 3 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if n := calls.Load(); n != 3 {
		t.Errorf("dialogs = %d after the first was dismissed, want 3", n)
	}
}

// TestFavoriteFailuresOneDialog is the ML-28 guard for writeFavorite: repeated
// failed favorite writes (a read-only DB) keep one dialog open, not one each.
func TestFavoriteFailuresOneDialog(t *testing.T) {
	calls, _ := blockingWarnings(t)
	dir := t.TempDir()
	c := newTestController(t, filepath.Join(dir, "lib"), filepath.Join(dir, "cache"))
	path := filepath.Join(dir, "lib", "gone.jpg") // no row: SetFavorite fails
	for range 20 {
		c.writeFavorite(favWrite{path: path, want: true})
	}
	waitInFlight(t, "favorite", true)
	time.Sleep(20 * time.Millisecond)
	if n := calls.Load(); n != 1 {
		t.Errorf("dialogs = %d for 20 failed writes, want 1", n)
	}
}
