package ui

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/dns/photo-viewer/internal/cache"
	"github.com/dns/photo-viewer/internal/scan"
)

var (
	refileTestDay4 = time.Date(2024, 3, 4, 12, 0, 0, 0, time.Local)
	refileTestDay5 = time.Date(2024, 3, 5, 12, 0, 0, 0, time.Local)
)

// loadRefileIndex builds a throwaway index holding the given rows.
func loadRefileIndex(t *testing.T, results []scan.Result) *cache.Index {
	t.Helper()
	idx, err := cache.Load(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatalf("cache.Load: %v", err)
	}
	t.Cleanup(func() { idx.Close() })
	idx.ReconcileBatch(results)
	return idx
}

// stubMediaDates points the Re-file metadata prober at a fixed path→date map.
func stubMediaDates(t *testing.T, dates map[string]time.Time) {
	t.Helper()
	orig := mediaDateProber
	mediaDateProber = func(p string) (time.Time, bool) { return dates[p], true }
	t.Cleanup(func() { mediaDateProber = orig })
}

// runRefileScan runs one synchronous Re-file scan over idx and returns the plan
// and the count of file-time-only files.
func runRefileScan(t *testing.T, idx *cache.Index, looseRoot string) ([]*refileGroup, int) {
	t.Helper()
	v := NewOrganizeView(func() {})
	v.scanRefile(context.Background(), func() {}, idx, looseRoot)
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.plan, v.fileTime
}

// waitRefile waits for a started move pass to finish.
func waitRefile(t *testing.T, v *OrganizeView) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		v.mu.Lock()
		running := v.running
		v.mu.Unlock()
		if !running {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("re-file did not finish")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestRefileOnlyDateFolders is the LIB-02 guard: only files inside a date folder
// are planned; an album folder is left alone, and a file already in the right
// folder is not planned either.
func TestRefileOnlyDateFolders(t *testing.T) {
	root := t.TempDir()
	d4 := refileTestDay4

	loose := filepath.Join(root, "Trips", "clip.mp4")
	wrong := filepath.Join(root, "2024-03-05", "v.mp4")
	right := filepath.Join(root, "2024-03-04", "ok.mp4")
	results := []scan.Result{
		{Path: loose, Type: scan.TypeVideo, Size: 1, ModTime: d4.Add(-time.Hour)},
		{Path: wrong, Type: scan.TypeVideo, Size: 1, ModTime: d4.Add(-time.Hour)},
		// The negative controls below are also dated by their mtime, kept
		// inside the 24 h margin so refileDate trusts the capture date.
		{Path: right, Type: scan.TypeVideo, Size: 1, ModTime: d4.Add(-time.Hour)},
	}
	idx := loadRefileIndex(t, results)
	stubMediaDates(t, map[string]time.Time{loose: d4, wrong: d4, right: d4})

	plan, _ := runRefileScan(t, idx, "")

	if len(plan) != 1 {
		t.Fatalf("plan has %d groups, want 1: %v", len(plan), plan)
	}
	g := plan[0]
	if got, want := g.Paths, []string{wrong}; !slices.Equal(got, want) {
		t.Errorf("group paths = %v, want %v", got, want)
	}
	if want := filepath.Join(root, "2024-03-04"); g.DestDir != want {
		t.Errorf("DestDir = %q, want %q", g.DestDir, want)
	}
	for _, p := range []string{loose, right} {
		for _, g := range plan {
			if slices.Contains(g.Paths, p) {
				t.Errorf("%s must not be planned", p)
			}
		}
	}
}

// TestRefileSiblingFolder is the LIB-01 guard: the destination is the date
// folder next to the current one, in the same layout (YYYY-MM-DD or YYYY/MM/DD).
func TestRefileSiblingFolder(t *testing.T) {
	root := t.TempDir()
	d4 := refileTestDay4

	flat := filepath.Join(root, "Photos", "Imported", "2024-03-05", "v.mp4")
	slashed := filepath.Join(root, "2024", "03", "05", "w.mp4")
	results := []scan.Result{
		{Path: flat, Type: scan.TypeVideo, Size: 1, ModTime: d4.Add(-time.Hour)},
		{Path: slashed, Type: scan.TypeVideo, Size: 1, ModTime: d4.Add(-time.Hour)},
	}
	idx := loadRefileIndex(t, results)
	stubMediaDates(t, map[string]time.Time{flat: d4, slashed: d4})

	plan, _ := runRefileScan(t, idx, "")

	want := map[string]string{
		flat:    filepath.Join(root, "Photos", "Imported", "2024-03-04"),
		slashed: filepath.Join(root, "2024", "03", "04"),
	}
	if len(plan) != len(want) {
		t.Fatalf("plan has %d groups, want %d: %v", len(plan), len(want), plan)
	}
	for _, g := range plan {
		if len(g.Paths) != 1 {
			t.Fatalf("group %v has %d paths, want 1", g.Paths, len(g.Paths))
		}
		if got, ok := want[g.Paths[0]]; !ok {
			t.Errorf("unexpected path %q in the plan", g.Paths[0])
		} else if g.DestDir != got {
			t.Errorf("DestDir for %s = %q, want %q", g.Paths[0], g.DestDir, got)
		}
	}
}

// TestRefilePairMovesTogether is the LIB-03 guard: a live photo's HEIC+MOV pair
// moves as one group under one shared collision suffix.
func TestRefilePairMovesTogether(t *testing.T) {
	root := t.TempDir()
	d4 := refileTestDay4
	srcDir := filepath.Join(root, "2024-03-05")
	destDir := filepath.Join(root, "2024-03-04")
	heic := filepath.Join(srcDir, "IMG_1.HEIC")
	mov := filepath.Join(srcDir, "IMG_1.MOV")

	idx := loadRefileIndex(t, []scan.Result{
		{Path: heic, Type: scan.TypeHEIC, Size: 1, ModTime: d4.Add(-time.Hour)},
		{Path: mov, Type: scan.TypeVideo, Size: 1, ModTime: d4.Add(-time.Hour)},
	})
	stubMediaDates(t, map[string]time.Time{heic: d4, mov: d4})

	v := NewOrganizeView(func() {})
	v.scanRefile(context.Background(), func() {}, idx, "")
	v.mu.Lock()
	plan := v.plan
	v.mu.Unlock()

	if len(plan) != 1 {
		t.Fatalf("plan has %d groups, want 1: %v", len(plan), plan)
	}
	if got, want := plan[0].Paths, []string{heic, mov}; !slices.Equal(got, want) {
		t.Fatalf("group paths = %v, want %v", got, want)
	}
	if plan[0].DestDir != destDir {
		t.Fatalf("DestDir = %q, want %q", plan[0].DestDir, destDir)
	}

	// Put the pair on disk plus a different same-named occupant in the target,
	// so the group must take the shared _1 suffix.
	writeAt(t, heic, "h", d4)
	writeAt(t, mov, "m", d4)
	writeAt(t, filepath.Join(destDir, "IMG_1.HEIC"), "other", d4)

	for _, g := range plan {
		g.include.Value = true
	}
	v.startRefile()
	waitRefile(t, v)

	for _, tc := range []struct{ name, content string }{
		{"IMG_1_1.HEIC", "h"},
		{"IMG_1_1.MOV", "m"},
	} {
		p := filepath.Join(destDir, tc.name)
		got, err := os.ReadFile(p)
		if err != nil {
			t.Errorf("%s not filed: %v", tc.name, err)
			continue
		}
		if string(got) != tc.content {
			t.Errorf("%s = %q, want %q", tc.name, got, tc.content)
		}
	}
	if got, err := os.ReadFile(filepath.Join(destDir, "IMG_1.HEIC")); err != nil || string(got) != "other" {
		t.Errorf("occupant changed: %q, %v", got, err)
	}
}

// TestRefileTrashesTwinInTarget is the LIB-03 guard for a move that lands next
// to an identical file: the copy is handed to the twin resolver (trash), never
// filed as a _1 duplicate. Negative control: different bytes move to _1.
func TestRefileTrashesTwinInTarget(t *testing.T) {
	newCase := func(t *testing.T, body string) (root, src, dst string, v *OrganizeView, got *[]DupResolution) {
		t.Helper()
		root = t.TempDir()
		src = filepath.Join(root, "2024-03-05", "v.mp4")
		dst = filepath.Join(root, "2024-03-04", "v.mp4")
		writeAt(t, src, body, refileTestDay5)
		writeAt(t, dst, "same", refileTestDay4)

		v = NewOrganizeView(func() {})
		v.plan = []*refileGroup{{
			Paths:   []string{src},
			DestDir: filepath.Dir(dst),
			Date:    refileTestDay4,
			Kind:    refileMisdated,
		}}
		var sets []DupResolution
		v.resolveTwins = func(s []DupResolution) { sets = s }
		return root, src, dst, v, &sets
	}

	t.Run("identical twin is trashed", func(t *testing.T) {
		root, src, dst, v, got := newCase(t, "same")
		_ = root
		includeAll(v.plan)
		v.startRefile()
		waitRefile(t, v)

		want := []DupResolution{{Keep: dst, Drop: []string{src}}}
		if !slices.EqualFunc(*got, want, func(a, b DupResolution) bool {
			return a.Keep == b.Keep && slices.Equal(a.Drop, b.Drop)
		}) {
			t.Errorf("resolveTwins got %v, want %v", *got, want)
		}
		if _, err := os.Stat(filepath.Join(filepath.Dir(dst), "v_1.mp4")); !os.IsNotExist(err) {
			t.Errorf("a v_1.mp4 copy was filed: %v", err)
		}
	})

	// Negative control: different bytes are moved to the next free name.
	t.Run("different bytes move to _1", func(t *testing.T) {
		root, src, dst, v, got := newCase(t, "diff")
		_ = root
		includeAll(v.plan)
		v.startRefile()
		waitRefile(t, v)

		if len(*got) != 0 {
			t.Errorf("resolveTwins called with %v, want no twins", *got)
		}
		moved := filepath.Join(filepath.Dir(dst), "v_1.mp4")
		if content, err := os.ReadFile(moved); err != nil || string(content) != "diff" {
			t.Errorf("%s = %q, %v; want the moved source", moved, content, err)
		}
		if _, err := os.Stat(src); !os.IsNotExist(err) {
			t.Errorf("source still present after the move: %v", err)
		}
	})
}

// TestRefileLeavesFileTimeOnly is the LIB-04 guard: a file whose only date is
// its file time (the capture date equals the mtime, i.e. no metadata date) is
// counted and left in place.
func TestRefileLeavesFileTimeOnly(t *testing.T) {
	root := t.TempDir()
	d4 := refileTestDay4
	p := filepath.Join(root, "2024-03-05", "s.png")
	idx := loadRefileIndex(t, []scan.Result{
		{Path: p, Type: scan.TypePhoto, Size: 1, ModTime: d4},
	})
	stubMediaDates(t, map[string]time.Time{p: d4})

	plan, fileTime := runRefileScan(t, idx, "")
	if len(plan) != 0 {
		t.Errorf("plan = %v, want none", plan)
	}
	if fileTime != 1 {
		t.Errorf("fileTime = %d, want 1", fileTime)
	}
}

// TestRefileRawFromOtherCamera is the IMP-15 guard: a RAW whose capture day
// disagrees with the folder of a same-named photo that does match it was filed
// under another camera's date; it moves alone. The photo itself stays.
func TestRefileRawFromOtherCamera(t *testing.T) {
	root := t.TempDir()
	rawDay := time.Date(2024, 3, 1, 12, 0, 0, 0, time.Local)
	jpg := filepath.Join(root, "2024-03-05", "IMG_1.jpg")
	raw := filepath.Join(root, "2024-03-05", "IMG_1.CR2")

	idx := loadRefileIndex(t, []scan.Result{
		{Path: jpg, Type: scan.TypePhoto, Size: 1, ModTime: refileTestDay5.Add(-time.Hour)},
		{Path: raw, Type: scan.TypeRAW, Size: 1, ModTime: rawDay.Add(-time.Hour)},
	})
	stubMediaDates(t, map[string]time.Time{jpg: refileTestDay5, raw: rawDay})

	plan, _ := runRefileScan(t, idx, "")
	if len(plan) != 1 {
		t.Fatalf("plan has %d groups, want 1: %v", len(plan), plan)
	}
	g := plan[0]
	if got, want := g.Paths, []string{raw}; !slices.Equal(got, want) {
		t.Errorf("group paths = %v, want %v", got, want)
	}
	if g.Kind != refileRawPair {
		t.Errorf("Kind = %v, want refileRawPair", g.Kind)
	}
	if want := filepath.Join(root, "2024-03-01"); g.DestDir != want {
		t.Errorf("DestDir = %q, want %q", g.DestDir, want)
	}
	if slices.Contains(g.Paths, jpg) {
		t.Error("the matching JPEG must not be planned")
	}
}

// TestRefileUntickedStays: an unticked preview row is not moved and no move
// pass starts.
func TestRefileUntickedStays(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "2024-03-05", "v.mp4")
	writeAt(t, src, "v", refileTestDay5)

	v := NewOrganizeView(func() {})
	v.plan = []*refileGroup{{
		Paths:   []string{src},
		DestDir: filepath.Join(root, "2024-03-04"),
		Date:    refileTestDay4,
		Kind:    refileMisdated,
	}}
	// include.Value stays false.
	v.startRefile()

	v.mu.Lock()
	running := v.running
	v.mu.Unlock()
	if running {
		t.Error("a move pass started for an unticked plan")
	}
	if _, err := os.Stat(src); err != nil {
		t.Errorf("unticked file moved: %v", err)
	}
}

// TestResolveDuplicatesKeepsOnTrashFailure is the LIB-05 guard: a bulk dedupe
// whose trash move fails leaves the dropped copy on disk, and the kept copy
// still inherits its favorite flag. Negative control: with a working trash the
// copy is gone from its path and from the index.
func TestResolveDuplicatesKeepsOnTrashFailure(t *testing.T) {
	newLib := func(t *testing.T) (root, keep, drop string, c *Controller) {
		t.Helper()
		root = t.TempDir()
		c = newTestController(t, root, filepath.Join(t.TempDir(), "cache"))
		keep = filepath.Join(root, "a", "x.jpg")
		drop = filepath.Join(root, "b", "x.jpg")
		writeAt(t, keep, "same", refileTestDay5)
		writeAt(t, drop, "same", refileTestDay5)
		mt := refileTestDay5
		c.index.ReconcileBatch([]scan.Result{
			{Path: keep, Type: scan.TypePhoto, Size: 4, ModTime: mt},
			{Path: drop, Type: scan.TypePhoto, Size: 4, ModTime: mt},
		})
		if err := c.index.SetFavorite(drop, true); err != nil {
			t.Fatalf("SetFavorite: %v", err)
		}
		return root, keep, drop, c
	}

	t.Run("failed trash keeps the copy", func(t *testing.T) {
		_, keep, drop, c := newLib(t)
		unusable := filepath.Join(t.TempDir(), "not-a-dir")
		if err := os.WriteFile(unusable, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		c.trashDir = unusable

		c.ResolveDuplicates([]DupResolution{{Keep: keep, Drop: []string{drop}}})
		if !c.DrainDeletions(5 * time.Second) {
			t.Fatal("DrainDeletions timed out")
		}

		if _, err := os.Stat(drop); err != nil {
			t.Errorf("dropped copy removed although the trash was unusable: %v", err)
		}
		if !c.index.IsFavorite(keep) {
			t.Error("the kept copy did not inherit the favorite flag")
		}
	})

	// Negative control: the constructor's trash dir is writable.
	t.Run("working trash removes the copy", func(t *testing.T) {
		_, keep, drop, c := newLib(t)
		if c.trashDir == "" {
			t.Skip("no trash dir configured")
		}

		c.ResolveDuplicates([]DupResolution{{Keep: keep, Drop: []string{drop}}})
		if !c.DrainDeletions(5 * time.Second) {
			t.Fatal("DrainDeletions timed out")
		}

		if _, err := os.Stat(drop); !os.IsNotExist(err) {
			t.Errorf("dropped copy still at its path: %v", err)
		}
		if _, ok := c.index.GetEntry(drop); ok {
			t.Error("dropped copy still indexed")
		}
	})
}
