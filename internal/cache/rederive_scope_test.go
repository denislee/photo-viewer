package cache

import (
	"database/sql"
	"testing"
)

// zeroDrift asserts that a full re-derive finds nothing left to correct after
// step: every scoped operation is supposed to re-derive exactly the faces it
// can affect (FR-08), so RederiveAll must be a no-op.
func zeroDrift(t *testing.T, idx *Index, step string) {
	t.Helper()
	n, err := idx.RederiveAll()
	if err != nil {
		t.Fatalf("RederiveAll after %s: %v", step, err)
	}
	if n != 0 {
		t.Errorf("RederiveAll after %s changed %d rows, want 0 (the operation missed part of its scope)", step, n)
	}
}

// TestScopedRederiveIsComplete drives every scoped people operation over a
// fixture with several clusters and tag decisions, and checks after each one
// (and after each undo) that a full re-derive would change no row.
func TestScopedRederiveIsComplete(t *testing.T) {
	idx, cleanup := loadEmpty(t)
	defer cleanup()

	a := mustCreatePerson(t, idx, "A")
	b := mustCreatePerson(t, idx, "B")
	c := mustCreatePerson(t, idx, "C")

	cluster1, facesA := clusterOf(t, idx,
		[]string{"/lib/a1.jpg", "/lib/a2.jpg", "/lib/a3.jpg"},
		[][]float32{vec(0, 1), vec(0, 0.95), vec(0, 0.9)}, NoNBox)
	mustAssignCluster(t, idx, cluster1, a)

	cluster2, facesB := clusterOf(t, idx,
		[]string{"/lib/b1.jpg", "/lib/b2.jpg"},
		[][]float32{vec(1, 1), vec(1, 0.95)}, NoNBox)
	mustAssignCluster(t, idx, cluster2, b)

	c1, _ := writeOneFace(t, idx, "/lib/c1.jpg", vec(2, 1), NoNBox)

	zeroDrift(t, idx, "fixture")

	mustTagFaces(t, idx, []int64{c1}, VerdictConfirmed, c)
	zeroDrift(t, idx, "confirm c1 as C")

	mustTagFaces(t, idx, []int64{facesA[1]}, VerdictRejected, a)
	zeroDrift(t, idx, "reject A on a2")

	mustTagFaces(t, idx, []int64{facesB[1]}, VerdictIgnored, 0)
	zeroDrift(t, idx, "ignore b2")

	u, err := idx.MergePeople(b, c)
	if err != nil {
		t.Fatalf("MergePeople(B, C): %v", err)
	}
	zeroDrift(t, idx, "MergePeople(B, C)")
	if err := idx.ApplyUndo(u); err != nil {
		t.Fatalf("ApplyUndo(MergePeople(B, C)): %v", err)
	}
	zeroDrift(t, idx, "undo MergePeople(B, C)")

	u, err = idx.DeletePerson(a)
	if err != nil {
		t.Fatalf("DeletePerson(A): %v", err)
	}
	zeroDrift(t, idx, "DeletePerson(A)")
	if err := idx.ApplyUndo(u); err != nil {
		t.Fatalf("ApplyUndo(DeletePerson(A)): %v", err)
	}
	zeroDrift(t, idx, "undo DeletePerson(A)")

	u, err = idx.MergePeople(a, b)
	if err != nil {
		t.Fatalf("MergePeople(A, B): %v", err)
	}
	zeroDrift(t, idx, "MergePeople(A, B)")
	if err := idx.ApplyUndo(u); err != nil {
		t.Fatalf("ApplyUndo(MergePeople(A, B)): %v", err)
	}
	zeroDrift(t, idx, "undo MergePeople(A, B)")
}

// TestScopedRederiveNegativeControl proves zeroDrift is not vacuous: a row
// deliberately left stale by a simulated scope miss is reported by the full
// re-derive, and only once.
func TestScopedRederiveNegativeControl(t *testing.T) {
	idx, cleanup := loadEmpty(t)
	defer cleanup()

	a := mustCreatePerson(t, idx, "A")
	b := mustCreatePerson(t, idx, "B")
	mustCreatePerson(t, idx, "C")

	cluster1, facesA := clusterOf(t, idx,
		[]string{"/lib/a1.jpg", "/lib/a2.jpg", "/lib/a3.jpg"},
		[][]float32{vec(0, 1), vec(0, 0.95), vec(0, 0.9)}, NoNBox)
	mustAssignCluster(t, idx, cluster1, a)

	cluster2, _ := clusterOf(t, idx,
		[]string{"/lib/b1.jpg", "/lib/b2.jpg"},
		[][]float32{vec(1, 1), vec(1, 0.95)}, NoNBox)
	mustAssignCluster(t, idx, cluster2, b)

	writeOneFace(t, idx, "/lib/c1.jpg", vec(2, 1), NoNBox)

	if _, err := idx.db.Exec("UPDATE faces SET person_id = NULL, assign = 'cluster' WHERE id = ?", facesA[0]); err != nil {
		t.Fatalf("simulate scope miss: %v", err)
	}

	n, err := idx.RederiveAll()
	if err != nil {
		t.Fatalf("RederiveAll after scope miss: %v", err)
	}
	if n != 1 {
		t.Errorf("RederiveAll after scope miss changed %d rows, want exactly 1", n)
	}

	n, err = idx.RederiveAll()
	if err != nil {
		t.Fatalf("second RederiveAll: %v", err)
	}
	if n != 0 {
		t.Errorf("second RederiveAll changed %d rows, want 0", n)
	}
}

// TestReplaceClustersIdenticalWritesNoFaces guards FR-09: regrouping into the
// clustering that is already stored reuses the cluster ids and writes no face
// row at all.
func TestReplaceClustersIdenticalWritesNoFaces(t *testing.T) {
	idx, cleanup := loadEmpty(t)
	defer cleanup()

	a := mustCreatePerson(t, idx, "A")

	cluster1, facesA := clusterOf(t, idx,
		[]string{"/lib/a1.jpg", "/lib/a2.jpg", "/lib/a3.jpg"},
		[][]float32{vec(0, 1), vec(0, 0.95), vec(0, 0.9)}, NoNBox)
	mustAssignCluster(t, idx, cluster1, a)

	_, facesB := clusterOf(t, idx,
		[]string{"/lib/b1.jpg", "/lib/b2.jpg"},
		[][]float32{vec(1, 1), vec(1, 0.95)}, NoNBox)

	all := append(append([]int64(nil), facesA...), facesB...)
	before := make(map[int64]sql.NullInt64, len(all))
	for _, id := range all {
		f, ok := idx.Face(id)
		if !ok {
			t.Fatalf("Face(%d) before ReplaceClusters: not found", id)
		}
		before[id] = f.ClusterID
	}

	for _, q := range []string{
		"CREATE TABLE face_writes (n INTEGER)",
		"INSERT INTO face_writes VALUES (0)",
		"CREATE TRIGGER count_face_writes AFTER UPDATE ON faces BEGIN UPDATE face_writes SET n = n + 1; END",
	} {
		if _, err := idx.db.Exec(q); err != nil {
			t.Fatalf("setup write counter (%s): %v", q, err)
		}
	}

	err := idx.ReplaceClusters([]RegroupCluster{
		{Members: facesA, Centroid: vec(0, 1), PersonID: a},
		{Members: facesB, Centroid: vec(1, 1), PersonID: 0},
	})
	if err != nil {
		t.Fatalf("ReplaceClusters(same clustering): %v", err)
	}

	var writes int
	if err := idx.db.QueryRow("SELECT n FROM face_writes").Scan(&writes); err != nil {
		t.Fatalf("read face_writes: %v", err)
	}
	if writes != 0 {
		t.Errorf("ReplaceClusters(same clustering) updated %d face rows, want 0", writes)
	}

	for _, id := range all {
		f, ok := idx.Face(id)
		if !ok {
			t.Fatalf("Face(%d) after ReplaceClusters: not found", id)
		}
		if f.ClusterID != before[id] {
			t.Errorf("face %d cluster = %v, want the reused cluster %v", id, f.ClusterID, before[id])
		}
	}
	for _, id := range facesA {
		wantIdentity(t, idx, id, a, AssignCluster)
	}
	for _, id := range facesB {
		wantIdentity(t, idx, id, 0, AssignCluster)
	}
}

// TestReplaceClustersMovesAndDrops guards the cluster-id vote and the drop of
// faces that the new clustering leaves out: the winning old id survives, and
// dropped faces lose their cluster and any identity it gave them.
func TestReplaceClustersMovesAndDrops(t *testing.T) {
	idx, cleanup := loadEmpty(t)
	defer cleanup()

	a := mustCreatePerson(t, idx, "A")

	cluster1, facesA := clusterOf(t, idx,
		[]string{"/lib/a1.jpg", "/lib/a2.jpg", "/lib/a3.jpg"},
		[][]float32{vec(0, 1), vec(0, 0.95), vec(0, 0.9)}, NoNBox)
	mustAssignCluster(t, idx, cluster1, a)

	_, facesB := clusterOf(t, idx,
		[]string{"/lib/b1.jpg", "/lib/b2.jpg"},
		[][]float32{vec(1, 1), vec(1, 0.95)}, NoNBox)

	all := append(append([]int64(nil), facesA...), facesB...)

	err := idx.ReplaceClusters([]RegroupCluster{
		{Members: all, Centroid: vec(0, 1), PersonID: a},
	})
	if err != nil {
		t.Fatalf("ReplaceClusters(all five faces): %v", err)
	}
	for _, id := range all {
		f, ok := idx.Face(id)
		if !ok {
			t.Fatalf("Face(%d) after first ReplaceClusters: not found", id)
		}
		if !f.ClusterID.Valid || f.ClusterID.Int64 != cluster1 {
			t.Errorf("face %d cluster = %v, want the plurality winner %d", id, f.ClusterID, cluster1)
		}
		wantIdentity(t, idx, id, a, AssignCluster)
	}
	var clusters int
	if err := idx.db.QueryRow("SELECT COUNT(*) FROM face_clusters").Scan(&clusters); err != nil {
		t.Fatalf("count face_clusters: %v", err)
	}
	if clusters != 1 {
		t.Errorf("face_clusters has %d rows, want 1", clusters)
	}

	err = idx.ReplaceClusters([]RegroupCluster{
		{Members: facesB, Centroid: vec(1, 1), PersonID: 0},
	})
	if err != nil {
		t.Fatalf("ReplaceClusters(only cluster2's faces): %v", err)
	}
	for _, id := range facesB {
		f, ok := idx.Face(id)
		if !ok {
			t.Fatalf("Face(%d) after second ReplaceClusters: not found", id)
		}
		if !f.ClusterID.Valid || f.ClusterID.Int64 != cluster1 {
			t.Errorf("face %d cluster = %v, want the reused cluster %d", id, f.ClusterID, cluster1)
		}
		wantIdentity(t, idx, id, 0, AssignCluster)
	}
	for _, id := range facesA {
		f, ok := idx.Face(id)
		if !ok {
			t.Fatalf("Face(%d) after second ReplaceClusters: not found", id)
		}
		if f.ClusterID.Valid {
			t.Errorf("dropped face %d cluster = %v, want unclustered", id, f.ClusterID)
		}
		wantIdentity(t, idx, id, 0, AssignCluster)
	}

	n, err := idx.RederiveAll()
	if err != nil {
		t.Fatalf("RederiveAll after ReplaceClusters: %v", err)
	}
	if n != 0 {
		t.Errorf("RederiveAll after ReplaceClusters changed %d rows, want 0", n)
	}
}

// TestSplitFacesAtomic guards UI-10: SplitFaces moves every face in one
// transaction, so a failure on a later face leaves the earlier ones where
// they were; on success every face gets a singleton cluster of its own.
func TestSplitFacesAtomic(t *testing.T) {
	idx, cleanup := loadEmpty(t)
	defer cleanup()
	cluster, faces := clusterOf(t, idx,
		[]string{"/lib/a1.jpg", "/lib/a2.jpg", "/lib/a3.jpg"},
		[][]float32{vec(0, 1), vec(0, 0.95), vec(0, 0.9)}, NoNBox)

	if _, err := idx.db.Exec(`CREATE TRIGGER split_boom BEFORE UPDATE OF cluster_id ON faces
		WHEN NEW.id = ` + itoa(faces[1]) + ` BEGIN SELECT RAISE(ABORT, 'boom'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := idx.SplitFaces(faces[:2]); err == nil {
		t.Fatal("SplitFaces with a failing second face returned nil")
	}
	for _, id := range faces {
		if f, _ := idx.Face(id); f.ClusterID.Int64 != cluster {
			t.Errorf("face %d moved to %v after a failed split, want it left in %d", id, f.ClusterID, cluster)
		}
	}

	if _, err := idx.db.Exec("DROP TRIGGER split_boom"); err != nil {
		t.Fatal(err)
	}
	from, err := idx.SplitFaces(append(faces[:2:2], 1<<40))
	if err != nil {
		t.Fatalf("SplitFaces: %v", err)
	}
	if from[0] != cluster || from[1] != cluster || from[2] != -1 {
		t.Fatalf("SplitFaces returned %v, want [%d %d -1]", from, cluster, cluster)
	}
	seen := map[int64]bool{}
	for _, id := range faces[:2] {
		f, _ := idx.Face(id)
		if !f.ClusterID.Valid || f.ClusterID.Int64 == cluster || seen[f.ClusterID.Int64] {
			t.Errorf("face %d cluster = %v after split, want a new singleton", id, f.ClusterID)
		}
		seen[f.ClusterID.Int64] = true
	}
	zeroDrift(t, idx, "SplitFaces")
}
