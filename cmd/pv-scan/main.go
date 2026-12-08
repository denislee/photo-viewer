// Command pv-scan is a headless smoke-test entry point: it scans a directory
// and writes the cache, useful for verifying the pipeline without a display.
// It does no face detection: that is owned by the GUI.
package main

import (
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"

	"github.com/dns/photo-viewer/internal/cache"
	"github.com/dns/photo-viewer/internal/cliutil"
	"github.com/dns/photo-viewer/internal/debugpprof"
	"github.com/dns/photo-viewer/internal/format"
	"github.com/dns/photo-viewer/internal/scan"
)

const batchSize = 256

// resolveRoot makes -root absolute. The index is keyed by absolute path and
// the GUI always resolves its root, so a relative root here would store rows
// the GUI never matches and hash a different fallback db path (S6-01).
func resolveRoot(root string) (string, error) {
	if root == "" {
		return "", errors.New("-root is required")
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("resolve -root: %w", err)
	}
	return abs, nil
}

func main() {
	root := flag.String("root", "", "library root to scan (required)")
	verbose := flag.Bool("v", false, "print one line per file (debug firehose) instead of periodic progress")
	flag.Parse()

	// PV_PPROF=localhost:6060 serves net/http/pprof (ML-34); off by default.
	if _, err := debugpprof.StartFromEnv(); err != nil {
		log.Printf("pv-scan: pprof: %v", err)
	}

	absRoot, err := resolveRoot(*root)
	if err != nil {
		log.Fatalf("pv-scan: %v", err)
	}

	cacheDir, dbPath, err := cache.Locate(absRoot, true)
	if err != nil {
		log.Fatalf("pv-scan: cache dir: %v", err)
	}
	fmt.Println("cache dir:", cacheDir)

	idx, err := cache.Load(dbPath)
	if err != nil {
		log.Fatalf("pv-scan: open index: %v", err)
	}

	store, err := cache.NewThumbStore(cacheDir)
	if err != nil {
		log.Fatalf("pv-scan: thumb store: %v", err)
	}

	// The first SIGINT/SIGTERM cancels ctx: the walk stops, queued thumbnails
	// are skipped, and the batch already walked is still reconciled and the
	// index saved (S-23). A second Ctrl-C force-quits.
	ctx := cliutil.InterruptContext()

	cache.PrepareCache(ctx, idx, store, absRoot)

	prog := &progress{out: os.Stdout, verbose: *verbose, every: progressEvery}

	opts := scan.WalkOptions{
		// Skip re-forking ffprobe for videos whose duration is already
		// stored for the current file version (X5-01).
		KnownDurationMs: idx.KnownDurationMs,
		OnError: func(path string, werr error) {
			log.Printf("pv-scan: walk error %s: %v", path, werr)
		},
	}

	// Walk and reconcile first, generate afterwards: moves made outside the
	// app (pv-organize, a file manager) can only be recognised once both the
	// old and the new row are indexed, and relinking their renditions before
	// the thumbnail pass saves regenerating them (TC-11).
	var walked []cache.Entry
	var batch []scan.Result
	flushBatch := func() {
		if len(batch) == 0 {
			return
		}
		walked = append(walked, idx.ReconcileBatch(batch)...)
		batch = batch[:0]
	}
	for r := range scan.WalkWith(ctx, absRoot, opts) {
		batch = append(batch, r)
		if len(batch) >= batchSize {
			flushBatch()
		}
	}
	flushBatch()

	exists := func(p string) bool {
		_, err := os.Lstat(p)
		return err == nil
	}
	if ctx.Err() == nil {
		if n, err := cache.RelinkMovedThumbs(idx, store, exists); err != nil {
			log.Printf("pv-scan: relink thumbnails: %v", err)
		} else if n > 0 {
			fmt.Printf("thumbnails: relinked %d moved file(s)\n", n)
		}
	}

	// Thumb worker pool. Workers generate the thumbnail and record progress.
	workers := store.WarmUpConcurrency()
	thumbJobs := make(chan cache.Entry, workers)
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for e := range thumbJobs {
				if ctx.Err() != nil {
					continue // interrupted: drain without generating
				}
				p, perr := store.PathBackground(e)
				prog.record(e.Path, p, perr)
			}
		})
	}
	for _, e := range walked {
		thumbJobs <- e
	}
	close(thumbJobs)
	wg.Wait()
	// The RAW preview probe ran through the exiftool daemon pool; ExifTool
	// daemons are not reaped by our exit, so close them now (ML-01).
	scan.CloseExiftoolPool()
	fmt.Println(prog.line())

	if ctx.Err() != nil {
		closeIndex(idx)
		fmt.Println("interrupted: index saved; rerun to pick up where the scan stopped")
		os.Exit(130)
	}
	// Every writer has stopped by now, so Close (and its PRAGMA optimize) runs
	// against a quiet database.
	defer closeIndex(idx)

	if n, err := idx.RelinkMovedFavorites(exists); err != nil {
		log.Printf("pv-scan: relink favorites: %v", err)
	} else if n > 0 {
		fmt.Printf("favorites: relinked %d moved file(s)\n", n)
	}
	// Reclaim renditions no indexed row refers to any more (TC-03).
	trashDir, _ := cache.TrashDir(absRoot, cacheDir)
	if res, err := cache.SweepOrphans(ctx, idx, store, trashDir); err != nil {
		if !errors.Is(err, cache.ErrNoLiveRows) {
			log.Printf("pv-scan: sweep orphaned renditions: %v", err)
		}
	} else if res.Files > 0 {
		fmt.Printf("cache: removed %d orphaned rendition(s), %s\n", res.Files, format.Bytes(res.Bytes))
	}

	fmt.Println("faces: detected by the photo-viewer GUI (People), not pv-scan")
}

// closeIndex closes idx, which also runs PRAGMA optimize.
func closeIndex(idx *cache.Index) {
	if err := idx.Close(); err != nil {
		log.Printf("pv-scan: close index: %v", err)
	}
}
