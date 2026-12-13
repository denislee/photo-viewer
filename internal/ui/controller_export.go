package ui

import (
	"context"
	"errors"
	"fmt"

	"github.com/dns/photo-viewer/internal/cache"
	"github.com/dns/photo-viewer/internal/export"
)

// ExportOptions carries the user-tunable knobs for the export views.
// Defaults (zero values) mean: copy, preserve subfolders, no recompression.
type ExportOptions struct {
	Dst         string
	Move        bool
	Flatten     bool
	MaxLongEdge int // > 0 enables image/video recompression
}

// ExportFavorites copies (or moves) every entry currently flagged as a
// favorite into opts.Dst. When opts.MaxLongEdge > 0, images and videos
// are recompressed to fit that pixel limit. Runs on a goroutine; appears
// in the process bar with Cancel support, and done is invoked once the
// work finishes (nil if no callback is wanted).
func (c *Controller) ExportFavorites(opts ExportOptions, done func(export.Result, error)) {
	c.runExport("favorites", opts, func(ctx context.Context, eo export.Options, p export.Progress) (export.Result, error) {
		return export.Favorites(ctx, c.index, eo, p)
	}, done)
}

// ExportEntries exports the given entries (the active sidebar view's listing)
// into opts.Dst; what names them in the process title. Runs on a goroutine;
// appears in the process bar with Cancel support, and done is invoked once the
// work finishes (nil if no callback is wanted).
func (c *Controller) ExportEntries(what string, entries []cache.Entry, opts ExportOptions, done func(export.Result, error)) {
	c.runExport(what, opts, func(ctx context.Context, eo export.Options, p export.Progress) (export.Result, error) {
		return export.Entries(ctx, entries, eo, p)
	}, done)
}

// runExport drives one export on a goroutine behind a process-bar row: it
// builds the export options, reports progress, invokes done with the outcome
// and wakes the UI.
func (c *Controller) runExport(what string, opts ExportOptions, run func(context.Context, export.Options, export.Progress) (export.Result, error), done func(export.Result, error)) {
	if opts.Dst == "" {
		if done != nil {
			done(export.Result{}, nil)
		}
		return
	}
	go func() {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		title := "Export " + what + ": copy"
		switch {
		case opts.Move:
			title = "Export " + what + ": move"
		case opts.MaxLongEdge > 0:
			title = "Export " + what + ": recompress"
		}
		proc := c.processes.Begin(ctx, ProcExport, title, cancel, false)
		proc.SetStatus("Starting…")
		defer proc.End()
		progress := func(step, total int, action, msg string) {
			proc.SetTotal(int64(total))
			proc.SetDone(int64(step))
			proc.SetStatus(action + " " + msg)
		}
		res, err := run(ctx, export.Options{
			Root:        c.libraryRoot,
			Dst:         opts.Dst,
			Flatten:     opts.Flatten,
			Move:        opts.Move,
			MaxLongEdge: opts.MaxLongEdge,
		}, progress)
		if done != nil {
			done(res, err)
		}
		if c.invalidate != nil {
			c.invalidate()
		}
	}()
}

// exportDone builds an export's completion callback: it warns the user when
// the export failed or skipped files on error, and stays quiet on success or a
// user Cancel. what names the exported view.
func exportDone(what, dst string) func(export.Result, error) {
	return func(res export.Result, err error) {
		switch {
		case err != nil && !errors.Is(err, context.Canceled):
			warnUser("Export "+what, fmt.Sprintf("Export of %s to %s failed after %d file(s): %v", what, dst, res.Done, err))
		case err == nil && res.Failed > 0:
			warnUser("Export "+what, fmt.Sprintf("Exported %d file(s) of %s to %s; %d failed (see the log).", res.Done, what, dst, res.Failed))
		}
	}
}
