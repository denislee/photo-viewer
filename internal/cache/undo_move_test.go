package cache

import (
	"testing"
)

// tagsAt returns the verdict/person of every face_tags row at path.
func tagsAt(t *testing.T, idx *Index, path string) map[int64]int64 {
	t.Helper()
	rows, err := idx.db.Query("SELECT id, COALESCE(person_id, 0) FROM face_tags WHERE path = ?", path)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[int64]int64{}
	for rows.Next() {
		var id, p int64
		if err := rows.Scan(&id, &p); err != nil {
			t.Fatal(err)
		}
		out[id] = p
	}
	return out
}

// TestUndoAfterMoveRestoresTagsAtNewPath is FP-1: after a file move re-keys
// its tags (Re-file by date, a trash restore under a new name, a Duplicates
// resolve), undoing an earlier people op must restore the tags where the file
// now is and delete the op's own tag — not leave it in force and drag the old
// tag back to a dead path for SweepOrphanTags.
func TestUndoAfterMoveRestoresTagsAtNewPath(t *testing.T) {
	idx, cleanup := loadEmpty(t)
	defer cleanup()
	seed(t, idx, "/lib", 1)
	oldPath, newPath := "/lib/000000.jpg", "/lib/2020-01-01/000000.jpg"
	a := mustCreatePerson(t, idx, "A")
	b := mustCreatePerson(t, idx, "B")
	_, faces := clusterOf(t, idx, []string{oldPath}, [][]float32{vec(0, 1)}, [4]float64{0.1, 0.1, 0.2, 0.2})
	f := faces[0]
	mustTagFaces(t, idx, []int64{f}, VerdictConfirmed, a)
	before := tagsAt(t, idx, oldPath)

	u := mustTagFaces(t, idx, []int64{f}, VerdictConfirmed, b)
	wantIdentity(t, idx, f, b, AssignUser)

	if err := idx.MovePath(oldPath, newPath); err != nil {
		t.Fatal(err)
	}
	if err := idx.ApplyUndo(u); err != nil {
		t.Fatal(err)
	}
	if got := tagsAt(t, idx, oldPath); len(got) != 0 {
		t.Errorf("undo put tags back on the old path: %v", got)
	}
	got := tagsAt(t, idx, newPath)
	if len(got) != len(before) {
		t.Fatalf("tags at the new path = %v, want the pre-op tags %v", got, before)
	}
	for id, p := range before {
		if got[id] != p {
			t.Errorf("tag %d person = %d at the new path, want %d", id, got[id], p)
		}
	}
	wantIdentity(t, idx, f, a, AssignUser)
}
