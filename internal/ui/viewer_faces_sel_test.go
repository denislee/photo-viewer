package ui

import (
	"testing"

	"gioui.org/io/key"

	"github.com/dns/photo-viewer/internal/cache"
)

// TestViewerFaceSelectionIsPerPhoto is the UR-2 guard: a box selected on
// photo A does not survive a step to B. Y/N/X/Enter on B must not tag A's
// face (the nil controller would panic if a Retag were attempted) and Esc
// falls through to the viewer.
func TestViewerFaceSelectionIsPerPhoto(t *testing.T) {
	vf := newViewerFaces(nil, nil)
	vf.path = "/lib/a.jpg"
	vf.faces = []cache.FaceInfo{{Face: cache.Face{ID: 7, Path: "/lib/a.jpg"}}}
	vf.sel, vf.selPath = 0, "/lib/a.jpg"
	if _, ok := vf.selected("/lib/a.jpg"); !ok {
		t.Fatal("the selection on its own photo is not seen")
	}

	for _, name := range []key.Name{"X", "Y", "N", key.NameReturn, key.NameEscape} {
		vf.sel, vf.selPath = 0, "/lib/a.jpg"
		if vf.handleKey(key.Event{Name: name}, "/lib/clip.mp4") {
			t.Fatalf("%s on another photo was consumed as a face verdict for a.jpg's face", name)
		}
		if vf.sel != -1 {
			t.Fatalf("%s on another photo kept the selection %d", name, vf.sel)
		}
	}

	// Navigating clears the selection outright.
	vf.sel, vf.selPath = 0, "/lib/a.jpg"
	v := &Viewer{faces: vf}
	v.Close()
	if vf.sel != -1 {
		t.Fatalf("Close kept the face selection %d", vf.sel)
	}
}
