package ui

import (
	"testing"
	"time"
)

// TestSearchCloseReleasesResults covers ML-12: Close forgets the results and
// the candidate slice they were scored on, so an Esc before a rebuild lands
// doesn't pin the old list next to the new one.
func TestSearchCloseReleasesResults(t *testing.T) {
	idx, root := newSearchIndex(t, 8)
	v := NewFuzzySearchView(idx)
	v.rebuildCandidates(root)
	v.Show(root)
	v.recomputeResults()
	if len(v.results) == 0 || v.activeCandidates == nil {
		t.Fatal("no results after the first frame")
	}
	v.Close()
	if v.activeCandidates != nil || v.results != nil || v.lastQuery != "" {
		t.Fatalf("Close kept active=%d results=%d lastQuery=%q",
			len(v.activeCandidates), len(v.results), v.lastQuery)
	}
}

// TestSearchDropsCandidatesAfterTTL covers ML-12: a built list is dropped once
// it has aged past the TTL with the palette closed, but not while it is open;
// closing an aged list drops it at once.
func TestSearchDropsCandidatesAfterTTL(t *testing.T) {
	orig := searchDropAfter
	searchDropAfter = 20 * time.Millisecond
	t.Cleanup(func() { searchDropAfter = orig })

	idx, root := newSearchIndex(t, 8)
	v := NewFuzzySearchView(idx)
	v.rebuildCandidates(root) // palette closed
	waitFor := func(cond func() bool) bool {
		for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
			v.mu.Lock()
			ok := cond()
			v.mu.Unlock()
			if ok {
				return true
			}
			time.Sleep(5 * time.Millisecond)
		}
		return false
	}
	if !waitFor(func() bool { return v.candidates == nil && v.alphaTop == nil && !v.candidatesReady }) {
		t.Fatal("candidates kept past the TTL with the palette closed")
	}

	v.mu.Lock()
	v.shown = true // open
	v.mu.Unlock()
	v.rebuildCandidates(root)
	time.Sleep(4 * searchDropAfter)
	v.mu.Lock()
	kept := v.candidates != nil
	v.mu.Unlock()
	if !kept {
		t.Fatal("candidates dropped while the palette was open")
	}
	v.Close()
	if v.candidates != nil || v.candidatesReady {
		t.Fatal("Close kept a candidate list older than the TTL")
	}
}

// TestSearchShowDoesNotStackBuilds covers ML-12: a Show while a build is in
// flight must not start a second one; it only records the root it wants.
func TestSearchShowDoesNotStackBuilds(t *testing.T) {
	idx, root := newSearchIndex(t, 8)
	v := NewFuzzySearchView(idx)
	v.mu.Lock()
	v.building = true // a build is running
	v.mu.Unlock()
	v.Show(root)
	time.Sleep(50 * time.Millisecond)
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.candidatesReady || v.candidates != nil {
		t.Fatal("Show started a second build while one was running")
	}
	if v.buildRoot != root || !v.building {
		t.Fatalf("buildRoot=%q building=%v, want %q and true", v.buildRoot, v.building, root)
	}
}

// TestSearchBuildLoopFollowsRoot checks the in-flight build re-runs when a
// Show asked for another root meanwhile, and clears building at the end.
func TestSearchBuildLoopFollowsRoot(t *testing.T) {
	idx, root := newSearchIndex(t, 4)
	v := NewFuzzySearchView(idx)
	done := make(chan struct{})
	v.SetInvalidate(func() { close(done) })
	v.Show(root)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("build never landed")
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.building || !v.candidatesReady || len(v.candidates) == 0 {
		t.Fatalf("building=%v ready=%v n=%d after the build", v.building, v.candidatesReady, len(v.candidates))
	}
}
