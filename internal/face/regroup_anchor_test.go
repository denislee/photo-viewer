package face

import (
	"context"
	"testing"
	"time"

	"github.com/dns/photo-viewer/internal/cache"
	"github.com/dns/photo-viewer/internal/scan"
)

// TestRebuildKeepsGroupNames: a group named without confirming any face
// lives only in the machine layer. Rebuild keeps that layer (FR-02), so
// after Clear, the rescan and RestoreFaceScan, Regroup re-links the name
// from the old cluster. A far cluster stays unnamed (negative control).
func TestRebuildKeepsGroupNames(t *testing.T) {
	idx := testIndex(t)
	p := NewPipeline(idx, nil)
	paths := []string{"/a.jpg", "/b.jpg", "/c.jpg", "/far.jpg"}
	reconcile := func() {
		var rs []scan.Result
		for _, path := range paths {
			rs = append(rs, scan.Result{Type: scan.TypePhoto, Path: path, Size: 1, ModTime: time.Unix(1, 0)})
		}
		idx.ReconcileBatch(rs)
	}
	reconcile()
	for k, path := range paths[:3] {
		p.assignAndPersist(Job{Entry: cache.Entry{Type: scan.TypePhoto, Path: path}, ThumbMod: 1},
			[]Detection{{BBox: [4]int{1, 1, 5, 5}, ImgW: 10, ImgH: 10, Embedding: axisVec(0.01 * float32(k))}})
	}
	p.assignAndPersist(Job{Entry: cache.Entry{Type: scan.TypePhoto, Path: "/far.jpg"}, ThumbMod: 1},
		[]Detection{{BBox: [4]int{1, 1, 5, 5}, ImgW: 10, ImgH: 10, Embedding: farVec()}})
	pid, err := idx.CreatePerson("Ana")
	if err != nil {
		t.Fatal(err)
	}
	f, _ := idx.FacesInPhoto("/a.jpg")
	if _, err := idx.AssignClusterToPerson(f[0].ClusterID.Int64, pid); err != nil {
		t.Fatal(err)
	}

	if err := idx.Clear(); err != nil {
		t.Fatal(err)
	}
	reconcile()
	if n, err := idx.RestoreFaceScan(true); err != nil || n != 4 {
		t.Fatalf("RestoreFaceScan = %d, %v; want 4", n, err)
	}
	p.InvalidateClusters()
	for _, path := range paths {
		if !p.hasFreshCached(path, 1) {
			t.Errorf("%s would be re-detected after Rebuild", path)
		}
	}
	if err := p.Regroup(context.Background(), RegroupOptions{}); err != nil {
		t.Fatal(err)
	}
	got, _ := idx.FacesOfPerson(pid, cache.OrderPath)
	if len(got) != 3 {
		t.Fatalf("after rebuild+regroup Ana has %d faces, want 3", len(got))
	}
	if far, _ := idx.FacesInPhoto("/far.jpg"); len(far) != 1 || far[0].PersonID.Valid {
		t.Errorf("far face picked up a name: %+v", far)
	}
}

// TestRegroupConsumesLegacyAnchors: anchors a pre-FR-02 Clear saved still
// name the nearest regrouped cluster; a far one stays unnamed.
func TestRegroupConsumesLegacyAnchors(t *testing.T) {
	faces := []cache.RegroupFace{
		{ID: 1, Embedding: axisVec(0), Quality: 1},
		{ID: 2, Embedding: axisVec(0.01), Quality: 1},
		{ID: 3, Embedding: farVec(), Quality: 1},
	}
	out, err := regroupCore(context.Background(), faces, nil, RegroupOptions{
		anchors: []cache.Anchor{{PersonID: 9, Centroid: axisVec(0.005)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	named := map[int64]int64{}
	for _, c := range out {
		for _, m := range c.Members {
			named[m] = c.PersonID
		}
	}
	if named[1] != 9 || named[2] != 9 || named[3] != 0 {
		t.Errorf("names = %v, want faces 1,2 → 9 and 3 unnamed", named)
	}
}

func farVec() []float32 {
	v := make([]float32, 128)
	v[64] = 1
	return v
}
