package ui

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/dns/photo-viewer/internal/cache"
)

// TestCancelledRebuildDropsVanishedFaces guards the FR-02 follow-up: when a
// Rebuild is cancelled before its face step, the faces of photos deleted in
// the meantime must not outlive the next whole-library scan (their /face
// crops would stay servable), while a subfolder scan must not drop the faces
// of the rest of the library.
func TestCancelledRebuildDropsVanishedFaces(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	kept := filepath.Join(sub, "kept.jpg")
	gone := filepath.Join(root, "gone.jpg")
	for _, p := range []string{kept, gone} {
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	c := newTestController(t, root, t.TempDir())
	idx := c.Index()
	c.scanInto(context.Background(), root)
	for k, p := range []string{kept, gone} {
		emb := make([]float32, 128)
		emb[k] = 1
		if _, err := idx.WriteFacesForPath(p, 1, []cache.FaceOp{{
			Face:               cache.Face{Path: p, ThumbMtime: 1, Embedding: emb, NBox: cache.NoNBox},
			NewClusterCentroid: emb,
		}}); err != nil {
			t.Fatal(err)
		}
	}
	faces := func(p string) int {
		fs, err := idx.FacesInPhoto(p)
		if err != nil {
			t.Fatal(err)
		}
		return len(fs)
	}

	// A Rebuild cancelled right after Clear, then the photo is deleted.
	if err := idx.Clear(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}

	c.scanInto(context.Background(), sub)
	if faces(kept) != 1 || faces(gone) != 1 {
		t.Fatalf("after a subfolder scan: kept %d, gone %d faces; want 1 and 1 (nothing dropped yet)", faces(kept), faces(gone))
	}
	if !idx.FaceScanParked() {
		t.Fatal("a subfolder scan finished the Rebuild's face restore")
	}

	c.scanInto(context.Background(), root)
	if faces(kept) != 1 {
		t.Errorf("after the whole-library scan: kept photo has %d faces, want 1", faces(kept))
	}
	if faces(gone) != 0 {
		t.Errorf("after the whole-library scan: deleted photo still has %d faces, want 0", faces(gone))
	}
	if idx.FaceScanParked() {
		t.Error("parked face freshness left behind after the whole-library scan")
	}
}
