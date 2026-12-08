// Command pv-export-favorites copies every file flagged as a favorite in the
// library index into a target directory. Paths from the library root are
// preserved under dst (so files do not collide and the source layout is
// recognisable in the export).
package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/dns/photo-viewer/internal/cache"
	"github.com/dns/photo-viewer/internal/cliutil"
	"github.com/dns/photo-viewer/internal/export"
	"github.com/dns/photo-viewer/internal/scan"
)

func main() {
	root := flag.String("root", "", "library root (the same path used when scanning)")
	dst := flag.String("dst", "", "destination directory for exported favorites")
	flatten := flag.Bool("flatten", false, "copy all files into dst directly instead of preserving the relative path under root")
	move := flag.Bool("move", false, "move files instead of copying")
	dryRun := flag.Bool("dry-run", false, "list actions without touching the filesystem")
	maxEdge := flag.Int("max-long-edge", 0, "if > 0, recompress images/videos so their longest edge does not exceed this many pixels (RAW always copied as-is)")
	jpegQ := flag.Int("jpeg-quality", 82, "JPEG quality used when recompressing images (1-100; ignored when -max-long-edge is 0)")
	videoCRF := flag.Int("video-crf", 26, "libx264 constant rate factor used when recompressing videos (lower = better quality; ignored when -max-long-edge is 0)")
	flag.Parse()

	if *root == "" || *dst == "" {
		fmt.Fprintln(os.Stderr, "Usage: pv-export-favorites -root <library> -dst <target> [-flatten] [-move] [-dry-run] [-max-long-edge px] [-jpeg-quality q] [-video-crf n]")
		flag.PrintDefaults()
		os.Exit(1)
	}

	// -move and -max-long-edge are mutually exclusive: -move relocates the
	// original file, while -max-long-edge re-encodes it into a brand-new file
	// (leaving the original in place — which isn't a move at all). Previously
	// the two flags were wired independently and -move simply won, silently
	// skipping the requested recompression. Reject the combination up front so
	// the user never believes their export was down-scaled when it wasn't.
	if *move && *maxEdge > 0 {
		fmt.Fprintln(os.Stderr, "Error: -move and -max-long-edge cannot be combined (-move relocates the original file; -max-long-edge re-encodes it into a new file). Choose one.")
		os.Exit(1)
	}

	absRoot, err := filepath.Abs(*root)
	if err != nil {
		log.Fatalf("resolve root: %v", err)
	}
	// The index lives inside the library when the GUI/pv-scan ran with
	// --root, or in the user cache otherwise. Locate(false) finds either
	// (an existing <root>/.photo-viewer.db wins) without writing anything
	// into the library (S6-02).
	_, dbPath, err := cache.Locate(absRoot, false)
	if err != nil {
		log.Fatalf("cache dir: %v", err)
	}
	if _, err := os.Stat(dbPath); err != nil {
		log.Fatalf("index not found at %s: %v\n(run the GUI or pv-scan against the library first)", dbPath, err)
	}
	idx, err := cache.Load(dbPath)
	if err != nil {
		log.Fatalf("open index: %v", err)
	}

	progress := func(step, total int, action, msg string) {
		prefix := action
		if *dryRun && (action == "COPY" || action == "MOVE") {
			prefix = "DRY-" + action
		}
		fmt.Printf("[%s] (%d/%d) %s\n", prefix, step, total, msg)
	}

	ctx := cliutil.InterruptContext()
	res, err := export.Favorites(ctx, idx, export.Options{
		Root:        absRoot,
		Dst:         *dst,
		Flatten:     *flatten,
		Move:        *move,
		DryRun:      *dryRun,
		MaxLongEdge: *maxEdge,
		JpegQuality: *jpegQ,
		VideoCRF:    *videoCRF,
	}, progress)
	// Export may read metadata through the exiftool daemon pool; ExifTool
	// daemons are not reaped by our exit, so close them before any os.Exit
	// below (ML-01).
	scan.CloseExiftoolPool()
	// Close (and its PRAGMA optimize) before any exit below: os.Exit skips
	// defers. Nothing uses the index after Favorites returns.
	if cerr := idx.Close(); cerr != nil {
		log.Printf("close index: %v", cerr)
	}
	if err != nil {
		if ctx.Err() != nil {
			fmt.Printf("\nInterrupted after %d favorites (skipped %d, failed %d).\n", res.Done, res.Skipped, res.Failed)
			os.Exit(130)
		}
		log.Fatalf("export: %v", err)
	}

	verb := "Copied"
	switch {
	case *move:
		verb = "Moved"
	case *maxEdge > 0:
		verb = fmt.Sprintf("Exported (recompressed to ≤%dpx)", *maxEdge)
	}
	if *dryRun {
		verb = "Would " + strings.ToLower(verb)
	}
	fmt.Printf("\n%s %d favorites (skipped %d, failed %d).\n", verb, res.Done, res.Skipped, res.Failed)
	if res.Failed > 0 {
		os.Exit(1)
	}
}
