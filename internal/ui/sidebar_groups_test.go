package ui

import "testing"

// groupRowIndex returns the index of group g's header row in rows, or -1.
func groupRowIndex(rows []sidebarRow, g sidebarGroup) int {
	for k, r := range rows {
		if r.kind == rowGroup && r.group == g {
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
	if rows := s.buildRows(root, treeDir, nil, map[string]int{root: 3}, 1, false); groupRowIndex(rows, groupCameras) >= 0 {
		t.Fatalf("buildRows without camera counts has a Cameras group row: %+v", rows)
	}

	// Two models: the header sits right after Trash, totalling both counts,
	// and no model rows are visible while collapsed.
	rows := s.buildRows(root, treeDir, nil, map[string]int{
		CameraDir("Nikon D750"):   2,
		CameraDir("Canon EOS R5"): 5,
	}, 2, false)

	at := groupRowIndex(rows, groupCameras)
	if at < 0 {
		t.Fatalf("no Cameras group row in %+v", rows)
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
	s.toggleGroup(groupCameras)
	rows = s.buildRows(root, treeDir, nil, map[string]int{
		CameraDir("Nikon D750"):   2,
		CameraDir("Canon EOS R5"): 5,
	}, 2, false)

	at = groupRowIndex(rows, groupCameras)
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

// TestBuildRowsYearsGroup covers the collapsible Years group: a collapsed
// header totalling the per-year counts, then the years newest-first with their
// counts once expanded, and no header at all without LibraryYearViewPrefix
// keys.
func TestBuildRowsYearsGroup(t *testing.T) {
	root, treeDir := "/lib", "/lib"

	s := NewSidebar()
	counts := map[string]int{
		root:                    6,
		LibraryYearDir(2023):    2,
		LibraryYearDir(2024):    3,
		LibraryYearDir(2019):    1,
		CameraDir("Nikon D750"): 4,
	}
	rows := s.buildRows(root, treeDir, nil, counts, 1, false)

	camAt := groupRowIndex(rows, groupCameras)
	at := groupRowIndex(rows, groupYears)
	if camAt < 0 {
		t.Fatalf("no Cameras group row in %+v", rows)
	}
	if at != camAt+1 {
		t.Fatalf("Years header at %d, want right after the Cameras header at %d: %+v", at, camAt, rows)
	}
	if got := rows[at].countLabel; got != "6" {
		t.Errorf("Years header countLabel = %q, want \"6\" (2+3+1)", got)
	}
	if at+1 >= len(rows) {
		t.Fatalf("no row after the collapsed Years header: %+v", rows)
	}
	if next := rows[at+1]; next.path != root {
		t.Errorf("row after collapsed Years header = %q, want the library root", next.path)
	}

	// Expanded: years newest first, indented, with their counts, then the root.
	s.toggleGroup(groupYears)
	rows = s.buildRows(root, treeDir, nil, counts, 1, false)
	at = groupRowIndex(rows, groupYears)
	if at < 0 || at+3 >= len(rows) {
		t.Fatalf("expanded rows too short or no Years header: %+v", rows)
	}
	want := []struct {
		label, path, count string
	}{
		{"2024", LibraryYearDir(2024), "3"},
		{"2023", LibraryYearDir(2023), "2"},
		{"2019", LibraryYearDir(2019), "1"},
	}
	for i, w := range want {
		r := rows[at+1+i]
		if r.label != w.label || r.path != w.path || r.countLabel != w.count || r.indent != 1 {
			t.Errorf("year row %d = %+v, want label %q path %q count %q indent 1",
				i, r, w.label, w.path, w.count)
		}
	}
	if rootRow := rows[at+4]; rootRow.path != root {
		t.Errorf("row after the years = %q, want the library root", rootRow.path)
	}

	// No LibraryYearViewPrefix keys: no Years header.
	rows = s.buildRows(root, treeDir, nil, map[string]int{root: 3}, 3, false)
	if at := groupRowIndex(rows, groupYears); at >= 0 {
		t.Errorf("buildRows without library years has a Years group row: %+v", rows[at])
	}
}

// TestCameraProgressLabel pins the formatting of the backfill's camera-step
// progress: only a running step with a known total yields a label, done is
// clamped to total so the percentage never exceeds 100.
func TestCameraProgressLabel(t *testing.T) {
	tests := []struct {
		done, total int64
		running     bool
		want        string
	}{
		{0, 0, false, ""},
		{5, 10, false, ""},
		{0, 200, true, "reading 0%"},
		{50, 200, true, "reading 25%"},
		{250, 200, true, "reading 100%"},
		{3, 0, true, ""},
	}
	for _, tc := range tests {
		if got := cameraProgressLabel(tc.done, tc.total, tc.running); got != tc.want {
			t.Errorf("cameraProgressLabel(%d, %d, %v) = %q, want %q",
				tc.done, tc.total, tc.running, got, tc.want)
		}
	}
}

// TestCamerasHeaderShowsProgress covers CameraProgress on the Cameras header:
// it makes the header appear before any model is known, it overrides the
// summed count once models are known, and clearing it invalidates the
// buildRows memo even when every other input (countsVer included) is
// unchanged — with no models left, the header then disappears.
func TestCamerasHeaderShowsProgress(t *testing.T) {
	root, treeDir := "/lib", "/lib"
	s := NewSidebar()
	s.CameraProgress = "reading 25%"

	// No camera counts: progress alone creates the header, right after Trash.
	counts := map[string]int{root: 3}
	rows := s.buildRows(root, treeDir, nil, counts, 7, false)
	at := groupRowIndex(rows, groupCameras)
	if at < 1 {
		t.Fatalf("no Cameras header with CameraProgress set: %+v", rows)
	}
	if tr := rows[at-1]; tr.path != TrashView {
		t.Errorf("row before the Cameras header = %q, want the Trash row", tr.path)
	}
	if got := rows[at].countLabel; got != "reading 25%" {
		t.Errorf("Cameras header countLabel = %q, want %q", got, "reading 25%")
	}

	// Clearing the progress with the same countsVer and counts must rebuild
	// (the memo keys on CameraProgress) and drop the header again.
	s.CameraProgress = ""
	rows = s.buildRows(root, treeDir, nil, counts, 7, false)
	if at := groupRowIndex(rows, groupCameras); at >= 0 {
		t.Errorf("stale memo kept the Cameras header after CameraProgress cleared: %+v", rows[at])
	}

	// Known models plus progress: the progress string still wins the count.
	s.CameraProgress = "reading 25%"
	withModels := map[string]int{CameraDir("Canon EOS R5"): 4}
	rows = s.buildRows(root, treeDir, nil, withModels, 8, false)
	at = groupRowIndex(rows, groupCameras)
	if at < 0 {
		t.Fatalf("no Cameras header with camera counts: %+v", rows)
	}
	if got := rows[at].countLabel; got != "reading 25%" {
		t.Errorf("Cameras header countLabel = %q, want the progress string %q", got, "reading 25%")
	}

	// With the progress done, the header falls back to the summed counts.
	s.CameraProgress = ""
	rows = s.buildRows(root, treeDir, nil, withModels, 8, false)
	at = groupRowIndex(rows, groupCameras)
	if at < 0 {
		t.Fatalf("no Cameras header after the progress ended: %+v", rows)
	}
	if got := rows[at].countLabel; got != "4" {
		t.Errorf("Cameras header countLabel = %q, want the summed count %q", got, "4")
	}
}

// TestSidebarActivateCamerasHeader checks that activating the header toggles
// the group and keeps keyboard focus in the sidebar (no OnPick).
func TestSidebarActivateCamerasHeader(t *testing.T) {
	s := NewSidebar()
	picked := false
	s.OnPick = func(string) { picked = true }
	s.rows = []sidebarRow{{label: "▸  Cameras", kind: rowGroup, group: groupCameras}}
	s.Selected = 0

	if got := s.Activate(); got {
		t.Errorf("Activate on the Cameras header = true, want false")
	}
	if !s.groupExpanded[groupCameras] {
		t.Errorf("groupExpanded[groupCameras] = false after Activate, want true")
	}
	if picked {
		t.Errorf("OnPick was called for the Cameras header")
	}
}
