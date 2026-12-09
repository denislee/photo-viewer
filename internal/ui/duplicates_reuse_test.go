package ui

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"gioui.org/widget"

	"github.com/dns/photo-viewer/internal/cache"
	"github.com/dns/photo-viewer/internal/scan"
)

// newDupFixture indexes two byte-identical files so a hashing pass finds one
// duplicate group.
func newDupFixture(t *testing.T) *cache.Index {
	t.Helper()
	idx := newDuplicatesTestIndex(t)
	dir := t.TempDir()
	now := time.Now().Truncate(time.Second)
	var results []scan.Result
	for _, n := range []string{"a.jpg", "b.jpg"} {
		p := filepath.Join(dir, n)
		if err := os.WriteFile(p, []byte("same bytes"), 0o644); err != nil {
			t.Fatal(err)
		}
		results = append(results, scan.Result{Path: p, Type: scan.TypePhoto, Size: 10, ModTime: now})
	}
	idx.ReconcileBatch(results)
	return idx
}

func waitDupIdle(t *testing.T, d *DuplicatesView) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		d.mu.Lock()
		h := d.hashing
		d.mu.Unlock()
		if !h {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("hashing pass never finished")
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// TestDuplicatesReopenReusesResult covers B-8: reopening the view after a
// finished pass shows that result instead of re-hashing.
func TestDuplicatesReopenReusesResult(t *testing.T) {
	d := NewDuplicatesView(newDupFixture(t), nil, nil, func() {})
	d.Show()
	waitDupIdle(t, d)
	d.mu.Lock()
	gen, n := d.gen, len(d.groups)
	d.mu.Unlock()
	if n != 1 {
		t.Fatalf("groups = %d, want 1", n)
	}
	d.Close()
	d.Show()
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.gen != gen || d.hashing {
		t.Fatalf("reopen re-hashed (gen %d -> %d, hashing=%v)", gen, d.gen, d.hashing)
	}
	if len(d.groups) != 1 || !d.Open {
		t.Fatalf("reopen: groups=%d open=%v, want 1 group shown", len(d.groups), d.Open)
	}
}

// TestDuplicatesReleasesResultAfterClose covers ML-49: Close drops the row
// Clickables at once and the groups once the view has stayed closed for the
// result TTL, both for a pass that finished while open and for one that
// finished behind a closed view.
func TestDuplicatesReleasesResultAfterClose(t *testing.T) {
	for _, closeDuring := range []bool{false, true} {
		name := "finished_then_closed"
		if closeDuring {
			name = "closed_during_hashing"
		}
		t.Run(name, func(t *testing.T) {
			d := NewDuplicatesView(newDupFixture(t), nil, nil, func() {})
			d.resultTTL = 20 * time.Millisecond
			d.Show()
			if !closeDuring {
				waitDupIdle(t, d)
			}
			d.groupClicks = []*widget.Clickable{{}} // what Layout would have built
			d.Close()
			if d.groupClicks != nil {
				t.Fatal("groupClicks kept after Close")
			}
			waitDupIdle(t, d)
			deadline := time.Now().Add(2 * time.Second)
			for {
				d.mu.Lock()
				kept := d.groups != nil
				d.mu.Unlock()
				if !kept {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("groups still kept 2 s after Close (TTL 20 ms)")
				}
				time.Sleep(5 * time.Millisecond)
			}
			// After the release, Show hashes again.
			d.mu.Lock()
			gen := d.gen
			d.mu.Unlock()
			d.Show()
			waitDupIdle(t, d)
			d.mu.Lock()
			defer d.mu.Unlock()
			if d.gen == gen || len(d.groups) != 1 {
				t.Fatalf("Show after release: gen %d -> %d, groups %d; want a fresh pass with 1 group", gen, d.gen, len(d.groups))
			}
		})
	}
}
