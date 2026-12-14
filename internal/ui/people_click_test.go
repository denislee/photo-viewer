package ui

import (
	"image"
	"testing"

	"gioui.org/f32"
	"gioui.org/io/input"
	"gioui.org/io/pointer"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/op/clip"
	"gioui.org/unit"

	"github.com/dns/photo-viewer/internal/cache"
)

// peopleClickHarness lays the overview's cards out in one row of 100 px
// slots, in the current card order, through a real Gio router, and records
// which card a click activates (the dispatch layoutCard does).
type peopleClickHarness struct {
	r      input.Router
	p      *PeoplePane
	opened []int64
}

func (h *peopleClickHarness) frame() {
	ops := new(op.Ops)
	gtx := layout.Context{
		Ops:         ops,
		Source:      h.r.Source(),
		Metric:      unit.Metric{PxPerDp: 1, PxPerSp: 1},
		Constraints: layout.Exact(image.Pt(400, 100)),
	}
	cards := h.p.cards()
	h.p.ensureClicks(cards, nil)
	for i, c := range cards {
		cl := h.p.cardClick(c)
		if cl.Clicked(gtx) {
			h.opened = append(h.opened, c.group.ClusterID)
		}
		st := op.Offset(image.Pt(i*100, 0)).Push(ops)
		area := clip.Rect{Max: image.Pt(90, 90)}.Push(ops)
		cgtx := gtx
		cgtx.Constraints = layout.Exact(image.Pt(90, 90))
		cl.Layout(cgtx, func(gtx layout.Context) layout.Dimensions {
			return layout.Dimensions{Size: gtx.Constraints.Max}
		})
		area.Pop()
		st.Pop()
	}
	h.r.Frame(ops)
}

func (h *peopleClickHarness) pointer(kind pointer.Kind, btn pointer.Buttons, x float32) {
	h.r.Queue(pointer.Event{Kind: kind, Source: pointer.Mouse, Buttons: btn, Position: f32.Pt(x, 40)})
	h.frame()
}

// TestPeopleClickSurvivesReorder is the UV-5 guard: a press on group 10's
// card, then a reload that re-orders the groups (a detection pass grows
// group 20 past it), then the release at the same spot must not open group
// 20, the card that slid under the pointer.
func TestPeopleClickSurvivesReorder(t *testing.T) {
	snap := func(ver uint64, ids ...int64) PeopleSnapshot {
		s := PeopleSnapshot{Ver: ver, Full: true}
		for _, id := range ids {
			s.Groups = append(s.Groups, cache.Group{ClusterID: id, Faces: 5})
		}
		return s
	}
	h := &peopleClickHarness{p: NewPeoplePane(nil, nil)}
	h.p.setSnapshotForTest(snap(1, 10, 20), 4)
	h.frame()

	h.pointer(pointer.Press, pointer.ButtonPrimary, 40)
	h.p.snap, h.p.loaded = snap(2, 20, 10), true // the reload
	h.frame()
	h.pointer(pointer.Release, 0, 40)
	for _, id := range h.opened {
		if id != 10 {
			t.Fatalf("a click pressed on group 10 opened group %d after a reload", id)
		}
	}

	// A plain click still opens the card under the pointer.
	h.opened = nil
	h.pointer(pointer.Press, pointer.ButtonPrimary, 140)
	h.pointer(pointer.Release, 0, 140)
	if len(h.opened) != 1 || h.opened[0] != 10 {
		t.Fatalf("click on slot 1 opened %v, want [10]", h.opened)
	}
}
