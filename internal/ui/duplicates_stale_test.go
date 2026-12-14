package ui

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/dns/photo-viewer/internal/cache"
	"github.com/dns/photo-viewer/internal/scan"
)

// TestResolveDuplicatesSkipsMissingKeep is the UV-1 guard on the controller
// side: a set whose KEEP copy is gone (a stale Duplicates result) trashes
// nothing, so the last copy of the file survives. Negative control: the same
// set with the keeper present trashes the copy
// (TestResolveDuplicatesKeepsOnTrashFailure/working_trash_removes_the_copy).
func TestResolveDuplicatesSkipsMissingKeep(t *testing.T) {
	root := t.TempDir()
	c := newTestController(t, root, filepath.Join(t.TempDir(), "cache"))
	keep := filepath.Join(root, "a", "x.jpg")
	drop := filepath.Join(root, "b", "x.jpg")
	writeAt(t, drop, "same", refileTestDay5)
	c.index.ReconcileBatch([]scan.Result{
		{Path: keep, Type: scan.TypePhoto, Size: 4, ModTime: refileTestDay5},
		{Path: drop, Type: scan.TypePhoto, Size: 4, ModTime: refileTestDay5},
	})

	c.ResolveDuplicates([]DupResolution{{Keep: keep, Drop: []string{drop}}})
	if !c.DrainDeletions(5 * time.Second) {
		t.Fatal("DrainDeletions timed out")
	}
	if _, err := os.Stat(drop); err != nil {
		t.Fatalf("the only surviving copy was trashed although its keeper is gone: %v", err)
	}
	if _, ok := c.index.GetEntry(drop); !ok {
		t.Error("the surviving copy was dropped from the index")
	}
}

// newDupTriple indexes three byte-identical files (one duplicate group of
// three) and returns the index.
func newDupTriple(t *testing.T) *cache.Index {
	t.Helper()
	idx := newDuplicatesTestIndex(t)
	dir := t.TempDir()
	now := time.Now().Truncate(time.Second)
	var results []scan.Result
	for _, n := range []string{"a.jpg", "b.jpg", "c.jpg"} {
		p := filepath.Join(dir, n)
		if err := os.WriteFile(p, []byte("same bytes"), 0o644); err != nil {
			t.Fatal(err)
		}
		results = append(results, scan.Result{Path: p, Type: scan.TypePhoto, Size: 10, ModTime: now})
	}
	idx.ReconcileBatch(results)
	return idx
}

// TestDuplicatesReopenDropsMissingKeeper is the UV-1 guard on the view side:
// a reused result is re-checked on Show, so a keeper trashed while the view
// was closed is no longer the copy a resolve keeps.
func TestDuplicatesReopenDropsMissingKeeper(t *testing.T) {
	d := NewDuplicatesView(newDupTriple(t), nil, nil, func() {})
	var mu sync.Mutex
	var got []DupResolution
	d.SetResolver(func(sets []DupResolution) {
		mu.Lock()
		got = append(got, sets...)
		mu.Unlock()
	})
	d.Show()
	waitDupIdle(t, d)
	d.mu.Lock()
	if len(d.groups) != 1 || len(d.groups[0].Entries) != 3 {
		d.mu.Unlock()
		t.Fatalf("want one group of 3, got %+v", d.groups)
	}
	keeper := d.groups[0].Entries[0].Path
	d.mu.Unlock()
	d.Close()

	if err := os.Remove(keeper); err != nil {
		t.Fatal(err)
	}
	d.Show() // reuses the finished result (B-8)

	deadline := time.Now().Add(5 * time.Second)
	for {
		d.mu.Lock()
		stale := len(d.groups) == 1 && d.groups[0].Entries[0].Path == keeper
		d.mu.Unlock()
		if !stale {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("reopened result still keeps a copy that no longer exists")
		}
		time.Sleep(2 * time.Millisecond)
	}

	d.mu.Lock()
	d.selected = 0
	d.mu.Unlock()
	d.Activate()
	d.Activate()
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 {
		t.Fatalf("resolved %d set(s), want 1", len(got))
	}
	if _, err := os.Stat(got[0].Keep); err != nil {
		t.Fatalf("resolution keeps a missing copy %s: %v", got[0].Keep, err)
	}
}

// dupGroupsForKeys builds n synthetic two-copy groups without touching disk.
func dupGroupsForKeys(n int) []cache.DuplicateGroup {
	groups := make([]cache.DuplicateGroup, n)
	for i := range groups {
		k := string(rune('a' + i))
		groups[i] = cache.DuplicateGroup{Hash: k, Entries: []cache.Entry{
			{Path: "/lib/keep-" + k + ".jpg"}, {Path: "/lib/drop-" + k + ".jpg"},
		}}
	}
	return groups
}

// TestDuplicatesHeldEnterTrashesOneGroup is the UV-2 guard: a held Enter
// (key repeat delivers Press after Press) arms and resolves the reviewed
// group only; the selection is cleared so the next group is never armed.
func TestDuplicatesHeldEnterTrashesOneGroup(t *testing.T) {
	d := NewDuplicatesView(newDuplicatesTestIndex(t), nil, nil, func() {})
	var resolved int
	d.SetResolver(func(sets []DupResolution) { resolved += len(sets) })
	d.groups = dupGroupsForKeys(10)
	d.selected = 0

	for range 25 {
		d.Activate()
	}
	if resolved != 1 {
		t.Fatalf("held Enter resolved %d group(s), want 1", resolved)
	}
	// j picks the selection up at the group that slid into the deleted row.
	if !d.Move(1) || d.selected != 0 || d.groups[0].Hash != "b" {
		t.Fatalf("after delete Move(1) selected %d (%s), want the next group", d.selected, d.groups[max(d.selected, 0)].Hash)
	}
}

// TestDuplicatesConfirmTiedToArmedGroup is the UV-2 guard for a confirmation
// whose group changed under the selection: the armed group vanished (a
// revalidate dropped it), so Enter on the group now at that index must not
// trash it.
func TestDuplicatesConfirmTiedToArmedGroup(t *testing.T) {
	d := NewDuplicatesView(newDuplicatesTestIndex(t), nil, nil, func() {})
	var resolved int
	d.SetResolver(func(sets []DupResolution) { resolved += len(sets) })
	d.groups = dupGroupsForKeys(3)
	d.selected = 0
	d.Activate() // arm group a
	d.applyDeletion([]string{"/lib/keep-a.jpg", "/lib/drop-a.jpg"})
	d.Activate() // selection 0 is now group b
	if resolved != 0 {
		t.Fatalf("confirm armed for one group resolved %d other group(s)", resolved)
	}
}
