package ui

import "testing"

// cameraRowIndex returns the index of the rowCameras header in rows, or -1.
func cameraRowIndex(rows []sidebarRow) int {
	for k, r := range rows {
		if r.kind == rowCameras {
			return k
		}
	}
	return -1
}

// TestBuildRowsCamerasGroup covers the collapsible Cameras group: absent with
// no camera counts, a collapsed header otherwise, and the model rows (sorted)
// once expanded.
func TestBuildRowsCamerasGroup(t *testing.T) {
	root, treeDir := "/lib", "/lib"

	// No CameraViewPrefix keys: no Cameras row at all.
	s := NewSidebar()
	if rows := s.buildRows(root, treeDir, nil, map[string]int{root: 3}, 1, false); cameraRowIndex(rows) >= 0 {
		t.Fatalf("buildRows without camera counts has a rowCameras row: %+v", rows)
	}

	// Two models: the header sits right after Trash, totalling both counts,
	// and no model rows are visible while collapsed.
	rows := s.buildRows(root, treeDir, nil, map[string]int{
		CameraDir("Nikon D750"):   2,
		CameraDir("Canon EOS R5"): 5,
	}, 2, false)

	at := cameraRowIndex(rows)
	if at < 0 {
		t.Fatalf("no rowCameras row in %+v", rows)
	}
	if tr := rows[at-1]; tr.path != TrashView {
		t.Errorf("row before the Cameras header = %q, want the Trash row", tr.path)
	}
	header := rows[at]
	if header.countLabel != "7" {
		t.Errorf("Cameras header countLabel = %q, want \"7\"", header.countLabel)
	}
	if got := len(rows); got != at+2 {
		t.Errorf("collapsed rows = %d, want %d (header + library root only, no model rows)", got, at+2)
	}
	if next := rows[at+1]; next.path != treeDir {
		t.Errorf("row after collapsed header = %q, want the library root", next.path)
	}

	// Expanded: models by name, indented under the header, then the root.
	s.toggleCameras()
	rows = s.buildRows(root, treeDir, nil, map[string]int{
		CameraDir("Nikon D750"):   2,
		CameraDir("Canon EOS R5"): 5,
	}, 2, false)

	at = cameraRowIndex(rows)
	if at < 0 || at+3 >= len(rows) {
		t.Fatalf("expanded rows too short or no header: %+v", rows)
	}
	canon, nikon, rootRow := rows[at+1], rows[at+2], rows[at+3]
	if canon.label != "Canon EOS R5" || canon.path != CameraDir("Canon EOS R5") ||
		canon.countLabel != "5" || canon.indent != 1 {
		t.Errorf("first model row = %+v, want Canon EOS R5 count 5 indent 1", canon)
	}
	if nikon.label != "Nikon D750" || nikon.path != CameraDir("Nikon D750") || nikon.indent != 1 {
		t.Errorf("second model row = %+v, want Nikon D750 indent 1", nikon)
	}
	if rootRow.path != treeDir {
		t.Errorf("row after the models = %q, want the library root", rootRow.path)
	}
}

// TestSidebarActivateCamerasHeader checks that activating the header toggles
// the group and keeps keyboard focus in the sidebar (no OnPick).
func TestSidebarActivateCamerasHeader(t *testing.T) {
	s := NewSidebar()
	picked := false
	s.OnPick = func(string) { picked = true }
	s.rows = []sidebarRow{{label: "▸  Cameras", kind: rowCameras}}
	s.Selected = 0

	if got := s.Activate(); got {
		t.Errorf("Activate on the Cameras header = true, want false")
	}
	if !s.camerasExpanded {
		t.Errorf("camerasExpanded = false after Activate, want true")
	}
	if picked {
		t.Errorf("OnPick was called for the Cameras header")
	}
}
