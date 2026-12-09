package cache

import (
	"fmt"
	"runtime"
	"testing"
)

// seedUnattributed inserts n unattributed faces (assign 'cluster', no
// person) straight into the faces table; every near-th one sits next to
// axis 0 (a suggestion for whoever is confirmed there), the rest far away.
// Faces k and k+1 share a file, so Photos < Faces.
func seedUnattributed(t *testing.T, idx *Index, n, near int) {
	t.Helper()
	tx, err := idx.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	st, err := tx.Prepare(`INSERT INTO faces (path, thumb_mtime, bbox_x, bbox_y, bbox_w, bbox_h, embedding,
		cluster_id, person_id, assign, quality) VALUES (?, 1, 0, 0, 10, 10, ?, NULL, NULL, 'cluster', 0.5)`)
	if err != nil {
		t.Fatal(err)
	}
	nearB, farB := EncodeEmbedding(vec(0, 0.9)), EncodeEmbedding(vec(1, 1))
	for k := range n {
		b := farB
		if k%near == 0 {
			b = nearB
		}
		if _, err := st.Exec(fmt.Sprintf("/lib/s/%06d.jpg", k/2), b); err != nil {
			t.Fatal(err)
		}
	}
	st.Close()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// TestSuggestionsStreamRows is ML-41: Suggestions decodes every row's
// embedding into one reused buffer and keeps only the matches, so its
// allocations stay well under the old per-row cost (a 512 B blob copy plus a
// 512 B decoded embedding plus a materialised FaceInfo for every
// unattributed face). Negative control: the materialising version allocates
// more than 1.5 KiB per row.
func TestSuggestionsStreamRows(t *testing.T) {
	idx, cleanup := loadEmpty(t)
	defer cleanup()
	a := mustCreatePerson(t, idx, "A")
	x, _ := writeOneFace(t, idx, "/lib/x.jpg", vec(0, 1), NoNBox)
	mustTagFaces(t, idx, []int64{x}, VerdictConfirmed, a)
	const rows, near = 20000, 100
	seedUnattributed(t, idx, rows, near)

	if _, err := idx.Suggestions(); err != nil { // warm the statement cache
		t.Fatal(err)
	}
	var m0, m1 runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&m0)
	all, err := idx.Suggestions()
	runtime.ReadMemStats(&m1)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(all[a]); got != rows/near {
		t.Fatalf("suggestions for A = %d, want %d", got, rows/near)
	}
	for _, f := range all[a] {
		if f.Embedding != nil {
			t.Fatal("suggestion kept its embedding")
		}
	}
	perRow := float64(m1.TotalAlloc-m0.TotalAlloc) / rows
	t.Logf("Suggestions allocated %.0f B per row", perRow)
	// The driver still hands every row's 512 B blob and its path over;
	// everything above that was the materialisation this test guards.
	if perRow > 1024 {
		t.Errorf("Suggestions allocated %.0f B per row, want <= 1024 (rows streamed, not materialised)", perRow)
	}
}

// TestSuggestionCountsMatchSuggestions is ML-41's counts-only half: the
// People overview's SuggestionCounts reports exactly the faces and distinct
// files Suggestions lists.
func TestSuggestionCountsMatchSuggestions(t *testing.T) {
	idx, cleanup := loadEmpty(t)
	defer cleanup()
	a := mustCreatePerson(t, idx, "A")
	x, _ := writeOneFace(t, idx, "/lib/x.jpg", vec(0, 1), NoNBox)
	mustTagFaces(t, idx, []int64{x}, VerdictConfirmed, a)
	seedUnattributed(t, idx, 40, 1) // 40 near faces in 20 files

	all, err := idx.Suggestions()
	if err != nil {
		t.Fatal(err)
	}
	counts, err := idx.SuggestionCounts()
	if err != nil {
		t.Fatal(err)
	}
	photos := map[string]bool{}
	for _, f := range all[a] {
		photos[f.Path] = true
	}
	if got, want := counts[a], (SuggestionCount{Faces: len(all[a]), Photos: len(photos)}); got != want || want.Faces != 40 || want.Photos != 20 {
		t.Errorf("SuggestionCounts[A] = %+v, want %+v (40 faces / 20 photos)", got, want)
	}
	if len(counts) != 1 {
		t.Errorf("SuggestionCounts = %v, want only A", counts)
	}
}
