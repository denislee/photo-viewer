package cache

import (
	"context"
	"errors"
	"testing"
	"time"
)

// TestPathCtxAbandonedWhileQueued pins B-14 at the store level: a PathCtx
// whose caller leaves while it waits for a slot returns at once with the
// context error, is not memoized as a failure, and an interactive Path that
// had joined its flight takes the lead and still gets its thumbnail.
func TestPathCtxAbandonedWhileQueued(t *testing.T) {
	store, err := NewThumbStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e := pngEntry(t, "c.png")
	sem := store.cpuSem
	n := sem.Cap()
	for range n {
		sem.acquire(PrioInteractive)
	}

	ctx, cancel := context.WithCancel(context.Background())
	web := make(chan error, 1)
	go func() {
		_, err := store.PathCtx(ctx, e, PrioBackground)
		web <- err
	}()
	waitQueued(t, sem, PrioBackground, 1)

	gui := make(chan error, 1)
	go func() {
		_, err := store.Path(e)
		gui <- err
	}()
	time.Sleep(50 * time.Millisecond) // let the GUI caller join the flight

	cancel()
	select {
	case err := <-web:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("abandoned PathCtx err = %v, want context.Canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("PathCtx kept waiting for a slot after its context ended")
	}
	store.flightMu.Lock()
	_, memo := store.failed[e.ThumbID]
	store.flightMu.Unlock()
	if memo {
		t.Error("an abandoned request was memoized as a failure")
	}

	for range n {
		sem.release()
	}
	select {
	case err := <-gui:
		if err != nil {
			t.Errorf("GUI Path after the web leader left: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("GUI Path never finished")
	}
	sem.mu.Lock()
	free := sem.free
	sem.mu.Unlock()
	if free != n {
		t.Errorf("semaphore has %d free slots, want %d (a slot leaked)", free, n)
	}
}

// TestAcquireCtxPromote covers prioSem.acquireCtx directly: a promoted
// background waiter is served before older background waiters, and a
// cancelled waiter leaves the queue without taking a slot.
func TestAcquireCtxPromote(t *testing.T) {
	sem := newPrioSem(1)
	sem.acquire(PrioInteractive)

	order := make(chan string, 3)
	go func() { sem.acquire(PrioBackground); order <- "old"; sem.release() }()
	waitQueued(t, sem, PrioBackground, 1)

	ctx, cancel := context.WithCancel(context.Background())
	cancelled := make(chan error, 1)
	go func() { cancelled <- sem.acquireCtx(ctx, PrioBackground, nil) }()
	waitQueued(t, sem, PrioBackground, 2)

	promote := make(chan struct{})
	go func() {
		if err := sem.acquireCtx(context.Background(), PrioBackground, promote); err == nil {
			order <- "promoted"
			sem.release()
		}
	}()
	waitQueued(t, sem, PrioBackground, 3)

	cancel()
	if err := <-cancelled; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled acquire err = %v", err)
	}
	waitQueued(t, sem, PrioBackground, 2)
	close(promote)
	waitQueued(t, sem, PrioInteractive, 1)

	sem.release()
	if first := <-order; first != "promoted" {
		t.Errorf("first served = %q, want the promoted waiter", first)
	}
	<-order
	for deadline := time.Now().Add(5 * time.Second); ; {
		sem.mu.Lock()
		free := sem.free
		sem.mu.Unlock()
		if free == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("free = %d, want 1", free)
		}
		time.Sleep(2 * time.Millisecond)
	}
}
