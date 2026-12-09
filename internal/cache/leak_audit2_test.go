package cache

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

// Regression tests for the 2026-12-09 memory-leak audit (round 2) items
// owned by the index's SQLite layer: ML-38, ML-54 and B-10.

// TestVacuumRunsOnOneOffHandle is ML-38's regression test: Vacuum opens its
// own handle through sqlOpen, runs VACUUM there with temp_store=FILE and a
// 2 MB page cache, and closes it, so the main pool keeps no VACUUM heap.
// Negative control: VACUUM ran on a pooled connection (no sqlOpen call,
// temp_store=MEMORY, cache_size=-64000).
func TestVacuumRunsOnOneOffHandle(t *testing.T) {
	idx, cleanup := loadEmpty(t)
	defer cleanup()
	seed(t, idx, "/lib", 50)

	var opened []*sql.DB
	origOpen := sqlOpen
	sqlOpen = func(driver, dsn string) (*sql.DB, error) {
		db, err := origOpen(driver, dsn)
		if err == nil {
			opened = append(opened, db)
		}
		return db, err
	}
	t.Cleanup(func() { sqlOpen = origOpen })

	tempStore, cacheSize := -1, 0
	origExec := vacuumExec
	vacuumExec = func(ctx context.Context, conn *sql.Conn, q string) error {
		if q == "VACUUM" {
			if err := conn.QueryRowContext(ctx, "PRAGMA temp_store").Scan(&tempStore); err != nil {
				return err
			}
			if err := conn.QueryRowContext(ctx, "PRAGMA cache_size").Scan(&cacheSize); err != nil {
				return err
			}
		}
		return origExec(ctx, conn, q)
	}
	t.Cleanup(func() { vacuumExec = origExec })

	poolBefore := idx.db.Stats().OpenConnections
	if err := idx.Vacuum(); err != nil {
		t.Fatalf("Vacuum: %v", err)
	}
	if len(opened) != 1 {
		t.Fatalf("Vacuum opened %d handles through sqlOpen, want 1", len(opened))
	}
	if got := opened[0].Stats().OpenConnections; got != 0 {
		t.Errorf("Vacuum's handle still has %d open connections", got)
	}
	if err := opened[0].Ping(); err == nil {
		t.Error("Vacuum's handle is still usable; want it closed")
	}
	if got := idx.db.Stats().OpenConnections; got > poolBefore {
		t.Errorf("main pool grew from %d to %d connections across Vacuum", poolBefore, got)
	}
	if tempStore != 1 {
		t.Errorf("temp_store during VACUUM = %d, want 1 (FILE)", tempStore)
	}
	if cacheSize != -2000 {
		t.Errorf("cache_size during VACUUM = %d, want -2000", cacheSize)
	}
	// The main handle stays live and sees the analysed database.
	if got := idx.Count(); got != 50 {
		t.Errorf("Count after Vacuum = %d, want 50", got)
	}
	if n := countRows(t, idx, "SELECT COUNT(*) FROM sqlite_stat1 WHERE tbl = 'entries'"); n == 0 {
		t.Error("no sqlite_stat1 rows for entries after Vacuum; ANALYZE did not run")
	}
}

// TestLoadPoolMaxLifetime is ML-38's pool half: a connection that never
// idles (the most recently returned one is reused first) is still recycled
// after connMaxLifetime. Negative control: without SetConnMaxLifetime no
// connection is ever closed for its age.
func TestLoadPoolMaxLifetime(t *testing.T) {
	oldLife, oldIdle := connMaxLifetime, connMaxIdleTime
	connMaxLifetime = 50 * time.Millisecond
	connMaxIdleTime = time.Hour
	t.Cleanup(func() { connMaxLifetime, connMaxIdleTime = oldLife, oldIdle })
	idx, cleanup := loadEmpty(t)
	defer cleanup()
	seed(t, idx, "/lib", 3)
	deadline := time.Now().Add(5 * time.Second)
	for idx.db.Stats().MaxLifetimeClosed == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("no connection recycled after %v: %+v", connMaxLifetime, idx.db.Stats())
		}
		if idx.Count() != 3 {
			t.Fatal("Count != 3")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestMigrationV12ReapsEmptyUnnamedClusters is ML-54's regression test: a
// v11 database holding empty clusters from before ML-19 loses the unnamed
// ones on upgrade, and keeps the named empty one and every cluster with a
// face. Negative control: without the v12 step the empty unnamed cluster
// stays.
func TestMigrationV12ReapsEmptyUnnamedClusters(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "index.db")
	idx, err := Load(dbPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	a := mustCreatePerson(t, idx, "A")
	_, live := writeOneFace(t, idx, "/lib/a.jpg", vec(0, 1), NoNBox)
	insert := func(pid any) int64 {
		t.Helper()
		res, err := idx.db.Exec("INSERT INTO face_clusters (centroid, person_id) VALUES (?, ?)",
			EncodeEmbedding(vec(1, 1)), pid)
		if err != nil {
			t.Fatalf("insert cluster: %v", err)
		}
		id, _ := res.LastInsertId()
		return id
	}
	emptyUnnamed := insert(nil)
	emptyNamed := insert(a)
	if _, err := idx.db.Exec("PRAGMA user_version = 11"); err != nil {
		t.Fatal(err)
	}
	if err := idx.Close(); err != nil {
		t.Fatal(err)
	}

	idx2, err := Load(dbPath)
	if err != nil {
		t.Fatalf("v11 -> v12 upgrade: %v", err)
	}
	defer idx2.Close()
	if uv := userVersion(t, idx2); uv != schemaVersion || schemaVersion < 12 {
		t.Errorf("user_version = %d after upgrade, want %d (>= 12)", uv, schemaVersion)
	}
	has := func(id int64) bool {
		return countRows(t, idx2, "SELECT COUNT(*) FROM face_clusters WHERE id = ?", id) == 1
	}
	if has(emptyUnnamed) {
		t.Errorf("empty unnamed cluster %d survived the v12 upgrade", emptyUnnamed)
	}
	if !has(emptyNamed) {
		t.Errorf("empty named cluster %d was reaped by v12", emptyNamed)
	}
	if !has(live) {
		t.Errorf("cluster %d with a face was reaped by v12", live)
	}
}

// TestNamedEmptyClustersAreKept is B-10's regression test: the paths that
// empty a cluster outside reapEmptyClustersTx (ReassignFace, a complete
// RestoreFaceScan, ReplaceClusters) delete an emptied cluster only when it
// is unnamed, like ML-19. Negative control: each deleted the named one too.
func TestNamedEmptyClustersAreKept(t *testing.T) {
	type setup struct {
		idx            *Index
		named, unnamed int64 // clusters with one face each
		fNamed, fUnnam int64 // their faces
	}
	build := func(t *testing.T) (setup, func()) {
		idx, cleanup := loadEmpty(t)
		seed(t, idx, "/lib", 1)
		a := mustCreatePerson(t, idx, "A")
		fn, cn := writeOneFace(t, idx, "/lib/n.jpg", vec(0, 1), NoNBox)
		mustAssignCluster(t, idx, cn, a)
		fu, cu := writeOneFace(t, idx, "/lib/u.jpg", vec(1, 1), NoNBox)
		return setup{idx, cn, cu, fn, fu}, cleanup
	}
	for name, empty := range map[string]func(*testing.T, setup){
		"ReassignFace": func(t *testing.T, s setup) {
			for _, f := range []int64{s.fNamed, s.fUnnam} {
				if _, err := s.idx.ReassignFace(f, -1, 0); err != nil {
					t.Fatal(err)
				}
			}
		},
		"RestoreFaceScan": func(t *testing.T, s setup) {
			// Neither face's path is in entries, as after a Rebuild whose
			// rescan did not bring them back.
			if _, err := s.idx.db.Exec("INSERT INTO face_scan_keep (path, thumb_mtime) VALUES ('/lib/000000.jpg', 1)"); err != nil {
				t.Fatal(err)
			}
			if _, err := s.idx.RestoreFaceScan(true); err != nil {
				t.Fatal(err)
			}
			if n := countRows(t, s.idx, "SELECT COUNT(*) FROM faces"); n != 0 {
				t.Fatalf("setup: %d faces left, want 0", n)
			}
		},
		"ReplaceClusters": func(t *testing.T, s setup) {
			if err := s.idx.ReplaceClusters(nil); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, cleanup := build(t)
			defer cleanup()
			empty(t, s)
			if n := countRows(t, s.idx, "SELECT COUNT(*) FROM faces WHERE cluster_id IN (?, ?)", s.named, s.unnamed); n != 0 {
				t.Fatalf("setup: %d faces still in the two clusters", n)
			}
			if got := countRows(t, s.idx, "SELECT COUNT(*) FROM face_clusters WHERE id = ?", s.named); got != 1 {
				t.Errorf("named emptied cluster %d was deleted", s.named)
			}
			if got := countRows(t, s.idx, "SELECT COUNT(*) FROM face_clusters WHERE id = ?", s.unnamed); got != 0 {
				t.Errorf("unnamed emptied cluster %d still stored", s.unnamed)
			}
			if got := countRows(t, s.idx,
				"SELECT COUNT(*) FROM face_clusters WHERE sample_face_id IS NOT NULL AND sample_face_id NOT IN (SELECT id FROM faces WHERE cluster_id = face_clusters.id)"); got != 0 {
				t.Errorf("%d kept clusters point sample_face_id at a face they no longer hold", got)
			}
		})
	}
}
