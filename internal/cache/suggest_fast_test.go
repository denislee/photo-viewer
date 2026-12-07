package cache

import (
	"math"
	"math/rand"
	"testing"
)

// naiveNearest is the pre-FR-04 Suggestions inner loop: every exemplar, the
// full distance, first nearest wins, threshold applied afterwards.
func naiveNearest(v []float32, ex []Exemplar) (int64, float64) {
	best, bestD := int64(0), math.Inf(1)
	for _, e := range ex {
		if d := sqDist(v, e.Embedding); d < bestD {
			best, bestD = e.PersonID, d
		}
	}
	if best == 0 || bestD >= SuggestionMaxSqDistance {
		return 0, 0
	}
	return best, bestD
}

func syntheticExemplars(r *rand.Rand, people, per int) ([]Exemplar, [][]float32) {
	const dim = 128
	sigma := math.Sqrt(0.24 / (2 * dim))
	spread := math.Sqrt(0.8/(2*dim) - sigma*sigma)
	centres := make([][]float32, people)
	var ex []Exemplar
	for p := range centres {
		c := make([]float32, dim)
		for d := range c {
			c[d] = float32(r.NormFloat64() * spread)
		}
		centres[p] = c
		for range per {
			e := make([]float32, dim)
			for d := range e {
				e[d] = c[d] + float32(r.NormFloat64()*sigma)
			}
			ex = append(ex, Exemplar{PersonID: int64(p + 1), Embedding: e})
		}
	}
	r.Shuffle(len(ex), func(a, b int) { ex[a], ex[b] = ex[b], ex[a] })
	return ex, centres
}

// TestSuggestionKernelsMatchNaive is FR-04's regression test: the
// early-abandon nearest exemplar and the per-person check agree with the
// full scan on every face. The negative control (accept any d_P under the
// threshold, skipping the nearest-person check) must disagree somewhere.
func TestSuggestionKernelsMatchNaive(t *testing.T) {
	r := rand.New(rand.NewSource(3))
	ex, centres := syntheticExemplars(r, 40, 10)
	sigma := math.Sqrt(0.24 / 256)
	hits, brokenDiffers := 0, false
	for n := range 3000 {
		c := centres[r.Intn(5)]
		if n%3 == 0 {
			c = centres[r.Intn(len(centres))]
		}
		o := c
		if n%4 == 0 { // between two people: under the threshold for both
			o = centres[r.Intn(5)]
		}
		v := make([]float32, len(c))
		for d := range v {
			v[d] = (c[d]+o[d])/2 + float32(r.NormFloat64()*sigma*1.3)
		}
		wantP, wantD := naiveNearest(v, ex)
		gotP, gotD := nearestExemplar(v, ex)
		if gotP != wantP || (wantP != 0 && gotD != wantD) {
			t.Fatalf("nearestExemplar = (%d, %v), want (%d, %v)", gotP, gotD, wantP, wantD)
		}
		if wantP != 0 {
			hits++
		}
		for p := int64(1); p <= 5; p++ {
			gp, gd := nearestIsPerson(v, ex, p)
			if (gp == p) != (wantP == p) || (gp == p && gd != wantD) {
				t.Fatalf("nearestIsPerson(%d) = (%d, %v), naive (%d, %v)", p, gp, gd, wantP, wantD)
			}
			// Negative control: P's nearest exemplar under the threshold alone.
			dP := math.Inf(1)
			for _, e := range ex {
				if e.PersonID == p {
					dP = math.Min(dP, sqDist(v, e.Embedding))
				}
			}
			if (dP < SuggestionMaxSqDistance) != (wantP == p) {
				brokenDiffers = true
			}
		}
	}
	if hits < 100 {
		t.Fatalf("fixture too sparse: %d suggestions", hits)
	}
	if !brokenDiffers {
		t.Fatal("negative control: skipping the nearest-person check should change a result")
	}
}
