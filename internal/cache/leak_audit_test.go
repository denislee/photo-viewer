package cache

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/dns/photo-viewer/internal/scan"
)

// Regression tests for the 2026-12-08 memory-leak audit items owned by the
// index: ML-07, ML-08, ML-10, ML-11, ML-19, ML-20, U-2 and U-8.

// TestLoadPoolLimits is ML-07's regression test: the pool is capped and an
// idle connection is closed after connMaxIdleTime, handing its page cache
// back. Negative control: without SetMaxOpenConns/SetConnMaxIdleTime the cap
// reads 0 (unlimited) and no connection is ever closed for idling.
func TestLoadPoolLimits(t *testing.T) {
	old := connMaxIdleTime
	connMaxIdleTime = 50 * time.Millisecond
	t.Cleanup(func() { connMaxIdleTime = old })
	idx, cleanup := loadEmpty(t)
	defer cleanup()
	if got := idx.db.Stats().MaxOpenConnections; got != maxOpenConns || got < 4 {
		t.Fatalf("MaxOpenConnections = %d, want %d (>= 4)", got, maxOpenConns)
	}
	seed(t, idx, "/lib", 3)
	if idx.Count() != 3 {
		t.Fatal("setup: Count != 3")
	}
	deadline := time.Now().Add(5 * time.Second)
	for idx.db.Stats().MaxIdleTimeClosed == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("no idle connection closed after %v: %+v", connMaxIdleTime, idx.db.Stats())
		}
		time.Sleep(20 * time.Millisecond)
	}
	// The pool reopens on demand.
	if idx.Count() != 3 {
		t.Error("Count after the idle close != 3")
	}
}

// TestListMediaDatesReleasesConnOnScanError is ML-08's regression test: a
// NULL size makes the Scan fail, and the rows (with their connection and
// read snapshot) must still be released. Negative control: without the
// deferred Close the connection stays in use.
func TestListMediaDatesReleasesConnOnScanError(t *testing.T) {
	idx, cleanup := loadEmpty(t)
	defer cleanup()
	seed(t, idx, "/lib", 2)
	if _, err := idx.db.Exec("UPDATE entries SET size = NULL WHERE path = ?", "/lib/000000.jpg"); err != nil {
		t.Fatal(err)
	}
	if _, err := idx.ListMediaDates(); err == nil {
		t.Fatal("ListMediaDates with a NULL size: want a Scan error")
	}
	if got := idx.db.Stats().InUse; got != 0 {
		t.Fatalf("connections in use after the Scan error = %d, want 0", got)
	}
}

// TestLoadClosesDBOnEarlyError is ML-20's regression test: a Load that fails
// on one of its early schema statements closes the *sql.DB it opened.
// Negative control: without the deferred close the captured handle still
// pings.
func TestLoadClosesDBOnEarlyError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.db")
	// A view named entries makes CREATE TABLE IF NOT EXISTS a no-op and the
	// first CREATE INDEX on it fail: an early error path.
	pre, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pre.Exec("CREATE VIEW entries AS SELECT 'x' AS path, 1 AS size"); err != nil {
		t.Fatal(err)
	}
	pre.Close()

	var opened *sql.DB
	orig := sqlOpen
	sqlOpen = func(driver, dsn string) (*sql.DB, error) {
		db, err := orig(driver, dsn)
		opened = db
		return db, err
	}
	t.Cleanup(func() { sqlOpen = orig })

	if idx, err := Load(path); err == nil {
		idx.Close()
		t.Fatal("Load over a view named entries: want an error")
	}
	if opened == nil {
		t.Fatal("sqlOpen was not called")
	}
	if err := opened.Ping(); err == nil {
		opened.Close()
		t.Fatal("Load returned an error but left its *sql.DB open")
	}
}

// TestLoadFaceFreshnessErrorIsNil is U-2's cache half: a failed read returns
// nil (not loaded), never an empty map the pipeline would take as "nothing is
// fresh". Negative control: the old code returned map[string]int64{}.
func TestLoadFaceFreshnessErrorIsNil(t *testing.T) {
	idx, cleanup := loadEmpty(t)
	defer cleanup()
	if got := idx.LoadFaceFreshness(); got == nil {
		t.Fatal("setup: a working read must return a non-nil map")
	}
	idx.db.Close()
	if got := idx.LoadFaceFreshness(); got != nil {
		t.Fatalf("LoadFaceFreshness on a closed db = %#v, want nil", got)
	}
}

// TestClearKeepsFavorites is U-8's regression test: a Rebuild (Clear + the
// rescan's upsert) keeps every favorite, drops the other rows, and the
// upsert still refreshes a kept row whose file changed. Negative control:
// with Clear deleting every row the favorite is gone.
func TestClearKeepsFavorites(t *testing.T) {
	idx, cleanup := loadEmpty(t)
	defer cleanup()
	es := seed(t, idx, "/lib", 3)
	fav, changed := es[0].Path, es[1].Path
	for _, p := range []string{fav, changed} {
		if err := idx.SetFavorite(p, true); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := idx.db.Exec("UPDATE entries SET quick_hash = 'q', media_date = 5"); err != nil {
		t.Fatal(err)
	}

	if err := idx.Clear(); err != nil {
		t.Fatal(err)
	}
	if got := idx.Count(); got != 2 {
		t.Fatalf("after Clear: Count = %d, want the 2 favorites", got)
	}
	// The rescan finds fav unchanged and changed with new bytes.
	idx.ReconcileBatch([]scan.Result{
		{Path: fav, Type: scan.TypePhoto, Size: es[0].Size, ModTime: es[0].ModTime},
		{Path: changed, Type: scan.TypePhoto, Size: es[1].Size + 1, ModTime: es[1].ModTime.Add(time.Hour)},
		{Path: es[2].Path, Type: scan.TypePhoto, Size: es[2].Size, ModTime: es[2].ModTime},
	})
	for _, p := range []string{fav, changed} {
		if !idx.IsFavorite(p) {
			t.Errorf("%s lost its favorite across Clear + rescan", p)
		}
	}
	if idx.IsFavorite(es[2].Path) {
		t.Errorf("%s became a favorite", es[2].Path)
	}
	if got := idx.CountFavorites("All", true); got != 2 {
		t.Errorf("CountFavorites = %d, want 2", got)
	}
	var q sql.NullString
	var md sql.NullInt64
	var size int64
	if err := idx.db.QueryRow("SELECT quick_hash, media_date, size FROM entries WHERE path = ?", changed).Scan(&q, &md, &size); err != nil {
		t.Fatal(err)
	}
	if q.Valid || md.Valid || size != es[1].Size+1 {
		t.Errorf("changed favorite: quick_hash %v media_date %v size %d, want NULL, NULL, %d", q, md, size, es[1].Size+1)
	}
	if err := idx.db.QueryRow("SELECT quick_hash, media_date FROM entries WHERE path = ?", fav).Scan(&q, &md); err != nil {
		t.Fatal(err)
	}
	if !q.Valid || !md.Valid {
		t.Errorf("unchanged favorite lost its cached values: quick_hash %v media_date %v", q, md)
	}
}

// TestEmptiedClustersAreReaped is ML-19's regression test: every path that
// takes a cluster's last face away deletes the unnamed cluster in the same
// transaction. Negative control: without reapEmptyClustersTx the cluster row
// stays (with its centroid).
func TestEmptiedClustersAreReaped(t *testing.T) {
	for name, remove := range map[string]func(*Index) error{
		"RemoveEntry":   func(i *Index) error { return i.RemoveEntry("/lib/a.jpg") },
		"RemoveEntries": func(i *Index) error { return i.RemoveEntries([]string{"/lib/a.jpg"}) },
		"WriteFacesForPath": func(i *Index) error {
			_, err := i.WriteFacesForPath("/lib/a.jpg", 2, nil)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			idx, cleanup := loadEmpty(t)
			defer cleanup()
			_, gone := writeOneFace(t, idx, "/lib/a.jpg", vec(0, 1), NoNBox)
			_, kept := writeOneFace(t, idx, "/lib/b.jpg", vec(1, 1), NoNBox)
			if err := remove(idx); err != nil {
				t.Fatal(err)
			}
			if got := countRows(t, idx, "SELECT COUNT(*) FROM face_clusters WHERE id = ?", gone); got != 0 {
				t.Errorf("emptied cluster %d still stored", gone)
			}
			if got := countRows(t, idx, "SELECT COUNT(*) FROM face_clusters WHERE id = ?", kept); got != 1 {
				t.Errorf("untouched cluster %d was reaped", kept)
			}
		})
	}
}

// TestRedetectionRejoiningClusterKeepsIt: a re-detection whose new face goes
// back to the cluster its old face left must not lose that cluster (the reap
// runs after the writes), and a cache that names a reaped cluster gets it
// recreated under the same id rather than a dangling cluster_id.
func TestRedetectionRejoiningClusterKeepsIt(t *testing.T) {
	idx, cleanup := loadEmpty(t)
	defer cleanup()
	_, cid := writeOneFace(t, idx, "/lib/a.jpg", vec(0, 1), NoNBox)
	if _, err := idx.WriteFacesForPath("/lib/a.jpg", 2, []FaceOp{{
		Face:              Face{Path: "/lib/a.jpg", Embedding: vec(0, 1)},
		ExistingClusterID: cid,
		UpdatedCentroid:   vec(0, 1),
	}}); err != nil {
		t.Fatal(err)
	}
	if got := countRows(t, idx, "SELECT COUNT(*) FROM faces WHERE cluster_id = ?", cid); got != 1 {
		t.Fatalf("cluster %d members = %d, want 1", cid, got)
	}
	if got := countRows(t, idx, "SELECT COUNT(*) FROM face_clusters WHERE id = ?", cid); got != 1 {
		t.Fatalf("rejoined cluster %d was reaped", cid)
	}

	// A stale cache: the cluster was reaped by a delete, then a face is sent
	// to it by id.
	if err := idx.RemoveEntry("/lib/a.jpg"); err != nil {
		t.Fatal(err)
	}
	if got := countRows(t, idx, "SELECT COUNT(*) FROM face_clusters WHERE id = ?", cid); got != 0 {
		t.Fatalf("setup: cluster %d not reaped", cid)
	}
	if _, err := idx.WriteFacesForPath("/lib/c.jpg", 1, []FaceOp{{
		Face:              Face{Path: "/lib/c.jpg", Embedding: vec(0, 1)},
		ExistingClusterID: cid,
		UpdatedCentroid:   vec(0, 1),
	}}); err != nil {
		t.Fatal(err)
	}
	if got := countRows(t, idx, "SELECT COUNT(*) FROM face_clusters WHERE id = ?", cid); got != 1 {
		t.Errorf("stale cluster id %d not recreated: faces point at a missing cluster", cid)
	}
}

// TestFaceListsDropEmbeddings is ML-10's cache half: the lists the People
// snapshot and the Review overlay keep carry no embeddings. Negative
// control: each row used to hold its 128 floats.
func TestFaceListsDropEmbeddings(t *testing.T) {
	idx, cleanup := loadEmpty(t)
	defer cleanup()
	a := mustCreatePerson(t, idx, "A")
	x, cx := writeOneFace(t, idx, "/lib/x.jpg", vec(0, 1), NoNBox)
	mustTagFaces(t, idx, []int64{x}, VerdictConfirmed, a)
	_, cy := writeOneFace(t, idx, "/lib/y.jpg", vec(0, 0.9), NoNBox)

	check := func(what string, fs []FaceInfo, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if len(fs) == 0 {
			t.Fatalf("%s: no faces", what)
		}
		for _, f := range fs {
			if f.Embedding != nil {
				t.Errorf("%s: face %d still carries its embedding", what, f.ID)
			}
		}
	}
	fs, err := idx.FacesOfPerson(a, OrderOutlierFirst)
	check("FacesOfPerson", fs, err)
	fs, err = idx.FacesOfCluster(cy, OrderOutlierFirst)
	check("FacesOfCluster", fs, err)
	all, err := idx.Suggestions()
	check("Suggestions", all[a], err)
	fs, err = idx.SuggestionsFor(a)
	check("SuggestionsFor", fs, err)
	_ = cx
	// Dist is still computed before the drop.
	if fs[0].Dist <= 0 {
		t.Errorf("suggestion Dist = %v, want > 0", fs[0].Dist)
	}
}

// TestUndoMergeKeepsOneTagSnapshot is ML-11's cache half: merging an undo
// whose paths overlap keeps one snapshot per path (the earlier op's), not
// both, and Bytes grows with the snapshot. Negative control: the old Merge
// appended every tag row of the shared path a second time.
func TestUndoMergeKeepsOneTagSnapshot(t *testing.T) {
	row := func(id int64, path string) tagRow {
		return tagRow{id: id, path: path, embedding: make([]byte, 512), verdict: "confirmed"}
	}
	u := &Undo{tagPaths: []string{"/a.jpg", "/b.jpg"}, tags: []tagRow{row(1, "/a.jpg"), row(2, "/a.jpg"), row(3, "/b.jpg")}}
	o := &Undo{tagPaths: []string{"/a.jpg"}, tags: []tagRow{row(1, "/a.jpg")}}
	before := u.Bytes()
	u.Merge(o)
	if len(u.tags) != 2 {
		t.Fatalf("merged tags = %d rows, want 2 (o's /a.jpg row + u's /b.jpg row)", len(u.tags))
	}
	for _, tr := range u.tags {
		if tr.path == "/a.jpg" && tr.id != 1 {
			t.Errorf("kept u's later /a.jpg row %d; o's snapshot must win", tr.id)
		}
	}
	if len(u.tagPaths) != 2 {
		t.Errorf("tagPaths = %v, want 2 distinct", u.tagPaths)
	}
	if after := u.Bytes(); after >= before || after < 2*512 {
		t.Errorf("Bytes = %d (before %d): want it to track the 2 remaining 512 B rows", after, before)
	}
	if (*Undo)(nil).Bytes() != 0 {
		t.Error("nil Undo Bytes != 0")
	}
}
