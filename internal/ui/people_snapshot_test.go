package ui

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/dns/photo-viewer/internal/cache"
)

// snapshotCounters swaps the People snapshot's index seams for counting
// wrappers for the test's duration.
type snapshotCounters struct {
	listPeople, listGroups, countGroups, suggestions atomic.Int32
}

func countSnapshotReads(t *testing.T) *snapshotCounters {
	t.Helper()
	n := &snapshotCounters{}
	lp, lg, cg, sg := peopleListPeople, peopleListGroups, peopleCountGroups, peopleSuggestions
	peopleListPeople = func(i *cache.Index) ([]cache.Person, error) { n.listPeople.Add(1); return lp(i) }
	peopleListGroups = func(i *cache.Index, m int) ([]cache.Group, error) { n.listGroups.Add(1); return lg(i, m) }
	peopleCountGroups = func(i *cache.Index, m int) int { n.countGroups.Add(1); return cg(i, m) }
	peopleSuggestions = func(i *cache.Index) (map[int64]cache.SuggestionCount, error) {
		n.suggestions.Add(1)
		return sg(i)
	}
	t.Cleanup(func() {
		peopleListPeople, peopleListGroups, peopleCountGroups, peopleSuggestions = lp, lg, cg, sg
	})
	return n
}

// waitSnapshot polls get until it reports a snapshot loaded at the current
// version.
func waitSnapshot(t *testing.T, c *Controller, get func() (PeopleSnapshot, bool)) PeopleSnapshot {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if s, ok := get(); ok && s.Ver == c.PeopleVersion() {
			return s
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatal("snapshot never loaded")
	return PeopleSnapshot{}
}

// TestPeopleTiers guards UI-02: the cheap tier (pickers, headers, viewer,
// Settings) never pays for the groups or the suggestions; the overview's
// full tier does.
func TestPeopleTiers(t *testing.T) {
	c := newTestController(t, t.TempDir(), t.TempDir())
	n := countSnapshotReads(t)
	if _, err := c.Index().CreatePerson("Ana"); err != nil {
		t.Fatal(err)
	}
	c.bumpPeople()

	s := waitSnapshot(t, c, c.People)
	if len(s.All) != 1 || s.All[0].Name != "Ana" || s.Full {
		t.Fatalf("People() = %+v, want Ana in the cheap tier", s)
	}
	if n.listGroups.Load() != 0 || n.suggestions.Load() != 0 {
		t.Fatalf("cheap tier ran ListGroups %d / Suggestions %d times, want 0",
			n.listGroups.Load(), n.suggestions.Load())
	}
	if n.countGroups.Load() != 1 {
		t.Fatalf("cheap tier ran CountGroups %d times, want 1", n.countGroups.Load())
	}

	// Negative control: the overview's tier loads both.
	if s := waitSnapshot(t, c, c.PeopleFull); !s.Full {
		t.Fatalf("PeopleFull() = %+v, want Full", s)
	}
	if n.listGroups.Load() != 1 || n.suggestions.Load() != 1 {
		t.Fatalf("full tier ran ListGroups %d / Suggestions %d times, want 1 each",
			n.listGroups.Load(), n.suggestions.Load())
	}
}

// TestPeopleReloadThrottled guards UI-01: a detection pass's cluster churn
// (bumpPipeline every 500 ms) reloads the snapshot at most once per
// peopleReloadEvery, while a user edit still reloads at once.
func TestPeopleReloadThrottled(t *testing.T) {
	old := peopleReloadEvery
	peopleReloadEvery = time.Hour
	t.Cleanup(func() { peopleReloadEvery = old })
	c := newTestController(t, t.TempDir(), t.TempDir())
	n := countSnapshotReads(t)
	waitSnapshot(t, c, c.PeopleFull)
	loads := n.listPeople.Load()

	for range 20 {
		c.bumpPipeline()
		if _, ok := c.PeopleFull(); !ok {
			t.Fatal("snapshot dropped while throttled")
		}
	}
	time.Sleep(20 * time.Millisecond)
	if got := n.listPeople.Load() - loads; got != 0 {
		t.Fatalf("20 pipeline bumps inside the throttle window reloaded %d times, want 0", got)
	}

	// A user op reloads within one call, throttle or not.
	c.bumpPeople()
	waitSnapshot(t, c, c.PeopleFull)
	if got := n.listPeople.Load() - loads; got != 1 {
		t.Fatalf("a user bump reloaded %d times, want 1", got)
	}

	// Once the window has passed, pipeline churn reloads again.
	peopleReloadEvery = 0
	c.bumpPipeline()
	waitSnapshot(t, c, c.PeopleFull)
	if got := n.listPeople.Load() - loads; got != 2 {
		t.Fatalf("a pipeline bump past the window reloaded %d times in total, want 2", got)
	}
}

// TestPersonSentinelNameFromSnapshot guards UI-05: the toolbar title comes
// from the snapshot, so steady frames make no index call, and a rename
// shows up once the snapshot reloads.
func TestPersonSentinelNameFromSnapshot(t *testing.T) {
	c := newTestController(t, t.TempDir(), t.TempDir())
	n := countSnapshotReads(t)
	id, err := c.Index().CreatePerson("Ana")
	if err != nil {
		t.Fatal(err)
	}
	c.bumpPeople()
	waitSnapshot(t, c, c.People)
	loads := n.listPeople.Load()
	for range 10 {
		if got := c.PersonSentinelName(PersonDir(id)); got != "Ana" {
			t.Fatalf("PersonSentinelName = %q, want Ana", got)
		}
	}
	if got := n.listPeople.Load() - loads; got != 0 {
		t.Fatalf("10 frames at a constant version listed people %d times, want 0", got)
	}

	if _, err := c.Index().RenamePerson(id, "Bea"); err != nil {
		t.Fatal(err)
	}
	c.bumpPeople()
	waitSnapshot(t, c, c.People)
	if got := c.PersonSentinelName(PersonDir(id)); got != "Bea" {
		t.Fatalf("PersonSentinelName after rename = %q, want Bea", got)
	}
}

// TestAfterPeopleChangePatchesCount guards UI-04: a people edit while a
// plain folder is showing patches the sidebar's People count without
// re-querying the folder.
func TestAfterPeopleChangePatchesCount(t *testing.T) {
	c := newTestController(t, t.TempDir(), t.TempDir())
	c.mu.Lock()
	c.dirCounts = map[string]int{PeopleView: 0} // a refresh already published counts
	c.mu.Unlock()
	if _, err := c.Index().CreatePerson("Ana"); err != nil {
		t.Fatal(err)
	}
	c.afterPeopleChange()
	c.mu.Lock()
	got, pending := c.dirCounts[PeopleView], c.refreshPending
	c.mu.Unlock()
	if got != 1 {
		t.Fatalf("People count after afterPeopleChange = %d, want 1", got)
	}
	if pending {
		t.Fatal("afterPeopleChange in a folder scheduled a grid refresh")
	}
}
