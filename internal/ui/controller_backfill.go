package ui

import (
	"context"
	"log"
	"os"
	"sync/atomic"

	"github.com/dns/photo-viewer/internal/cache"
	"github.com/dns/photo-viewer/internal/scan"
	"github.com/dns/photo-viewer/internal/workpool"
)

// EnableBackfill turns on the idle-time backfill pass. The GUI calls it once at
// startup; tests never do, so a Controller built for a test stays idle.
func (c *Controller) EnableBackfill() { c.backfillOn.Store(true) }

// maybeBackfill starts the backfill pass unless it is disabled (tests). A
// request while a pass runs queues one re-run instead of being dropped: rows a
// scan added behind the running pass's keyset cursor would otherwise wait for
// the next whole-library scan.
func (c *Controller) maybeBackfill() {
	if !c.backfillOn.Load() {
		return
	}
	// Flag the request before trying to start, so a pass finishing right now
	// either sees it (and re-runs) or has already released backfillRunning
	// (and this call starts a new pass).
	c.backfillAgain.Store(true)
	if !c.backfillRunning.CompareAndSwap(false, true) {
		return
	}
	go func() {
		for {
			c.backfillAgain.Store(false)
			completed := c.backfill()
			c.backfillRunning.Store(false)
			// A pass the user cancelled is not restarted by requests queued
			// while it ran; the next scan asks again.
			if !completed || !c.backfillAgain.Load() || !c.backfillRunning.CompareAndSwap(false, true) {
				return
			}
		}
	}()
}

// backfill is the LIB-06 idle-time pass that fills camera for every row (first:
// it is the only one the UI shows, the sidebar's Cameras group), quick_hash
// for size-collision rows and media_date for every row, so the import
// duplicate check, Re-file by date and Duplicates' survivor choice need fewer
// reads. It is cancellable from the process bar, and uses two workers so the
// exiftool pool stays free for interactive work; files that vanished are
// skipped (a later scan drops their rows). It reports whether it ran to the
// end (false when cancelled or a step failed).
func (c *Controller) backfill() bool {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	proc := c.processes.Begin(ctx, ProcBackfill, "Reading library metadata", cancel, true)
	defer func() {
		proc.End()
		if c.invalidate != nil {
			c.invalidate()
		}
	}()

	// Step 1: probe the camera model of every row that lacks one, for the
	// sidebar's Cameras group; each stored page refreshes its counts, so the
	// group fills in while the pass runs. It goes first because nothing else
	// reads the model, while the other two steps only save work that their
	// users otherwise do on demand.
	if !backfillColumn(ctx, proc, &c.cameraProbe, "camera models", "Reading camera models",
		c.index.CountMissingCamera, c.index.PathsMissingCamera, stamped(cameraProber),
		c.index.SetCamerasStamped, c.afterCameraPage) {
		return false
	}

	// Step 2: quick-hash the rows that share a size with another row, so the
	// import duplicate check can compare the library copy without reading it.
	proc.SetStatus("Hashing size-matched files")
	if err := c.index.EnsureQuickHashes(ctx, nil, proc.Wait); err != nil && ctx.Err() == nil {
		log.Printf("backfill: quick hashes: %v", err)
	}
	if ctx.Err() != nil {
		return false
	}

	// Step 3: probe the capture date of every row that lacks one.
	return backfillColumn(ctx, proc, nil, "capture dates", "Reading capture dates",
		c.index.CountMissingMediaDate, c.index.PathsMissingMediaDate,
		stamped(mediaDateProber),
		c.index.SetProbedMediaDatesStamped, nil)
}

// stamped wraps a backfill probe so each value carries the size and mtime the
// file had when it was read: the write then skips a row a rescan saw change
// meanwhile, instead of caching a value of the old bytes for good (CI-2).
func stamped[T any](probe func(string) (T, bool)) func(string) (cache.Stamped[T], bool) {
	return func(p string) (cache.Stamped[T], bool) {
		info, err := os.Stat(p)
		if err != nil {
			return cache.Stamped[T]{}, false
		}
		v, ok := probe(p)
		return cache.StampOf(v, info), ok
	}
}

// afterCameraPage runs after each stored page of camera models. Only the
// Cameras group's counts moved, so it re-queries just those (UC-8): a full
// recount re-listed the grid and every sidebar count per 500-row page. A grid
// showing a camera view is re-listed, since its rows may have grown.
func (c *Controller) afterCameraPage() {
	c.refreshGroupCounts(true, false)
	if dir := c.activeDir(); isCameraDir(dir) {
		c.scheduleRefresh(dir)
	}
}

// probeProgress mirrors one backfill step's progress for UI outside the
// process bar: total is non-zero only while the step runs.
type probeProgress struct{ done, total atomic.Int64 }

// CameraProbeProgress reports the camera-model step of the backfill: running
// is true while it reads models, with done of total files probed so far. The
// sidebar's Cameras header shows it.
func (c *Controller) CameraProbeProgress() (done, total int64, running bool) {
	total = c.cameraProbe.total.Load()
	return c.cameraProbe.done.Load(), total, total > 0
}

// cameraProber is the camera-model lookup used by the backfill; a seam so
// tests can stub exiftool.
var cameraProber = scan.GetCameraModel

// backfillColumn probes every row whose cached column is unset, one keyset
// page at a time — a 100k-row library would otherwise hold every path for
// the whole ~40 min pass (ML-47) — with two workers, so the exiftool pool
// stays free for interactive work. Files that vanished, and files probe
// reports !ok for, are left unset; the keyset cursor keeps them from being
// listed again in this pass. stored (may be nil) runs after each page is
// written. prog (may be nil) mirrors the progress while the step runs. It
// reports whether the pass ran to the end.
func backfillColumn[T any](ctx context.Context, proc *Process, prog *probeProgress, what, status string,
	count func() (int, error), page func(after string, limit int) ([]string, error),
	probe func(string) (T, bool), store func(map[string]T) error, stored func()) bool {
	total, err := count()
	if err != nil {
		log.Printf("backfill: count missing %s: %v", what, err)
		return false
	}
	if total == 0 {
		return true
	}
	if prog != nil {
		prog.done.Store(0)
		prog.total.Store(int64(total))
		defer prog.total.Store(0)
	}
	proc.SetStatus(status)
	proc.SetDone(0)
	proc.SetTotal(int64(total))

	const chunkSize = 500
	after := ""
	for {
		chunk, err := page(after, chunkSize)
		if err != nil {
			log.Printf("backfill: list missing %s: %v", what, err)
			return false
		}
		if len(chunk) == 0 {
			return true
		}
		after = chunk[len(chunk)-1]
		vals := make([]T, len(chunk))
		ok := make([]bool, len(chunk))
		workpool.RunIndexed(ctx, len(chunk), 2, func(k int) {
			defer func() {
				proc.AddDone(1)
				if prog != nil {
					prog.done.Add(1)
				}
			}()
			proc.Wait()
			if ctx.Err() != nil {
				return
			}
			p := chunk[k]
			if _, err := os.Stat(p); err != nil {
				return
			}
			vals[k], ok[k] = probe(p)
		})
		m := make(map[string]T, len(chunk))
		for k, p := range chunk {
			if ok[k] {
				m[p] = vals[k]
			}
		}
		if err := store(m); err != nil {
			log.Printf("backfill: cache %s: %v", what, err)
		} else if len(m) > 0 && stored != nil {
			stored()
		}
		if ctx.Err() != nil {
			return false
		}
	}
}
