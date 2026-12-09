package ui

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestAsyncMemoOneWorkerNoDuplicates pins I-15 / G6-04: many paths requested
// back to back are computed by a single worker (never two lookups at once),
// each exactly once, and a repeat get while queued returns pending without
// queueing again.
func TestAsyncMemoOneWorkerNoDuplicates(t *testing.T) {
	var m asyncMemo[string]
	var inFlight, maxInFlight atomic.Int32
	var mu sync.Mutex
	calls := map[string]int{}
	compute := func(p string) string {
		n := inFlight.Add(1)
		for {
			old := maxInFlight.Load()
			if n <= old || maxInFlight.CompareAndSwap(old, n) {
				break
			}
		}
		time.Sleep(time.Millisecond)
		mu.Lock()
		calls[p]++
		mu.Unlock()
		inFlight.Add(-1)
		return "v:" + p
	}
	for i := range 50 {
		if i > 0 && i%asyncMemoQueueCap == 0 {
			// Stay within the queue cap (B-7) so every path gets computed.
			waitMemoIdle(t, &m)
		}
		p := fmt.Sprint(i)
		if got := m.get(p, "…", compute, nil); got != "…" {
			t.Fatalf("first get(%s) = %q, want pending", p, got)
		}
		m.get(p, "…", compute, nil) // repeat while queued
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		n := len(calls)
		mu.Unlock()
		if n == 50 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("memo never filled")
		}
		time.Sleep(time.Millisecond)
	}
	if got := maxInFlight.Load(); got != 1 {
		t.Errorf("max concurrent lookups = %d, want 1 (one shared worker)", got)
	}
	mu.Lock()
	defer mu.Unlock()
	for p, n := range calls {
		if n != 1 {
			t.Errorf("path %s computed %d times, want 1", p, n)
		}
	}
	if len(calls) != 50 {
		t.Errorf("computed %d paths, want 50", len(calls))
	}
}

// TestAsyncMemoNewestFirst: with the worker busy, the most recently requested
// path (the one on screen) is answered before older queued ones.
func TestAsyncMemoNewestFirst(t *testing.T) {
	var m asyncMemo[int]
	release := make(chan struct{})
	var order []string
	var mu sync.Mutex
	compute := func(p string) int {
		if p == "busy" {
			<-release
		}
		mu.Lock()
		order = append(order, p)
		mu.Unlock()
		return 1
	}
	m.get("busy", 0, compute, nil)
	time.Sleep(10 * time.Millisecond) // let the worker pick "busy"
	m.get("old", 0, compute, nil)
	m.get("new", 0, compute, nil)
	close(release)
	deadline := time.Now().Add(5 * time.Second)
	for m.get("old", 0, compute, nil) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("memo never filled")
		}
		time.Sleep(time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(order) != 3 || order[1] != "new" || order[2] != "old" {
		t.Errorf("compute order = %v, want [busy new old]", order)
	}
}

// set stores a ready value for path; tests seed the memo with it.
func (a *asyncMemo[T]) set(path string, v T) {
	a.mu.Lock()
	if a.m == nil {
		a.m = make(map[string]memoSlot[T])
	}
	a.m[path] = memoSlot[T]{v: v, ready: true}
	a.mu.Unlock()
}

// waitMemoIdle waits until the memo's worker has drained its queue.
func waitMemoIdle[T any](t *testing.T, a *asyncMemo[T]) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		a.mu.Lock()
		idle := !a.running
		a.mu.Unlock()
		if idle {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("memo worker never went idle")
		}
		time.Sleep(time.Millisecond)
	}
}

// TestAsyncMemoQueueCapped covers B-7: holding an arrow key through many
// items while the worker is busy must not queue a lookup per item. Only the
// newest few run once the worker frees up, and a dropped path is queued
// again (not stuck pending) when it is asked for later.
func TestAsyncMemoQueueCapped(t *testing.T) {
	var m asyncMemo[int]
	release := make(chan struct{})
	var computed atomic.Int32
	compute := func(p string) int {
		if p == "busy" {
			<-release
		}
		computed.Add(1)
		return 1
	}
	m.get("busy", 0, compute, nil)
	time.Sleep(10 * time.Millisecond) // let the worker pick "busy"
	const n = 200
	for i := range n {
		m.get(fmt.Sprint(i), 0, compute, nil)
	}
	close(release)
	waitMemoIdle(t, &m)
	// "busy" + at most asyncMemoQueueCap of the 200 held-key requests.
	if got := computed.Load(); got > asyncMemoQueueCap+1 {
		t.Fatalf("computed %d lookups after paging through %d items, want <= %d", got, n, asyncMemoQueueCap+1)
	}
	if got := m.get(fmt.Sprint(n-1), 0, compute, nil); got != 1 {
		t.Errorf("newest path = %d, want its computed value", got)
	}
	m.get("0", 0, compute, nil) // dropped earlier: must be queued again
	waitMemoIdle(t, &m)
	if got := m.get("0", 0, compute, nil); got != 1 {
		t.Errorf("dropped path re-requested = %d, want computed", got)
	}
}
