package ui

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dns/photo-viewer/internal/cache"
	"github.com/dns/photo-viewer/internal/scan"
)

// faceFixture is a library with one photo in a subfolder that has a face
// confirmed as a named person, plus a photo at the root.
type faceFixture struct {
	root, sub, kept, other string
	personID               int64
}

func newFaceFixture(t *testing.T, c func(root string) *Controller) (*Controller, faceFixture) {
	t.Helper()
	root := t.TempDir()
	f := faceFixture{root: root, sub: filepath.Join(root, "sub")}
	if err := os.MkdirAll(f.sub, 0o755); err != nil {
		t.Fatal(err)
	}
	f.kept = filepath.Join(f.sub, "kept.jpg")
	f.other = filepath.Join(root, "other.jpg")
	for _, p := range []string{f.kept, f.other} {
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ctrl := c(root)
	idx := ctrl.Index()
	ctrl.scanInto(context.Background(), root)
	emb := make([]float32, 128)
	emb[0] = 1
	if _, err := idx.WriteFacesForPath(f.kept, 1, []cache.FaceOp{{
		Face:               cache.Face{Path: f.kept, ThumbMtime: 1, Embedding: emb, NBox: [4]float64{0.1, 0.1, 0.3, 0.3}},
		NewClusterCentroid: emb,
	}}); err != nil {
		t.Fatal(err)
	}
	fs, err := idx.FacesInPhoto(f.kept)
	if err != nil || len(fs) != 1 {
		t.Fatalf("FacesInPhoto = %v, %v", fs, err)
	}
	if f.personID, err = idx.CreatePerson("Ana"); err != nil {
		t.Fatal(err)
	}
	if _, err := idx.TagFaces([]int64{fs[0].ID}, cache.VerdictConfirmed, f.personID); err != nil {
		t.Fatal(err)
	}
	return ctrl, f
}

// assertKeptFace checks the confirmed face of kept survived: after a
// completed whole-library scan it is back, still named.
func assertKeptFace(t *testing.T, c *Controller, f faceFixture) {
	t.Helper()
	fs, err := c.Index().FacesInPhoto(f.kept)
	if err != nil {
		t.Fatal(err)
	}
	if len(fs) != 1 {
		t.Fatalf("kept photo has %d faces, want 1 (dropped by a partial scan)", len(fs))
	}
	if !fs[0].PersonID.Valid || fs[0].PersonID.Int64 != f.personID {
		t.Errorf("kept face person = %v, want %d (the confirmed tag was lost)", fs[0].PersonID, f.personID)
	}
}

// TestCancelledScanKeepsParkedFaces is UC-2: a whole-library scan whose walk
// was cancelled ends its result loop normally; it must not judge the index
// complete and drop the faces of every photo it did not reach.
func TestCancelledScanKeepsParkedFaces(t *testing.T) {
	c, f := newFaceFixture(t, func(root string) *Controller { return newTestController(t, root, t.TempDir()) })
	idx := c.Index()
	if err := idx.Clear(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if c.scanDirs(ctx, []string{f.root}, true) {
		t.Error("a cancelled scan reported it finished")
	}
	if !idx.FaceScanParked() {
		t.Error("a cancelled scan finished the Rebuild's face restore")
	}
	// The next complete scan restores everything.
	if !c.scanInto(context.Background(), f.root) {
		t.Fatal("whole-library scan did not finish")
	}
	assertKeptFace(t, c, f)
}

// holdWalk makes scanWalk deliver nothing for dir until release is closed (or
// the scan is cancelled), then walk it normally.
func holdWalk(t *testing.T, dir string, release <-chan struct{}) {
	t.Helper()
	orig := scanWalk
	scanWalk = func(ctx context.Context, root string, opts scan.WalkOptions) <-chan scan.Result {
		if filepath.Clean(root) != filepath.Clean(dir) {
			return orig(ctx, root, opts)
		}
		out := make(chan scan.Result)
		go func() {
			defer close(out)
			select {
			case <-release:
			case <-ctx.Done():
				return
			}
			for r := range orig(ctx, root, opts) {
				select {
				case out <- r:
				case <-ctx.Done():
					return
				}
			}
		}()
		return out
	}
	t.Cleanup(func() { scanWalk = orig })
}

// waitProc returns the first process of kind, waiting for it to appear.
func waitProc(t *testing.T, reg *ProcessRegistry, kind ProcKind) *Process {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, s := range reg.Snapshot() {
			if s.Kind == kind {
				if p := reg.Get(s.ID); p != nil {
					return p
				}
			}
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("no process of kind %v appeared", kind)
	return nil
}

// TestRebuildCancelledFromProcessBarKeepsFaces is UC-1: the process bar's
// Cancel on a Rebuild's "Indexing" row cancels only the scan's own context;
// the Rebuild must then skip its face phase (RestoreFaceScan(true), the tag
// sweep), which on the partial index would delete the faces and the durable
// tags of every photo not rescanned yet.
func TestRebuildCancelledFromProcessBarKeepsFaces(t *testing.T) {
	c, f := newFaceFixture(t, func(root string) *Controller { return newTestController(t, root, t.TempDir()) })
	reg := NewProcessRegistry(nil)
	c.SetProcessRegistry(reg)
	release := make(chan struct{})
	holdWalk(t, f.root, release)

	if err := c.Rebuild(); err != nil {
		t.Fatal(err)
	}
	waitProc(t, reg, ProcScan).Cancel()
	c.waitRebuild()
	if !c.Index().FaceScanParked() {
		t.Error("the cancelled Rebuild ran its face restore")
	}
	close(release)
	if !c.scanInto(context.Background(), f.root) {
		t.Fatal("whole-library scan did not finish")
	}
	assertKeptFace(t, c, f)
	waitRefreshSettled(t, c)
}

// TestNavigationDoesNotCancelRebuild is UC-3: SelectDir, PreviewDir and the
// sentinel views cancel the running folder scan, but not a Rebuild: its
// rescan and post-scan face phase run to the end.
func TestNavigationDoesNotCancelRebuild(t *testing.T) {
	c, f := newFaceFixture(t, func(root string) *Controller { return newTestController(t, root, t.TempDir()) })
	release := make(chan struct{})
	holdWalk(t, f.root, release)

	if err := c.Rebuild(); err != nil {
		t.Fatal(err)
	}
	c.PreviewDir(f.sub)
	c.SelectDir(FavoritesView)
	c.SelectDir(f.sub)
	close(release)
	c.waitRebuild()
	if c.Index().FaceScanParked() {
		t.Error("navigation stopped the Rebuild before its face restore")
	}
	if _, ok := c.Index().GetEntry(f.other); !ok {
		t.Error("the Rebuild's rescan did not finish: other.jpg not indexed")
	}
	assertKeptFace(t, c, f)
	waitRefreshSettled(t, c)
}

// TestRebuildBackfillWaitsForVacuum is UC-5: the idle backfill writes a page
// of camera models per 500 rows, and after Clear every row lacks one; started
// before the Rebuild's VACUUM it would block on VACUUM's lock past
// busy_timeout. It must start only after the VACUUM.
func TestRebuildBackfillWaitsForVacuum(t *testing.T) {
	c, f := newFaceFixture(t, func(root string) *Controller { return newTestController(t, root, t.TempDir()) })
	reg := NewProcessRegistry(nil)
	c.SetProcessRegistry(reg)

	var vacuumed, earlyBackfill atomic.Bool
	origVac := rebuildVacuum
	rebuildVacuum = func(c *Controller) error {
		time.Sleep(200 * time.Millisecond) // let an early backfill reach its prober
		err := origVac(c)
		vacuumed.Store(true)
		return err
	}
	t.Cleanup(func() { rebuildVacuum = origVac })
	unblock := make(chan struct{})
	origCam := cameraProber
	cameraProber = func(string) (string, bool) {
		if !vacuumed.Load() {
			earlyBackfill.Store(true)
		}
		<-unblock
		return "Cam", true
	}
	t.Cleanup(func() { cameraProber = origCam })
	c.EnableBackfill()

	if err := c.Rebuild(); err != nil {
		t.Fatal(err)
	}
	// Stop the backfill once it reached the camera step; its date step would
	// run exiftool.
	bf := waitProc(t, reg, ProcBackfill)
	bf.Cancel()
	close(unblock)
	c.waitRebuild()
	waitBackfill(t, "the backfill to stop", func() bool { return !c.backfillRunning.Load() })
	if earlyBackfill.Load() {
		t.Error("the backfill probed camera models before the Rebuild's VACUUM finished")
	}
	_ = f
	waitRefreshSettled(t, c)
}

// TestFolderScanSkipsOrphanSweep is TH-2: a folder click scans that folder;
// it must not list every rendition shard of the library (nor sweep renditions
// against an index that, during a Rebuild, is only partly rebuilt). A
// whole-library scan still sweeps.
func TestFolderScanSkipsOrphanSweep(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "a.jpg"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	cacheDir := t.TempDir()
	c := newTestController(t, root, cacheDir)
	c.scanInto(context.Background(), root)

	orphan := filepath.Join(cacheDir, "thumbs", "ff", "ff00000000000000000000000000000000000000.jpg")
	if err := os.MkdirAll(filepath.Dir(orphan), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(orphan, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A new file makes the folder scan write a row.
	if err := os.WriteFile(filepath.Join(sub, "b.jpg"), []byte("y"), 0o644); err != nil {
		t.Fatal(err)
	}
	// The sweep spares files created within a second of its start (TH-3).
	time.Sleep(1100 * time.Millisecond)
	c.scanInto(context.Background(), sub)
	if _, err := os.Stat(orphan); err != nil {
		t.Fatalf("a folder scan swept the rendition cache: %v", err)
	}
	c.scanInto(context.Background(), root)
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Errorf("the whole-library scan did not sweep the orphan (stat err = %v)", err)
	}
}

// TestRestoreKeepsFavorite is UC-4: deleting a favorite drops its row; the
// restore from the trash must bring the flag back.
func TestRestoreKeepsFavorite(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, "fav.jpg")
	if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := newTestController(t, root, t.TempDir())
	c.scanInto(context.Background(), root)
	if err := c.Index().SetFavorite(p, true); err != nil {
		t.Fatal(err)
	}
	c.DeletePaths([]string{p})
	if !c.DrainDeletions(5 * time.Second) {
		t.Fatal("delete did not finish")
	}
	trashed := cache.ListTrash(c.trashDir)
	if len(trashed) != 1 {
		t.Fatalf("trash holds %d items, want 1", len(trashed))
	}
	c.DeletePaths([]string{trashed[0].Path}) // a delete inside the trash restores
	if !c.DrainDeletions(5 * time.Second) {
		t.Fatal("restore did not finish")
	}
	waitRefreshSettled(t, c)
	if !c.Index().IsFavorite(p) {
		t.Error("restored file lost its favorite flag")
	}
}

// TestDeleteUpdatesGroupCounts is UC-6: a delete patches the path keys
// locally; the Cameras and Years rows must drop too.
func TestDeleteUpdatesGroupCounts(t *testing.T) {
	root := t.TempDir()
	day := filepath.Join(root, "2024-03-05")
	if err := os.MkdirAll(day, 0o755); err != nil {
		t.Fatal(err)
	}
	a, b := filepath.Join(day, "a.jpg"), filepath.Join(day, "b.jpg")
	for _, p := range []string{a, b} {
		if err := os.WriteFile(p, []byte(p), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	c := newTestController(t, root, t.TempDir())
	c.scanInto(context.Background(), root)
	if err := c.Index().SetCameras(map[string]string{a: "Cam", b: "Cam"}); err != nil {
		t.Fatal(err)
	}
	c.SelectDir(root)
	waitRefreshSettled(t, c)
	c.scheduleRefreshRecount(root)
	waitRefreshSettled(t, c)
	counts, _ := c.DirCountsWithVersion()
	if counts[CameraDir("Cam")] != 2 || counts[LibraryYearDir(2024)] != 2 {
		t.Fatalf("before: camera %d, year %d; want 2 and 2", counts[CameraDir("Cam")], counts[LibraryYearDir(2024)])
	}
	c.DeletePaths([]string{a})
	if !c.DrainDeletions(5 * time.Second) {
		t.Fatal("delete did not finish")
	}
	waitRefreshSettled(t, c)
	counts, _ = c.DirCountsWithVersion()
	if counts[CameraDir("Cam")] != 1 || counts[LibraryYearDir(2024)] != 1 {
		t.Errorf("after: camera %d, year %d; want 1 and 1", counts[CameraDir("Cam")], counts[LibraryYearDir(2024)])
	}
}

// TestFavoriteSurvivesRacingRefresh is UC-7: a refresh whose queries ran
// before a favorite write committed publishes the old flag; it must queue a
// refresh that shows the committed one.
func TestFavoriteSurvivesRacingRefresh(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, "a.jpg")
	if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := newTestController(t, root, t.TempDir())
	c.scanInto(context.Background(), root)
	c.SelectDir(root)
	waitRefreshSettled(t, c)

	hold, entered := make(chan struct{}), make(chan struct{}, 1)
	var holding atomic.Bool
	holding.Store(true)
	orig := refreshBeforePublish
	refreshBeforePublish = func() {
		if holding.CompareAndSwap(true, false) {
			entered <- struct{}{}
			<-hold
		}
	}
	t.Cleanup(func() { refreshBeforePublish = orig })

	c.scheduleRefresh(root)
	<-entered // the refresh has queried: a.jpg is not a favorite in its rows
	c.ToggleFavorite(p, false)
	c.FlushFavorites(5 * time.Second)
	close(hold)
	time.Sleep(20 * time.Millisecond)
	waitRefreshSettled(t, c)
	_, _, entries, _ := c.Snapshot()
	for _, e := range entries {
		if e.Path == p && !e.Favorite {
			t.Error("a refresh that raced the favorite write left the old flag on screen")
		}
	}
}

// TestCameraPageRefreshesOnlyCounts is UC-8: each stored page of camera
// models re-queries the Cameras counts, not the whole grid and sidebar.
func TestCameraPageRefreshesOnlyCounts(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, "a.jpg")
	if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := newTestController(t, root, t.TempDir())
	c.scanInto(context.Background(), root)
	c.SelectDir(root)
	waitRefreshSettled(t, c)
	c.scheduleRefreshRecount(root)
	waitRefreshSettled(t, c)

	if err := c.Index().SetCameras(map[string]string{p: "Cam"}); err != nil {
		t.Fatal(err)
	}
	before := c.refreshCalls.Load()
	c.afterCameraPage()
	waitRefreshSettled(t, c)
	if n := c.refreshCalls.Load() - before; n != 0 {
		t.Errorf("a camera page ran %d full refreshes, want 0", n)
	}
	counts, _ := c.DirCountsWithVersion()
	if counts[CameraDir("Cam")] != 1 {
		t.Errorf("Cameras count = %d, want 1", counts[CameraDir("Cam")])
	}
}
