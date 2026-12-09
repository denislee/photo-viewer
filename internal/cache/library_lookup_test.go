package cache

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/dns/photo-viewer/internal/scan"
)

// addRow indexes one synthetic entry.
func addRow(t *testing.T, idx *Index, path string, size int64, mtime time.Time) {
	t.Helper()
	res := idx.ReconcileBatch([]scan.Result{{
		Path:    path,
		Type:    scan.TypePhoto,
		Size:    size,
		ModTime: mtime,
	}})
	if len(res) != 1 {
		t.Fatalf("ReconcileBatch(%s) = %d entries, want 1", path, len(res))
	}
}

func TestPathsBySize(t *testing.T) {
	idx, cleanup := loadEmpty(t)
	defer cleanup()

	addRow(t, idx, "/lib/a.jpg", 10, time.Unix(100, 0))
	addRow(t, idx, "/lib/b.jpg", 10, time.Unix(100, 0))
	addRow(t, idx, "/lib/c.jpg", 20, time.Unix(100, 0))
	if _, err := idx.db.Exec("UPDATE entries SET quick_hash = 'q1' WHERE path = ?", "/lib/a.jpg"); err != nil {
		t.Fatal(err)
	}
	if _, err := idx.db.Exec("UPDATE entries SET quick_hash = 'q2' WHERE path = ?", "/lib/b.jpg"); err != nil {
		t.Fatal(err)
	}

	got, err := idx.PathsBySize(10)
	if err != nil {
		t.Fatalf("PathsBySize: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("PathsBySize(10) returned %d paths, want 2: %+v", len(got), got)
	}
	hashes := map[string]string{}
	for _, p := range got {
		hashes[p.Path] = p.QuickHash
	}
	if hashes["/lib/a.jpg"] != "q1" || hashes["/lib/b.jpg"] != "q2" {
		t.Fatalf("PathsBySize quick hashes = %+v, want a=q1 b=q2", hashes)
	}
}

func TestSetProbedMediaDates(t *testing.T) {
	idx, cleanup := loadEmpty(t)
	defer cleanup()

	addRow(t, idx, "/lib/a.jpg", 10, time.Unix(100, 0))
	date := time.Date(2021, 5, 6, 7, 8, 9, 0, time.Local)
	if err := idx.SetProbedMediaDates(map[string]time.Time{"/lib/a.jpg": date}); err != nil {
		t.Fatalf("SetProbedMediaDates: %v", err)
	}
	got, ok, err := idx.ProbedMediaDate("/lib/a.jpg")
	if err != nil {
		t.Fatal(err)
	}
	if !ok || got.Unix() != date.Unix() {
		t.Fatalf("ProbedMediaDate = %v, %v; want %v, true", got, ok, date)
	}
	if err := idx.SetProbedMediaDates(map[string]time.Time{}); err != nil {
		t.Fatalf("SetProbedMediaDates(empty) = %v, want nil", err)
	}
}

func TestListMediaDates(t *testing.T) {
	idx, cleanup := loadEmpty(t)
	defer cleanup()

	addRow(t, idx, "/lib/a.jpg", 10, time.Unix(100, 0))
	addRow(t, idx, "/lib/b.jpg", 10, time.Unix(200, 0))
	date := time.Date(2022, 1, 2, 3, 4, 5, 0, time.Local)
	if err := idx.SetProbedMediaDates(map[string]time.Time{"/lib/b.jpg": date}); err != nil {
		t.Fatal(err)
	}

	got, err := idx.ListMediaDates()
	if err != nil {
		t.Fatalf("ListMediaDates: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("ListMediaDates returned %d entries, want 2", len(got))
	}
	byPath := map[string]DatedEntry{}
	for _, e := range got {
		byPath[e.Path] = e
	}
	if e := byPath["/lib/a.jpg"]; e.HasMediaDate {
		t.Errorf("/lib/a.jpg HasMediaDate = true, want false")
	}
	e := byPath["/lib/b.jpg"]
	if !e.HasMediaDate || e.MediaDate.Unix() != date.Unix() {
		t.Errorf("/lib/b.jpg = %+v, want HasMediaDate with %v", e, date)
	}
	if !e.ModTime.Equal(time.Unix(200, 0)) {
		t.Errorf("/lib/b.jpg ModTime = %v, want %v", e.ModTime, time.Unix(200, 0))
	}
}

func TestPathsMissingMediaDate(t *testing.T) {
	idx, cleanup := loadEmpty(t)
	defer cleanup()

	addRow(t, idx, "/lib/a.jpg", 10, time.Unix(100, 0))
	addRow(t, idx, "/lib/b.jpg", 10, time.Unix(100, 0))
	addRow(t, idx, "/lib/c.jpg", 10, time.Unix(100, 0))
	if err := idx.SetProbedMediaDates(map[string]time.Time{"/lib/b.jpg": time.Unix(500, 0)}); err != nil {
		t.Fatal(err)
	}

	got, err := idx.PathsMissingMediaDate("", 10)
	if err != nil {
		t.Fatalf("PathsMissingMediaDate: %v", err)
	}
	if len(got) != 2 || got[0] != "/lib/a.jpg" || got[1] != "/lib/c.jpg" {
		t.Fatalf("PathsMissingMediaDate = %v, want [/lib/a.jpg /lib/c.jpg]", got)
	}

	limited, err := idx.PathsMissingMediaDate("", 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(limited) != 1 || limited[0] != "/lib/a.jpg" {
		t.Fatalf("PathsMissingMediaDate(1) = %v, want [/lib/a.jpg]", limited)
	}
	// The next keyset page starts after the last path seen (ML-47).
	next, err := idx.PathsMissingMediaDate(limited[0], 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(next) != 1 || next[0] != "/lib/c.jpg" {
		t.Fatalf("PathsMissingMediaDate(after a, 1) = %v, want [/lib/c.jpg]", next)
	}
	if n, err := idx.CountMissingMediaDate(); err != nil || n != 2 {
		t.Fatalf("CountMissingMediaDate = %d, %v; want 2", n, err)
	}
}

func TestMergeDuplicateInto(t *testing.T) {
	idx, cleanup := loadEmpty(t)
	defer cleanup()

	const survivor = "/lib/keep.jpg"
	const dup = "/lib/dup.jpg"
	addRow(t, idx, survivor, 10, time.Unix(100, 0))
	addRow(t, idx, dup, 10, time.Unix(100, 0))
	if _, err := idx.db.Exec("UPDATE entries SET favorite = 1 WHERE path = ?", dup); err != nil {
		t.Fatal(err)
	}

	const insertTag = `INSERT INTO face_tags (path,nx,ny,nw,nh,embedding,verdict,person_id,updated_at)
		VALUES (?,?,?,?,?,x'00000000','confirmed',NULL,0)`
	// Survivor and dup share a face; the dup also has one the survivor lacks.
	if _, err := idx.db.Exec(insertTag, survivor, 0.1, 0.1, 0.2, 0.2); err != nil {
		t.Fatal(err)
	}
	if _, err := idx.db.Exec(insertTag, dup, 0.1, 0.1, 0.2, 0.2); err != nil {
		t.Fatal(err)
	}
	if _, err := idx.db.Exec(insertTag, dup, 0.6, 0.1, 0.2, 0.2); err != nil {
		t.Fatal(err)
	}

	if err := idx.MergeDuplicateInto(survivor, []string{dup}); err != nil {
		t.Fatalf("MergeDuplicateInto: %v", err)
	}
	if !idx.IsFavorite(survivor) {
		t.Errorf("survivor favorite = false, want true")
	}

	count := func(path string) int {
		var n int
		if err := idx.db.QueryRow("SELECT COUNT(*) FROM face_tags WHERE path = ?", path).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := count(survivor); n != 2 {
		t.Errorf("survivor tags = %d, want 2", n)
	}
	if n := count(dup); n != 1 {
		t.Errorf("dup tags = %d, want 1", n)
	}
	var moved int
	if err := idx.db.QueryRow("SELECT COUNT(*) FROM face_tags WHERE path = ? AND nx = 0.6", survivor).Scan(&moved); err != nil {
		t.Fatal(err)
	}
	if moved != 1 {
		t.Errorf("survivor tags with the dup-only box = %d, want 1", moved)
	}
	var kept int
	if err := idx.db.QueryRow("SELECT COUNT(*) FROM face_tags WHERE path = ? AND nx = 0.1", dup).Scan(&kept); err != nil {
		t.Fatal(err)
	}
	if kept != 1 {
		t.Errorf("dup tags with the shared box = %d, want 1 (survivor's decision wins)", kept)
	}
}

func TestFindDuplicatesKeepsDatedCopy(t *testing.T) {
	idx, cleanup := loadEmpty(t)
	defer cleanup()

	const dated = "/lib/2024-03-05/v.jpg"
	const undated = "/lib/2024-03-04/v.jpg"
	for _, p := range []string{dated, undated} {
		addRow(t, idx, p, 10, time.Unix(100, 0))
		if _, err := idx.db.Exec("UPDATE entries SET content_hash = 'h1' WHERE path = ?", p); err != nil {
			t.Fatal(err)
		}
	}
	mediaDate := time.Date(2024, 3, 5, 12, 0, 0, 0, time.Local)
	if _, err := idx.db.Exec("UPDATE entries SET media_date = ? WHERE path = ?", mediaDate.Unix(), dated); err != nil {
		t.Fatal(err)
	}

	g := duplicateGroupByHash(t, idx.FindDuplicates(), "h1")
	if got := g.Entries[0].Path; got != dated {
		t.Errorf("Entries[0] = %q, want %q", got, dated)
	}
}

func TestFindDuplicatesSuffixBeatsFavorite(t *testing.T) {
	idx, cleanup := loadEmpty(t)
	defer cleanup()

	const plain = "/lib/x.jpg"
	const suffixed = "/lib/x_1.jpg"
	for _, p := range []string{plain, suffixed} {
		addRow(t, idx, p, 10, time.Unix(100, 0))
		if _, err := idx.db.Exec("UPDATE entries SET content_hash = 'h2' WHERE path = ?", p); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := idx.db.Exec("UPDATE entries SET favorite = 1 WHERE path = ?", suffixed); err != nil {
		t.Fatal(err)
	}

	g := duplicateGroupByHash(t, idx.FindDuplicates(), "h2")
	if got := g.Entries[0].Path; got != plain {
		t.Errorf("Entries[0] = %q, want %q (collision suffix beats favorite)", got, plain)
	}
}

func TestFindDuplicatesFavoriteFirst(t *testing.T) {
	idx, cleanup := loadEmpty(t)
	defer cleanup()

	const a = "/lib/a.jpg"
	const b = "/lib/b.jpg"
	for _, p := range []string{a, b} {
		addRow(t, idx, p, 10, time.Unix(100, 0))
		if _, err := idx.db.Exec("UPDATE entries SET content_hash = 'h3' WHERE path = ?", p); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := idx.db.Exec("UPDATE entries SET favorite = 1 WHERE path = ?", b); err != nil {
		t.Fatal(err)
	}

	g := duplicateGroupByHash(t, idx.FindDuplicates(), "h3")
	if got := g.Entries[0].Path; got != b {
		t.Errorf("Entries[0] = %q, want %q (favorite first)", got, b)
	}
}

func TestEnsureQuickHashesFillsQuickOnly(t *testing.T) {
	idx, cleanup := loadEmpty(t)
	defer cleanup()

	dir := t.TempDir()
	a := filepath.Join(dir, "a.bin")
	b := filepath.Join(dir, "b.bin")
	// Same size, different content: the quick hashes differ, so the full
	// SHA-256 pass would run if EnsureQuickHashes went past phase 1.
	if err := os.WriteFile(a, []byte("aaaa"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(b, []byte("bbbb"), 0o644); err != nil {
		t.Fatal(err)
	}
	infoA, err := os.Stat(a)
	if err != nil {
		t.Fatal(err)
	}
	infoB, err := os.Stat(b)
	if err != nil {
		t.Fatal(err)
	}
	if infoA.Size() != infoB.Size() {
		t.Fatalf("sizes differ: %d vs %d", infoA.Size(), infoB.Size())
	}

	idx.ReconcileBatch([]scan.Result{
		{Path: a, Type: scan.TypePhoto, Size: infoA.Size(), ModTime: infoA.ModTime()},
		{Path: b, Type: scan.TypePhoto, Size: infoB.Size(), ModTime: infoB.ModTime()},
	})

	if err := idx.EnsureQuickHashes(context.Background(), nil, nil); err != nil {
		t.Fatalf("EnsureQuickHashes: %v", err)
	}

	paths, err := idx.PathsBySize(infoA.Size())
	if err != nil {
		t.Fatalf("PathsBySize: %v", err)
	}
	if len(paths) != 2 {
		t.Fatalf("PathsBySize returned %d rows, want 2", len(paths))
	}
	for _, p := range paths {
		if p.QuickHash == "" {
			t.Errorf("%s has an empty quick hash after EnsureQuickHashes", p.Path)
		}
	}

	var fullHashes int
	if err := idx.db.QueryRow("SELECT COUNT(*) FROM entries WHERE content_hash IS NOT NULL AND content_hash != ''").Scan(&fullHashes); err != nil {
		t.Fatal(err)
	}
	if fullHashes != 0 {
		t.Errorf("rows with a full content hash = %d, want 0 (phase 2 must not run)", fullHashes)
	}
}

func duplicateGroupByHash(t *testing.T, groups []DuplicateGroup, hash string) DuplicateGroup {
	t.Helper()
	for _, g := range groups {
		if g.Hash == hash {
			return g
		}
	}
	t.Fatalf("no duplicate group with hash %q in %+v", hash, groups)
	return DuplicateGroup{}
}
