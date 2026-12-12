package ui

import (
	"context"
	"log"
	"os"
	"time"

	"github.com/dns/photo-viewer/internal/scan"
	"github.com/dns/photo-viewer/internal/workpool"
)

// EnableBackfill turns on the idle-time backfill pass. The GUI calls it once at
// startup; tests never do, so a Controller built for a test stays idle.
func (c *Controller) EnableBackfill() { c.backfillOn.Store(true) }

// maybeBackfill starts the backfill pass unless it is disabled (tests) or one
// is already running.
func (c *Controller) maybeBackfill() {
	if !c.backfillOn.Load() {
		return
	}
	if !c.backfillRunning.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer c.backfillRunning.Store(false)
		c.backfill()
	}()
}

// backfill is the LIB-06 idle-time pass that fills quick_hash for size-collision
// rows, and media_date and camera for every row, so the import duplicate check,
// Re-file by date and Duplicates' survivor choice need fewer reads and the
// sidebar can group by camera. It is cancellable from
// the process bar, and uses two workers so the exiftool pool stays free for
// interactive work; files that vanished are skipped (a later scan drops their
// rows).
func (c *Controller) backfill() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	proc := c.processes.Begin(ctx, ProcBackfill, "Reading library metadata", cancel, true)
	defer func() {
		proc.End()
		if c.invalidate != nil {
			c.invalidate()
		}
	}()

	// Step 1: quick-hash the rows that share a size with another row, so the
	// import duplicate check can compare the library copy without reading it.
	proc.SetStatus("Hashing size-matched files")
	if err := c.index.EnsureQuickHashes(ctx, nil, proc.Wait); err != nil && ctx.Err() == nil {
		log.Printf("backfill: quick hashes: %v", err)
	}
	if ctx.Err() != nil {
		return
	}

	// Step 2: probe the capture date of every row that lacks one.
	if !backfillColumn(ctx, proc, "capture dates", "Reading capture dates",
		c.index.CountMissingMediaDate, c.index.PathsMissingMediaDate,
		func(p string) (time.Time, bool) { return mediaDateProber(p), true },
		c.index.SetProbedMediaDates, nil) {
		return
	}

	// Step 3: probe the camera model of every row that lacks one, for the
	// sidebar's Cameras group; each stored page refreshes its counts.
	backfillColumn(ctx, proc, "camera models", "Reading camera models",
		c.index.CountMissingCamera, c.index.PathsMissingCamera, cameraProber,
		c.index.SetCameras, func() { c.scheduleRefreshRecount(c.activeDir()) })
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
// written. It reports whether the pass ran to the end.
func backfillColumn[T any](ctx context.Context, proc *Process, what, status string,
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
			defer proc.AddDone(1)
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
