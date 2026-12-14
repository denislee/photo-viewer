package ui

import (
	"image"
	"path/filepath"
	"testing"
	"time"

	"gioui.org/io/input"
	"gioui.org/io/key"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/unit"
)

// TestSearchEnterPicksFromCurrentQuery drives the palette through a real Gio
// router: the last keystroke and Enter arrive in the same frame. UV-7: the
// pick comes from the results of the query as typed, not the previous one.
// UV-6: the pick closes the palette and Layout does not re-pin the
// candidate list Close let go of.
func TestSearchEnterPicksFromCurrentQuery(t *testing.T) {
	t.Run("typed", func(t *testing.T) { searchEnterPick(t, true) })
	t.Run("enter only", func(t *testing.T) { searchEnterPick(t, false) })
}

func searchEnterPick(t *testing.T, typed bool) {
	idx, root := newSearchIndex(t, 8) // a.jpg … h.jpg
	v := NewFuzzySearchView(idx)
	v.rebuildCandidates(root)
	v.Show(root)
	var picked []string
	v.OnPick = func(path string, isDir bool) {
		picked = append(picked, path)
		v.Close()
	}
	th := NewTheme()
	var r input.Router
	frame := func(focus bool) {
		ops := new(op.Ops)
		gtx := layout.Context{
			Ops:         ops,
			Now:         time.Now(),
			Source:      r.Source(),
			Metric:      unit.Metric{PxPerDp: 1, PxPerSp: 1},
			Constraints: layout.Exact(image.Pt(600, 400)),
		}
		if focus {
			v.FocusEditor(gtx)
		}
		v.Layout(gtx, th)
		r.Frame(ops)
	}
	frame(true)
	frame(false)
	if v.lastQuery != "" || len(v.results) == 0 {
		t.Fatalf("first frames: query %q, %d results", v.lastQuery, len(v.results))
	}

	if typed {
		r.Queue(key.EditEvent{Text: "h.jpg"}, key.Event{Name: key.NameReturn, State: key.Press})
	} else {
		r.Queue(key.Event{Name: key.NameReturn, State: key.Press})
	}
	frame(false)

	if len(picked) != 1 || (typed && picked[0] != filepath.Join(root, "h.jpg")) {
		t.Fatalf("picked %v (typed=%v)", picked, typed)
	}
	if v.Open || v.activeCandidates != nil || v.results != nil {
		t.Fatalf("after the pick: open=%v, %d candidates and %d results pinned", v.Open, len(v.activeCandidates), len(v.results))
	}
}
