package ui

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"gioui.org/layout"
	"gioui.org/unit"
	"gioui.org/widget"
	"gioui.org/widget/material"

	"github.com/dns/photo-viewer/internal/cache"
	"github.com/dns/photo-viewer/internal/fsutil"
	"github.com/dns/photo-viewer/internal/scan"
	"github.com/dns/photo-viewer/internal/workpool"
)

// mediaDateProber is the metadata-date lookup used by the Re-file scan and the
// backfill, indirected through a package var so tests can substitute a
// counting stub and assert the persisted media_date cache spares the second
// scan from re-probing (U-14). It returns scan.GetMediaDate's answer and
// whether that answer may be cached: false when the metadata could not be read
// (exiftool missing or timed out, file unreadable), because the mtime fallback
// would otherwise be stored as the capture date for good (IM-3).
var mediaDateProber = probeMediaDateForCache

// probeMediaDateForCache is mediaDateProber's production implementation.
func probeMediaDateForCache(path string) (time.Time, bool) {
	t, _, err := scan.ProbeMediaDate(path)
	return t, err == nil
}

// refileKind says why Re-file by date plans to move a group.
type refileKind int

const (
	// refileMisdated: the group's capture date disagrees with its date folder.
	refileMisdated refileKind = iota
	// refileRawPair: a RAW filed under the date of another camera's photo
	// with the same name (the IMP-15 signature).
	refileRawPair
	// refileLoose: a video outside any date folder, filed into the Outbox
	// (opt-in).
	refileLoose
)

// refileGroup is one pairing group (same folder and stem: RAW+JPEG, a live
// photo's HEIC+MOV) that moves together into DestDir (LIB-03).
type refileGroup struct {
	Paths   []string
	DestDir string
	Date    time.Time
	Kind    refileKind
	// include is the preview row's checkbox: unticked groups stay put.
	include widget.Bool
}

// OrganizeView is "Re-file by date": it moves library files whose capture
// date disagrees with the date folder they sit in (videos misdated by IMP-04,
// RAWs filed under another camera's date by IMP-15, …) to the right date
// folder next to it, after a preview the user can trim (LIB-01..04).
//
// Only files already in a date folder (YYYY-MM-DD, or pv-organize's
// YYYY/MM/DD) are considered; album folders are left alone, and loose videos
// are filed into the Outbox only on request (LIB-02). A file whose only date
// is its file time is never moved (LIB-04). A file identical to one already
// in the target folder goes to the trash instead, with its favorite and face
// names carried over (LIB-03).
type OrganizeView struct {
	Open    bool
	OnClose func()

	// Shared task plumbing (taskui.go): mu, statusMsg, log, progress, scope, invalidate, logList.
	taskView

	idx      *cache.Index
	plan     []*refileGroup
	fileTime int // files left in place: dated by file time only
	scanning bool
	running  bool
	// Separate cancel funcs for the two passes: the metadata scan and the move.
	// Keeping them apart guarantees the Cancel button (and the process bar)
	// aborts the pass that is actually running — a re-entrant scan can never
	// clobber the cancel of an in-flight move, and vice-versa.
	scanCancel context.CancelFunc
	moveCancel context.CancelFunc

	closeBtn    widget.Clickable
	cancelBtn   widget.Clickable
	organizeBtn widget.Clickable
	looseCheck  widget.Bool // also file loose videos (re-scans on change)
	// looseWanted mirrors looseCheck.Value under mu, so a re-scan started off
	// the UI goroutine (finishScan) reads the option without touching the
	// widget. rescanPending: the option changed while a scan ran; that scan
	// was cancelled and finishScan starts the new one (IM-4). scanLoose is
	// the loose-video root the current (or last) scan was started with.
	looseWanted   bool
	rescanPending bool
	scanLoose     string
	planList      widget.List

	// applyMove keeps the index + thumbnail store consistent after each on-disk
	// rename in the move pass; refreshActive repaints the grid once at the end;
	// resolveTwins trashes a copy that is already in its target folder, after
	// carrying its favorite and face names over; looseTarget is where loose
	// videos are filed (the Outbox when it is in the library, else the
	// library root). All are wired to the controller in window.go.
	applyMove     func(old, new string) error
	refreshActive func()
	resolveTwins  func(sets []DupResolution)
	looseTarget   func() string
}

func NewOrganizeView(invalidate func()) *OrganizeView {
	v := &OrganizeView{}
	v.initTaskView(invalidate)
	v.planList.Axis = layout.Vertical
	return v
}

// SetMover wires the per-rename index/thumbnail bookkeeping callback. Without
// it the move pass would still rename files, but the grid would show broken
// entries (and regenerate thumbnails) until a manual rebuild.
func (v *OrganizeView) SetMover(f func(old, new string) error) { v.applyMove = f }

// SetRefresh wires the callback that repaints the grid from the index once the
// whole move pass finishes.
func (v *OrganizeView) SetRefresh(f func()) { v.refreshActive = f }

// SetTwinResolver wires the callback that trashes a file already present in
// its target folder (Controller.ResolveDuplicates). Without it such a file is
// left in place.
func (v *OrganizeView) SetTwinResolver(f func(sets []DupResolution)) { v.resolveTwins = f }

// SetLooseTarget wires where loose videos are filed. Without it the "also
// file loose videos" option is hidden.
func (v *OrganizeView) SetLooseTarget(f func() string) { v.looseTarget = f }

func (v *OrganizeView) Show(idx *cache.Index) {
	v.mu.Lock()
	// Running-guard: if a scan or move pass is already in flight (e.g. the user
	// reopened the modal from the process bar), just re-surface the existing
	// state instead of kicking off a SECOND concurrent exiftool scan. A second
	// scan would orphan the first scan's cancel func and, worse, if the move
	// pass is running it would replace the move's cancel so the Cancel button
	// would abort the scan instead of the in-flight move. Mirrors the
	// ImportView / DuplicatesView running-guards.
	if v.scanning || v.running {
		v.Open = true
		v.mu.Unlock()
		return
	}
	v.Open = true
	v.idx = idx
	v.looseWanted = v.looseCheck.Value
	v.mu.Unlock()
	v.rescan()
}

// rescan starts a fresh scan pass with the current options.
func (v *OrganizeView) rescan() {
	v.mu.Lock()
	start := v.startScanLocked()
	v.mu.Unlock()
	if start != nil {
		start()
	}
}

// startScanLocked prepares a scan pass with the current options and returns
// the function that launches it (call it after releasing mu), or nil when a
// pass is already running or there is no index. v.mu must be held.
func (v *OrganizeView) startScanLocked() func() {
	if v.scanning || v.running || v.idx == nil {
		return nil
	}
	idx := v.idx
	v.plan = nil
	v.fileTime = 0
	v.scanning = true
	v.rescanPending = false
	v.statusMsg = "Preparing library scan..."
	v.log.reset()
	ctx, cancel := context.WithCancel(context.Background())
	v.scanCancel = cancel
	loose := ""
	if v.looseWanted && v.looseTarget != nil {
		loose = v.looseTarget()
	}
	v.scanLoose = loose
	return func() { go v.scanRefile(ctx, cancel, idx, loose) }
}

// setLooseVideos records the "Also file loose videos" option and re-scans
// with it. A scan already running was planned with the old option, so it is
// cancelled and the new one starts as soon as it has wound down; otherwise
// its plan could still hold ticked loose-video moves the user just turned
// off (IM-4).
func (v *OrganizeView) setLooseVideos(on bool) {
	v.mu.Lock()
	v.looseWanted = on
	if v.scanning {
		v.rescanPending = true
		if v.scanCancel != nil {
			v.scanCancel()
		}
		v.mu.Unlock()
		return
	}
	v.mu.Unlock()
	v.rescan()
}

func (v *OrganizeView) Close() {
	// Closing the modal only hides it — any scan or move pass keeps running in
	// the background and stays visible (with a Cancel control) in the process
	// bar, matching the import flow. Reopening via the process bar re-attaches
	// to the same pass thanks to the running-guard in Show. Cancellation is an
	// explicit user action (the Cancel button or the process bar), never a
	// side effect of closing the window — which is what lets a long move
	// continue safely while the user browses.
	v.Open = false
	if v.OnClose != nil {
		v.OnClose()
	}
}

// dateFolder is the date folder a file sits in.
type dateFolder struct {
	day     string // YYYY-MM-DD
	slashed bool   // pv-organize's YYYY/MM/DD layout
	parent  string // the folder holding the date folder (the YYYY folder's parent when slashed)
}

// dest returns the folder for t in the same layout, next to this one (LIB-01).
func (f dateFolder) dest(t time.Time) string {
	if f.slashed {
		return filepath.Join(f.parent, t.Format("2006"), t.Format("01"), t.Format("02"))
	}
	return filepath.Join(f.parent, t.Format("2006-01-02"))
}

// parseDateFolder reports the date folder p sits in: .../YYYY-MM-DD/p or
// .../YYYY/MM/DD/p.
func parseDateFolder(p string) (dateFolder, bool) {
	dir := filepath.Dir(p)
	name := filepath.Base(dir)
	if scan.DateFolderRe.MatchString(name) {
		if _, err := time.Parse("2006-01-02", name); err == nil {
			return dateFolder{day: name, parent: filepath.Dir(dir)}, true
		}
	}
	month := filepath.Dir(dir)
	year := filepath.Dir(month)
	ymd := filepath.Base(year) + "-" + filepath.Base(month) + "-" + name
	if len(ymd) == 10 && scan.DateFolderRe.MatchString(ymd) {
		if _, err := time.Parse("2006-01-02", ymd); err == nil {
			return dateFolder{day: ymd, slashed: true, parent: filepath.Dir(year)}, true
		}
	}
	return dateFolder{}, false
}

// refileCand is one library file the scan dates.
type refileCand struct {
	e      cache.DatedEntry
	folder dateFolder
	loose  bool
	group  string    // pairKey
	own    time.Time // its date by the import's rule
	byFile bool      // own is the file time, not a capture date
}

// scanRefile dates every file in a date folder (and, when looseRoot is set,
// every loose video with its pair) and plans the moves. Dates come from the
// media_date cache, probing and persisting it once per file version (U-14).
func (v *OrganizeView) scanRefile(ctx context.Context, cancel context.CancelFunc, idx *cache.Index, looseRoot string) {
	proc, end := v.scope.beginProc(ctx, ProcOrganize, "Re-file: scan", cancel, "Dating library files…", nil)
	defer end()

	entries, err := idx.ListMediaDates()
	if err != nil {
		v.finishScan(ctx, nil, 0, err)
		return
	}
	var cands []*refileCand
	looseGroups := map[string]bool{}
	for _, e := range entries {
		if e.Type == scan.TypeUnknown {
			continue
		}
		g := pairKey(e.Path, filepath.Base(e.Path))
		if f, ok := parseDateFolder(e.Path); ok {
			cands = append(cands, &refileCand{e: e, folder: f, group: g})
		} else if looseRoot != "" && e.Type == scan.TypeVideo {
			looseGroups[g] = true
		}
	}
	// A loose video brings its pair along (a live photo's HEIC).
	if len(looseGroups) > 0 {
		for _, e := range entries {
			g := pairKey(e.Path, filepath.Base(e.Path))
			if looseGroups[g] && e.Type != scan.TypeUnknown {
				cands = append(cands, &refileCand{e: e, loose: true, group: g})
			}
		}
	}
	v.setProgress(0, int64(len(cands)))
	v.setStatus(fmt.Sprintf("Dating %d files in date folders…", len(cands)))

	workpool.RunIndexed(ctx, len(cands), scan.ExiftoolPoolSize(), func(i int) {
		proc.Wait()
		if ctx.Err() != nil {
			return
		}
		c := cands[i]
		// The cached media_date is keyed to the file's size/mtime
		// (ReconcileBatch NULLs it on change), so a hit is fresh and spares
		// the exiftool round trip; a miss is probed once and persisted.
		meta := c.e.MediaDate
		if !c.e.HasMediaDate {
			var cacheable bool
			meta, cacheable = mediaDateProber(c.e.Path)
			// A failed read is used for this scan only (it is the file
			// time, so the file is never moved) and probed again next time.
			if cacheable {
				_ = idx.SetProbedMediaDate(c.e.Path, meta)
			}
		}
		c.own, c.byFile = refileDate(meta, c.e.ModTime)
		v.bumpProgress()
	})
	if ctx.Err() != nil {
		v.finishScan(ctx, nil, 0, nil)
		return
	}
	plan, fileTime := planRefile(cands, looseRoot)
	v.finishScan(ctx, plan, fileTime, nil)
}

// refileDate applies the import's dating rule to a library file: the capture
// date, unless the file time is more than scan.MtimeOlderMargin older (import
// would have filed it by the file time). byFile reports a date that is only
// the file time — no capture date, or an older file time (GetMediaDate falls
// back to the mtime when the metadata holds no date).
func refileDate(meta, mtime time.Time) (own time.Time, byFile bool) {
	if meta.Sub(mtime) > scan.MtimeOlderMargin {
		return mtime, true
	}
	return meta, meta.Unix() == mtime.Unix()
}

// planRefile turns dated files into the groups to move, in path order, and
// counts the files left in place because only their file time dates them.
func planRefile(cands []*refileCand, looseRoot string) ([]*refileGroup, int) {
	groups := map[string][]*refileCand{}
	var order []string
	for _, c := range cands {
		if _, ok := groups[c.group]; !ok {
			order = append(order, c.group)
		}
		groups[c.group] = append(groups[c.group], c)
	}
	slices.Sort(order)
	day := func(t time.Time) string { return t.Format("2006-01-02") }
	var plan []*refileGroup
	fileTime := 0
	for _, k := range order {
		members := groups[k]
		slices.SortFunc(members, func(a, b *refileCand) int { return cmp.Compare(a.e.Path, b.e.Path) })
		loose := members[0].loose
		folder := members[0].folder
		if !loose && len(members) > 1 {
			// IMP-15: a RAW whose own capture day disagrees with the folder
			// while a same-named photo's matches it was filed under another
			// camera's date. It moves alone.
			matched := slices.ContainsFunc(members, func(m *refileCand) bool {
				return m.e.Type != scan.TypeRAW && !m.byFile && day(m.own) == folder.day
			})
			if matched {
				var rest []*refileCand
				for _, m := range members {
					if m.e.Type == scan.TypeRAW && !m.byFile && day(m.own) != folder.day {
						plan = append(plan, &refileGroup{Paths: []string{m.e.Path}, DestDir: folder.dest(m.own), Date: m.own, Kind: refileRawPair})
						continue
					}
					rest = append(rest, m)
				}
				members = rest
			}
		}
		// The group files by its oldest date, as import does (foldDates).
		oldest := members[0]
		for _, m := range members[1:] {
			if m.own.Before(oldest.own) {
				oldest = m
			}
		}
		if !loose && day(oldest.own) == folder.day {
			continue
		}
		if oldest.byFile {
			fileTime += len(members)
			continue
		}
		g := &refileGroup{Date: oldest.own, Kind: refileMisdated, DestDir: folder.dest(oldest.own)}
		if loose {
			g.Kind, g.DestDir = refileLoose, filepath.Join(looseRoot, day(oldest.own))
		}
		for _, m := range members {
			g.Paths = append(g.Paths, m.e.Path)
		}
		plan = append(plan, g)
	}
	for _, g := range plan {
		g.include.Value = true
	}
	return plan, fileTime
}

// finishScan publishes a scan pass's plan and status line.
func (v *OrganizeView) finishScan(ctx context.Context, plan []*refileGroup, fileTime int, err error) {
	v.mu.Lock()
	if v.rescanPending {
		// The options changed while this pass ran: discard its plan and
		// start over with them, without a window where the stale plan
		// could be applied (IM-4).
		v.scanning = false
		v.scanCancel = nil
		start := v.startScanLocked()
		v.mu.Unlock()
		if start != nil {
			start()
		}
		return
	}
	defer v.mu.Unlock()
	v.plan = plan
	v.fileTime = fileTime
	v.scanning = false
	v.scanCancel = nil
	files := 0
	for _, g := range plan {
		files += len(g.Paths)
	}
	switch {
	case err != nil:
		v.statusMsg = "Scan failed: " + err.Error()
	case ctx.Err() != nil:
		v.statusMsg = "Scan cancelled."
	case len(plan) == 0:
		v.statusMsg = "Every file is in the right date folder."
	default:
		v.statusMsg = fmt.Sprintf("%d files in %d groups are in the wrong date folder. Untick any you want to keep where they are.", files, len(plan))
	}
	if fileTime > 0 && err == nil && ctx.Err() == nil {
		v.statusMsg += fmt.Sprintf(" %d files have no capture date (only a file time) and are left in place.", fileTime)
	}
	if v.invalidate != nil {
		v.invalidate()
	}
}

// startRefile moves the ticked groups of the plan.
func (v *OrganizeView) startRefile() {
	v.mu.Lock()
	if v.running || v.scanning || len(v.plan) == 0 {
		v.mu.Unlock()
		return
	}
	var groups []*refileGroup
	files := 0
	for _, g := range v.plan {
		if g.include.Value {
			groups = append(groups, g)
			files += len(g.Paths)
		}
	}
	if len(groups) == 0 {
		v.mu.Unlock()
		return
	}
	v.running = true
	ctx, cancel := context.WithCancel(context.Background())
	v.moveCancel = cancel
	v.mu.Unlock()

	v.progress.set(0, int64(files))

	go func() {
		defer cancel()
		proc, end := v.scope.beginProc(ctx, ProcOrganize, "Re-file: move", cancel, fmt.Sprintf("Moving %d files…", files), nil)
		proc.SetTotal(int64(files))
		var res refileResult
		defer func() {
			v.mu.Lock()
			v.running = false
			v.moveCancel = nil
			v.mu.Unlock()
			end()
			// One refresh at the end (not per file): the index rows were already
			// relocated in lockstep with each rename by applyMove, so a single
			// coalesced repaint surfaces the whole batch. Skipped when nothing
			// moved so a cancelled/no-op pass doesn't churn the grid.
			if res.moved > 0 && v.refreshActive != nil {
				v.refreshActive()
			}
			if v.invalidate != nil {
				v.invalidate()
			}
		}()

		names := make(filedNames)
		for _, g := range groups {
			proc.Wait()
			if ctx.Err() != nil {
				v.appendLog("Re-filing cancelled.")
				v.setStatus("Cancelled.")
				// break, not return, so the deferred end-of-pass refresh still
				// surfaces the files that were moved before the cancel.
				break
			}
			v.refileGroup(g, names, &res)
		}
		if len(res.twins) > 0 && v.resolveTwins != nil {
			v.resolveTwins(res.twins)
		}

		v.mu.Lock()
		// Preserve the "Cancelled." status set above; only declare completion
		// when the pass ran to the end.
		if ctx.Err() == nil {
			v.statusMsg = organizeSummary(res.moved, len(res.twins), res.errs, res.warns)
		}
		v.plan = nil
		v.mu.Unlock()
	}()
}

// refileResult tallies a move pass.
type refileResult struct {
	moved, errs, warns int
	twins              []DupResolution
}

// refileGroup moves one group into its target folder under one shared
// collision suffix (IMP-10). A member identical to a file already there is
// trashed instead (resolveTwins), never moved next to it as a _1 copy.
func (v *OrganizeView) refileGroup(g *refileGroup, names filedNames, res *refileResult) {
	if err := os.MkdirAll(g.DestDir, 0o755); err != nil {
		v.appendLog(fmt.Sprintf("[ERROR] mkdir %s: %v", g.DestDir, err))
		res.errs += len(g.Paths)
		for range g.Paths {
			v.bumpProgress()
		}
		return
	}
	var toMove []toFile
	for _, p := range g.Paths {
		base := filepath.Base(p)
		kind, twin, err := findFiledTwin(p, g.DestDir, base, names)
		switch {
		case err != nil:
			v.appendLog(fmt.Sprintf("[ERROR] Move %s: %v", base, err))
			res.errs++
			v.bumpProgress()
		case kind == twinSelf:
			v.bumpProgress()
		case kind == twinCopy && v.resolveTwins != nil:
			res.twins = append(res.twins, DupResolution{Keep: twin, Drop: []string{p}})
			v.appendLog(fmt.Sprintf("[TRASH] %s is identical to %s: moved to the trash (favorite and face names kept on %s)", p, twin, filepath.Base(twin)))
			v.bumpProgress()
		case kind == twinCopy:
			v.appendLog(fmt.Sprintf("[SKIP] %s is identical to %s: left in place", p, twin))
			v.bumpProgress()
		default:
			toMove = append(toMove, toFile{it: fileItem{path: p}, destDir: g.DestDir, baseName: base})
		}
	}
	n := groupSuffix(toMove)
	for _, tf := range toMove {
		// Claim the first free name from the group's suffix on, never
		// replacing an existing file (U-18). The move stays within the
		// library, so it is a rename.
		dest, err := fsutil.RenameUnique(tf.it.path, func(k int) string {
			return fsutil.SuffixName(tf.destDir, tf.baseName, n+k)
		})
		if err != nil {
			v.appendLog(fmt.Sprintf("[ERROR] Move %s: %v", tf.baseName, err))
			res.errs++
			v.bumpProgress()
			continue
		}
		names.add(tf.destDir, filepath.Base(dest))
		// Relocate the index row + thumbnail so the grid resolves the entry
		// at its new path instead of showing a broken row and re-decoding the
		// thumbnail from scratch.
		if v.applyMove != nil {
			if err := v.applyMove(tf.it.path, dest); err != nil {
				v.appendLog(fmt.Sprintf("[WARN] Index update after moving %s: %v", tf.baseName, err))
				res.warns++
			}
		}
		res.moved++
		v.appendLog(fmt.Sprintf("[OK] Moved %s -> %s", tf.it.path, dest))
		v.bumpProgress()
	}
}

// organizeSummary is the status line for a move pass that ran to the end.
// Failures are logged per file; the summary makes sure they aren't hidden
// behind a plain "complete".
func organizeSummary(moved, trashed, errs, warns int) string {
	s := fmt.Sprintf("Moved %d", moved)
	if trashed > 0 {
		s += fmt.Sprintf(" • %d duplicate(s) moved to the trash", trashed)
	}
	switch {
	case errs == 0 && warns == 0:
		return "Re-filing complete. " + s + "."
	case warns == 0:
		return fmt.Sprintf("Re-filing finished. %s • %d error(s) — see log.", s, errs)
	case errs == 0:
		return fmt.Sprintf("Re-filing finished. %s • %d warning(s) — see log.", s, warns)
	default:
		return fmt.Sprintf("Re-filing finished. %s • %d error(s) • %d warning(s) — see log.", s, errs, warns)
	}
}

// refileLabel is a preview row: what moves where, and why.
func refileLabel(g *refileGroup, root string) string {
	rel := func(p string) string {
		if r, err := filepath.Rel(root, p); err == nil && filepath.IsLocal(r) {
			return r
		}
		return p
	}
	from := rel(g.Paths[0])
	if len(g.Paths) > 1 {
		var bases []string
		for _, p := range g.Paths[1:] {
			bases = append(bases, filepath.Base(p))
		}
		from += " + " + strings.Join(bases, " + ")
	}
	why := "captured " + g.Date.Format("2006-01-02")
	switch g.Kind {
	case refileRawPair:
		why = "RAW from another camera, " + why
	case refileLoose:
		why = "loose video, " + why
	}
	return fmt.Sprintf("%s → %s/  (%s)", from, rel(g.DestDir), why)
}

func (v *OrganizeView) Layout(gtx layout.Context, th *Theme, root string) layout.Dimensions {
	v.log.drain()

	if v.closeBtn.Clicked(gtx) {
		v.Close()
	}
	if v.cancelBtn.Clicked(gtx) {
		v.mu.Lock()
		// Cancel whichever pass is actually in flight. The scan and move keep
		// separate cancel funcs, so cancelling one never aborts the other.
		if v.scanning && v.scanCancel != nil {
			v.rescanPending = false
			v.scanCancel()
		} else if v.running && v.moveCancel != nil {
			v.moveCancel()
		}
		v.mu.Unlock()
	}
	if v.organizeBtn.Clicked(gtx) {
		v.startRefile()
	}
	if v.looseCheck.Update(gtx) {
		v.setLooseVideos(v.looseCheck.Value)
	}

	progressDone, progressMax := v.progress.load()
	logVisible := v.log.lines()
	v.mu.Lock()
	statusMsg := v.statusMsg
	scanning := v.scanning
	running := v.running
	plan := v.plan
	v.mu.Unlock()
	ticked := 0
	for _, g := range plan {
		if g.include.Value {
			ticked += len(g.Paths)
		}
	}

	// Background.
	drawBackground(gtx, th.Background)

	pad := layout.Inset{Top: unit.Dp(12), Bottom: unit.Dp(12), Left: unit.Dp(12), Right: unit.Dp(12)}
	return pad.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				title := material.H6(th.Theme, "Re-file by date")
				title.Color = th.Foreground
				return title.Layout(gtx)
			}),
			layout.Rigid(layout.Spacer{Height: unit.Dp(8)}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				lbl := material.Label(th.Theme, unit.Sp(14), statusMsg)
				lbl.Color = th.Foreground
				return lbl.Layout(gtx)
			}),
			layout.Rigid(layout.Spacer{Height: unit.Dp(8)}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				if v.looseTarget == nil || running {
					return layout.Dimensions{}
				}
				return checkbox(th, &v.looseCheck, "Also file loose videos (outside any date folder) into the Outbox")(gtx)
			}),
			layout.Rigid(layout.Spacer{Height: unit.Dp(8)}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				if scanning || running {
					return layoutProgressBar(gtx, th, progressDone, progressMax, unit.Dp(6))
				}
				return layout.Dimensions{}
			}),
			layout.Rigid(layout.Spacer{Height: unit.Dp(8)}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return layout.Flex{Axis: layout.Horizontal}.Layout(gtx,
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						if scanning || running {
							return material.Button(th.Theme, &v.cancelBtn, "Cancel").Layout(gtx)
						}
						return material.Button(th.Theme, &v.closeBtn, "Close").Layout(gtx)
					}),
					layout.Rigid(layout.Spacer{Width: unit.Dp(8)}.Layout),
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						if scanning || running || ticked == 0 {
							return layout.Dimensions{}
						}
						return material.Button(th.Theme, &v.organizeBtn, fmt.Sprintf("Move %d Files", ticked)).Layout(gtx)
					}),
				)
			}),
			layout.Rigid(layout.Spacer{Height: unit.Dp(12)}.Layout),
			// The preview: one row per group, each with its own opt-out.
			layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
				if len(plan) == 0 || running {
					return layout.Dimensions{Size: gtx.Constraints.Min}
				}
				return material.List(th.Theme, &v.planList).Layout(gtx, len(plan), func(gtx layout.Context, i int) layout.Dimensions {
					return checkbox(th, &plan[i].include, refileLabel(plan[i], root))(gtx)
				})
			}),
			layout.Rigid(layout.Spacer{Height: unit.Dp(12)}.Layout),
			layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
				return v.layoutLog(gtx, th, logVisible, unit.Sp(12))
			}),
		)
	})
}
