package ui

import (
	"context"
	"log"
	"os"
	"time"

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
// rows and media_date for every row, so the import duplicate check, Re-file by
// date and Duplicates' survivor choice need fewer reads. It is cancellable from
// the process bar, and uses two workers so the exiftool pool stays free for
// interactive work; files that vanished are skipped (a later scan drops their
// rows).
func (c *Controller) backfill() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	proc := c.processes.Begin(ctx, ProcBackfill, "Dating library", cancel, true)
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

	// Step 2: probe the capture date of every row that lacks one, one keyset
	// page at a time: a 100k-row library would otherwise hold every path for
	// the whole ~40 min pass (ML-47).
	total, err := c.index.CountMissingMediaDate()
	if err != nil {
		log.Printf("backfill: count missing media dates: %v", err)
		return
	}
	proc.SetStatus("Reading capture dates")
	proc.SetTotal(int64(total))

	const chunkSize = 500
	after := ""
	for {
		chunk, err := c.index.PathsMissingMediaDate(after, chunkSize)
		if err != nil {
			log.Printf("backfill: list missing media dates: %v", err)
			return
		}
		if len(chunk) == 0 {
			return
		}
		after = chunk[len(chunk)-1]
		dates := make([]time.Time, len(chunk))
		ok := make([]bool, len(chunk))
		workpool.RunIndexed(ctx, len(chunk), 2, func(k int) {
			proc.Wait()
			if ctx.Err() != nil {
				return
			}
			p := chunk[k]
			if _, err := os.Stat(p); err != nil {
				proc.AddDone(1)
				return
			}
			dates[k] = mediaDateProber(p)
			ok[k] = true
			proc.AddDone(1)
		})
		m := make(map[string]time.Time, len(chunk))
		for k, p := range chunk {
			if ok[k] {
				m[p] = dates[k]
			}
		}
		if err := c.index.SetProbedMediaDates(m); err != nil {
			log.Printf("backfill: cache media dates: %v", err)
		}
		if ctx.Err() != nil {
			return
		}
	}
}
