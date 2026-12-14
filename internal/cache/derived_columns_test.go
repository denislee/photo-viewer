package cache

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/dns/photo-viewer/internal/scan"
)

// TestQuickHashPassKeepsMissingRows is CI-1: the hash candidates include
// stale rows of moved or offline files; the pass must skip them, not delete
// the row with its favorite flag and faces.
func TestQuickHashPassKeepsMissingRows(t *testing.T) {
	idx, cleanup := loadEmpty(t)
	defer cleanup()
	dir := t.TempDir()
	present := filepath.Join(dir, "a.jpg")
	if err := os.WriteFile(present, []byte("same-size"), 0o644); err != nil {
		t.Fatal(err)
	}
	gone := filepath.Join(dir, "offline", "b.jpg") // e.g. on an unmounted drive
	mt := time.Unix(1_700_000_000, 0)
	idx.ReconcileBatch([]scan.Result{
		{Path: present, Type: scan.TypePhoto, Size: 9, ModTime: mt},
		{Path: gone, Type: scan.TypePhoto, Size: 9, ModTime: mt},
	})
	if err := idx.SetFavorite(gone, true); err != nil {
		t.Fatal(err)
	}
	if err := idx.EnsureQuickHashes(context.Background(), nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, ok := idx.GetEntry(gone); !ok {
		t.Fatal("the hashing pass deleted the row of a missing file")
	}
	if !idx.IsFavorite(gone) {
		t.Error("the missing file lost its favorite flag")
	}
}

func columnOf(t *testing.T, idx *Index, col, path string) sql.NullString {
	t.Helper()
	var v sql.NullString
	if err := idx.db.QueryRow("SELECT "+col+" FROM entries WHERE path = ?", path).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

// TestHashWriteSkipsChangedRow is CI-2 for the hash passes: a rescan that saw
// the file change while it was being hashed NULLed its hash; the batched
// write must not put the hash of the old bytes back.
func TestHashWriteSkipsChangedRow(t *testing.T) {
	idx, cleanup := loadEmpty(t)
	defer cleanup()
	p := "/lib/a.jpg"
	mt := time.Unix(1_700_000_000, 0)
	idx.ReconcileBatch([]scan.Result{{Path: p, Type: scan.TypePhoto, Size: 10, ModTime: mt}})
	todo := []hashCand{{path: p, size: 10, mtime: sql.NullInt64{Int64: mt.Unix(), Valid: true}}}
	hash := func(string, int64) (string, error) {
		// The file is edited in place and rescanned while it is hashed.
		idx.ReconcileBatch([]scan.Result{{Path: p, Type: scan.TypePhoto, Size: 11, ModTime: mt.Add(time.Minute)}})
		return "old-bytes", nil
	}
	if err := idx.hashPass(context.Background(), todo, []int{0}, 1, hash,
		func(c *hashCand) *string { return &c.quick },
		quickHashUpdateSQL,
		nil, nil, 0, 1); err != nil {
		t.Fatal(err)
	}
	if v := columnOf(t, idx, "quick_hash", p); v.Valid {
		t.Errorf("quick_hash = %q: the hash of the pre-edit bytes was written over the rescan's reset", v.String)
	}

	// The real pass lists mtime and writes through the same guard.
	if err := idx.EnsureQuickHashes(context.Background(), nil, nil); err != nil {
		t.Fatal(err)
	}
}

// TestStampedColumnWriteSkipsChangedRow is CI-2 for the backfill columns: a
// camera model or capture date probed from the old bytes must not be stored
// on a row whose size or mtime changed since.
func TestStampedColumnWriteSkipsChangedRow(t *testing.T) {
	idx, cleanup := loadEmpty(t)
	defer cleanup()
	p := "/lib/a.jpg"
	mt := time.Unix(1_700_000_000, 0)
	idx.ReconcileBatch([]scan.Result{{Path: p, Type: scan.TypePhoto, Size: 10, ModTime: mt}})

	if err := idx.SetCamerasStamped(map[string]Stamped[string]{p: {Value: "Old", Size: 9, ModTime: mt}}); err != nil {
		t.Fatal(err)
	}
	if err := idx.SetProbedMediaDatesStamped(map[string]Stamped[time.Time]{p: {Value: mt, Size: 10, ModTime: mt.Add(-time.Hour)}}); err != nil {
		t.Fatal(err)
	}
	if v := columnOf(t, idx, "camera", p); v.Valid {
		t.Errorf("camera = %q written for a stale probe", v.String)
	}
	if v := columnOf(t, idx, "media_date", p); v.Valid {
		t.Errorf("media_date = %s written for a stale probe", v.String)
	}

	if err := idx.SetCamerasStamped(map[string]Stamped[string]{p: {Value: "Cam", Size: 10, ModTime: mt}}); err != nil {
		t.Fatal(err)
	}
	if v := columnOf(t, idx, "camera", p); v.String != "Cam" {
		t.Errorf("camera = %q, want Cam for a probe of the current file", v.String)
	}
}
