package ui

import (
	"fmt"
	"image"
	"path/filepath"
	"testing"

	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/unit"

	"github.com/dns/photo-viewer/internal/cache"
	"github.com/dns/photo-viewer/internal/scan"
)

// liveCells counts the non-nil Clickables in the grid's whole backing array.
func liveCells(g *Grid) int {
	n := 0
	for _, c := range g.cells[:cap(g.cells)] {
		if c != nil {
			n++
		}
	}
	return n
}

// gridEntries returns n photo entries that have no file behind them.
func gridEntries(n int) []cache.Entry {
	es := make([]cache.Entry, n)
	for i := range es {
		es[i] = cache.Entry{Path: fmt.Sprintf("/grid/%05d.jpg", i), Type: scan.TypePhoto}
	}
	return es
}

// TestGridLayoutPrunesOffscreenCells covers ML-14 end to end: scrolling a
// large grid keeps a Clickable only for the rows around the viewport, and
// switching to a small folder releases the big folder's cells and array.
func TestGridLayoutPrunesOffscreenCells(t *testing.T) {
	dir := t.TempDir()
	c := newTestController(t, dir, filepath.Join(dir, "cache"))
	th := NewTheme()
	g := &Grid{cellSize: 100, lastSelByDir: map[string]int{}}
	big := gridEntries(5000)
	frame := func(entries []cache.Entry) {
		gtx := layout.Context{
			Ops:         new(op.Ops),
			Metric:      unit.Metric{PxPerDp: 1, PxPerSp: 1},
			Constraints: layout.Exact(image.Pt(1000, 600)),
		}
		g.Layout(gtx, th, entries, c)
	}
	frame(big)
	cols := g.Cols()
	visible := liveCells(g)
	if visible == 0 {
		t.Fatal("no cells laid out")
	}
	// Scroll through the whole list a viewport at a time.
	for first := 0; first*cols < len(big); first += 5 {
		g.list.Position.First = first
		g.list.Position.Offset = 0
		frame(big)
	}
	limit := (g.viewportRows + 2 + 2*gridKeepRows) * cols
	if n := liveCells(g); n > limit {
		t.Fatalf("%d Clickables kept after scrolling %d entries, want <= %d", n, len(big), limit)
	}

	// A smaller folder that still fits the array (no reallocation): the
	// cells at the end of the big one must not survive past the new length.
	g.list.Position.First = (len(big) - 1) / cols
	frame(big)
	medium := gridEntries(2000)
	g.list.Position.First = 0
	frame(medium)
	for i, c := range g.cells[len(g.cells):cap(g.cells)] {
		if c != nil {
			t.Fatalf("cell %d of the old folder kept past the new length %d", len(g.cells)+i, len(medium))
		}
	}

	small := gridEntries(10)
	g.list.Position.First = 0
	frame(small)
	if n := liveCells(g); n > len(small) {
		t.Fatalf("%d Clickables kept after switching to a %d-entry folder", n, len(small))
	}
	if cap(g.cells) > 4*len(small)+64 {
		t.Fatalf("cells array cap %d kept for %d entries", cap(g.cells), len(small))
	}
}

// TestGridPruneCellsWindow checks pruneCells keeps exactly the visible rows ±
// gridKeepRows and tracks the live range across jumps.
func TestGridPruneCellsWindow(t *testing.T) {
	g := &Grid{}
	const cols, n = 4, 400
	g.ensureCells(n)
	touch := func(fromRow, toRow int) {
		for i := fromRow * cols; i < toRow*cols; i++ {
			g.cellAt(i)
		}
	}
	touch(0, 10)
	g.pruneCells(0, 10, cols)
	if got := liveCells(g); got != 10*cols {
		t.Fatalf("live = %d after the first frame, want %d", got, 10*cols)
	}
	touch(90, 100) // jump to the end
	g.pruneCells(90, 100, cols)
	if got := liveCells(g); got != 10*cols {
		t.Fatalf("live = %d after a jump, want %d", got, 10*cols)
	}
	for i := range 80 * cols {
		if g.cells[i] != nil {
			t.Fatalf("cell %d kept after jumping away", i)
		}
	}
	touch(50, 52)
	g.pruneCells(50, 52, cols) // a small viewport mid-list
	if got, want := liveCells(g), 2*cols; got != want {
		t.Fatalf("live = %d, want %d", got, want)
	}
}
