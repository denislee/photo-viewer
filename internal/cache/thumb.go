package cache

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dns/photo-viewer/internal/scan"
	"github.com/dns/photo-viewer/internal/thumb"
)

// ThumbSize is the target longest-edge of cached thumbnails.
const ThumbSize = 256

// LargeThumbSize is the longest edge of the larger thumbnail tier the grid
// uses for big cells (G5). It is generated on demand, only for thumbnails
// actually viewed large, under LargeThumbDir.
const LargeThumbSize = 512

// LargeThumbDir is the cache subdirectory of the LargeThumbSize tier.
const LargeThumbDir = "thumbs-512"

// ThumbDir is the cache subdirectory of the default ThumbSize tier.
const ThumbDir = "thumbs"

// HLSDir is the cache subdirectory of the HLS transcode cache.
const HLSDir = "hls"

// DisplaySize is the target longest-edge of the larger "display" renditions
// the webserver serves to the browser viewer (W-03). A file a browser can't
// render (RAW/HEIC/TIFF) or a needlessly-large JPEG is downscaled to this size
// instead of shipping the full-resolution original: ~2048 px is visually
// indistinguishable on a phone/tablet screen while being an order of magnitude
// smaller over the wire.
const DisplaySize = 2048

// DisplayDir is the cache subdirectory of the DisplaySize tier.
const DisplayDir = "display"

// FacesDir is the cache subdirectory of the face-crop avatars (face.ThumbPath).
const FacesDir = "faces"

// thumbGenTimeout bounds a single thumbnail generation. Each of the four
// thumbnailers shells out under exec.CommandContext, but nothing ever fed
// them a deadline — so a hung ffmpeg/exiftool/heif-convert would block its
// goroutine forever, permanently burn its cpuSem/extSem slot and (via the
// singleflight below) wedge every future Path() for that thumb id on a
// channel that never closes. That is the "viewer gradually stops producing
// thumbnails until restart" failure mode. Arming the ctx here is what
// actually fires the thumbnailers' kill paths; a timeout then unwinds
// exactly like any other generation failure.
//
// The deadline is armed only once the work holds its semaphore slot (genCtx):
// started before the prioSem wait, a generation queued behind a busy pool
// began with an expired context, failed, and was memoized as failed for
// failMemoTTL (U-1). A var so tests can shorten it.
var thumbGenTimeout = 30 * time.Second

// genCtx returns a context bounded by thumbGenTimeout. Call it after acquiring
// the semaphore slot the work runs under, never before.
func genCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), thumbGenTimeout)
}

// staleTmpMaxAge bounds how long a half-written "*.tmp" rendition may linger in
// a shard directory before a startup sweep reclaims it. Path() writes each
// thumbnail to an os.CreateTemp file and atomically renames it into place; a
// crash or SIGKILL in that window strands the temp, and without a sweep they
// accumulate across runs forever (C-07). One hour is comfortably beyond
// thumbGenTimeout (30 s), so an in-flight generation is never mistaken for an
// orphan. Mirrors the webserver's hlsTmpMaxAge .tmp reaper.
const staleTmpMaxAge = time.Hour

// failMemo records one thumbnail-generation failure, keyed in ThumbStore.failed
// by thumb id. It is only valid while the source still has srcMod: a newer
// source mtime naturally bypasses it. until bounds how long the failure is
// remembered.
type failMemo struct {
	srcMod time.Time
	until  time.Time
	err    error
}

// failMemoTTL is how long a generation failure is remembered before Path tries
// again. Without it, /thumb and /display would re-fork ffmpeg (or re-run a
// wedged decoder to its timeout) on every request for a broken rendition.
const failMemoTTL = 5 * time.Minute

// failMemoCap bounds the failure memo map. Expired entries are dropped on
// every insert, and the map is reset wholesale if it still reaches this size,
// so a scan over a large library of corrupt files can't grow it without limit.
const failMemoCap = 4096

// failMemoErrMax bounds the error text a failure memo keeps (ML-52). A
// generation error is often a *tools.Error carrying up to 64 KB of the tool's
// stderr; the memo keeps only its first line, so 4096 entries cost about 1 MB
// per store at most rather than 256 MB.
const failMemoErrMax = 256

// memoErr is err reduced to what a failure memo keeps: its first line, at
// most failMemoErrMax bytes, as a plain error that retains nothing else.
func memoErr(err error) error {
	msg, _, _ := strings.Cut(err.Error(), "\n")
	if len(msg) > failMemoErrMax {
		msg = strings.ToValidUTF8(msg[:failMemoErrMax], "")
	}
	return errors.New(msg)
}

// errAbandoned marks a generation its caller gave up on (its ctx ended)
// before the work held a slot (B-14). It is never memoized, and followers of
// the flight retry instead of reporting a failure.
var errAbandoned = errors.New("cache: rendition request abandoned")

// flight is one in-progress generation of a thumb id, shared by every
// concurrent caller for it (singleflight).
type flight struct {
	done chan struct{}
	// abandoned is set before done closes when the leader gave up because its
	// own caller left (errAbandoned): a follower then retries rather than fail.
	abandoned bool
	// promoted closes once an interactive caller waits on this flight (B-11):
	// the leader's queued slot wait then moves to the interactive queue, so a
	// background leader no longer holds an on-screen cell behind every other
	// background request.
	promoted    chan struct{}
	promoteOnce sync.Once
}

func newFlight() *flight {
	return &flight{done: make(chan struct{}), promoted: make(chan struct{})}
}

func (f *flight) promote() { f.promoteOnce.Do(func() { close(f.promoted) }) }

// stampMarker is the file a store directory carries once every rendition in it
// is stamped with its source's mtime (TC-02). A directory without it predates
// stamping: its renditions carry their generation time instead, so the store
// runs in legacy mode until MigrateThumbStamps restamps them.
const stampMarker = ".stamped-v1"

// ThumbStore turns Entry → on-disk thumbnail JPEG path. It generates the
// thumbnail on demand if the file does not yet exist.
//
// Two semaphores split CPU-bound decoders (native Go image package) from
// external-tool decoders (heif-convert, exiftool, ffmpeg). The external
// decoders spend most of their time waiting on a child process, so capping
// them at NumCPU under-utilises hardware; CPU-bound decoders, on the other
// hand, must stay capped or the system bogs down under rapid scrolling. Both
// serve interactive requests ahead of background ones (TC-08).
//
// Every rendition is stamped with its source's mtime (whole seconds), and it
// is fresh only while the two still match (TC-02). Generation time would miss
// a source replaced by an older-mtime copy (a backup restore, cp -p), which
// is what used to force Rebuild to wipe the cache.
type ThumbStore struct {
	dir    string // <cache>/thumbs (or <cache>/display for a display store)
	size   int    // target longest-edge for generated renditions
	cpuSem *prioSem
	extSem *prioSem

	// legacy is set while the directory holds renditions stamped with their
	// generation time rather than their source's mtime (no stampMarker).
	// fresh then also accepts a rendition newer than its source, the old
	// rule, until MigrateThumbStamps converts the directory.
	legacy atomic.Bool

	// coarseMtime is set when the store's filesystem cannot hold an odd-second
	// mtime (FAT's 2 s granularity), probed once at construction. Only then
	// does freshInfo allow a stamp one second off its source (TH-6).
	coarseMtime bool

	// Singleflight: concurrent Path() calls for the same thumb id share one
	// generation. The first caller stores a channel here; followers wait on
	// it and re-stat the result. Keyed by thumb id.
	flightMu sync.Mutex
	inflight map[string]*flight

	// failed memoizes recent generation failures by thumb id (C5-06), guarded
	// by flightMu. A request for a rendition that just failed returns the same
	// error immediately instead of regenerating it, until failMemoTTL expires
	// or the source's mtime changes.
	failed map[string]failMemo

	// fam is every size of this cache created through Tier, this store
	// included. Forget and Rename apply to all of them, so trashing or
	// deleting a file doesn't orphan its other renditions, and a missing
	// rendition is derived from a larger sibling's file when one is fresh
	// (TC-04).
	fam *family
}

// family is the set of stores of one cache directory, keyed by subdir.
type family struct {
	mu     sync.Mutex
	stores map[string]*ThumbStore
}

func (f *family) list() []*ThumbStore {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Collect(maps.Values(f.stores))
}

func NewThumbStore(cacheDir string) (*ThumbStore, error) {
	return newStore(cacheDir, ThumbDir, ThumbSize, nil, nil, nil)
}

// NewDisplayStore constructs a second store rooted at <cacheDir>/display that
// generates larger (DisplaySize) JPEG renditions. It shares every bit of
// ThumbStore's machinery — sharding, singleflight, mtime stamping, atomic
// rename — differing only in the on-disk subdirectory and the target size, so
// the webserver gets browser-renderable images for RAW/HEIC/TIFF and oversized
// originals for free (W-03). The GUI reaches the same directory through
// Tier(DisplayDir, DisplaySize) instead, so it joins the thumbnail family.
func NewDisplayStore(cacheDir string) (*ThumbStore, error) {
	return newStore(cacheDir, DisplayDir, DisplaySize, nil, nil, nil)
}

// newStore builds a store rooted at <cacheDir>/<subdir> whose generated
// renditions fit within size×size. NewThumbStore and NewDisplayStore pass nil
// semaphores and family, so each independent store root owns its own
// generation pools; Tier passes the parent store's, so all its sizes together
// stay within one CPU / external-tool bound. A nil cpuSem is allocated at
// max(runtime.NumCPU(), 2) and a nil extSem at that plus two: every external
// child runs -threads 1 (C-06), so a wider pool only oversubscribes the CPUs
// and stretches each generation, including the ones on screen (TC-08).
func newStore(cacheDir, subdir string, size int, cpuSem, extSem *prioSem, fam *family) (*ThumbStore, error) {
	d := filepath.Join(cacheDir, subdir)
	if err := os.MkdirAll(d, 0o755); err != nil {
		return nil, err
	}
	if cpuSem == nil {
		cpuSem = newPrioSem(max(runtime.NumCPU(), 2))
	}
	if extSem == nil {
		extSem = newPrioSem(cpuSem.Cap() + 2)
	}
	// Reclaim any "*.tmp" renditions a previous run's crash stranded between
	// os.CreateTemp and rename. Run in the background so the walk never blocks
	// store construction (mirrors the webserver kicking its HLS sweep off a
	// goroutine at init). Targets this store's own root, so a display store
	// gets swept alongside the thumb store (W-03) for free.
	go sweepStaleTmp(d, staleTmpMaxAge, time.Now())
	if fam == nil {
		// A root store also sweeps the face-crop cache next to it, which has
		// no store of its own but writes its crops the same temp-and-rename
		// way (ML-31).
		go sweepStaleTmp(filepath.Join(cacheDir, FacesDir), staleTmpMaxAge, time.Now())
	}
	s := &ThumbStore{
		dir:      d,
		size:     size,
		cpuSem:   cpuSem,
		extSem:   extSem,
		inflight: make(map[string]*flight),
		failed:   make(map[string]failMemo),
	}
	s.legacy.Store(!initStampMarker(d))
	s.coarseMtime = coarseMtimes(d)
	if fam == nil {
		fam = &family{stores: map[string]*ThumbStore{}}
	}
	fam.mu.Lock()
	fam.stores[subdir] = s
	fam.mu.Unlock()
	s.fam = fam
	return s, nil
}

// initStampMarker reports whether dir's renditions are mtime-stamped: it has
// the marker, or it holds no renditions yet, in which case the marker is
// written now so every file it will ever hold is stamped.
func initStampMarker(dir string) bool {
	marker := filepath.Join(dir, stampMarker)
	if fileExists(marker) {
		return true
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, de := range ents {
		if de.IsDir() || strings.HasSuffix(de.Name(), ".jpg") {
			return false
		}
	}
	return os.WriteFile(marker, nil, 0o644) == nil
}

// coarseMtimeProbe is the odd-second mtime coarseMtimes stamps on its probe
// file; a filesystem that stores mtimes at 2 s granularity cannot keep it.
var coarseMtimeProbe = time.Unix(1_700_000_001, 0)

// coarseMtimes reports whether dir's filesystem rounds mtimes to more than a
// second: it stamps a probe file with an odd-second mtime and reads it back.
// A probe that cannot be written or read is treated as coarse, the lenient
// (pre-TH-6) rule, so an odd filesystem never makes every rendition stale.
func coarseMtimes(dir string) bool {
	f, err := os.CreateTemp(dir, ".mtime-probe-*")
	if err != nil {
		return true
	}
	name := f.Name()
	f.Close()
	defer os.Remove(name)
	if err := os.Chtimes(name, coarseMtimeProbe, coarseMtimeProbe); err != nil {
		return true
	}
	info, err := os.Stat(name)
	if err != nil {
		return true
	}
	return info.ModTime().Unix() != coarseMtimeProbe.Unix()
}

// Tier returns the sibling store at <cacheDir>/<subdir> generating size px
// renditions, creating it on first use. Asking for an existing subdir with a
// different size is an error, since that subdir's renditions are already
// generated at the size it was created with. A tier shares this store's
// generation semaphores, so all sizes together stay within one CPU /
// external-tool bound, and joins this store's family (Forget, Rename,
// derivation).
func (s *ThumbStore) Tier(subdir string, size int) (*ThumbStore, error) {
	s.fam.mu.Lock()
	t, ok := s.fam.stores[subdir]
	s.fam.mu.Unlock()
	if ok {
		if t.size != size {
			return nil, fmt.Errorf("cache: tier %q already exists with size %d, not %d", subdir, t.size, size)
		}
		return t, nil
	}
	// newStore registers the tier itself. Two racing first calls would both
	// build one; the second registration wins and both are equivalent views
	// of the same directory, so that is harmless.
	return newStore(s.CacheDir(), subdir, size, s.cpuSem, s.extSem, s.fam)
}

// sweepStaleTmp walks root once, removing crash-orphaned "*.tmp" files older
// than tmpMaxAge. Only files matching the ".tmp" suffix are ever removed — the
// final ".jpg" renditions are never touched — and only when their mtime is
// beyond the threshold, so an in-flight generation's fresh temp survives.
// Best-effort throughout: an unreadable or vanished entry (including a missing
// root) is skipped rather than aborting the walk. Split from newStore with
// explicit age/now parameters so it's testable without racing wall-clock time.
// Mirrors the webserver's sweepHLSDir .tmp reaper.
func sweepStaleTmp(root string, tmpMaxAge time.Duration, now time.Time) {
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil // unreadable / vanished dir (or missing root): skip
		}
		if d.IsDir() || !strings.HasSuffix(path, ".tmp") {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil {
			return nil
		}
		if now.Sub(info.ModTime()) > tmpMaxAge {
			os.Remove(path)
		}
		return nil
	})
}

// CacheDir returns the base cache directory the store lives under (the
// parent of <cache>/thumbs). Other on-disk caches that want to sit
// alongside the thumbnails — e.g. the HLS segment cache — derive their
// location from here so they share the same writable root the store
// already resolved.
func (s *ThumbStore) CacheDir() string {
	return filepath.Dir(s.dir)
}

// Has reports whether a fresh thumbnail for e already exists on disk — i.e.
// one stamped with the source's current mtime. It is a single stat with no
// generation, singleflight, or directory creation, so a bulk warm-up can use
// it to cheaply skip the (usually large) set of already-cached thumbnails
// before paying the cost of entering Path's generation machinery.
func (s *ThumbStore) Has(e Entry) bool {
	_, ok := s.fresh(s.thumbPath(e.ThumbID), e.ModTime)
	return ok
}

// ErrNotFresh is returned by OpenFresh when the rendition is missing, empty or
// stamped for another version of the source.
var ErrNotFresh = errors.New("cache: rendition missing or stale")

// OpenFresh opens e's rendition when it is fresh, returning the open file and
// its fstat (TC-12): one open plus one fstat replaces the Has stat, the Path
// stat and ReadFile's open+fstat of the cached-decode path. A rendition that
// is missing or stale returns ErrNotFresh and no file; the caller then goes
// through Path to generate it.
func (s *ThumbStore) OpenFresh(e Entry) (*os.File, os.FileInfo, error) {
	f, err := os.Open(s.thumbPath(e.ThumbID))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, ErrNotFresh
		}
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	if !s.freshInfo(info, e.ModTime) {
		f.Close()
		return nil, nil, ErrNotFresh
	}
	return f, info, nil
}

// WarmUpConcurrency is the number of worker goroutines a bulk warm-up should
// run so both decode semaphores stay saturated. Path() is internally bounded
// by cpuSem/extSem, but a single caller only ever keeps one decode in flight;
// fanning out to this many callers lets the CPU-bound and external-tool pools
// run at full width at once.
func (s *ThumbStore) WarmUpConcurrency() int {
	return s.cpuSem.Cap() + s.extSem.Cap()
}

func (s *ThumbStore) thumbPath(id string) string {
	if len(id) < 2 {
		return filepath.Join(s.dir, id+".jpg")
	}
	return filepath.Join(s.dir, id[:2], id+".jpg")
}

// Path returns the on-disk thumbnail path for e, generating it if missing
// or stale (stamped for another source mtime). Returns ("", err) if
// generation failed (e.g. tool not installed). It runs at PrioInteractive.
func (s *ThumbStore) Path(e Entry) (string, error) {
	p, _, err := s.PathInfo(e, PrioInteractive)
	return p, err
}

// PathBackground is Path for bulk work (warm-up, face pass, pv-scan): its
// generation yields the store's slots to any interactive request (TC-08).
func (s *ThumbStore) PathBackground(e Entry) (string, error) {
	p, _, err := s.PathInfo(e, PrioBackground)
	return p, err
}

// PathInfo is Path at priority prio that also returns the rendition's
// FileInfo, so a caller that needs its mtime (the face pass) doesn't stat it
// again (TC-12).
func (s *ThumbStore) PathInfo(e Entry, prio Prio) (string, os.FileInfo, error) {
	return s.PathInfoCtx(context.Background(), e, prio)
}

// PathCtx is Path at priority prio for a caller that may go away, such as a
// web request (B-14): when ctx ends while the request is still waiting (on
// another caller's generation of the same rendition, or for a generation
// slot) it returns ctx's error at once. A generation that already holds its
// slot runs on to completion under its own timeout, so its result is cached
// for the next request. A request given up this way is not memoized as a
// failure.
func (s *ThumbStore) PathCtx(ctx context.Context, e Entry, prio Prio) (string, error) {
	p, _, err := s.PathInfoCtx(ctx, e, prio)
	return p, err
}

// PathInfoCtx is PathInfo with PathCtx's ctx.
func (s *ThumbStore) PathInfoCtx(ctx context.Context, e Entry, prio Prio) (string, os.FileInfo, error) {
	dst := s.thumbPath(e.ThumbID)
	if info, ok := s.fresh(dst, e.ModTime); ok {
		return dst, info, nil
	}

	// Singleflight: dedupe concurrent calls for the same thumb id. The failure
	// memo is checked under the same lock, before joining or starting a flight:
	// a generation that failed recently for this exact source mtime is not
	// retried until it expires (C5-06). An interactive follower promotes the
	// flight (B-11). A follower whose leader was abandoned by its own caller
	// loops and takes the lead itself (B-14).
	var f *flight
	for {
		s.flightMu.Lock()
		if m, ok := s.failed[e.ThumbID]; ok && m.srcMod.Equal(e.ModTime) && time.Now().Before(m.until) {
			s.flightMu.Unlock()
			return "", nil, fmt.Errorf("thumb generation failed recently for %s: %w", e.Path, m.err)
		}
		leader, ok := s.inflight[e.ThumbID]
		if !ok {
			f = newFlight()
			s.inflight[e.ThumbID] = f
			s.flightMu.Unlock()
			break
		}
		s.flightMu.Unlock()
		if prio == PrioInteractive {
			leader.promote()
		}
		select {
		case <-leader.done:
		case <-ctx.Done():
			return "", nil, fmt.Errorf("%w: %w", errAbandoned, ctx.Err())
		}
		if info, ok := s.fresh(dst, e.ModTime); ok {
			return dst, info, nil
		}
		if !leader.abandoned {
			return "", nil, fmt.Errorf("thumb generation failed for %s", e.Path)
		}
	}
	if prio == PrioInteractive {
		f.promote()
	}
	var err error
	defer func() {
		f.abandoned = errors.Is(err, errAbandoned)
		s.endFlight(e.ThumbID, f)
	}()

	// Re-check under the flight: a prior leader may have generated the thumb and
	// closed its channel in the window between our fast-path stat above and our
	// acquiring the flight.
	if info, ok := s.fresh(dst, e.ModTime); ok {
		return dst, info, nil
	}

	// A larger sibling being generated for the same file right now (a big grid
	// cell asks for 512 and 256 together) is about to give us a file to derive
	// from in ~1 ms; wait for it rather than decode the source a second time.
	s.waitLargerInflight(ctx, e.ThumbID, f)

	fromSource := false
	err = s.writeRendition(e, dst, true, func(tmp string) error {
		// A larger rendition that fails to decode (truncated by a crash) is
		// no reason to fail: go back to the source.
		if src := s.largerFresh(e); src != "" && s.derive(ctx, src, tmp, prio, f.promoted) == nil {
			return nil
		}
		fromSource = true
		sem := s.semFor(e.Type)
		if err := sem.acquireCtx(ctx, prio, f.promoted); err != nil {
			return fmt.Errorf("%w: %w", errAbandoned, err)
		}
		defer sem.release()
		ctx, cancel := genCtx()
		defer cancel()
		return s.generate(ctx, e, tmp)
	})
	if err != nil {
		return "", nil, err
	}
	// Fan out: having just paid for a source decode at this size, give the
	// family's base tier its rendition too, from our file (TC-04). It runs at
	// the caller's priority, since the caller is still waiting on it.
	if fromSource {
		s.fanOut(e, dst, prio, f.promoted)
	}
	info, ok := s.fresh(dst, e.ModTime)
	if !ok {
		err = fmt.Errorf("thumb for %s vanished after generation", e.Path)
		return "", nil, err
	}
	return dst, info, nil
}

func (s *ThumbStore) endFlight(id string, f *flight) {
	s.flightMu.Lock()
	delete(s.inflight, id)
	s.flightMu.Unlock()
	close(f.done)
}

// writeRendition runs gen into a unique temp file next to dst, stamps it with
// e's mtime and renames it into place. With memo, a gen failure is memoized
// (memoFail). The caller holds dst's singleflight. gen bounds its own work
// with genCtx once it holds its semaphore slot (U-1).
func (s *ThumbStore) writeRendition(e Entry, dst string, memo bool, gen func(tmp string) error) error {
	// Unique temp name. The GUI and pv-scan share this cache directory, so a
	// fixed "<id>.jpg.tmp" would collide across processes and let one truncate
	// the other's half-written thumb; os.CreateTemp gives each writer its own.
	// We only need the name — the thumbnailers (re)write it via their own fd —
	// so close our handle immediately.
	// The shard dir is only created when CreateTemp reports it missing, so the
	// common case (shard already present) pays no MkdirAll.
	tmpf, err := os.CreateTemp(filepath.Dir(dst), e.ThumbID+"-*.tmp")
	if errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		tmpf, err = os.CreateTemp(filepath.Dir(dst), e.ThumbID+"-*.tmp")
	}
	if err != nil {
		return err
	}
	tmp := tmpf.Name()
	tmpf.Close()

	// gen bounds its work with genCtx so a wedged decoder can't hold the
	// semaphore slot (or the singleflight channel) forever. On timeout gen
	// returns the context error just like any other failure: the caller's
	// deferred endFlight still fires, releasing followers, and the caller
	// falls back to a placeholder — never a hang.
	if err = gen(tmp); err != nil {
		os.Remove(tmp)
		// A request its caller gave up on says nothing about the source.
		if memo && !errors.Is(err, errAbandoned) {
			s.memoFail(e, err)
		}
		return err
	}
	// A generator that reports success but leaves the temp empty (ffmpeg can
	// exit 0 having encoded nothing) produced no rendition: fresh() would
	// reject the renamed file, and every later request would run the
	// generator again. Count it as a generation failure so the memo holds it
	// off (TH-1).
	if info, err := os.Stat(tmp); err == nil && info.Size() == 0 {
		os.Remove(tmp)
		err = fmt.Errorf("thumb for %s: generator wrote an empty file", e.Path)
		if memo {
			s.memoFail(e, err)
		}
		return err
	}
	// Stamp the source's mtime (TC-02). Without it the rendition is never
	// fresh, so a failure is returned rather than renamed into place.
	if err := stamp(tmp, e.ModTime); err != nil {
		os.Remove(tmp)
		return err
	}
	// No fsync before the rename (G4): it cost one disk flush per thumbnail,
	// which dominated first-time generation and pv-scan on HDDs and SD cards.
	// A crash before writeback can still leave a zero-byte or truncated file
	// behind the rename; fresh() rejects zero-byte files, and readers that
	// fail to decode a thumb call Discard and regenerate it (self-healing).
	if err := os.Rename(tmp, dst); err != nil {
		os.Remove(tmp)
		// Deliberately not memoized: this is a filesystem error, not a failing
		// generator, and a successful generation's temp file is thrown away —
		// retrying is cheap (see memoFail).
		return err
	}
	s.flightMu.Lock()
	delete(s.failed, e.ThumbID)
	s.flightMu.Unlock()
	return nil
}

// stamp sets p's mtime to srcMod truncated to whole seconds, the precision the
// index stores. A zero srcMod (no known source time) leaves p alone.
func stamp(p string, srcMod time.Time) error {
	if srcMod.IsZero() {
		return nil
	}
	return os.Chtimes(p, time.Now(), time.Unix(srcMod.Unix(), 0))
}

// waitLargerInflight blocks until no larger sibling is generating id, or ctx
// ends. Once own is promoted (an interactive caller waits on it, B-11) the
// sibling's flight is promoted too, since own is waiting on it.
func (s *ThumbStore) waitLargerInflight(ctx context.Context, id string, own *flight) {
	for _, t := range s.fam.list() {
		if t.size <= s.size {
			continue
		}
		t.flightMu.Lock()
		f := t.inflight[id]
		t.flightMu.Unlock()
		if f == nil {
			continue
		}
		promoted := own.promoted
		for done := false; !done; {
			select {
			case <-f.done:
				done = true
			case <-ctx.Done():
				return
			case <-promoted:
				f.promote()
				promoted = nil
			}
		}
	}
}

// Stamped reports whether the store's renditions carry their source's mtime
// (TC-02), i.e. it is not in legacy mode.
func (s *ThumbStore) Stamped() bool { return !s.legacy.Load() }

// LargerFresh is largerFresh for callers outside the store: a fresh
// rendition of e in a larger tier, or "" — it never generates anything.
// Face crops use it to cut avatars from more pixels when they exist (FR-10).
func (s *ThumbStore) LargerFresh(e Entry) string { return s.largerFresh(e) }

// largerFresh returns the path of the smallest fresh rendition of e in a
// larger sibling tier, or "" when there is none. Derivation is only worth it
// from a strictly larger file: it is already upright and DCT-scales down in
// about a millisecond, where the source may need a fork (TC-04).
func (s *ThumbStore) largerFresh(e Entry) string {
	best, bestSize := "", 0
	for _, t := range s.fam.list() {
		if t.size <= s.size || (bestSize != 0 && t.size >= bestSize) {
			continue
		}
		p := t.thumbPath(e.ThumbID)
		if _, ok := t.fresh(p, e.ModTime); ok {
			best, bestSize = p, t.size
		}
	}
	return best
}

// derive writes this store's rendition into dst from a larger rendition file
// src: a DCT-scaled decode plus FitEncode, under the CPU semaphore. src is
// already upright, so no orientation step. The read and the decode each get
// their own thumbGenTimeout, the decode's armed only once it holds its slot.
// The slot wait gives up when reqCtx ends, and moves to the interactive queue
// once promote closes (see prioSem.acquireCtx).
func (s *ThumbStore) derive(reqCtx context.Context, src, dst string, prio Prio, promote <-chan struct{}) error {
	ctx, cancel := genCtx()
	data, err := thumb.ReadFile(ctx, src)
	cancel()
	if err != nil {
		return err
	}
	if err := s.cpuSem.acquireCtx(reqCtx, prio, promote); err != nil {
		return fmt.Errorf("%w: %w", errAbandoned, err)
	}
	defer s.cpuSem.release()
	ctx, cancel = genCtx()
	defer cancel()
	return thumb.Derive(ctx, data, dst, s.size)
}

// fanOut derives the family's smallest tier for e from the rendition this
// store just generated at dst, when that tier lacks a fresh one. It is the
// tier every grid cell and the face pass need, and deriving it costs about a
// millisecond against a second decode of the source later (a whole ffmpeg
// fork for a video). Larger tiers are never fanned out to: they cost much
// more and only big cells or the viewer want them. Best-effort and
// non-blocking: a sibling already generating e is left to finish on its own.
//
// fanOut runs while the caller still holds its own flight, so an interactive
// caller joining that flight (B-11) is waiting on the fan-out too: leaderPromoted
// (the caller's flight's promoted channel) promotes the base-tier flight, whose
// slot wait then moves to the interactive queue (TH-4).
func (s *ThumbStore) fanOut(e Entry, src string, prio Prio, leaderPromoted <-chan struct{}) {
	var base *ThumbStore
	for _, t := range s.fam.list() {
		if base == nil || t.size < base.size {
			base = t
		}
	}
	if base == nil || base.size >= s.size {
		return
	}
	dst := base.thumbPath(e.ThumbID)
	if _, ok := base.fresh(dst, e.ModTime); ok {
		return
	}
	base.flightMu.Lock()
	if _, busy := base.inflight[e.ThumbID]; busy {
		base.flightMu.Unlock()
		return
	}
	f := newFlight()
	base.inflight[e.ThumbID] = f
	base.flightMu.Unlock()
	defer base.endFlight(e.ThumbID, f)
	if leaderPromoted != nil {
		go func() {
			select {
			case <-leaderPromoted:
				f.promote()
			case <-f.done:
			}
		}()
	}
	if _, ok := base.fresh(dst, e.ModTime); ok {
		return
	}
	// Not memoized: a failed derive says nothing about the source, and the
	// base tier's own Path must still be free to generate from it.
	_ = base.writeRendition(e, dst, false, func(tmp string) error {
		return base.derive(context.Background(), src, tmp, prio, f.promoted)
	})
}

// memoFail records err as the recent failure for e's thumb id, so subsequent
// Path calls return it without regenerating until failMemoTTL expires or the
// source's mtime changes. Context/timeout failures are memoized too — a wedged
// decoder is exactly what this must not retry on every request — but
// filesystem errors (os.CreateTemp / os.MkdirAll before generation, and the
// os.Rename that moves the finished temp into place) are not, since those are
// transient and cheap to retry.
//
// The memo keeps only a short form of err (memoErr, ML-52), and each insert
// first drops the entries that have expired.
func (s *ThumbStore) memoFail(e Entry, err error) {
	short := memoErr(err)
	now := time.Now()
	s.flightMu.Lock()
	defer s.flightMu.Unlock()
	maps.DeleteFunc(s.failed, func(_ string, m failMemo) bool { return !now.Before(m.until) })
	if len(s.failed) >= failMemoCap {
		clear(s.failed)
	}
	s.failed[e.ThumbID] = failMemo{srcMod: e.ModTime, until: now.Add(failMemoTTL), err: short}
}

// fresh stats dst and reports whether it is a usable rendition of a source
// whose mtime is srcMod (see freshInfo), returning the FileInfo when it is.
func (s *ThumbStore) fresh(dst string, srcMod time.Time) (os.FileInfo, bool) {
	info, err := os.Stat(dst)
	if err != nil || !s.freshInfo(info, srcMod) {
		return nil, false
	}
	return info, true
}

// freshInfo reports whether a rendition with this FileInfo belongs to the
// source version with mtime srcMod. It must be non-empty (a crash between
// rename and writeback can leave a zero-byte file) and stamped with srcMod
// (TC-02). On a filesystem with coarse mtimes (coarseMtime) the comparison
// allows one second either way, because FAT stores mtimes at 2 s granularity
// and a cache on an SD card would otherwise never be fresh for odd-second
// sources; everywhere else the stamp must match exactly, so a source rewritten
// a second after its rendition was made is regenerated (TH-6). In legacy mode
// a rendition newer than its
// source (generation time) is also accepted. A zero srcMod (no known source
// time) accepts any non-empty file.
func (s *ThumbStore) freshInfo(info os.FileInfo, srcMod time.Time) bool {
	if info.Size() == 0 {
		return false
	}
	if srcMod.IsZero() {
		return true
	}
	d := info.ModTime().Unix() - srcMod.Unix()
	if d == 0 || (s.coarseMtime && d >= -1 && d <= 1) {
		return true
	}
	return d > 0 && s.legacy.Load()
}

func (s *ThumbStore) semFor(t scan.MediaType) *prioSem {
	switch t {
	case scan.TypeRAW, scan.TypeHEIC, scan.TypeVideo:
		return s.extSem
	default:
		return s.cpuSem
	}
}

func (s *ThumbStore) generate(ctx context.Context, e Entry, dst string) error {
	switch e.Type {
	case scan.TypePhoto:
		return thumb.Image(ctx, e.Path, dst, s.size)
	case scan.TypeRAW:
		return thumb.RAW(ctx, e.Path, dst, s.size)
	case scan.TypeHEIC:
		return thumb.HEIC(ctx, e.Path, dst, s.size)
	case scan.TypeVideo:
		return thumb.Video(ctx, e.Path, dst, s.size)
	}
	return fmt.Errorf("unsupported media type: %s", e.Type)
}

// Forget deletes the rendition for the given thumb id, if any, in every store
// of this family.
func (s *ThumbStore) Forget(id string) {
	for _, t := range s.fam.list() {
		t.Discard(id)
	}
}

// Discard deletes this store's thumbnail for id only, leaving its tiers alone.
// Readers call it on a thumbnail that exists but won't decode, so the next
// Path regenerates it.
func (s *ThumbStore) Discard(id string) {
	s.flightMu.Lock()
	delete(s.failed, id)
	s.flightMu.Unlock()
	os.Remove(s.thumbPath(id))
}

// Rename moves the renditions of oldID to newID in every store of this
// family, creating destination shard directories as needed. Used by the
// soft-delete and move flows, and by RelinkMovedThumbs, so a file that moved
// keeps its renditions without regeneration; a move keeps the source mtime,
// so the stamps stay valid. Missing source files are silently treated as
// success.
func (s *ThumbStore) Rename(oldID, newID string) error {
	if oldID == newID {
		return nil
	}
	var first error
	for _, t := range s.fam.list() {
		if err := t.renameOne(oldID, newID); err != nil && first == nil {
			first = err
		}
	}
	return first
}

func (s *ThumbStore) renameOne(oldID, newID string) error {
	src := s.thumbPath(oldID)
	if _, err := os.Stat(src); os.IsNotExist(err) {
		return nil
	}
	dst := s.thumbPath(newID)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	return os.Rename(src, dst)
}
