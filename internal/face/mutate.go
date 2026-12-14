package face

import (
	"context"

	"github.com/dns/photo-viewer/internal/cache"
)

// Mutate is the single serialisation point for every write to clusters or
// identity (plan §3.6). It holds clusterMu — the lock the workers' assign
// step takes — while fn runs, then drops the in-memory cluster and exemplar
// cache, so a worker can never write centroids computed from a view of the
// clusters that predates the edit. The freshness mirror is kept (an edit
// does not change which files were scanned), which is why this is not
// InvalidateClusters.
//
// It works on a disabled pipeline (helper missing) and on a nil *Pipeline,
// so people stay editable without the helper.
func (p *Pipeline) Mutate(fn func(*cache.Index) error) error {
	if p == nil {
		return nil
	}
	p.clusterMu.Lock()
	defer p.clusterMu.Unlock()
	err := fn(p.idx)
	p.cachedClusters = nil
	p.exemplars = nil
	p.assigner = nil
	p.clusterCacheOK = false
	return err
}

// RemoveEntries drops paths' index rows (and with them their faces, links
// and their share of every centroid) through Mutate, so a worker can't write
// a centroid computed from the cached, pre-delete one (FP-3), and forgets
// them in the freshness mirror, so a file restored from the trash with the
// same thumbnail is detected again (FP-4). Safe on a nil Pipeline.
func (p *Pipeline) RemoveEntries(idx *cache.Index, paths []string) error {
	if p == nil {
		return idx.RemoveEntries(paths)
	}
	err := p.Mutate(func(idx *cache.Index) error { return idx.RemoveEntries(paths) })
	p.freshnessMu.Lock()
	for _, path := range paths {
		delete(p.freshness, path)
	}
	p.freshnessMu.Unlock()
	return err
}

// Retag records a user decision on faces (cache.Index.TagFaces) and then
// re-places each face the decision moves:
//
//   - rejected(P): out of P's cluster into the nearest cluster of anyone
//     else, or a new singleton;
//   - confirmed(P): into P's nearest cluster unless its cluster is already
//     P's;
//   - ignored: out of clustering.
//
// The returned undo also moves the faces back.
func (p *Pipeline) Retag(faceIDs []int64, verdict cache.Verdict, personID int64) (*cache.Undo, error) {
	var undo *cache.Undo
	err := p.Mutate(func(idx *cache.Index) error {
		var err error
		undo, err = Retag(idx, p.maxSq, faceIDs, verdict, personID)
		return err
	})
	return undo, err
}

// Retag is Pipeline.Retag for callers without a pipeline (tests).
// maxSq is the strictness threshold (0 = default).
func Retag(idx *cache.Index, maxSq float64, faceIDs []int64, verdict cache.Verdict, personID int64) (*cache.Undo, error) {
	undo, err := idx.TagFaces(faceIDs, verdict, personID)
	if err != nil || verdict == cache.VerdictNone {
		return undo, err
	}
	// Clusters are loaded once and then kept in step with each move in
	// memory, as assignAndPersist does, instead of re-reading every cluster
	// after every face (FR-06).
	clusters := allClusters(idx)
	ex, err := idx.Exemplars()
	if err != nil {
		return undo, err
	}
	as := &Assigner{MaxSq: maxSq, Exemplars: ex}
	for _, id := range faceIDs {
		f, ok := idx.Face(id)
		if !ok {
			continue
		}
		hint, err := idx.FaceHint(id)
		if err != nil {
			return undo, err
		}
		cur := -1
		for k := range clusters {
			if f.ClusterID.Valid && clusters[k].ID == f.ClusterID.Int64 {
				cur = k
				break
			}
		}
		if verdict == cache.VerdictConfirmed && cur >= 0 &&
			clusters[cur].PersonID.Valid && clusters[cur].PersonID.Int64 == personID {
			continue // already in one of P's clusters
		}
		if verdict == cache.VerdictRejected && (cur < 0 ||
			!clusters[cur].PersonID.Valid || clusters[cur].PersonID.Int64 != personID) {
			// Its cluster isn't P's (it was P by an exemplar or nothing):
			// the rejection alone already un-attributes it.
			continue
		}
		// Decide against the clusters without this face's own.
		d := as.DecideSkip(f.Embedding, f.Quality, hint, clusters, cur)
		to := int64(-1)
		newPerson := int64(0)
		switch {
		case d.Cluster >= 0:
			to = clusters[d.Cluster].ID
		case d.New:
			to, newPerson = 0, d.Person
		}
		from := f.ClusterID.Int64
		if to == from && to > 0 {
			continue
		}
		newID, err := idx.ReassignFace(id, to, newPerson)
		if err != nil {
			return undo, err
		}
		undo.AddMove(id, from)
		clusters = applyMove(clusters, cur, d.Cluster, newID, newPerson, f.Embedding)
	}
	return undo, nil
}

// allClusters is idx.AllClusters; tests count the calls through it.
var allClusters = (*cache.Index).AllClusters

// applyMove mirrors ReassignFace on the in-memory clusters: the face leaves
// clusters[from] (dropped when it was the last member), joins clusters[to],
// or seeds a new cluster newID (to < 0, newID > 0). It returns the slice.
func applyMove(clusters []cache.Cluster, from, to int, newID, newPerson int64, emb []float32) []cache.Cluster {
	if to >= 0 {
		c := &clusters[to]
		c.Centroid = UpdatedCentroid(c.Centroid, emb, c.Count)
		c.Count++
	} else if newID > 0 {
		c := cache.Cluster{ID: newID, Centroid: append([]float32(nil), emb...), Count: 1}
		if newPerson > 0 {
			c.PersonID.Int64, c.PersonID.Valid = newPerson, true
		}
		clusters = append(clusters, c)
	}
	if from >= 0 {
		c := &clusters[from]
		if c.Count <= 1 {
			clusters = append(clusters[:from], clusters[from+1:]...)
		} else {
			c.Centroid = cache.CentroidWithout(c.Centroid, emb, c.Count)
			c.Count--
		}
	}
	return clusters
}

// Regroup runs face.Regroup under Mutate, with the pipeline's strictness
// when opt.MaxSq is 0. Workers wait on the assign lock while it runs.
func (p *Pipeline) Regroup(ctx context.Context, opt RegroupOptions) error {
	return p.Mutate(func(idx *cache.Index) error {
		if opt.MaxSq <= 0 {
			opt.MaxSq = p.maxSq
		}
		return Regroup(ctx, idx, opt)
	})
}
