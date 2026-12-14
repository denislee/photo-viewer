package cache

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dns/photo-viewer/internal/scan"
	"github.com/dns/photo-viewer/internal/tools"
	"golang.org/x/image/draw"
)

// indexFile writes nothing; it records path in idx as a photo/video row with
// the file's current size and mtime and returns the Entry.
func indexFile(t *testing.T, idx *Index, path string, typ scan.MediaType) Entry {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	out := idx.ReconcileBatch([]scan.Result{{Path: path, Type: typ, Size: info.Size(), ModTime: info.ModTime()}})
	if len(out) != 1 {
		t.Fatalf("ReconcileBatch returned %d entries", len(out))
	}
	return out[0]
}

func loadIndex(t *testing.T) *Index {
	t.Helper()
	idx, err := Load(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { idx.Close() })
	return idx
}

// centerColor decodes a JPEG file and returns its centre pixel.
func centerColor(t *testing.T, path string) color.RGBA {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	img, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	b := img.Bounds()
	r, g, bl, a := img.At(b.Dx()/2, b.Dy()/2).RGBA()
	return color.RGBA{uint8(r >> 8), uint8(g >> 8), uint8(bl >> 8), uint8(a >> 8)}
}

func setMtime(t *testing.T, path string, mt time.Time) {
	t.Helper()
	if err := os.Chtimes(path, mt, mt); err != nil {
		t.Fatal(err)
	}
}

// TestPathRegeneratesOlderMtimeReplacement covers TC-02: a source replaced by
// a copy with an *older* mtime (a backup restore, cp -p) gets a new
// thumbnail. Under the old "not older than the source" rule — which legacy
// mode still applies — the stale thumbnail would be served; that is the
// negative control.
func TestPathRegeneratesOlderMtimeReplacement(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		store, err := NewThumbStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		src := filepath.Join(t.TempDir(), "photo.jpg")
		writeTestJPEG(t, src, color.RGBA{220, 20, 20, 255})
		newer := time.Now().Add(-time.Hour).Truncate(time.Second)
		setMtime(t, src, newer)
		e := Entry{Path: src, Type: scan.TypePhoto, ThumbID: ThumbIDFor(src), ModTime: newer}
		p, err := store.Path(e)
		if err != nil {
			t.Fatal(err)
		}
		if fi, _ := os.Stat(p); fi.ModTime().Unix() != newer.Unix() {
			t.Fatalf("thumbnail stamped %v, want the source mtime %v", fi.ModTime(), newer)
		}

		// Restore an older copy: different pixels, older mtime.
		writeTestJPEG(t, src, color.RGBA{20, 20, 220, 255})
		older := newer.Add(-24 * time.Hour)
		setMtime(t, src, older)
		e.ModTime = older
		store.legacy.Store(legacy)
		if _, err := store.Path(e); err != nil {
			t.Fatal(err)
		}
		c := centerColor(t, p)
		blue := c.B > 150 && c.R < 100
		if legacy && blue {
			t.Fatal("negative control: the legacy rule regenerated, so this test cannot tell the rules apart")
		}
		if !legacy && !blue {
			t.Fatalf("older-mtime replacement kept the old thumbnail (centre %v)", c)
		}
	}
}

// TestOpenFresh covers TC-12: a fresh rendition opens with its fstat; a stale
// or missing one reports ErrNotFresh.
func TestOpenFresh(t *testing.T) {
	store, err := NewThumbStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(t.TempDir(), "photo.jpg")
	writeTestJPEG(t, src, color.RGBA{1, 2, 3, 255})
	info, _ := os.Stat(src)
	e := Entry{Path: src, Type: scan.TypePhoto, ThumbID: ThumbIDFor(src), ModTime: info.ModTime()}
	if _, _, err := store.OpenFresh(e); !errors.Is(err, ErrNotFresh) {
		t.Fatalf("missing rendition: err = %v, want ErrNotFresh", err)
	}
	if _, err := store.Path(e); err != nil {
		t.Fatal(err)
	}
	f, fi, err := store.OpenFresh(e)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	if fi.Size() == 0 {
		t.Fatal("fstat of a fresh rendition is empty")
	}
	stale := e
	stale.ModTime = e.ModTime.Add(time.Hour)
	if _, _, err := store.OpenFresh(stale); !errors.Is(err, ErrNotFresh) {
		t.Fatalf("stale rendition: err = %v, want ErrNotFresh", err)
	}
}

// TestMigrateThumbStamps covers the TC-02 upgrade: a pre-stamp directory
// (renditions carry their generation time, no marker) starts in legacy mode,
// MigrateThumbStamps restamps its fresh renditions in place — no regeneration
// — carries the face pass's thumbnail mtime over, leaves a stale rendition
// alone, and marks the directory.
func TestMigrateThumbStamps(t *testing.T) {
	cacheDir := t.TempDir()
	idx := loadIndex(t)
	lib := t.TempDir()

	fresh := filepath.Join(lib, "fresh.jpg")
	stale := filepath.Join(lib, "stale.jpg")
	writeTestJPEG(t, fresh, color.RGBA{9, 9, 9, 255})
	writeTestJPEG(t, stale, color.RGBA{9, 9, 9, 255})
	srcMod := time.Now().Add(-48 * time.Hour).Truncate(time.Second)
	setMtime(t, fresh, srcMod)
	setMtime(t, stale, srcMod)
	ef := indexFile(t, idx, fresh, scan.TypePhoto)
	es := indexFile(t, idx, stale, scan.TypePhoto)

	// Legacy renditions: generated an hour after the source (fresh) and a day
	// before it (stale).
	gen := srcMod.Add(time.Hour)
	for _, c := range []struct {
		e  Entry
		mt time.Time
	}{{ef, gen}, {es, srcMod.Add(-24 * time.Hour)}} {
		p := filepath.Join(cacheDir, ThumbDir, c.e.ThumbID[:2], c.e.ThumbID+".jpg")
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		writeTestJPEG(t, p, color.RGBA{9, 9, 9, 255})
		setMtime(t, p, c.mt)
	}
	if _, err := idx.db.Exec("UPDATE entries SET face_thumb_mtime = ? WHERE path = ?", gen.Unix(), fresh); err != nil {
		t.Fatal(err)
	}

	store, err := NewThumbStore(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	if !store.legacy.Load() {
		t.Fatal("a pre-stamp directory did not start in legacy mode")
	}
	if !store.Has(ef) {
		t.Fatal("legacy mode does not accept a generation-time rendition")
	}
	before, _ := os.Stat(store.thumbPath(ef.ThumbID))

	n, err := MigrateThumbStamps(context.Background(), idx, store)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("restamped %d renditions, want 1", n)
	}
	after, _ := os.Stat(store.thumbPath(ef.ThumbID))
	if !os.SameFile(before, after) || after.ModTime().Unix() != srcMod.Unix() {
		t.Fatalf("fresh rendition not restamped in place: mtime %v, want %v", after.ModTime(), srcMod)
	}
	if store.legacy.Load() || !fileExists(filepath.Join(store.dir, stampMarker)) {
		t.Fatal("directory not marked stamped after the migration")
	}
	if store.Has(es) {
		t.Fatal("a stale legacy rendition became fresh")
	}
	if got := idx.LoadFaceFreshness()[fresh]; got != srcMod.Unix() {
		t.Fatalf("face_thumb_mtime = %d, want it carried over to %d", got, srcMod.Unix())
	}
}

// TestLocatePerLibraryCacheDirs covers TC-01: two user-cache libraries get
// disjoint cache directories, each paired with its index by hash, so an
// orphan sweep (or a wipe) of one leaves the other's thumbnails alone. The
// negative control runs the same sweep over a shared directory, the old
// layout, and loses the other library's thumbnail.
func TestLocatePerLibraryCacheDirs(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	rootA, rootB := t.TempDir(), t.TempDir()
	cacheA, dbA, err := Locate(rootA, false)
	if err != nil {
		t.Fatal(err)
	}
	cacheB, _, err := Locate(rootB, false)
	if err != nil {
		t.Fatal(err)
	}
	if cacheA == cacheB {
		t.Fatalf("two libraries share the cache dir %s", cacheA)
	}
	hash := filepath.Base(cacheA)[len(libDirPrefix):]
	if filepath.Base(dbA) != "index-"+hash+".db" || filepath.Dir(dbA) != filepath.Dir(cacheA) {
		t.Fatalf("index %s does not pair with cache dir %s", dbA, cacheA)
	}

	// sweepA indexes one file of library A and runs A's orphan sweep over
	// sweepDir, after B has a thumbnail at bThumb.
	sweepA := func(sweepDir, bThumb string) {
		t.Helper()
		idx := loadIndex(t)
		srcA := filepath.Join(rootA, "a.jpg")
		writeTestJPEG(t, srcA, color.RGBA{1, 1, 1, 255})
		indexFile(t, idx, srcA, scan.TypePhoto)
		if err := os.MkdirAll(filepath.Dir(bThumb), 0o755); err != nil {
			t.Fatal(err)
		}
		writeTestJPEG(t, bThumb, color.RGBA{2, 2, 2, 255})
		storeA, err := NewThumbStore(sweepDir)
		if err != nil {
			t.Fatal(err)
		}
		sweepAfterFixtures(t)
		if _, err := SweepOrphans(context.Background(), idx, storeA, ""); err != nil {
			t.Fatal(err)
		}
	}
	bID := ThumbIDFor(filepath.Join(rootB, "b.jpg"))

	// Negative control, the old shared layout: B's thumbnail sits in the
	// directory A sweeps, and A's sweep deletes it.
	shared := t.TempDir()
	sharedB := filepath.Join(shared, ThumbDir, bID[:2], bID+".jpg")
	sweepA(shared, sharedB)
	if fileExists(sharedB) {
		t.Fatal("negative control: a sweep over a shared directory kept the other library's thumbnail")
	}

	ownB := filepath.Join(cacheB, ThumbDir, bID[:2], bID+".jpg")
	sweepA(cacheA, ownB)
	if !fileExists(ownB) {
		t.Fatal("sweeping library A deleted library B's thumbnail")
	}
}

// TestAdoptSharedRenditions covers TC-01's migration: a library opened in its
// new lib-<hash> directory takes its own renditions and trashed files out of
// the old shared directories, leaves other libraries' alone, and the adopted
// renditions are restamped rather than regenerated.
func TestAdoptSharedRenditions(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	root := t.TempDir()
	base, _ := UserCacheDir()
	idx := loadIndex(t)
	src := filepath.Join(root, "a.jpg")
	writeTestJPEG(t, src, color.RGBA{4, 4, 4, 255})
	srcMod := time.Now().Add(-time.Hour).Truncate(time.Second)
	setMtime(t, src, srcMod)
	e := indexFile(t, idx, src, scan.TypePhoto)

	mine := filepath.Join(base, ThumbDir, e.ThumbID[:2], e.ThumbID+".jpg")
	other := filepath.Join(base, ThumbDir, "dd", "dd"+string(bytes.Repeat([]byte("0"), 38))+".jpg")
	for _, p := range []string{mine, other} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		writeTestJPEG(t, p, color.RGBA{4, 4, 4, 255})
		setMtime(t, p, srcMod.Add(30*time.Minute)) // generation time
	}
	// A trashed file of this library and one of another.
	sharedTrash := filepath.Join(base, "trash")
	if err := os.MkdirAll(sharedTrash, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, orig := range map[string]string{"x.jpg": filepath.Join(root, "x.jpg"), "y.jpg": "/elsewhere/y.jpg"} {
		os.WriteFile(filepath.Join(sharedTrash, name), []byte("x"), 0o644)
		os.WriteFile(filepath.Join(sharedTrash, name+trashMetaSuffix), []byte(`{"original_path":"`+orig+`"}`), 0o644)
	}

	cacheDir, _, err := Locate(root, false)
	if err != nil {
		t.Fatal(err)
	}
	store, err := NewThumbStore(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	PrepareCache(context.Background(), idx, store, root)

	if !store.Has(e) {
		t.Fatal("adopted rendition is not fresh after PrepareCache")
	}
	if fileExists(mine) || !fileExists(other) {
		t.Fatalf("adoption moved the wrong files: mine left=%v, other kept=%v", fileExists(mine), fileExists(other))
	}
	if !fileExists(filepath.Join(cacheDir, "trash", "x.jpg"+trashMetaSuffix)) || !fileExists(filepath.Join(sharedTrash, "y.jpg")) {
		t.Fatal("trash adoption moved the wrong files")
	}
	if n, _ := AdoptSharedRenditions(idx, store, root); n != 0 {
		t.Fatalf("second adoption moved %d files, want 0 (runs once)", n)
	}
}

// TestSweepOrphans covers TC-03: only renditions no row (or trashed file)
// refers to are deleted, in every tier and the face crops; temp files are
// left to sweepStaleTmp; and an empty index refuses to sweep at all.
func TestSweepOrphans(t *testing.T) {
	cacheDir := t.TempDir()
	store, err := NewThumbStore(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	idx := loadIndex(t)
	lib := t.TempDir()

	ctx := context.Background()
	if _, err := SweepOrphans(ctx, idx, store, ""); !errors.Is(err, ErrNoLiveRows) {
		t.Fatalf("empty index: err = %v, want ErrNoLiveRows", err)
	}

	var live []Entry
	for _, n := range []string{"a.jpg", "b.jpg", "c.jpg"} {
		p := filepath.Join(lib, n)
		writeTestJPEG(t, p, color.RGBA{5, 5, 5, 255})
		live = append(live, indexFile(t, idx, p, scan.TypePhoto))
	}
	trashDir := t.TempDir()
	trashed := filepath.Join(trashDir, "t.jpg")
	os.WriteFile(trashed, []byte("x"), 0o644)

	put := func(tier, id string) string {
		p := filepath.Join(cacheDir, tier, id[:2], id+".jpg")
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte("jpg"), 0o644)
		return p
	}
	var keep, gone []string
	for _, tier := range []string{ThumbDir, LargeThumbDir} {
		for _, e := range live {
			keep = append(keep, put(tier, e.ThumbID))
		}
		keep = append(keep, put(tier, ThumbIDFor(trashed)))
		gone = append(gone, put(tier, ThumbIDFor("/gone/1.jpg")), put(tier, ThumbIDFor("/gone/2.jpg")))
	}
	tmp := filepath.Join(cacheDir, ThumbDir, "ee", "ee-123.tmp")
	os.MkdirAll(filepath.Dir(tmp), 0o755)
	os.WriteFile(tmp, []byte("x"), 0o644)
	keep = append(keep, tmp)
	faceOrphan := filepath.Join(cacheDir, "faces", "00", "0000000000000063.jpg")
	os.MkdirAll(filepath.Dir(faceOrphan), 0o755)
	os.WriteFile(faceOrphan, []byte("x"), 0o644)
	gone = append(gone, faceOrphan)

	sweepAfterFixtures(t)
	res, err := SweepOrphans(ctx, idx, store, trashDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range keep {
		if !fileExists(p) {
			t.Errorf("live file swept: %s", p)
		}
	}
	for _, p := range gone {
		if fileExists(p) {
			t.Errorf("orphan kept: %s", p)
		}
	}
	if res.Files != len(gone) {
		t.Errorf("SweepResult.Files = %d, want %d", res.Files, len(gone))
	}
}

// TestRelinkMovedThumbs covers TC-11: a file moved outside the app keeps its
// renditions (same inode) under its new path's id after the post-scan
// relink, so nothing regenerates them. Negative control: before the relink
// the new row has no thumbnail.
func TestRelinkMovedThumbs(t *testing.T) {
	store, err := NewThumbStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	large, err := store.Tier(LargeThumbDir, LargeThumbSize)
	if err != nil {
		t.Fatal(err)
	}
	idx := loadIndex(t)
	lib := t.TempDir()
	oldPath := filepath.Join(lib, "2024", "a.jpg")
	os.MkdirAll(filepath.Dir(oldPath), 0o755)
	writeTestJPEG(t, oldPath, color.RGBA{6, 6, 6, 255})
	setMtime(t, oldPath, time.Now().Add(-time.Hour).Truncate(time.Second))
	oldE := indexFile(t, idx, oldPath, scan.TypePhoto)
	p256, err := store.Path(oldE)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := large.Path(oldE); err != nil {
		t.Fatal(err)
	}
	before, _ := os.Stat(p256)

	newPath := filepath.Join(lib, "2025", "a.jpg")
	os.MkdirAll(filepath.Dir(newPath), 0o755)
	if err := os.Rename(oldPath, newPath); err != nil {
		t.Fatal(err)
	}
	newE := indexFile(t, idx, newPath, scan.TypePhoto)
	if store.Has(newE) {
		t.Fatal("negative control: the moved file already has a thumbnail before the relink")
	}

	n, err := RelinkMovedThumbs(idx, store, fileExists)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("relinked %d, want 1", n)
	}
	after, err := os.Stat(store.thumbPath(newE.ThumbID))
	if err != nil || !os.SameFile(before, after) {
		t.Fatalf("256 thumbnail not moved to the new id (err %v)", err)
	}
	if !store.Has(newE) || !large.Has(newE) {
		t.Fatal("relinked renditions are not fresh in every tier")
	}
}

// TestPrioSemServesInteractiveFirst covers TC-08: with every slot held, a
// released slot goes to a waiting interactive request ahead of background
// requests that queued before it.
func TestPrioSemServesInteractiveFirst(t *testing.T) {
	s := newPrioSem(1)
	s.acquire(PrioBackground) // the one slot, held
	var order []string
	var mu sync.Mutex
	var wg sync.WaitGroup
	start := func(name string, p Prio) {
		wg.Go(func() {
			s.acquire(p)
			mu.Lock()
			order = append(order, name)
			mu.Unlock()
			s.release()
		})
	}
	waitQueued := func(p Prio, n int) {
		for {
			s.mu.Lock()
			q := len(s.waiters[p])
			s.mu.Unlock()
			if q >= n {
				return
			}
			time.Sleep(time.Millisecond)
		}
	}
	start("bg1", PrioBackground)
	waitQueued(PrioBackground, 1)
	start("bg2", PrioBackground)
	waitQueued(PrioBackground, 2)
	start("ui", PrioInteractive)
	waitQueued(PrioInteractive, 1)
	s.release()
	wg.Wait()
	if len(order) != 3 || order[0] != "ui" || order[1] != "bg1" || order[2] != "bg2" {
		t.Fatalf("service order %v, want [ui bg1 bg2]", order)
	}
}

// writeTestVideo makes a 2 s clip with ffmpeg, skipping without it.
func writeTestVideo(t *testing.T, path string) {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	// -g 12: a keyframe every half second, so Video's 1 s keyframe seek
	// succeeds on its first fork.
	out, err := exec.Command("ffmpeg", "-loglevel", "error", "-y", "-f", "lavfi", "-i", "testsrc2=size=1280x720:duration=2",
		"-pix_fmt", "yuv420p", "-g", "12", path).CombinedOutput()
	if err != nil {
		t.Fatalf("ffmpeg fixture: %v\n%s", err, out)
	}
}

// TestDeriveFromLargerTier covers TC-04: once the 512 tier of a video exists,
// its 256 thumbnail is derived from that file instead of forking ffmpeg
// again. Negative control: with the 512 rendition removed, the 256 request
// forks ffmpeg itself.
func TestDeriveFromLargerTier(t *testing.T) {
	src := filepath.Join(t.TempDir(), "clip.mp4")
	writeTestVideo(t, src)
	info, _ := os.Stat(src)

	var forks atomic.Int32
	t.Cleanup(tools.SetRunHook(func(name string, _ []string) {
		if name == "ffmpeg" {
			forks.Add(1)
		}
	}))

	for _, control := range []bool{false, true} {
		store, err := NewThumbStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		large, err := store.Tier(LargeThumbDir, LargeThumbSize)
		if err != nil {
			t.Fatal(err)
		}
		e := Entry{Path: src, Type: scan.TypeVideo, ThumbID: ThumbIDFor(src), ModTime: info.ModTime()}
		forks.Store(0)
		p512, err := large.Path(e)
		if err != nil {
			t.Fatal(err)
		}
		if control {
			// Undo the fan-out too, so the 256 request finds nothing to use.
			os.Remove(p512)
			store.Discard(e.ThumbID)
		}
		p256, err := store.Path(e)
		if err != nil {
			t.Fatal(err)
		}
		want := int32(1)
		if control {
			want = 2
		}
		if got := forks.Load(); got != want {
			t.Fatalf("control=%v: %d ffmpeg forks for 512 then 256, want %d", control, got, want)
		}
		cfg := jpegConfig(t, p256)
		if max(cfg.Width, cfg.Height) != ThumbSize {
			t.Fatalf("derived thumbnail is %dx%d, want a %d px long edge", cfg.Width, cfg.Height, ThumbSize)
		}
	}
}

func jpegConfig(t *testing.T, path string) image.Config {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	cfg, err := jpeg.DecodeConfig(f)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// TestDerivedThumbQuality checks TC-04's risk: a 256 thumbnail derived from
// the 512 rendition (one more resample, one more JPEG generation) is about as
// faithful as one generated from the source. Both are scored against an
// unencoded CatmullRom reference; the derived one may lose at most 1.5 dB.
// (Derived-vs-direct PSNR is the wrong measure: it compares two
// approximations, and on high-frequency synthetic sources it reads 34-38 dB
// even when both are equally close to the truth.)
func TestDerivedThumbQuality(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "photo.jpg")
	if out, err := exec.Command("ffmpeg", "-loglevel", "error", "-y", "-f", "lavfi", "-i", "testsrc2=size=2016x1512",
		"-frames:v", "1", "-q:v", "2", src).CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v\n%s", err, out)
	}
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	full, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	ref := image.NewRGBA(image.Rect(0, 0, 256, 192))
	draw.CatmullRom.Scale(ref, ref.Rect, full, full.Bounds(), draw.Src, nil)
	refPath := filepath.Join(dir, "ref.jpg")
	f, err := os.Create(refPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := jpeg.Encode(f, ref, &jpeg.Options{Quality: 100}); err != nil {
		t.Fatal(err)
	}
	f.Close()

	info, _ := os.Stat(src)
	e := Entry{Path: src, Type: scan.TypePhoto, ThumbID: ThumbIDFor(src), ModTime: info.ModTime()}
	direct, err := NewThumbStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	pDirect, err := direct.Path(e)
	if err != nil {
		t.Fatal(err)
	}
	derived, err := NewThumbStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	large, _ := derived.Tier(LargeThumbDir, LargeThumbSize)
	if _, err := large.Path(e); err != nil { // fans out the 256 from the 512
		t.Fatal(err)
	}
	dRef := jpegPSNR(t, pDirect, refPath)
	vRef := jpegPSNR(t, derived.thumbPath(e.ThumbID), refPath)
	if vRef < dRef-1.5 {
		t.Fatalf("derived thumbnail %.1f dB from the reference, direct %.1f dB: derivation loses more than 1.5 dB", vRef, dRef)
	}
}

func jpegPSNR(t *testing.T, a, b string) float64 {
	t.Helper()
	dec := func(p string) image.Image {
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		img, err := jpeg.Decode(bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		return img
	}
	ia, ib := dec(a), dec(b)
	if ia.Bounds() != ib.Bounds() {
		t.Fatalf("sizes differ: %v vs %v", ia.Bounds(), ib.Bounds())
	}
	var se float64
	var n int
	r := ia.Bounds()
	for y := r.Min.Y; y < r.Max.Y; y++ {
		for x := r.Min.X; x < r.Max.X; x++ {
			r1, g1, b1, _ := ia.At(x, y).RGBA()
			r2, g2, b2, _ := ib.At(x, y).RGBA()
			for _, d := range []float64{float64(r1>>8) - float64(r2>>8), float64(g1>>8) - float64(g2>>8), float64(b1>>8) - float64(b2>>8)} {
				se += d * d
				n++
			}
		}
	}
	if se == 0 {
		return math.Inf(1)
	}
	return 10 * math.Log10(255*255/(se/float64(n)))
}

// TestCorruptLargerTierFallsBackToSource: a larger rendition that is fresh by
// its stamp but does not decode (a crash truncated it) must not fail, or
// memoize a failure for, the smaller tier: it is generated from the source.
// Negative control: the same request with the source gone fails, which shows
// the success came from the source and not from the corrupt file.
func TestCorruptLargerTierFallsBackToSource(t *testing.T) {
	store, err := NewThumbStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	large, err := store.Tier(LargeThumbDir, LargeThumbSize)
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(t.TempDir(), "photo.jpg")
	writeTestJPEG(t, src, color.RGBA{30, 200, 30, 255})
	mod := time.Now().Add(-time.Hour).Truncate(time.Second)
	setMtime(t, src, mod)
	e := Entry{Path: src, Type: scan.TypePhoto, ThumbID: ThumbIDFor(src), ModTime: mod}

	bad := large.thumbPath(e.ThumbID)
	if err := os.MkdirAll(filepath.Dir(bad), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bad, []byte("\xff\xd8 truncated"), 0o644); err != nil {
		t.Fatal(err)
	}
	setMtime(t, bad, mod) // stamped: fresh as far as the store can tell

	p, err := store.Path(e)
	if err != nil {
		t.Fatalf("Path with a corrupt larger tier: %v", err)
	}
	if c := centerColor(t, p); c.G < 150 {
		t.Fatalf("thumbnail centre %v, want the green source", c)
	}

	store.Discard(e.ThumbID)
	os.Remove(src)
	if _, err := store.Path(e); err == nil {
		t.Fatal("negative control: Path succeeded with neither a source nor a decodable larger tier")
	}
}

// TestFreshToleranceOnlyOnCoarseMtimes pins TH-6: a rendition stamped one
// second off its source is fresh only on a filesystem that cannot store odd
// seconds (FAT). Elsewhere a source rewritten a second after its rendition was
// stamped (a sync tool writing twice) must be regenerated.
func TestFreshToleranceOnlyOnCoarseMtimes(t *testing.T) {
	store, err := NewThumbStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if store.coarseMtime {
		t.Skip("test temp dir is on a coarse-mtime filesystem")
	}
	rend := filepath.Join(t.TempDir(), "r.jpg")
	if err := os.WriteFile(rend, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	src := time.Unix(1_700_000_000, 0)
	setMtime(t, rend, src)
	info, _ := os.Stat(rend)
	if !store.freshInfo(info, src) {
		t.Fatal("exact stamp not fresh")
	}
	if store.freshInfo(info, src.Add(time.Second)) {
		t.Error("stamp 1 s older than the source counted as fresh on a fine-grained filesystem")
	}
	if store.freshInfo(info, src.Add(-time.Second)) {
		t.Error("stamp 1 s newer than the source counted as fresh on a fine-grained filesystem")
	}
	store.coarseMtime = true
	if !store.freshInfo(info, src.Add(time.Second)) || !store.freshInfo(info, src.Add(-time.Second)) {
		t.Error("±1 s stamp not fresh on a coarse-mtime filesystem")
	}
	if left, _ := filepath.Glob(filepath.Join(store.dir, ".mtime-probe-*")); len(left) != 0 {
		t.Errorf("mtime probe left behind: %v", left)
	}
}

// sweepAfterFixtures moves SweepOrphans' clock forward for the rest of the
// test, so the fixture files it just created count as older than the sweep
// (TH-3 leaves files changed after the sweep started alone).
func sweepAfterFixtures(t *testing.T) {
	t.Helper()
	old := sweepStart
	sweepStart = func() time.Time { return time.Now().Add(time.Minute) }
	t.Cleanup(func() { sweepStart = old })
}

// TestSweepKeepsRenditionsChangedDuringSweep pins TH-3: a rendition renamed
// (the delete flow moving a file's thumbnails to its trash id) or created
// after the sweep took its live snapshot is not in that snapshot, but must
// not be deleted; an orphan that predates the sweep still is.
func TestSweepKeepsRenditionsChangedDuringSweep(t *testing.T) {
	cacheDir := t.TempDir()
	store, err := NewThumbStore(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	idx := loadIndex(t)
	src := filepath.Join(t.TempDir(), "a.jpg")
	writeTestJPEG(t, src, color.RGBA{5, 5, 5, 255})
	indexFile(t, idx, src, scan.TypePhoto)

	put := func(id string) string {
		p := filepath.Join(cacheDir, ThumbDir, id[:2], id+".jpg")
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte("jpg"), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	oldOrphan := put(ThumbIDFor("/gone/old.jpg"))
	toRename := put(ThumbIDFor("/lib/b.jpg"))

	time.Sleep(50 * time.Millisecond)
	start := time.Now()
	old := sweepStart
	sweepStart = func() time.Time { return start.Add(sweepCtimeGrace) }
	t.Cleanup(func() { sweepStart = old })
	time.Sleep(50 * time.Millisecond)

	// After the sweep started: b.jpg is trashed, its rendition renamed to the
	// trash path's id (no trash dir is passed, so that id is not live).
	renamed := filepath.Join(cacheDir, ThumbDir, ThumbIDFor("/trash/b.jpg")[:2], ThumbIDFor("/trash/b.jpg")+".jpg")
	os.MkdirAll(filepath.Dir(renamed), 0o755)
	if err := os.Rename(toRename, renamed); err != nil {
		t.Fatal(err)
	}
	created := put(ThumbIDFor("/lib/new-import.jpg"))

	if _, err := SweepOrphans(context.Background(), idx, store, ""); err != nil {
		t.Fatal(err)
	}
	if fileExists(oldOrphan) {
		t.Error("orphan older than the sweep was kept")
	}
	if !fileExists(renamed) {
		t.Error("rendition renamed after the sweep started was deleted")
	}
	if !fileExists(created) {
		t.Error("rendition created after the sweep started was deleted")
	}
}
