package ui

import (
	"image"
	"image/color"
	"image/jpeg"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"gioui.org/f32"
	"gioui.org/io/event"
	"gioui.org/io/input"
	"gioui.org/io/pointer"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/op/clip"
	"gioui.org/unit"

	"github.com/dns/photo-viewer/internal/cache"
	"github.com/dns/photo-viewer/internal/scan"
)

func TestDragOutDetector(t *testing.T) {
	var d dragOut
	if d.drag(f32.Pt(100, 0), 8) {
		t.Fatal("drag without a press started a drag")
	}
	d.press(f32.Pt(10, 10))
	if d.drag(f32.Pt(15, 15), 8) {
		t.Fatal("a move inside the slop started a drag")
	}
	if !d.drag(f32.Pt(10, 19), 8) {
		t.Fatal("a move past the slop did not start a drag")
	}
	if d.drag(f32.Pt(10, 40), 8) {
		t.Fatal("one press started two drags")
	}
	d.release()
	if d.drag(f32.Pt(10, 80), 8) {
		t.Fatal("a drag after the release started a drag")
	}
	d.press(f32.Pt(0, 0))
	if !d.drag(f32.Pt(-9, 0), 8) {
		t.Fatal("a new press did not re-arm the detector")
	}
}

func TestDragOffers(t *testing.T) {
	offers := dragOffers([]cache.Entry{{Path: "/photos/2024-01-02/a b#1 $HOME;`x`.jpg"}, {Path: "/photos/ç (1).mp4"}})
	want := map[string]string{
		"text/uri-list":            "file:///photos/2024-01-02/a%20b%231%20$HOME;%60x%60.jpg\r\nfile:///photos/%C3%A7%20%281%29.mp4\r\n",
		"text/plain;charset=utf-8": "'/photos/2024-01-02/a b#1 $HOME;`x`.jpg' '/photos/ç (1).mp4'",
	}
	if len(offers) != len(want) || offers[0].MIME != "text/uri-list" {
		t.Fatalf("offers = %+v, want text/uri-list first of %d", offers, len(want))
	}
	for _, o := range offers {
		if got := string(o.Data); got != want[o.MIME] {
			t.Errorf("%s = %q, want %q", o.MIME, got, want[o.MIME])
		}
	}
}

// A file name that a terminal could act on, or that some shell would not take
// literally inside single quotes, must never be typed into a terminal: the
// drag then carries the uri-list alone.
func TestDragOffersDropTextForUnsafeNames(t *testing.T) {
	for _, name := range []string{
		"/p/a\nrm -rf ~.jpg", "/p/b\r.jpg", "/p/c\x1b[2J.jpg", "/p/d\x7f.jpg", // C0, DEL
		"/p/e\u009b2J.jpg", "/p/f\u0085.jpg", // C1 (8-bit CSI, NEL)
		"/p/g\xff\x9b.jpg",                       // invalid UTF-8
		"/p/h\u202egpj.exe",                      // bidi override (format char)
		"/p/i's.jpg", `/p/j\'.jpg`, "/p/k!!.jpg", // quote, fish escape, csh history
	} {
		offers := dragOffers([]cache.Entry{{Path: "/p/ok.jpg"}, {Path: name}})
		if len(offers) != 1 || offers[0].MIME != "text/uri-list" {
			t.Errorf("%q: offers = %+v, want only text/uri-list", name, offers)
			continue
		}
		for _, b := range offers[0].Data[:len(offers[0].Data)-2] {
			if b < 0x20 && b != '\r' && b != '\n' || b >= 0x7f {
				t.Errorf("%q: uri-list %q carries a raw byte %#x", name, offers[0].Data, b)
				break
			}
		}
		if strings.Count(string(offers[0].Data), "\n") != 2 {
			t.Errorf("%q: uri-list %q is not two CRLF lines", name, offers[0].Data)
		}
	}
}

func TestDragIcon(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "a.jpg")
	writeJPEG(t, src, 400, 200)
	info, err := os.Stat(src)
	if err != nil {
		t.Fatal(err)
	}
	store, err := cache.NewThumbStore(filepath.Join(dir, "cache"))
	if err != nil {
		t.Fatal(err)
	}
	e := cache.Entry{Path: src, Type: scan.TypePhoto, Size: info.Size(), ModTime: info.ModTime(), ThumbID: cache.ThumbIDFor(src)}

	if img := dragIcon(store, e, 96); img != nil {
		t.Fatal("dragIcon generated a missing thumbnail on the UI goroutine")
	}
	if _, err := store.Path(e); err != nil {
		t.Fatal(err)
	}
	img := dragIcon(store, e, 96)
	if img == nil {
		t.Fatal("dragIcon = nil for a fresh thumbnail")
	}
	if got := img.Bounds().Size(); got != image.Pt(96, 48) {
		t.Fatalf("icon size = %v, want 96x48", got)
	}
	if dragIcon(nil, e, 96) != nil {
		t.Fatal("dragIcon without a store returned an icon")
	}
}

func writeJPEG(t *testing.T, path string, w, h int) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for i := range img.Pix {
		img.Pix[i] = 0x80
	}
	img.Set(0, 0, color.RGBA{R: 0xff, A: 0xff})
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := jpeg.Encode(f, img, nil); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
}

// gridDragHarness lays out two 100×100 cells side by side under the grid's
// drag-out handler, the way Grid.Layout nests them, and feeds it events
// through a real Gio router.
type gridDragHarness struct {
	r       input.Router
	g       *Grid
	entries []cache.Entry
	sel     map[string]bool
	drags   [][]cache.Entry
}

func newGridDragHarness() *gridDragHarness {
	h := &gridDragHarness{
		g:       &Grid{lastSelByDir: map[string]int{}},
		entries: []cache.Entry{{Path: "/p/a.jpg"}, {Path: "/p/b.jpg"}, {Path: "/p/c.jpg"}},
	}
	h.g.ensureCells(len(h.entries))
	h.g.OnDragOut = func(es []cache.Entry, iconPx int) bool {
		h.drags = append(h.drags, es)
		return true
	}
	h.frame()
	return h
}

func (h *gridDragHarness) frame() {
	ops := new(op.Ops)
	gtx := layout.Context{
		Ops:         ops,
		Source:      h.r.Source(),
		Metric:      unit.Metric{PxPerDp: 1, PxPerSp: 1},
		Constraints: layout.Exact(image.Pt(300, 100)),
	}
	for i := range h.entries {
		h.g.cellAt(i).Clicked(gtx)
	}
	h.g.handleDragOut(gtx, h.entries, h.sel != nil, h.sel, 0, len(h.entries))
	area := clip.Rect{Max: image.Pt(300, 100)}.Push(ops)
	event.Op(ops, &h.g.dragTag)
	for i := range h.entries {
		st := op.Offset(image.Pt(i*100, 0)).Push(ops)
		cgtx := gtx
		cgtx.Constraints = layout.Exact(image.Pt(90, 90))
		h.g.cellAt(i).Layout(cgtx, func(gtx layout.Context) layout.Dimensions {
			return layout.Dimensions{Size: gtx.Constraints.Max}
		})
		st.Pop()
	}
	area.Pop()
	h.r.Frame(ops)
}

func (h *gridDragHarness) pointer(kind pointer.Kind, btn pointer.Buttons, x, y float32) {
	h.r.Queue(pointer.Event{Kind: kind, Source: pointer.Mouse, Buttons: btn, Position: f32.Pt(x, y)})
	h.frame()
}

func paths(es []cache.Entry) []string {
	out := make([]string, len(es))
	for i, e := range es {
		out[i] = e.Path
	}
	return out
}

func TestGridDragOutStartsOncePastSlop(t *testing.T) {
	h := newGridDragHarness()
	h.pointer(pointer.Press, pointer.ButtonPrimary, 120, 40)
	h.pointer(pointer.Move, pointer.ButtonPrimary, 124, 42)
	if len(h.drags) != 0 {
		t.Fatalf("a move inside the slop dragged %v", h.drags)
	}
	h.pointer(pointer.Move, pointer.ButtonPrimary, 160, 40)
	h.pointer(pointer.Move, pointer.ButtonPrimary, 250, 40)
	if len(h.drags) != 1 || !reflect.DeepEqual(paths(h.drags[0]), []string{"/p/b.jpg"}) {
		t.Fatalf("drags = %v, want one drag of the pressed cell b.jpg", h.drags)
	}
	h.pointer(pointer.Release, 0, 250, 40)
	if h.g.cellAt(1).Clicked(layout.Context{Source: h.r.Source()}) {
		t.Fatal("the release after a drag counted as a click on the cell")
	}
}

func TestGridDragOutCarriesSelection(t *testing.T) {
	h := newGridDragHarness()
	h.sel = map[string]bool{"/p/a.jpg": true, "/p/c.jpg": true}
	h.frame()
	h.pointer(pointer.Press, pointer.ButtonPrimary, 220, 40)
	h.pointer(pointer.Move, pointer.ButtonPrimary, 260, 40)
	if len(h.drags) != 1 || !reflect.DeepEqual(paths(h.drags[0]), []string{"/p/c.jpg", "/p/a.jpg"}) {
		t.Fatalf("drags = %v, want the selection with the pressed c.jpg first", h.drags)
	}

	// A cell outside the selection drags alone.
	h.pointer(pointer.Release, 0, 260, 40)
	h.pointer(pointer.Press, pointer.ButtonPrimary, 120, 40)
	h.pointer(pointer.Move, pointer.ButtonPrimary, 160, 40)
	if len(h.drags) != 2 || !reflect.DeepEqual(paths(h.drags[1]), []string{"/p/b.jpg"}) {
		t.Fatalf("drags = %v, want b.jpg alone", h.drags)
	}
}

func TestGridDragOutIgnoresOtherPresses(t *testing.T) {
	h := newGridDragHarness()
	// Secondary button.
	h.pointer(pointer.Press, pointer.ButtonSecondary, 20, 40)
	h.pointer(pointer.Move, pointer.ButtonSecondary, 80, 40)
	h.pointer(pointer.Release, 0, 80, 40)
	// The gap between cells holds no press.
	h.pointer(pointer.Press, pointer.ButtonPrimary, 95, 40)
	h.pointer(pointer.Move, pointer.ButtonPrimary, 140, 40)
	h.pointer(pointer.Release, 0, 140, 40)
	if len(h.drags) != 0 {
		t.Fatalf("drags = %v, want none", h.drags)
	}
}
