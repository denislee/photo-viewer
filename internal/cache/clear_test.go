package cache

import (
	"slices"
	"testing"

	"github.com/dns/photo-viewer/internal/scan"
)

// TestClear verifies the Rebuild primitive: Clear empties entries but keeps
// the face layer (FR-02), while leaving the same *Index handle usable. This is the core of
// I-01 — a rebuild must not delete/reopen the db (which orphaned the WAL and
// invalidated long-lived *Index captures); it resets the live handle instead.
func TestClear(t *testing.T) {
	idx, cleanup := loadEmpty(t)
	defer cleanup()

	root := "/lib"
	seed(t, idx, root, 5)

	// Add a face + cluster so Clear's faces-table wipe is exercised too.
	if _, err := idx.WriteFacesForPath(root+"/000000.jpg", 1, []FaceOp{{
		Face:               Face{Path: root + "/000000.jpg", ThumbMtime: 1, BBox: [4]int{1, 2, 3, 4}, Embedding: []float32{0.1, 0.2}},
		NewClusterCentroid: []float32{0.1, 0.2},
	}}); err != nil {
		t.Fatalf("WriteFacesForPath: %v", err)
	}

	if got := idx.Count(); got != 5 {
		t.Fatalf("before Clear: Count = %d, want 5", got)
	}
	if got := len(idx.AllClusters()); got != 1 {
		t.Fatalf("before Clear: clusters = %d, want 1", got)
	}
	if got := len(idx.LoadFaceFreshness()); got != 1 {
		t.Fatalf("before Clear: face rows = %d, want 1", got)
	}

	if err := idx.Clear(); err != nil {
		t.Fatalf("Clear: %v", err)
	}

	if got := idx.Count(); got != 0 {
		t.Errorf("after Clear: Count = %d, want 0", got)
	}
	if got := len(idx.AllClusters()); got != 1 {
		t.Errorf("after Clear: clusters = %d, want 1 (kept for Regroup)", got)
	}
	if got := len(idx.LoadFaceFreshness()); got != 0 {
		t.Errorf("after Clear: freshness rows = %d, want 0 (parked)", got)
	}

	// The handle must remain live — the whole point of clearing in place is
	// that the same *Index keeps working (no reopen, no stale capture).
	seed(t, idx, root, 3)
	if got := idx.Count(); got != 3 {
		t.Fatalf("after re-seed on same handle: Count = %d, want 3", got)
	}
}

// TestRestoreFaceScan is FR-02's cache regression test: after Clear and a
// rescan of the same path, RestoreFaceScan gives the path back its face rows
// and face_thumb_mtime, so nothing is re-detected; a path the rescan did not
// bring back loses its faces and its emptied cluster. Negative control: the
// rescanned row has no freshness before the restore (what made every photo
// re-detect).
func TestRestoreFaceScan(t *testing.T) {
	idx, cleanup := loadEmpty(t)
	defer cleanup()
	seed(t, idx, "/lib", 2)
	keep, gone := "/lib/000000.jpg", "/lib/000001.jpg"
	for k, p := range []string{keep, gone} {
		if _, err := idx.WriteFacesForPath(p, 7, []FaceOp{{
			Face:               Face{Path: p, ThumbMtime: 7, BBox: [4]int{1, 2, 3, 4}, Embedding: vec(k, 1)},
			NewClusterCentroid: vec(k, 1),
		}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := idx.Clear(); err != nil {
		t.Fatal(err)
	}
	seed(t, idx, "/lib", 1) // the rescan finds only keep
	if got := idx.LoadFaceFreshness()[keep]; got != 0 {
		t.Fatalf("negative control: freshness before restore = %d, want 0", got)
	}
	// A partial restore (after an ordinary scan) restores freshness but must
	// leave the parked rows, so the Rebuild's complete restore still runs.
	if n, err := idx.RestoreFaceScan(false); err != nil || n != 1 {
		t.Fatalf("partial RestoreFaceScan = %d, %v; want 1", n, err)
	}
	if fs, _ := idx.FacesInPhoto(gone); len(fs) != 1 {
		t.Fatalf("partial restore dropped %s's faces", gone)
	}
	if _, err := idx.RestoreFaceScan(true); err != nil {
		t.Fatal(err)
	}
	if got := idx.LoadFaceFreshness()[keep]; got != 7 {
		t.Errorf("freshness of %s = %d, want 7", keep, got)
	}
	if fs, _ := idx.FacesInPhoto(keep); len(fs) != 1 {
		t.Errorf("%s faces = %d, want 1", keep, len(fs))
	}
	if fs, _ := idx.FacesInPhoto(gone); len(fs) != 0 {
		t.Errorf("%s faces = %d, want 0", gone, len(fs))
	}
	if got := len(idx.AllClusters()); got != 1 {
		t.Errorf("clusters = %d, want 1 (the gone path's emptied)", got)
	}
	if got := countRows(t, idx, "SELECT COUNT(*) FROM face_scan_keep"); got != 0 {
		t.Errorf("face_scan_keep rows = %d, want 0", got)
	}
	if n, err := idx.RestoreFaceScan(true); err != nil || n != 0 {
		t.Errorf("second restore = %d, %v; want a no-op", n, err)
	}
}

// TestForEachFaceStale is FR-05's regression test: an entry whose face scan
// recorded its own mtime is not streamed; an unscanned entry, a ±1 s stamp
// (FAT) and a non-candidate type are handled as documented. Negative
// control: ForEachEntry streams the fresh entry too.
func TestForEachFaceStale(t *testing.T) {
	idx, cleanup := loadEmpty(t)
	defer cleanup()
	seed(t, idx, "/lib", 3)
	all := map[string]Entry{}
	idx.ForEachEntry(func(e Entry) bool { all[e.Path] = e; return true })
	fresh, fat, unscanned := "/lib/000000.jpg", "/lib/000001.jpg", "/lib/000002.jpg"
	for p, off := range map[string]int64{fresh: 0, fat: 1} {
		if _, err := idx.WriteFacesForPath(p, all[p].ModTime.Unix()+off, nil); err != nil {
			t.Fatal(err)
		}
	}
	var got []string
	idx.ForEachFaceStale([]scan.MediaType{scan.TypePhoto}, func(e Entry) bool { got = append(got, e.Path); return true })
	if want := []string{fat, unscanned}; !slices.Equal(got, want) {
		t.Errorf("stale = %v, want %v", got, want)
	}
	got = nil
	idx.ForEachFaceStale([]scan.MediaType{scan.TypeVideo}, func(e Entry) bool { got = append(got, e.Path); return true })
	if len(got) != 0 {
		t.Errorf("video filter streamed %v", got)
	}
	// The paged form the detection pass uses (ML-47) applies the same filter.
	types := []scan.MediaType{scan.TypePhoto}
	if n := idx.CountFaceCandidates(types, true); n != 2 {
		t.Errorf("CountFaceCandidates(stale) = %d, want 2", n)
	}
	if n := idx.CountFaceCandidates(types, false); n != 3 {
		t.Errorf("CountFaceCandidates(all) = %d, want 3", n)
	}
	var paged []string
	for after := ""; ; {
		page := idx.FaceCandidatesPage(types, true, after, 1)
		if len(page) == 0 {
			break
		}
		paged = append(paged, page[0].Path)
		after = page[0].Path
	}
	if want := []string{fat, unscanned}; !slices.Equal(paged, want) {
		t.Errorf("paged stale = %v, want %v", paged, want)
	}
	if len(all) != 3 {
		t.Errorf("negative control: ForEachEntry streamed %d, want 3", len(all))
	}
}
