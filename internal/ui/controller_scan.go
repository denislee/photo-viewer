package ui

import (
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dns/photo-viewer/internal/cache"
	"github.com/dns/photo-viewer/internal/format"
	"github.com/dns/photo-viewer/internal/scan"
)

// Rebuild empties the index in place and kicks off a full rescan of the
// library root. Generated renditions are kept: each is stamped with its
// source's mtime and regenerated whenever that changes (TC-02), so a rebuilt
// index reuses them instead of regenerating the whole library, and the orphan
// sweep after the rescan reclaims the ones nothing refers to any more (TC-01,
// TC-03). Settings › Storage › Clear thumbnail cache is the explicit "start
// over". The active grid view is preserved — the rescan surfaces only as a
// process-bar entry, and entries are repopulated as scan batches land via the
// usual refresh path.
func (c *Controller) Rebuild() error {
	c.mu.Lock()
	c.cancelScanLocked()
	if c.warmUpCancel != nil {
		c.warmUpCancel()
		c.warmUpCancel = nil
	}
	// A previous Rebuild still running (rescan or face phase) is superseded:
	// cancel it and wait below until it stops writing, so its scan cannot
	// restore or sweep against the index this one is about to wipe (UC-2).
	if c.rebuildCancel != nil {
		c.rebuildCancel()
	}
	prevDone := c.rebuildDone
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	c.rebuildCancel, c.rebuildDone = cancel, done
	idx := c.index
	c.mu.Unlock()
	finish := func() {
		c.mu.Lock()
		if c.rebuildDone == done {
			c.rebuildCancel, c.rebuildDone = nil, nil
		}
		c.mu.Unlock()
		cancel()
		close(done)
	}
	if prevDone != nil {
		<-prevDone
	}
	// A detection pass writing face rows would race the wipe below, and so
	// would a Regroup's ReplaceClusters or an import's index scan: cancel
	// those two and wait for them (B-4).
	c.cancelFacePass()
	c.stopRegroup()
	c.stopImportIndexing()

	// Reset the index in place instead of deleting and reopening the db.
	// Keeping the same *cache.Index handle means the duplicates view, fuzzy
	// search, and webserver — which captured the pointer at startup — keep
	// querying the live database after a rebuild, there is no orphaned WAL to
	// replay into a freshly recreated file, and c.index is never reassigned
	// (so the lock-free readers of it no longer race). cache.IndexPath's
	// read-only-root handling is irrelevant here since we touch no db path.
	if err := idx.Clear(); err != nil {
		finish()
		return err
	}
	// Drop the on-the-fly HLS transcode cache. Unlike the renditions, its
	// segments are still judged fresh by "not older than the source", so a
	// source replaced by an older-mtime copy would keep serving old segments;
	// it is rebuilt on demand, one segment at a time. Best-effort: the
	// per-request check already guards the common case, so log and press on.
	if err := os.RemoveAll(filepath.Join(c.cacheDir, cache.HLSDir)); err != nil {
		log.Printf("rebuild: clear %s cache: %v", cache.HLSDir, err)
	}
	go func() {
		defer finish()
		// scanDirs blocks until the rescan's result channel drains and its final
		// ReconcileBatch has committed, so this returns with the index fully
		// repopulated — or reports that it did not: the process bar's Cancel
		// stops only the scan's own context, so its result, not ctx, is what
		// says whether the rescan finished (UC-1). Only a finished rescan may
		// run the post-scan phase: RestoreFaceScan(true) and SweepOrphanTags
		// judge every row missing from the index as deleted, and on a partial
		// index that would drop the faces and the durable tags of the photos
		// not rescanned yet.
		if !c.scanDirsOpts(ctx, []string{c.libraryRoot}, scanOpts{tidy: true, deferBackfill: true}) {
			c.maybeBackfill()
			return
		}
		// The opportunistic VACUUM (C-05): Clear above moved the old library's
		// pages to the freelist but never handed them back to the filesystem,
		// so the `.photo-viewer.db` next to the media keeps its old high-water
		// mark until something rewrites the file. VACUUM is done here — after a
		// full rebuild, off the UI goroutine, once the scan writes are finished —
		// rather than inside Clear (which would add its cost to rebuild latency)
		// or after an incremental SelectDir scan (nothing was purged there). The
		// backfill waits for it (UC-5): after Clear every row lacks its camera,
		// and its write pages would block on VACUUM's lock past busy_timeout.
		// Best-effort: log on failure, never block or crash the app.
		if err := rebuildVacuum(c); err != nil {
			log.Printf("rebuild: vacuum: %v", err)
		}
		c.maybeBackfill()
		// scanDirs already swept orphans against the rebuilt rows.
		// Faces: re-detect (the durable tags re-attach as rows are written),
		// regroup so names re-link, then sweep tags of vanished files.
		c.afterRebuildFaces(ctx)
	}()
	return nil
}

// rebuildVacuum is the Rebuild's VACUUM; a seam so tests can observe it.
var rebuildVacuum = func(c *Controller) error { return c.index.Vacuum() }

// rebuilding reports whether a Rebuild's rescan or post-scan phase is running.
func (c *Controller) rebuilding() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.rebuildDone != nil
}

// waitRebuild blocks until the running Rebuild, if any, has returned. A test
// seam.
func (c *Controller) waitRebuild() {
	c.mu.Lock()
	done := c.rebuildDone
	c.mu.Unlock()
	if done != nil {
		<-done
	}
}

// ClearThumbnailCache deletes every generated rendition (thumbnails at each
// size, display renditions, face crops, HLS segments) off the UI goroutine,
// then calls done. It is the explicit "start over" Settings › Storage offers
// now that Rebuild keeps the renditions (TC-01); they regenerate on demand.
// The warm-up is cancelled first, since it would be writing into the
// directories being emptied.
func (c *Controller) ClearThumbnailCache(done func(error)) {
	c.mu.Lock()
	if c.warmUpCancel != nil {
		c.warmUpCancel()
		c.warmUpCancel = nil
	}
	store := c.store
	c.mu.Unlock()
	go func() {
		var err error
		if store != nil {
			err = cache.ClearRenditions(store)
		}
		if done != nil {
			done(err)
		}
	}()
}

// scanInto incrementally scans dir into the index, then re-links moved
// favorites and thumbnails and sweeps orphaned renditions. It reports whether
// the scan ran to the end (see scanDirs).
func (c *Controller) scanInto(ctx context.Context, dir string) bool {
	return c.scanDirs(ctx, []string{dir}, true)
}

// scanOpts tunes scanDirsOpts.
type scanOpts struct {
	// tidy runs the post-scan housekeeping (favorite and thumbnail relinks,
	// face-scan restore, orphan sweep).
	tidy bool
	// deferBackfill leaves the idle backfill to the caller (Rebuild starts it
	// after its VACUUM, UC-5).
	deferBackfill bool
}

// scanWalk walks one directory for scanDirsOpts; a seam so tests can hold a
// scan open.
var scanWalk = scan.WalkWith

// tidyPartialEvery throttles the rendition relink after scans of less than
// the whole library (TH-2).
const tidyPartialEvery = time.Minute

// scanDirs incrementally scans each of dirs into the index under one process
// bar entry. With tidy it then runs the post-scan housekeeping (favorite and
// thumbnail relinks, orphan sweep); a scan that only adds files — the date
// folders an import filed into (OPT-07) — skips it. It reports whether the
// scan ran to the end: false when it was cancelled (by its caller's context
// or by the process bar's Cancel, which only reaches the scan's own context).
func (c *Controller) scanDirs(ctx context.Context, dirs []string, tidy bool) bool {
	return c.scanDirsOpts(ctx, dirs, scanOpts{tidy: tidy})
}

// scanDirsOpts is scanDirs with every option.
func (c *Controller) scanDirsOpts(ctx context.Context, dirs []string, opts scanOpts) bool {
	tidy := opts.tidy
	if len(dirs) == 0 {
		return true
	}
	dir := dirs[0]
	if len(dirs) > 1 {
		dir = filepath.Dir(dirs[0])
	}
	// Give this scan its own cancellable context so the process bar's Cancel
	// (and the pause-gate release) only aborts this scan: it can't take down
	// the Thumbnails warm-up or a newer scan that has since started (U5-03).
	ctx, cancelThis := context.WithCancel(ctx)
	defer cancelThis()

	// Register with the process bar so the user can pause / resume /
	// cancel from the main screen.
	proc := c.processes.Begin(ctx, ProcScan, "Indexing", cancelThis, true)
	proc.SetStatus("Indexing " + filepath.Base(dir))

	// The idle-time backfill (camera models, quick hashes, capture dates:
	// LIB-06) starts when a scan of the whole library ends, finished or not,
	// and after any scan that wrote rows. It used to wait for a whole-library
	// scan to complete uncancelled, but SelectDir and PreviewDir cancel the
	// running scan, so browsing during the startup scan of a large library
	// meant no backfill — and no Cameras group — for the whole session.
	whole := len(dirs) == 1 && filepath.Clean(dirs[0]) == filepath.Clean(c.libraryRoot)
	wrote := false
	defer func() {
		proc.End()
		if (whole || wrote) && !opts.deferBackfill {
			c.maybeBackfill()
		}
		if c.invalidate != nil {
			c.invalidate()
		}
	}()

	// Count the files alongside the scan so the process bar can show
	// "done / total (pct)" instead of a bare running count. The count only
	// reads directory entries, so it finishes long before the scan's
	// stat/ffprobe work; until then the bar stays indeterminate.
	if proc != nil {
		go func() {
			total := 0
			for _, d := range dirs {
				n, err := scan.Count(ctx, d)
				if err != nil { // cancelled with the scan
					return
				}
				total += n
			}
			proc.SetTotal(int64(total))
		}()
	}

	// Pass an index-backed duration lookup so videos that already have a
	// stored duration_ms skip the ffprobe fork on incremental rescans. The
	// index only trusts the stored duration when the file's size and mtime
	// still match the indexed version.
	results := make(chan scan.Result)
	go func() {
		defer close(results)
		for _, d := range dirs {
			for r := range scanWalk(ctx, d, scan.WalkOptions{KnownDurationMs: c.index.KnownDurationMs}) {
				select {
				case results <- r:
				case <-ctx.Done():
				}
			}
		}
	}()
	var batch []scan.Result
	flushAt := time.Now().Add(time.Second)
	// refreshPending records that some batch since the last scheduled refresh
	// changed rows. Refreshes are throttled: during a first scan the index is
	// growing fast and each refresh re-runs the grid listing plus the sidebar
	// counts, so issuing one per 1s flush lets the refresh work saturate the
	// frame loop. Spacing them by at least max(500ms, 2x the last refresh's own
	// duration) caps grid refreshes at ~2/s, or half the duty cycle when a
	// refresh is slow (U5-04).
	var refreshPending bool
	var lastSched time.Time
	flush := func(final bool) {
		if len(batch) > 0 {
			n := len(batch)
			changed := c.index.ReconcileBatchChanged(batch)
			batch = batch[:0]
			flushAt = time.Now().Add(time.Second)
			proc.AddDone(int64(n))
			// An incremental rescan of an unchanged library reconciles every
			// file but changes no row (the upsert's WHERE guard skips them);
			// refreshing the grid then would re-run ListDir + the sidebar
			// counts for nothing, back to back for the whole scan (C4-01).
			if changed > 0 {
				refreshPending = true
				wrote = true
			}
		}
		if refreshPending && (final || time.Since(lastSched) >= max(500*time.Millisecond, 2*time.Duration(c.lastRefreshNanos.Load()))) {
			// The scan inserts rows, so the sidebar counts are stale: ask for a
			// recount, not just a grid re-query.
			c.scheduleRefreshRecount(c.activeDir())
			lastSched = time.Now()
			refreshPending = false
		}
	}
	for r := range results {
		proc.Wait()
		if ctx.Err() != nil {
			// A superseded scan: the last scheduled refresh may be behind its
			// throttle window, but its changes were committed, so fire one last
			// recount rather than leave them invisible.
			if refreshPending {
				c.scheduleRefreshRecount(c.activeDir())
			}
			return false
		}
		batch = append(batch, r)
		if len(batch) >= 1000 || (len(batch) > 0 && time.Now().After(flushAt)) {
			flush(false)
		}
	}
	flush(true)
	// A cancelled walk closes its channel, so the loop above can end normally
	// on a scan that stopped half-way: everything below judges the index as a
	// complete picture of dirs and must not run on a partial one (UC-2).
	if ctx.Err() != nil {
		return false
	}
	if !tidy {
		return true
	}
	// Re-attach favorites whose files moved outside the app (pv-organize, a
	// file manager) to their new rows, so the Favorites view doesn't keep
	// pointing at paths that are gone.
	if n, err := c.index.RelinkMovedFavorites(fileExists); err != nil {
		log.Printf("relink favorites: %v", err)
	} else if n > 0 {
		log.Printf("relinked %d moved favorite(s)", n)
		c.scheduleRefreshRecount(c.activeDir())
	}
	// Rows rescanned after a Rebuild whose face step never ran (cancelled,
	// app closed) get their face-scan freshness back, so the next detection
	// pass doesn't re-detect them (FR-02). Once a scan of the whole library
	// completes, the faces of files that did not come back are dropped too,
	// so a cancelled Rebuild cannot keep faces (and their /face crops) of
	// deleted photos alive. A no-op unless a Rebuild left parked rows.
	// Re-checked here: RestoreFaceScan(true) drops the faces of every path
	// missing from the index, so it must only follow a scan that finished.
	if ctx.Err() == nil && c.index.FaceScanParked() {
		if _, err := c.index.RestoreFaceScan(whole); err != nil {
			log.Printf("restore face scan: %v", err)
		} else if p := c.facePipe(); whole && p != nil {
			p.InvalidateClusters()
			c.bumpPeople()
		}
	}
	c.tidyRenditions(ctx, proc, whole, wrote)
	return ctx.Err() == nil
}

// tidyRenditions runs after a completed scan: renditions of files moved
// outside the app follow them to their new rows (TC-11), then renditions no
// row refers to are deleted (TC-03). A cancelled scan skips them: its rows are
// incomplete. Both read every row and list every shard of every tier, so they
// do not run after each folder click (TH-2): the relink only when the scan
// covered the whole library or changed rows (throttled to tidyPartialEvery
// for partial scans), the sweep only after a whole-library scan — a folder
// scan says nothing about the rest of the library, and during a Rebuild the
// index holds only what the rescan has reached so far.
func (c *Controller) tidyRenditions(ctx context.Context, proc *Process, whole, wrote bool) {
	if ctx.Err() != nil || c.store == nil {
		return
	}
	if !whole {
		if !wrote {
			return
		}
		now := time.Now().UnixNano()
		last := c.lastPartialTidy.Load()
		if now-last < int64(tidyPartialEvery) || !c.lastPartialTidy.CompareAndSwap(last, now) {
			return
		}
	}
	proc.SetStatus("Tidying thumbnail cache")
	if n, err := cache.RelinkMovedThumbs(c.index, c.store, fileExists); err != nil {
		log.Printf("relink thumbnails: %v", err)
	} else if n > 0 {
		log.Printf("relinked the thumbnails of %d moved file(s)", n)
	}
	if !whole {
		return
	}
	if res, err := cache.SweepOrphans(ctx, c.index, c.store, c.trashDir); err != nil {
		if !errors.Is(err, cache.ErrNoLiveRows) { // an empty library: nothing to judge
			log.Printf("sweep orphaned renditions: %v", err)
		}
	} else if res.Files > 0 {
		log.Printf("removed %d orphaned rendition(s), %s", res.Files, format.Bytes(res.Bytes))
	}
}

// WarmUp iterates over every entry in the index and ensures its thumbnail
// is generated. It runs in the background under its own cancel context, so
// switching directories or running an incremental scan does not abort it —
// only its process-bar Cancel, a Rebuild or another WarmUp invocation stops
// it.
func (c *Controller) WarmUp() {
	c.mu.Lock()
	if c.warmUpCancel != nil {
		c.warmUpCancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	c.warmUpCancel = cancel
	c.warmUpGen++
	myGen := c.warmUpGen
	c.mu.Unlock()

	go func() {
		defer cancel()
		proc := c.processes.Begin(ctx, ProcWarmUp, "Thumbnails", cancel, true)
		proc.SetStatus("Generating thumbnails…")
		defer func() {
			// A superseded pass (another WarmUp started since) leaves
			// warmUpCancel alone: it now belongs to the newer pass.
			c.mu.Lock()
			if c.warmUpGen == myGen {
				c.warmUpCancel = nil
			}
			c.mu.Unlock()
			proc.End()
			if c.invalidate != nil {
				c.invalidate()
			}
		}()

		proc.SetTotal(int64(c.index.Count()))

		// Fan out across a worker pool. store.Path is internally bounded by
		// the CPU/external decode semaphores, but driving it from a single
		// goroutine only ever keeps one decode in flight, so the semaphores
		// sit mostly idle. Running WarmUpConcurrency workers lets both pools
		// saturate; the channel back-pressures the producer so we never hold
		// more than a small window of entries in memory.
		workers := max(c.store.WarmUpConcurrency(), 1)
		jobs := make(chan cache.Entry, workers*2)

		// proc.SetDone already goes through the registry's ~30Hz coalescer, so
		// no second throttle here (U4-09).
		var done atomic.Int64

		var wg sync.WaitGroup
		for range workers {
			wg.Go(func() {
				for e := range jobs {
					proc.Wait()
					// Skip thumbnails that already exist and are fresh: a
					// single stat, no decode and no singleflight. On a warm
					// cache this is almost every entry, so it is what makes a
					// re-run of the warm-up cheap.
					if ctx.Err() == nil && !c.store.Has(e) {
						_, _ = c.store.PathBackground(e)
					}
					n := done.Add(1)
					proc.SetDone(n)
				}
			})
		}

		c.index.ForEachEntry(func(e cache.Entry) bool {
			if ctx.Err() != nil {
				return false
			}
			jobs <- e
			return true
		})
		close(jobs)
		wg.Wait()
	}()
}
