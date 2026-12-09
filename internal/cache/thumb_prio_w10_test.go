package cache

import (
	"bytes"
	"image"
	"image/png"
	"path/filepath"
	"testing"
	"time"
)

// pngEntry writes a small PNG and returns its Entry.
func pngEntry(t *testing.T, name string) Entry {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewNRGBA(image.Rect(0, 0, 400, 300))); err != nil {
		t.Fatal(err)
	}
	return failMemoEntry(t, filepath.Join(t.TempDir(), name), buf.Bytes())
}

// waitQueued polls until sem has n waiters at priority p.
func waitQueued(t *testing.T, sem *prioSem, p Prio, n int) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; {
		sem.mu.Lock()
		got := len(sem.waiters[p])
		sem.mu.Unlock()
		if got == n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("priority %d queue has %d waiters, want %d", p, got, n)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// TestInteractiveJoinPromotesBackgroundFlight pins B-11: an interactive Path
// that joins a background generation of the same thumbnail must not wait
// behind the background queue. The background leader is queued behind another
// background waiter that never gives its slot back; after one slot is freed,
// the interactive caller must get its thumbnail.
func TestInteractiveJoinPromotesBackgroundFlight(t *testing.T) {
	store, err := NewThumbStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e := pngEntry(t, "a.png")
	sem := store.cpuSem
	n := sem.Cap()
	for range n {
		sem.acquire(PrioInteractive)
	}

	// A background waiter ahead of the leader, holding its slot until the end.
	hog := make(chan struct{})
	hogGot := make(chan struct{})
	go func() {
		sem.acquire(PrioBackground)
		close(hogGot)
		<-hog
		sem.release()
	}()
	waitQueued(t, sem, PrioBackground, 1)

	bg := make(chan error, 1)
	go func() {
		_, err := store.PathBackground(e)
		bg <- err
	}()
	waitQueued(t, sem, PrioBackground, 2)

	fg := make(chan error, 1)
	go func() {
		_, err := store.Path(e)
		fg <- err
	}()
	time.Sleep(100 * time.Millisecond) // let the interactive caller join

	sem.release() // one slot frees up
	fgDone := false
	select {
	case err := <-fg:
		fgDone = true
		if err != nil {
			t.Errorf("interactive Path: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Error("interactive Path stayed queued behind a background waiter after a slot freed")
	}

	// Unwind: free the rest so every goroutine finishes.
	for range n - 1 {
		sem.release()
	}
	<-hogGot
	close(hog)
	if err := <-bg; err != nil {
		t.Errorf("background Path: %v", err)
	}
	if !fgDone {
		<-fg
	}
}
