package ui

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
)

// The ML-30 guards: removing from the front or middle of a slice must not
// leave the removed element reachable through the backing array. Each test
// keeps the original backing array and checks the dropped slot was zeroed.

func TestProcessRemoveClearsSlot(t *testing.T) {
	r := NewProcessRegistry(nil)
	a := r.Begin(context.Background(), ProcScan, "a", func() {}, false)
	b := r.Begin(context.Background(), ProcScan, "b", func() {}, false)
	r.mu.Lock()
	backing := r.procs[:len(r.procs):len(r.procs)]
	r.mu.Unlock()
	r.remove(a.ID)
	if backing[0] != b || backing[1] != nil {
		t.Errorf("backing after remove = %v, want [b nil]: the ended process stays reachable", backing)
	}
}

func TestFavQueuePopClearsSlot(t *testing.T) {
	dir := t.TempDir()
	c := newTestController(t, filepath.Join(dir, "lib"), filepath.Join(dir, "cache"))
	warned := captureWarnings(t)
	backing := []favWrite{{path: filepath.Join(dir, "lib", "gone.jpg"), want: true}}
	c.favMu.Lock()
	c.favQueue = backing
	c.favRunning = true
	c.favMu.Unlock()
	c.drainFavorites()
	<-warned // the failed write's dialog goroutine has run
	if backing[0].path != "" {
		t.Errorf("drained favorite write still in the queue's backing array: %+v", backing[0])
	}
}

func TestTaskLogTrimClearsDroppedLines(t *testing.T) {
	var l taskLog
	for i := range taskLogPendingCap {
		l.append(fmt.Sprint("line", i))
	}
	l.mu.Lock()
	full := cap(l.pending) > len(l.pending)
	backing := l.pending[:cap(l.pending)]
	l.mu.Unlock()
	if !full {
		t.Skip("no spare capacity: the next append reallocates anyway")
	}
	l.append("newest")
	if backing[0] != "" {
		t.Errorf("trimmed line %q still in the pending backing array", backing[0])
	}

	// drain clears the pending slots it moved to visible.
	l.mu.Lock()
	moved := l.pending[:len(l.pending)]
	l.mu.Unlock()
	l.drain()
	for i, s := range moved {
		if s != "" {
			t.Fatalf("pending slot %d still holds %q after drain", i, s)
		}
	}
	if got := len(l.lines()); got != taskLogPendingCap {
		t.Errorf("visible = %d lines, want %d", got, taskLogPendingCap)
	}
}
