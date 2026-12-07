package face

import (
	"math"
	"runtime"
	"sort"
	"sync"

	"github.com/dns/photo-viewer/internal/cache"
)

// MaxClusterSqDistance is the squared-Euclidean distance above which a new face
// is treated as a new identity rather than merged into an existing cluster.
//
// dlib's canonical same-person threshold for its 128-d face embedding is a
// *Euclidean* distance of 0.6 (this is what face_recognition.compare_faces uses
// as its default tolerance). We compare *squared* distances so the hot inner
// loop can skip a sqrt, hence 0.6² = 0.36. The important correctness point is
// the metric: the previous code applied 0.6 to *cosine* distance instead. For
// these near-unit dlib vectors a cosine distance of 0.6 corresponds to a
// Euclidean distance of ~1.1, so the greedy clusterer chained clearly-different
// people into one cluster and the running-mean centroid updates then
// accelerated the merge cascade. Comparing squared-Euclidean against 0.36
// restores dlib's calibrated semantics.
const MaxClusterSqDistance = 0.36

// SquaredEuclidean returns the squared L2 distance between a and b. It is the
// square (not the sqrt) because the clusterer only ever compares the result
// against a squared threshold, so taking the root would be wasted work in the
// nearest-cluster inner loop. Returns +Inf when the vectors are empty or their
// dimensions disagree, so such a pair can never win the nearest search.
func SquaredEuclidean(a, b []float32) float64 {
	return sqDistBelow(a, b, math.Inf(1))
}

// sqDistBelow is the shared early-abandon kernel (cache.SqDistBelow, FR-03):
// the exact squared distance when it is below limit, else some value
// >= limit, so an argmin taken with a strict "<" never changes.
func sqDistBelow(a, b []float32, limit float64) float64 { return cache.SqDistBelow(a, b, limit) }

// distBelow is the distance kernel the assigner uses; tests swap in a plain
// SquaredEuclidean to prove the early abandon changes nothing.
var distBelow = sqDistBelow

// NearestCluster returns the index of the cluster whose centroid is closest
// to v under squared-Euclidean distance, or -1 when none is within
// MaxClusterSqDistance (the caller then starts a new cluster). See
// MaxClusterSqDistance for why the metric is squared-Euclidean, not cosine.
func NearestCluster(v []float32, clusters []cache.Cluster) int {
	if len(v) == 0 {
		return -1
	}
	best, _ := nearestIn(v, clusters, MaxClusterSqDistance, nil, -1, false)
	return best
}

// parallelMinClusters is the cluster count from which a parallel Assigner
// splits its centroid scan across goroutines.
var parallelMinClusters = 2048

// nearestIn returns the index of the centroid nearest to v strictly under
// limit (ties to the lowest index), skipping index skip and clusters whose
// person skipPerson reports, or (-1, limit). With parallel set and enough
// clusters the scan is split over GOMAXPROCS goroutines; every chunk keeps
// the lowest index on ties and chunks are merged in order, so the result is
// the sequential one.
func nearestIn(v []float32, clusters []cache.Cluster, limit float64, skipPerson func(int64) bool, skip int, parallel bool) (int, float64) {
	scan := func(lo, hi int, limit float64) (int, float64) {
		best, bestD := -1, limit
		for k := lo; k < hi; k++ {
			if k == skip {
				continue
			}
			c := &clusters[k]
			if skipPerson != nil && c.PersonID.Valid && skipPerson(c.PersonID.Int64) {
				continue
			}
			if d := distBelow(v, c.Centroid, bestD); d < bestD {
				best, bestD = k, d
			}
		}
		return best, bestD
	}
	n := len(clusters)
	workers := runtime.GOMAXPROCS(0)
	if !parallel || n < parallelMinClusters || workers < 2 {
		return scan(0, n, limit)
	}
	type res struct {
		k int
		d float64
	}
	out := make([]res, workers)
	chunk := (n + workers - 1) / workers
	var wg sync.WaitGroup
	for w := range workers {
		lo, hi := w*chunk, min((w+1)*chunk, n)
		if lo >= hi {
			out[w] = res{-1, limit}
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			k, d := scan(lo, hi, limit)
			out[w] = res{k, d}
		}()
	}
	wg.Wait()
	best, bestD := -1, limit
	for _, r := range out {
		if r.k >= 0 && r.d < bestD {
			best, bestD = r.k, r.d
		}
	}
	return best, bestD
}

// UpdatedCentroid returns the running mean when adding `v` to a cluster of
// size `count` whose current centroid is `centroid`.
func UpdatedCentroid(centroid, v []float32, count int) []float32 {
	if count <= 0 || len(centroid) != len(v) {
		out := make([]float32, len(v))
		copy(out, v)
		return out
	}
	out := make([]float32, len(centroid))
	n := float32(count)
	for i := range centroid {
		out[i] = (centroid[i]*n + v[i]) / (n + 1)
	}
	return out
}

// People-aware assignment (plan §3.5, items 1–3).

// MinClusterQuality is the helper quality score below which a face is stored
// but not clustered: tiny or blurry crops give noisy embeddings, and one
// noisy early face is enough to drag a running-mean centroid toward someone
// else ("chaining"). A zero quality means "not reported" (older helper) and
// is clustered as before. Deliberately low until the W1 eval set says more.
const MinClusterQuality = 0.05

// ExemplarMargin is how much closer (squared distance) a face must be to
// person P's nearest confirmed face than to any other person's before the
// exemplar step sends it to P.
const ExemplarMargin = 0.04

// Exemplar is a confirmed face of a person, used as an anchor.
type Exemplar = cache.Exemplar

// Decision is where one detection goes.
type Decision struct {
	// Cluster is the index into the clusters slice to join, or -1.
	Cluster int
	// New is true when a new cluster should be created (Cluster == -1).
	// Cluster == -1 && !New means "store unclustered".
	New bool
	// Person names the new cluster (New only), 0 for unnamed.
	Person int64
}

// Assigner holds the knobs and anchors for one assignment pass. Exemplars
// must not change after the first Decide (they are grouped by person once),
// and Decide is not safe for concurrent use: the pipeline calls it under
// clusterMu, Regroup and Retag from one goroutine.
type Assigner struct {
	// MaxSq is the squared same-person threshold (strictness); 0 means
	// MaxClusterSqDistance.
	MaxSq     float64
	Exemplars []Exemplar
	// Parallel splits large centroid scans across goroutines (Regroup).
	Parallel bool

	grouped bool
	groups  []exemplarGroup
}

// exemplarGroup is one person's confirmed embeddings.
type exemplarGroup struct {
	person int64
	embs   [][]float32
}

// byPerson groups the exemplars by person, persons ascending, once per
// Assigner rather than in a fresh map per face.
func (a *Assigner) byPerson() []exemplarGroup {
	if !a.grouped {
		a.grouped = true
		at := map[int64]int{}
		for _, e := range a.Exemplars {
			k, ok := at[e.PersonID]
			if !ok {
				k = len(a.groups)
				at[e.PersonID] = k
				a.groups = append(a.groups, exemplarGroup{person: e.PersonID})
			}
			a.groups[k].embs = append(a.groups[k].embs, e.Embedding)
		}
		sort.Slice(a.groups, func(i, j int) bool { return a.groups[i].person < a.groups[j].person })
	}
	return a.groups
}

func (a *Assigner) maxSq() float64 {
	if a == nil || a.MaxSq <= 0 {
		return MaxClusterSqDistance
	}
	return a.MaxSq
}

// Decide places one detection with embedding v and helper quality q, given
// what the user's tags already say about it (hint) and the current clusters.
// Rules, in order:
//
//  1. ignored, or quality under MinClusterQuality → stored unclustered;
//  2. confirmed as P → P's nearest cluster, whatever the distance (or a new
//     cluster named P);
//  3. nearest confirmed exemplar is P within the threshold and beats every
//     other person by ExemplarMargin → P's nearest cluster (or a new one);
//  4. nearest centroid within the threshold, skipping clusters of people the
//     face rejected;
//  5. otherwise a new unnamed cluster.
func (a *Assigner) Decide(v []float32, q float64, hint cache.TagHint, clusters []cache.Cluster) Decision {
	return a.DecideSkip(v, q, hint, clusters, -1)
}

// DecideSkip is Decide with clusters[skip] left out (the face's own cluster
// when re-placing it), without copying the slice.
func (a *Assigner) DecideSkip(v []float32, q float64, hint cache.TagHint, clusters []cache.Cluster, skip int) Decision {
	if len(v) == 0 || hint.Ignored || (q > 0 && q < MinClusterQuality) {
		return Decision{Cluster: -1}
	}
	parallel := a != nil && a.Parallel
	toPerson := func(p int64) Decision {
		best, bestD := -1, math.Inf(1)
		for k := range clusters {
			c := &clusters[k]
			if k == skip || !c.PersonID.Valid || c.PersonID.Int64 != p {
				continue
			}
			if d := distBelow(v, c.Centroid, bestD); d < bestD {
				best, bestD = k, d
			}
		}
		if best >= 0 {
			return Decision{Cluster: best}
		}
		return Decision{Cluster: -1, New: true, Person: p}
	}
	if hint.Confirmed > 0 {
		return toPerson(hint.Confirmed)
	}
	maxSq := a.maxSq()
	if a != nil && len(a.Exemplars) > 0 {
		// Only distances under maxSq+ExemplarMargin can change the outcome:
		// a farther person can neither be accepted (bestD < maxSq) nor break
		// the margin of one that is. So each person's nearest exemplar is
		// searched with that cap, abandoning early (FR-03).
		capD := maxSq + ExemplarMargin
		bestP, bestD, otherD := int64(0), math.Inf(1), math.Inf(1)
		for _, g := range a.byPerson() {
			d := capD
			for _, e := range g.embs {
				if x := distBelow(v, e, d); x < d {
					d = x
				}
			}
			if d >= capD {
				continue
			}
			if rejected(hint, g.person) {
				// A rejected person still counts as "another person" for the margin.
				otherD = math.Min(otherD, d)
				continue
			}
			// Persons ascend, so a tie keeps the lower id as best.
			if d < bestD {
				otherD = math.Min(otherD, bestD)
				bestP, bestD = g.person, d
			} else {
				otherD = math.Min(otherD, d)
			}
		}
		if bestP > 0 && bestD < maxSq && bestD+ExemplarMargin <= otherD {
			return toPerson(bestP)
		}
	}
	var skipPerson func(int64) bool
	if len(hint.Rejected) > 0 {
		skipPerson = func(p int64) bool { return rejected(hint, p) }
	}
	if best, _ := nearestIn(v, clusters, maxSq, skipPerson, skip, parallel); best >= 0 {
		return Decision{Cluster: best}
	}
	return Decision{Cluster: -1, New: true}
}

func rejected(h cache.TagHint, p int64) bool {
	for _, r := range h.Rejected {
		if r == p {
			return true
		}
	}
	return false
}
