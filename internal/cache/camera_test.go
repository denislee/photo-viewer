package cache

import (
	"slices"
	"testing"
	"time"

	"github.com/dns/photo-viewer/internal/scan"
)

// cameraSeed indexes six rows — three Canon EOS R5 (two photos and a video),
// one iPhone 13 photo, one photo whose metadata names no camera and one row
// never probed (camera NULL) — and returns their paths plus the shared mtime.
func cameraSeed(t *testing.T, idx *Index) (map[string]string, time.Time) {
	t.Helper()
	mtime := time.Unix(1_700_000_000, 0)
	paths := map[string]string{
		"canon1":   "/lib/2024-01-01/canon1.jpg",
		"canon2":   "/lib/2024-01-02/canon2.jpg",
		"canonvid": "/lib/2024-01-03/canon.mp4",
		"iphone":   "/lib/2024-01-04/iphone.jpg",
		"nomodel":  "/lib/2024-01-05/nomodel.jpg",
		"unprobed": "/lib/2024-01-06/unprobed.jpg",
	}
	results := make([]scan.Result, 0, len(paths))
	for name, p := range paths {
		typ := scan.TypePhoto
		if name == "canonvid" {
			typ = scan.TypeVideo
		}
		results = append(results, scan.Result{Path: p, Type: typ, Size: 10, ModTime: mtime})
	}
	if got := idx.ReconcileBatch(results); len(got) != len(results) {
		t.Fatalf("ReconcileBatch = %d entries, want %d", len(got), len(results))
	}
	if err := idx.SetCameras(map[string]string{
		paths["canon1"]:   "Canon EOS R5",
		paths["canon2"]:   "Canon EOS R5",
		paths["canonvid"]: "Canon EOS R5",
		paths["iphone"]:   "iPhone 13",
		paths["nomodel"]:  "",
	}); err != nil {
		t.Fatalf("SetCameras: %v", err)
	}
	return paths, mtime
}

// TestCameraCounts checks the sidebar/backfill counts: ordered by model, with
// the media filter applied and "" / NULL rows excluded.
func TestCameraCounts(t *testing.T) {
	idx, cleanup := loadEmpty(t)
	defer cleanup()
	cameraSeed(t, idx)

	got, err := idx.CameraCounts("All", true)
	if err != nil {
		t.Fatalf("CameraCounts: %v", err)
	}
	want := []CameraCount{{Model: "Canon EOS R5", Count: 3}, {Model: "iPhone 13", Count: 1}}
	if !slices.Equal(got, want) {
		t.Errorf("CameraCounts(All) = %+v, want %+v", got, want)
	}

	videos, err := idx.CameraCounts("Videos", true)
	if err != nil {
		t.Fatalf("CameraCounts(Videos): %v", err)
	}
	wantVideos := []CameraCount{{Model: "Canon EOS R5", Count: 1}}
	if !slices.Equal(videos, wantVideos) {
		t.Errorf("CameraCounts(Videos) = %+v, want %+v", videos, wantVideos)
	}
}

// TestCameraViewListing checks that a camera view lists exactly that model's
// entries in path order, and that CountView agrees with the page.
func TestCameraViewListing(t *testing.T) {
	idx, cleanup := loadEmpty(t)
	defer cleanup()
	paths, _ := cameraSeed(t, idx)

	v := View{Kind: "camera", Camera: "Canon EOS R5", Filter: "All", ShowRAW: true}
	got := idx.ListPage(v, 0, 0)
	gotPaths := make([]string, len(got))
	for k, e := range got {
		gotPaths[k] = e.Path
	}
	want := []string{paths["canon1"], paths["canon2"], paths["canonvid"]}
	if !slices.Equal(gotPaths, want) {
		t.Errorf("ListPage(camera) = %v, want %v", gotPaths, want)
	}
	if n := idx.CountView(v); n != 3 {
		t.Errorf("CountView(camera) = %d, want 3", n)
	}
}

// TestCameraMissingProbe checks the backfill's work list: only the row never
// probed is reported missing.
func TestCameraMissingProbe(t *testing.T) {
	idx, cleanup := loadEmpty(t)
	defer cleanup()
	paths, _ := cameraSeed(t, idx)

	n, err := idx.CountMissingCamera()
	if err != nil {
		t.Fatalf("CountMissingCamera: %v", err)
	}
	if n != 1 {
		t.Errorf("CountMissingCamera = %d, want 1", n)
	}
	missing, err := idx.PathsMissingCamera("", 10)
	if err != nil {
		t.Fatalf("PathsMissingCamera: %v", err)
	}
	want := []string{paths["unprobed"]}
	if !slices.Equal(missing, want) {
		t.Errorf("PathsMissingCamera = %v, want %v", missing, want)
	}
}

// TestReconcileClearsCamera checks the upsert's cache invalidation: a changed
// size/mtime drops the probed camera (back to NULL), while an unchanged row
// keeps it.
func TestReconcileClearsCamera(t *testing.T) {
	idx, cleanup := loadEmpty(t)
	defer cleanup()
	paths, mtime := cameraSeed(t, idx)

	// Unchanged row: the upsert's WHERE guard skips it, so the camera stays.
	idx.ReconcileBatch([]scan.Result{{
		Path: paths["iphone"], Type: scan.TypePhoto, Size: 10, ModTime: mtime,
	}})
	counts, err := idx.CameraCounts("All", true)
	if err != nil {
		t.Fatalf("CameraCounts: %v", err)
	}
	want := []CameraCount{{Model: "Canon EOS R5", Count: 3}, {Model: "iPhone 13", Count: 1}}
	if !slices.Equal(counts, want) {
		t.Fatalf("CameraCounts after unchanged reconcile = %+v, want %+v", counts, want)
	}

	// Different mtime: the row updates and its cached camera is NULLed.
	idx.ReconcileBatch([]scan.Result{{
		Path: paths["canon2"], Type: scan.TypePhoto, Size: 10, ModTime: mtime.Add(time.Hour),
	}})
	n, err := idx.CountMissingCamera()
	if err != nil {
		t.Fatalf("CountMissingCamera: %v", err)
	}
	if n != 2 {
		t.Errorf("CountMissingCamera after changed reconcile = %d, want 2", n)
	}
}

// TestMovePathCarriesCamera checks that a rename keeps the probed model: the
// counts are unchanged and the camera view lists the new path.
func TestMovePathCarriesCamera(t *testing.T) {
	idx, cleanup := loadEmpty(t)
	defer cleanup()
	paths, _ := cameraSeed(t, idx)

	before, err := idx.CameraCounts("All", true)
	if err != nil {
		t.Fatalf("CameraCounts: %v", err)
	}
	newPath := "/lib/2024-09-09/canon1.jpg"
	if err := idx.MovePath(paths["canon1"], newPath); err != nil {
		t.Fatalf("MovePath: %v", err)
	}

	after, err := idx.CameraCounts("All", true)
	if err != nil {
		t.Fatalf("CameraCounts after MovePath: %v", err)
	}
	if !slices.Equal(before, after) {
		t.Errorf("CameraCounts after MovePath = %+v, want unchanged %+v", after, before)
	}

	v := View{Kind: "camera", Camera: "Canon EOS R5", Filter: "All", ShowRAW: true}
	list := idx.ListPage(v, 0, 0)
	gotPaths := make([]string, len(list))
	for k, e := range list {
		gotPaths[k] = e.Path
	}
	want := []string{paths["canon2"], paths["canonvid"], newPath}
	if !slices.Equal(gotPaths, want) {
		t.Errorf("camera view after MovePath = %v, want %v", gotPaths, want)
	}
}
