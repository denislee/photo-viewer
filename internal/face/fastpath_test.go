package face

import (
	"context"
	"fmt"
	"math"
	"math/rand"
	"reflect"
	"testing"

	"github.com/dns/photo-viewer/internal/cache"
)

// syntheticFaces builds a dlib-like set (FR-03): identities are random
// centres, faces are centre + noise, so a same-person pair is ~0.24 squared
// apart and a different-person pair ~0.8. The first `named` identities get
// `confirmed` confirmed faces each, and every 7th face rejects person 1.
func syntheticFaces(n, identities, named, confirmed int, seed int64) []cache.RegroupFace {
	r := rand.New(rand.NewSource(seed))
	const dim = 128
	sigma := math.Sqrt(0.24 / (2 * dim))
	spread := math.Sqrt(0.8/(2*dim) - sigma*sigma)
	centres := make([][]float32, identities)
	for k := range centres {
		c := make([]float32, dim)
		for d := range c {
			c[d] = float32(r.NormFloat64() * spread)
		}
		centres[k] = c
	}
	conf := make([]int, identities)
	faces := make([]cache.RegroupFace, n)
	for k := range faces {
		id := r.Intn(identities)
		// Skew: half the faces belong to the named identities.
		if named > 0 && k%2 == 0 {
			id = r.Intn(named)
		}
		emb := make([]float32, dim)
		for d := range emb {
			emb[d] = centres[id][d] + float32(r.NormFloat64()*sigma)
		}
		f := cache.RegroupFace{ID: int64(k + 1), Embedding: emb, Quality: r.Float64()}
		if id < named && conf[id] < confirmed {
			conf[id]++
			f.Confirmed = int64(id + 1)
		} else if k%7 == 0 {
			f.Rejected = []int64{1}
		}
		faces[k] = f
	}
	return faces
}

// withKernel runs fn with the assigner's distance kernel and parallel
// threshold swapped, restoring both afterwards.
func withKernel(kernel func(a, b []float32, limit float64) float64, parallelMin int, fn func()) {
	oldK, oldP := distBelow, parallelMinClusters
	distBelow, parallelMinClusters = kernel, parallelMin
	defer func() { distBelow, parallelMinClusters = oldK, oldP }()
	fn()
}

func plainKernel(a, b []float32, _ float64) float64 { return SquaredEuclidean(a, b) }

func TestSqDistBelow(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	vec := func() []float32 {
		v := make([]float32, 128)
		for k := range v {
			v[k] = float32(r.NormFloat64() * 0.05)
		}
		return v
	}
	for range 2000 {
		a, b := vec(), vec()
		exact := SquaredEuclidean(a, b)
		limit := r.Float64() * 2 * exact
		got := sqDistBelow(a, b, limit)
		if exact < limit && got != exact {
			t.Fatalf("below limit: got %v, want exactly %v", got, exact)
		}
		if exact >= limit && got < limit {
			t.Fatalf("at/over limit %v: got %v < limit (exact %v)", limit, got, exact)
		}
	}
	if !math.IsInf(sqDistBelow(nil, nil, 1), 1) || !math.IsInf(sqDistBelow([]float32{1}, []float32{1, 2}, 1), 1) {
		t.Error("empty or mismatched vectors must be +Inf")
	}
}

// TestRegroupFastPathIdentical is FR-03's regression test: the early-abandon
// kernel, grouped exemplars and the parallel argmin give exactly the output
// of the plain sequential scan. The negative control proves the comparison
// can fail: an abandon that stops at half the limit changes the result.
func TestRegroupFastPathIdentical(t *testing.T) {
	faces := syntheticFaces(2000, 300, 20, 5, 42)
	run := func() []cache.RegroupCluster {
		out, err := regroupCore(context.Background(), faces, map[int64]int64{}, RegroupOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	var want, fast, broken []cache.RegroupCluster
	withKernel(plainKernel, math.MaxInt, func() { want = run() })
	withKernel(sqDistBelow, 1, func() { fast = run() })
	if len(want) < 50 {
		t.Fatalf("fixture too easy: %d clusters", len(want))
	}
	if !reflect.DeepEqual(want, fast) {
		t.Fatalf("fast path differs: %d vs %d clusters", len(want), len(fast))
	}
	halfAbandon := func(a, b []float32, limit float64) float64 {
		var sum float64
		for k := range a {
			d := float64(a[k]) - float64(b[k])
			sum += d * d
			if sum > limit/2 {
				return sum
			}
		}
		return sum
	}
	withKernel(halfAbandon, math.MaxInt, func() { broken = run() })
	if reflect.DeepEqual(want, broken) {
		t.Fatal("negative control: a wrong abandon should change the regroup")
	}
}

// TestRetagBulkMatchesOneByOne is FR-06's regression test: a bulk "not this
// person" that keeps clusters in memory ends with the same membership and
// centroids as retagging one face at a time (a fresh AllClusters per face,
// the old behaviour), and reads the clusters once.
func TestRetagBulkMatchesOneByOne(t *testing.T) {
	build := func() (*cache.Index, int64, []int64) {
		idx := testIndex(t)
		p := NewPipeline(idx, nil)
		person, err := idx.CreatePerson("A")
		if err != nil {
			t.Fatal(err)
		}
		// A's cluster spread along axis 0; two unnamed clusters nearby so the
		// rejected faces have somewhere to go and the second follows the first.
		for i := range 8 {
			persistDetections(t, p, fmt.Sprintf("/a-%d.jpg", i), faceDetection(axisVal(0, 0.05*float32(i))))
		}
		persistDetections(t, p, "/b.jpg", faceDetection(axisVal(0, 0.9)))
		persistDetections(t, p, "/c.jpg", faceDetection(axisVal(3, 1)))
		var aID int64
		for _, c := range idx.AllClusters() {
			if c.Count == 8 {
				aID = c.ID
			}
		}
		if aID == 0 {
			t.Fatalf("no 8-face cluster: %+v", idx.AllClusters())
		}
		if _, err := idx.AssignClusterToPerson(aID, person); err != nil {
			t.Fatal(err)
		}
		fs, err := idx.FacesOfCluster(aID, cache.OrderPath)
		if err != nil {
			t.Fatal(err)
		}
		var ids []int64
		for _, f := range fs[4:] { // the far end of A's spread
			ids = append(ids, f.ID)
		}
		return idx, person, ids
	}
	snapshot := func(idx *cache.Index, ids []int64) (map[int64]int64, map[int64]cache.Cluster) {
		member := map[int64]int64{}
		for _, id := range ids {
			f, _ := idx.Face(id)
			member[id] = f.ClusterID.Int64
		}
		cl := map[int64]cache.Cluster{}
		for _, c := range idx.AllClusters() {
			cl[c.ID] = c
		}
		return member, cl
	}

	idxA, personA, ids := build()
	for _, id := range ids {
		if _, err := Retag(idxA, 0, []int64{id}, cache.VerdictRejected, personA); err != nil {
			t.Fatal(err)
		}
	}
	wantM, wantC := snapshot(idxA, ids)

	idxB, personB, idsB := build()
	calls := 0
	old := allClusters
	allClusters = func(i *cache.Index) []cache.Cluster { calls++; return old(i) }
	_, err := Retag(idxB, 0, idsB, cache.VerdictRejected, personB)
	allClusters = old
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Errorf("AllClusters calls = %d, want 1", calls)
	}
	gotM, gotC := snapshot(idxB, idsB)
	if !reflect.DeepEqual(wantM, gotM) {
		t.Fatalf("membership differs:\n got %v\nwant %v", gotM, wantM)
	}
	if len(wantC) != len(gotC) {
		t.Fatalf("cluster count %d, want %d", len(gotC), len(wantC))
	}
	for id, w := range wantC {
		g := gotC[id]
		if g.Count != w.Count {
			t.Errorf("cluster %d count %d, want %d", id, g.Count, w.Count)
		}
		for k := range w.Centroid {
			if math.Abs(float64(g.Centroid[k]-w.Centroid[k])) > 1e-6 {
				t.Fatalf("cluster %d centroid[%d] %v, want %v", id, k, g.Centroid[k], w.Centroid[k])
			}
		}
	}
}

// TestApplyMoveUpdatesCentroids pins the in-memory mirror of ReassignFace.
func TestApplyMoveUpdatesCentroids(t *testing.T) {
	cl := []cache.Cluster{
		{ID: 1, Centroid: axisVec(0), Count: 2},
		{ID: 2, Centroid: axisVec(1), Count: 1},
	}
	cl = applyMove(cl, 0, 1, 0, 0, axisVec(0.5))
	if cl[1].Count != 2 || math.Abs(float64(cl[1].Centroid[0])-0.75) > 1e-6 {
		t.Errorf("dest = %+v, want count 2 centroid 0.75", cl[1])
	}
	if cl[0].Count != 1 || math.Abs(float64(cl[0].Centroid[0])+0.5) > 1e-6 {
		t.Errorf("source = %+v, want count 1 centroid -0.5", cl[0])
	}
	// The last member leaving drops the cluster; a new singleton is appended.
	cl = applyMove(cl, 0, -1, 9, 4, axisVec(2))
	if len(cl) != 2 || cl[0].ID != 2 || cl[1].ID != 9 || !cl[1].PersonID.Valid || cl[1].PersonID.Int64 != 4 {
		t.Errorf("after drop+new = %+v", cl)
	}
}

// BenchmarkRegroup keeps FR-03's gain visible: 20k synthetic faces, the
// fast path against the plain sequential scan.
func BenchmarkRegroup(b *testing.B) {
	faces := syntheticFaces(20000, 5000, 50, 10, 7)
	for _, c := range []struct {
		name   string
		kernel func(a, b []float32, limit float64) float64
		parMin int
	}{{"fast", sqDistBelow, parallelMinClusters}, {"plain", plainKernel, math.MaxInt}} {
		b.Run(c.name, func(b *testing.B) {
			withKernel(c.kernel, c.parMin, func() {
				for b.Loop() {
					if _, err := regroupCore(context.Background(), faces, map[int64]int64{}, RegroupOptions{}); err != nil {
						b.Fatal(err)
					}
				}
			})
		})
	}
}
