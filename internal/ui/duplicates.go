package ui

import (
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"log"
	"os"
	"sync"
	"time"
	"unicode/utf8"

	"gioui.org/io/pointer"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/op/clip"
	"gioui.org/op/paint"
	"gioui.org/unit"
	"gioui.org/widget"
	"gioui.org/widget/material"

	"github.com/dns/photo-viewer/internal/cache"
	"github.com/dns/photo-viewer/internal/format"
)

// DuplicatesView is the modal "find duplicates" overlay. Open is true while
// the view should be drawn over the rest of the UI.
type DuplicatesView struct {
	Open    bool
	OnClose func()

	idx    *cache.Index
	store  *cache.ThumbStore
	thumbs *thumbCache

	// resolver keeps each group's first entry (FindDuplicates ranks the
	// copy to keep first), carries its favorite and face names over and
	// trashes the rest in one batch (Controller.ResolveDuplicates, LIB-05).
	// Nil falls back to removeOne per copy so tests can exercise the view
	// without a Controller.
	resolver func(sets []DupResolution)
	// removeEntries is the index-side bulk removal used by pruneMissing to
	// drop vanished rows in one transaction. Nil falls back to
	// idx.RemoveEntries; tests swap it in to count how many batches a prune
	// actually issues (U3-05).
	removeEntries func(paths []string) error

	mu      sync.Mutex
	hashing bool
	// gen is bumped by startHash on every fresh pass. The background
	// hashAndScan goroutine captures the value at launch and drops any state
	// write once d.gen no longer matches — so a pass that Rescan superseded
	// (its ctx cancelled) can't clobber the new pass's state during teardown
	// (e.g. writing "Error: context canceled" / hashing=false over it).
	gen       int
	done      int
	total     int
	groups    []cache.DuplicateGroup
	selected  int
	statusMsg string

	// haveResult is true while groups holds a finished pass's result. Show
	// reuses it instead of re-hashing (B-8) as long as the index generation
	// is still resultGen (a Rebuild bumps it). Once the view has stayed
	// closed for resultTTL the result is released (ML-49), so the next Show
	// hashes again.
	haveResult   bool
	resultGen    uint64
	releaseTimer *time.Timer
	resultTTL    time.Duration // 0 = dupResultTTL; tests shorten it

	cancel context.CancelFunc

	closeBtn      widget.Clickable
	rescanBtn     widget.Clickable
	acceptAllBtn  widget.Clickable
	confirmAllBtn widget.Clickable
	deleteBtn     widget.Clickable
	confirmBtn    widget.Clickable
	cancelBtn     widget.Clickable
	confirming    bool
	confirmingAll bool
	// confirmKeep is the KEEP path of the group the pending confirmation
	// was armed for: deleteNewer only executes for that same group (UV-2).
	confirmKeep string
	// resumeAt is where j/k pick the selection up again after a delete
	// cleared it (a delete leaves nothing selected so a held Enter cannot
	// arm and trash the next group, UV-2).
	resumeAt    int
	groupList   widget.List
	detailList  widget.List
	groupClicks []*widget.Clickable

	invalidate func()

	// scope owns the registry pointer and the live-Process slot published to the
	// process bar for the hashing pass; the gen guard below feeds its keep()
	// check so a Rescan-superseded pass can't claim or clear it (see taskui.go).
	scope procScope
}

// NewDuplicatesView wires the view to the index/store/thumb cache and an
// invalidate callback used to wake the Gio frame loop from background
// goroutines.
func NewDuplicatesView(idx *cache.Index, store *cache.ThumbStore, thumbs *thumbCache, invalidate func()) *DuplicatesView {
	d := &DuplicatesView{idx: idx, store: store, thumbs: thumbs, invalidate: invalidate, selected: -1}
	d.scope.mu = &d.mu
	d.groupList.Axis = layout.Vertical
	d.detailList.Axis = layout.Vertical
	return d
}

// SetProcessRegistry wires the hashing pass into the main-screen
// process bar so the user can pause / resume / cancel without keeping
// the modal open.
func (d *DuplicatesView) SetProcessRegistry(r *ProcessRegistry) { d.scope.reg = r }

// SetResolver wires the bulk resolve callback (Controller.ResolveDuplicates):
// one in-memory patch and one index transaction for a whole "Delete all
// duplicates", with favorites and face names carried to the kept copy.
func (d *DuplicatesView) SetResolver(f func(sets []DupResolution)) { d.resolver = f }

// removeOne removes path with a direct unlink, then drops the index row and
// forgets the thumb. Returns true when the on-disk operation succeeded (or
// the file was already gone) so the caller can keep the entry out of
// pruneMissing's "live" list.
func (d *DuplicatesView) removeOne(path string) bool {
	err := os.Remove(path)
	_ = d.idx.RemoveEntry(path)
	if d.store != nil {
		d.store.Forget(cache.ThumbIDFor(path))
	}
	if err != nil && !os.IsNotExist(err) {
		return false
	}
	return true
}

// dupResultTTL is how long a finished result is kept while the view is
// closed (after Close, or after a pass finishes behind a closed view)
// before it is released.
const dupResultTTL = 2 * time.Minute

// Show opens the overlay. If a hashing pass is already running (because a
// previous Close just hid the window) the live state is preserved so the
// user can keep watching its progress. A finished result that has not been
// released yet, and whose index generation still matches, is shown again
// without re-hashing (B-8). Otherwise a fresh pass kicks off.
func (d *DuplicatesView) Show() {
	d.mu.Lock()
	if d.hashing || (d.haveResult && d.idx.Generation() == d.resultGen) {
		d.Open = true
		d.stopReleaseLocked()
		reuse := !d.hashing
		gen := d.gen
		groups := d.groups
		d.mu.Unlock()
		if reuse {
			// Files may have been trashed, moved or re-filed since the pass
			// finished, and the index generation only moves on a Rebuild:
			// re-check the kept result off the UI goroutine so a group whose
			// keeper is gone is not resolved against it (UV-1).
			go d.revalidate(gen, groups)
		}
		return
	}
	d.mu.Unlock()
	d.startHash()
}

// revalidate re-runs pruneMissing over a reused result of pass gen and drops
// the copies that are gone from the groups the view currently shows (patched
// through applyDeletion, so a delete made meanwhile is not undone).
func (d *DuplicatesView) revalidate(gen int, groups []cache.DuplicateGroup) {
	alive := make(map[string]bool)
	for _, g := range d.pruneMissing(groups) {
		for _, e := range g.Entries {
			alive[e.Path] = true
		}
	}
	var missing []string
	for _, g := range groups {
		for _, e := range g.Entries {
			if !alive[e.Path] {
				missing = append(missing, e.Path)
			}
		}
	}
	if len(missing) == 0 {
		return
	}
	d.mu.Lock()
	if d.gen != gen || d.hashing {
		d.mu.Unlock()
		return
	}
	d.confirming = false
	d.confirmingAll = false
	d.mu.Unlock()
	d.applyDeletion(missing)
}

// armReleaseLocked schedules the release of pass gen's result once the view
// has stayed closed for resultTTL. d.mu must be held.
func (d *DuplicatesView) armReleaseLocked(gen int) {
	d.stopReleaseLocked()
	if !d.haveResult && len(d.groups) == 0 {
		return
	}
	ttl := d.resultTTL
	if ttl <= 0 {
		ttl = dupResultTTL
	}
	d.releaseTimer = time.AfterFunc(ttl, func() {
		d.mu.Lock()
		if d.gen == gen && !d.Open && !d.hashing {
			d.releaseLocked()
		}
		d.mu.Unlock()
	})
}

func (d *DuplicatesView) stopReleaseLocked() {
	if d.releaseTimer != nil {
		d.releaseTimer.Stop()
		d.releaseTimer = nil
	}
}

// releaseLocked drops the kept result (ML-49). d.mu must be held.
func (d *DuplicatesView) releaseLocked() {
	d.groups = nil
	d.haveResult = false
	d.selected = -1
	d.confirming = false
	d.confirmingAll = false
	d.statusMsg = ""
	d.releaseTimer = nil
}

// Rescan cancels any in-flight pass and restarts hashing from scratch. Bound
// to the Rescan button, which is only useful once the user wants to discard
// the current results.
func (d *DuplicatesView) Rescan() {
	d.mu.Lock()
	if d.cancel != nil {
		d.cancel()
		d.cancel = nil
	}
	d.mu.Unlock()
	d.startHash()
}

// startHash resets duplicate state and launches a fresh hashAndScan goroutine.
func (d *DuplicatesView) startHash() {
	d.mu.Lock()
	d.stopReleaseLocked()
	d.Open = true
	d.groups = nil
	d.haveResult = false
	d.selected = -1
	d.resumeAt = 0
	d.hashing = true
	d.done = 0
	d.total = 0
	d.confirming = false
	d.confirmingAll = false
	d.statusMsg = "Hashing files…"
	// Bump the generation before launching so any still-winding-down
	// goroutine from a prior pass (one Rescan just cancelled) recognises
	// itself as stale and drops its terminal writes instead of overwriting
	// this fresh "Hashing…" state. See hashAndScan's gen checks.
	d.gen++
	gen := d.gen
	ctx, cancel := context.WithCancel(context.Background())
	d.cancel = cancel
	d.mu.Unlock()
	go func() {
		defer cancel()
		d.hashAndScan(ctx, gen, cancel)
	}()
}

// Close hides the overlay. A hashing pass that is still running is left
// running in the background so the user can reopen the overlay later to see
// the result without restarting the work. A finished result is kept for
// resultTTL so a quick reopen shows it, then released (ML-49). The row
// Clickables are UI-goroutine state that Layout rebuilds lazily, so they
// are dropped right away.
func (d *DuplicatesView) Close() {
	d.mu.Lock()
	d.Open = false
	if !d.hashing {
		d.armReleaseLocked(d.gen)
	}
	d.mu.Unlock()
	clear(d.groupClicks)
	d.groupClicks = nil
	if d.OnClose != nil {
		d.OnClose()
	}
}

func (d *DuplicatesView) hashAndScan(ctx context.Context, gen int, cancel context.CancelFunc) {
	// Publish to the main-screen process bar so the user can pause /
	// resume / cancel without keeping the modal open. The row cancels this
	// pass's own ctx, not whatever d.cancel holds by the time it is clicked:
	// after a Rescan the old row is still on screen until EnsureHashes
	// unwinds, and its Cancel must not stop the new pass (U6-14).
	//
	// Only claim the shared proc slot if we're still the current pass — a
	// superseded goroutine must not overwrite the live pass's proc, nor nil
	// it out on the way down (that's why the end func's keep is gen-gated too).
	keep := func() bool { return d.gen == gen }
	proc, end := d.scope.beginProc(ctx, ProcDuplicates, "Duplicates", cancel, "Hashing files…", keep)
	defer end()

	err := d.idx.EnsureHashes(ctx, func(done, total int) {
		d.mu.Lock()
		// Drop progress writes from a superseded pass: a Rescan bumps d.gen
		// and starts a new goroutine, but this (old) EnsureHashes may still
		// emit a few progress ticks while tearing down. Writing them would
		// stomp the new pass's freshly-published state. Our own proc updates
		// below stay unconditional — that Process belongs to this goroutine.
		if d.gen == gen {
			d.done = done
			d.total = total
			if total > 0 {
				d.statusMsg = fmt.Sprintf("Hashing %d / %d", done, total)
			} else {
				d.statusMsg = "Nothing to hash"
			}
		}
		d.mu.Unlock()
		if proc != nil {
			// EnsureHashes fires this callback once per hashed candidate — a
			// storm on a large library. proc.SetDone routes through the
			// registry's ~30Hz coalescer (with a trailing flush that still
			// lands the final 100%), so we drop the per-candidate direct
			// d.invalidate() that used to peg a core here. The terminal
			// results below still repaint immediately via d.invalidate().
			proc.SetTotal(int64(total))
			proc.SetDone(int64(done))
		} else if d.invalidate != nil {
			d.invalidate()
		}
	}, func() {
		proc.Wait()
	})
	if err != nil {
		// The error branch runs *before* the ctx.Err() check below, so a
		// Rescan-cancelled pass returns here with "context canceled". Gate the
		// write on gen: otherwise this stale teardown overwrites the new
		// pass's status/hashing flag — the Rescan-clobber bug.
		d.mu.Lock()
		if d.gen == gen {
			d.statusMsg = dupStatusForErr(err)
			d.hashing = false
		}
		d.mu.Unlock()
		if d.invalidate != nil {
			d.invalidate()
		}
		return
	}
	if ctx.Err() != nil {
		return
	}
	idxGen := d.idx.Generation()
	groups := d.pruneMissing(d.idx.FindDuplicates())
	d.mu.Lock()
	// Publish results only if we're still the current pass.
	if d.gen == gen {
		d.hashing = false
		d.groups = groups
		d.haveResult = true
		d.resultGen = idxGen
		d.statusMsg = fmt.Sprintf("%d duplicate group(s)", len(groups))
		if !d.Open {
			// Finished behind a closed view: keep it for a reopen, but
			// not for the rest of the session (ML-49).
			d.armReleaseLocked(gen)
		}
	}
	d.mu.Unlock()
	if d.invalidate != nil {
		d.invalidate()
	}
}

// dupStatusForErr formats the status line shown when the hash pass ends with
// err. A pass cancelled through its own context is an expected outcome (the
// user pressed Cancel or Rescan), so it reads as "Cancelled." rather than the
// alarming bare "Error: context canceled"; every other error keeps the Error:
// prefix.
func dupStatusForErr(err error) string {
	if errors.Is(err, context.Canceled) {
		return "Cancelled."
	}
	return "Error: " + err.Error()
}

// pruneMissing stats every entry in groups, drops vanished paths from the
// index (and forgets their thumbnails), and returns only groups that still
// have at least two surviving copies. This is what prevents phantom groups
// composed of stale rows from sticking around after files are deleted or
// moved outside the app.
//
// The vanished rows are collected across every group and dropped with a
// single batched RemoveEntries transaction instead of one commit per vanished
// file (U3-05), so pruning a large stale result set costs one round-trip.
func (d *DuplicatesView) pruneMissing(groups []cache.DuplicateGroup) []cache.DuplicateGroup {
	remove := d.idx.RemoveEntries
	if d.removeEntries != nil {
		remove = d.removeEntries
	}
	var gone []string
	out := make([]cache.DuplicateGroup, 0, len(groups))
	for _, g := range groups {
		live := make([]cache.Entry, 0, len(g.Entries))
		for _, e := range g.Entries {
			_, err := os.Stat(e.Path)
			if err == nil {
				live = append(live, e)
				continue
			}
			if os.IsNotExist(err) {
				gone = append(gone, e.Path)
				if d.store != nil {
					d.store.Forget(cache.ThumbIDFor(e.Path))
				}
				continue
			}
			// Permission errors, transient I/O, etc — keep the entry so a
			// real duplicate isn't hidden behind a flaky filesystem.
			live = append(live, e)
		}
		if len(live) >= 2 {
			g.Entries = live
			out = append(out, g)
		}
	}
	if len(gone) > 0 {
		if err := remove(gone); err != nil {
			log.Printf("duplicates: prune %d missing row(s): %v", len(gone), err)
		}
	}
	return out
}

// CancelConfirm clears the pending delete confirmation if any. Returns true
// when it actually consumed a confirm prompt — handleKeys uses this to keep
// Esc from closing the whole modal while a confirm is up.
func (d *DuplicatesView) CancelConfirm() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.confirming && !d.confirmingAll {
		return false
	}
	d.confirming = false
	d.confirmingAll = false
	return true
}

// Move adjusts the keyboard selection by delta and clamps to bounds. Returns
// true if the selection changed. Used by j/k navigation in the modal.
func (d *DuplicatesView) Move(delta int) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	n := len(d.groups)
	if n == 0 {
		return false
	}
	old := d.selected
	if old < 0 {
		// After a delete resumeAt is the group that slid into the deleted
		// one's row: j lands on it, k on the one above.
		d.selected = d.resumeAt
		if delta < 0 {
			d.selected--
		}
	} else {
		d.selected += delta
	}
	d.selected = min(max(d.selected, 0), n-1)
	if d.selected != old {
		d.confirming = false
		// Keep the selected row visible. Snap First if the selection moved
		// outside the currently laid-out window.
		first := d.groupList.Position.First
		count := d.groupList.Position.Count
		if d.selected < first || (count > 0 && d.selected >= first+count) {
			d.groupList.Position.First = d.selected
			d.groupList.Position.Offset = 0
		}
		return true
	}
	return false
}

// Activate is the Enter handler for the modal. First press arms the delete
// confirmation; the second press executes it.
func (d *DuplicatesView) Activate() {
	d.mu.Lock()
	if d.selected < 0 || d.selected >= len(d.groups) {
		d.mu.Unlock()
		return
	}
	g := d.groups[d.selected]
	if len(g.Entries) < 2 {
		d.mu.Unlock()
		return
	}
	if d.confirming {
		d.mu.Unlock()
		d.deleteNewer()
		return
	}
	d.armConfirmLocked()
	d.mu.Unlock()
}

// armConfirmLocked arms the delete confirmation for the selected group and
// remembers which group it was armed for. d.mu must be held.
func (d *DuplicatesView) armConfirmLocked() {
	if d.selected < 0 || d.selected >= len(d.groups) || len(d.groups[d.selected].Entries) == 0 {
		return
	}
	d.confirming = true
	d.confirmKeep = d.groups[d.selected].Entries[0].Path
}

// deleteNewer removes every entry in the selected group except the copy to
// keep (Entries[0], see cache.FindDuplicates).
func (d *DuplicatesView) deleteNewer() {
	d.mu.Lock()
	if d.selected < 0 || d.selected >= len(d.groups) {
		d.mu.Unlock()
		return
	}
	g := d.groups[d.selected]
	armed := d.confirming && len(g.Entries) > 0 && g.Entries[0].Path == d.confirmKeep
	d.confirming = false
	d.confirmKeep = ""
	if !armed {
		// The confirmation was not armed for this group (the selection
		// moved, or the result changed under it): never trash unreviewed
		// copies (UV-2).
		d.mu.Unlock()
		return
	}
	// Leave nothing selected: a held or repeated Enter must not arm and
	// then trash the group that slides under the selection (UV-2).
	d.resumeAt = d.selected
	d.selected = -1
	d.mu.Unlock()
	if len(g.Entries) < 2 {
		return
	}
	set := resolutionFor(g)
	paths := set.Drop
	d.removeBatch([]DupResolution{set})
	// Patch the in-memory groups directly instead of re-querying
	// FindDuplicates. The controller does the actual index DELETE on a
	// background goroutine, so an immediate re-query races ahead of it and
	// re-materialises this just-resolved group as a "phantom" from rows that
	// aren't gone yet. We already know exactly which paths we removed, so
	// drop them locally; a real re-query only happens on explicit Rescan.
	d.applyDeletion(paths)
}

// applyDeletion removes the given paths from the in-memory duplicate groups,
// drops any group that falls below two surviving copies, clamps the selection,
// and republishes under the view mutex. This is the race-free alternative to
// re-running FindDuplicates right after a delete: the real index/filesystem
// removal happens asynchronously in the controller, so a re-query could still
// observe the just-deleted rows and rebuild a phantom group. Patching what we
// already know to be gone closes that window entirely.
func (d *DuplicatesView) applyDeletion(paths []string) {
	if len(paths) == 0 {
		return
	}
	deleted := make(map[string]bool, len(paths))
	for _, p := range paths {
		deleted[p] = true
	}
	d.mu.Lock()
	// Fresh backing arrays throughout — Layout snapshots d.groups (and each
	// group's Entries) under the mutex and then reads them lock-free, so a
	// prior frame may still hold the old headers. Never mutate in place.
	next := make([]cache.DuplicateGroup, 0, len(d.groups))
	for _, g := range d.groups {
		kept := make([]cache.Entry, 0, len(g.Entries))
		for _, e := range g.Entries {
			if deleted[e.Path] {
				continue
			}
			kept = append(kept, e)
		}
		// A set that drops to a single (or zero) surviving copy is no longer
		// a duplicate group — leaving it would show as a 1-item phantom.
		if len(kept) >= 2 {
			g.Entries = kept
			next = append(next, g)
		}
	}
	d.groups = next
	d.statusMsg = fmt.Sprintf("%d duplicate group(s)", len(next))
	if d.selected >= len(next) {
		d.selected = -1
	}
	d.mu.Unlock()
	if d.invalidate != nil {
		d.invalidate()
	}
}

// deleteAllNewer removes every entry in every group except the copy to keep.
func (d *DuplicatesView) deleteAllNewer() {
	d.mu.Lock()
	groups := d.groups
	d.confirmingAll = false
	d.mu.Unlock()

	var sets []DupResolution
	var paths []string
	for _, g := range groups {
		if len(g.Entries) < 2 {
			continue
		}
		set := resolutionFor(g)
		sets = append(sets, set)
		paths = append(paths, set.Drop...)
	}
	d.removeBatch(sets)
	// In-memory patch rather than a re-query — see deleteNewer/applyDeletion.
	// Removing every newer copy drops each group to its single oldest member,
	// so applyDeletion empties the list; a fresh scan only runs on Rescan.
	d.applyDeletion(paths)
}

// resolutionFor keeps a group's first entry and drops the rest.
func resolutionFor(g cache.DuplicateGroup) DupResolution {
	set := DupResolution{Keep: g.Entries[0].Path}
	for _, e := range g.Entries[1:] {
		set.Drop = append(set.Drop, e.Path)
	}
	return set
}

// removeBatch routes through the resolver when wired so the Controller can
// do one in-memory patch + one index transaction; falls back to per-item
// removeOne otherwise (tests and standalone use of the view).
func (d *DuplicatesView) removeBatch(sets []DupResolution) {
	if len(sets) == 0 {
		return
	}
	if d.resolver != nil {
		d.resolver(sets)
		return
	}
	for _, set := range sets {
		for _, p := range set.Drop {
			d.removeOne(p)
		}
	}
}

// Layout draws the modal over the supplied constraints.
func (d *DuplicatesView) Layout(gtx layout.Context, th *Theme) layout.Dimensions {
	if d.closeBtn.Clicked(gtx) {
		d.Close()
		// Drawing on would rebuild the row Clickables Close just dropped.
		return layout.Dimensions{}
	}
	if d.rescanBtn.Clicked(gtx) {
		d.Rescan()
	}
	if d.deleteBtn.Clicked(gtx) {
		d.mu.Lock()
		d.armConfirmLocked()
		d.mu.Unlock()
	}
	if d.cancelBtn.Clicked(gtx) {
		d.mu.Lock()
		d.confirming = false
		d.confirmingAll = false
		d.mu.Unlock()
	}
	if d.confirmBtn.Clicked(gtx) {
		d.deleteNewer()
	}
	if d.acceptAllBtn.Clicked(gtx) {
		d.mu.Lock()
		d.confirmingAll = true
		d.mu.Unlock()
	}
	if d.confirmAllBtn.Clicked(gtx) {
		d.deleteAllNewer()
	}

	d.mu.Lock()
	groups := d.groups
	selected := d.selected
	statusMsg := d.statusMsg
	hashing := d.hashing
	done := d.done
	total := d.total
	confirmingAll := d.confirmingAll
	d.mu.Unlock()

	if cap(d.groupClicks) < len(groups) {
		d.groupClicks = make([]*widget.Clickable, len(groups))
	} else {
		d.groupClicks = d.groupClicks[:len(groups)]
	}
	for i := range groups {
		if d.groupClicks[i] == nil {
			d.groupClicks[i] = &widget.Clickable{}
		}
	}
	// Only rows laid out last frame can have received a click, so drain just
	// that window (+1 for a partly visible trailing row) instead of every
	// group's Clickable each frame (U4-13). With thousands of groups the old
	// full sweep burned a gesture update per row per frame.
	first := max(d.groupList.Position.First, 0)
	last := min(first+d.groupList.Position.Count+1, len(d.groupClicks))
	for i := first; i < last; i++ {
		c := d.groupClicks[i]
		if c.Clicked(gtx) {
			d.mu.Lock()
			if d.selected != i {
				d.confirming = false
			}
			d.selected = i
			d.mu.Unlock()
			selected = i
		}
	}

	// Background fill.
	drawBackground(gtx, th.Background)

	pad := layout.Inset{Top: unit.Dp(12), Bottom: unit.Dp(12), Left: unit.Dp(12), Right: unit.Dp(12)}
	return pad.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				title := material.H6(th.Theme, "Duplicates")
				title.Color = th.Foreground
				return title.Layout(gtx)
			}),
			layout.Rigid(layout.Spacer{Height: unit.Dp(6)}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				lbl := material.Label(th.Theme, unit.Sp(13), statusMsg)
				lbl.Color = th.Foreground
				return lbl.Layout(gtx)
			}),
			layout.Rigid(layout.Spacer{Height: unit.Dp(8)}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				if confirmingAll {
					lbl := material.Label(th.Theme, unit.Sp(13), "Move every extra copy to the trash? Each group keeps the copy marked KEEP (in its correct date folder, without a _N suffix, favorited or named, then oldest); favorites and face names move to it.")
					lbl.Color = color.NRGBA{R: 0xc0, G: 0x40, B: 0x40, A: 0xff}
					lbl.Font.Weight = 700
					yes := material.Button(th.Theme, &d.confirmAllBtn, "Yes, Trash All")
					yes.Background = color.NRGBA{R: 0xc0, G: 0x40, B: 0x40, A: 0xff}
					no := material.Button(th.Theme, &d.cancelBtn, "Cancel")
					return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
						layout.Rigid(lbl.Layout),
						layout.Rigid(layout.Spacer{Width: unit.Dp(12)}.Layout),
						layout.Rigid(yes.Layout),
						layout.Rigid(layout.Spacer{Width: unit.Dp(8)}.Layout),
						layout.Rigid(no.Layout),
					)
				}

				close := material.Button(th.Theme, &d.closeBtn, "Close (esc)")
				rescan := material.Button(th.Theme, &d.rescanBtn, "Rescan")
				return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
					layout.Rigid(close.Layout),
					layout.Rigid(layout.Spacer{Width: unit.Dp(8)}.Layout),
					layout.Rigid(rescan.Layout),
					layout.Rigid(layout.Spacer{Width: unit.Dp(8)}.Layout),
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						if len(groups) == 0 {
							return layout.Dimensions{}
						}
						return material.Button(th.Theme, &d.acceptAllBtn, "Delete All Duplicates").Layout(gtx)
					}),
				)
			}),
			layout.Rigid(layout.Spacer{Height: unit.Dp(10)}.Layout),
			layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
				if hashing {
					return d.layoutProgress(gtx, th, done, total)
				}
				return d.layoutSplit(gtx, th, groups, selected)
			}),
		)
	})
}

func (d *DuplicatesView) layoutProgress(gtx layout.Context, th *Theme, done, total int) layout.Dimensions {
	// Center the progress display vertically inside the available space —
	// the modal flex makes this a Flexed(1) child, so the parent gives us
	// the full remaining column. Without explicit centering the bar lands
	// at the very top and looks like a stray thin line.
	return layout.Center.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
		gtx.Constraints.Max.X = gtx.Dp(unit.Dp(420))
		gtx.Constraints.Min = image.Point{}
		return layout.Flex{Axis: layout.Vertical, Alignment: layout.Middle}.Layout(gtx,
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				lbl := material.H6(th.Theme, "Hashing files…")
				lbl.Color = th.Foreground
				lbl.Alignment = 0
				return lbl.Layout(gtx)
			}),
			layout.Rigid(layout.Spacer{Height: unit.Dp(10)}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return layoutProgressBar(gtx, th, int64(done), int64(total), unit.Dp(14))
			}),
			layout.Rigid(layout.Spacer{Height: unit.Dp(8)}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				var msg string
				if total <= 0 {
					msg = "Preparing…"
				} else {
					pct := min(int(float32(done)/float32(total)*100), 100)
					msg = fmt.Sprintf("%d / %d  (%d%%)", done, total, pct)
				}
				lbl := material.Label(th.Theme, unit.Sp(13), msg)
				lbl.Color = th.Foreground
				return lbl.Layout(gtx)
			}),
		)
	})
}

func (d *DuplicatesView) layoutSplit(gtx layout.Context, th *Theme, groups []cache.DuplicateGroup, selected int) layout.Dimensions {
	totalW := gtx.Constraints.Max.X
	totalH := gtx.Constraints.Max.Y
	listW := totalW * 35 / 100
	gap := gtx.Dp(unit.Dp(8))
	listW = min(max(listW, gtx.Dp(unit.Dp(260))), totalW-gap)
	rightW := totalW - listW - gap

	// Left list
	{
		gtx2 := gtx
		gtx2.Constraints = layout.Exact(image.Pt(listW, totalH))
		d.groupList.Layout(gtx2, len(groups), func(gtx layout.Context, i int) layout.Dimensions {
			return d.layoutGroupRow(gtx, th, groups[i], i == selected, d.groupClicks[i])
		})
	}

	// Right detail
	{
		gtx2 := gtx
		gtx2.Constraints = layout.Exact(image.Pt(rightW, totalH))
		stack := op.Offset(image.Pt(listW+gap, 0)).Push(gtx.Ops)
		d.detailList.Layout(gtx2, 1, func(gtx layout.Context, _ int) layout.Dimensions {
			return d.layoutDetail(gtx, th, groups, selected)
		})
		stack.Pop()
	}

	return layout.Dimensions{Size: image.Pt(totalW, totalH)}
}

func (d *DuplicatesView) layoutGroupRow(gtx layout.Context, th *Theme, g cache.DuplicateGroup, active bool, click *widget.Clickable) layout.Dimensions {
	const thumbDp = 48
	thumbPx := gtx.Dp(unit.Dp(thumbDp))
	rowPad := layout.Inset{Top: unit.Dp(6), Bottom: unit.Dp(6), Left: unit.Dp(8), Right: unit.Dp(8)}

	return click.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
		macro := op.Record(gtx.Ops)
		dims := rowPad.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
			return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return d.layoutThumbBox(gtx, th, g.Entries[0], thumbPx)
				}),
				layout.Rigid(layout.Spacer{Width: unit.Dp(8)}.Layout),
				layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
					var size int64
					if len(g.Entries) > 0 {
						size = g.Entries[0].Size
					}
					return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
						layout.Rigid(func(gtx layout.Context) layout.Dimensions {
							lbl := material.Label(th.Theme, unit.Sp(13), fmt.Sprintf("%d copies — %s each", len(g.Entries), format.Bytes(size)))
							lbl.Color = th.Foreground
							lbl.MaxLines = 1
							lbl.Font.Weight = 600
							return lbl.Layout(gtx)
						}),
						layout.Rigid(func(gtx layout.Context) layout.Dimensions {
							name := ""
							if len(g.Entries) > 0 {
								name = shortPath(g.Entries[0].Path)
							}
							lbl := material.Label(th.Theme, unit.Sp(11), name)
							lbl.Color = th.Foreground
							lbl.MaxLines = 1
							return lbl.Layout(gtx)
						}),
					)
				}),
			)
		})
		textCall := macro.Stop()

		w := gtx.Constraints.Max.X
		h := dims.Size.Y
		bg := image.Rect(0, 0, w, h)
		clipArea := clip.Rect(bg).Push(gtx.Ops)
		col := th.Background
		if active {
			col = th.SelectionBG
		}
		paint.ColorOp{Color: col}.Add(gtx.Ops)
		paint.PaintOp{}.Add(gtx.Ops)
		textCall.Add(gtx.Ops)
		pointer.CursorPointer.Add(gtx.Ops)
		clipArea.Pop()
		return layout.Dimensions{Size: image.Pt(w, h)}
	})
}

func (d *DuplicatesView) layoutDetail(gtx layout.Context, th *Theme, groups []cache.DuplicateGroup, selected int) layout.Dimensions {
	if selected < 0 || selected >= len(groups) {
		lbl := material.Label(th.Theme, unit.Sp(13), "Select a group on the left to view details.")
		lbl.Color = th.Foreground
		return lbl.Layout(gtx)
	}
	g := groups[selected]

	d.mu.Lock()
	confirming := d.confirming
	d.mu.Unlock()

	thumbPx := gtx.Dp(unit.Dp(180))
	rows := make([]layout.FlexChild, 0, len(g.Entries)+6)

	header := fmt.Sprintf("%d copies — %s each", len(g.Entries), format.Bytes(g.Entries[0].Size))
	rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
		lbl := material.Label(th.Theme, unit.Sp(14), header)
		lbl.Color = th.Foreground
		lbl.Font.Weight = 600
		return lbl.Layout(gtx)
	}))
	rows = append(rows, layout.Rigid(layout.Spacer{Height: unit.Dp(10)}.Layout))

	for i, e := range g.Entries {
		entry := e
		isOldest := i == 0
		rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return d.layoutEntryCard(gtx, th, entry, isOldest, thumbPx)
		}))
		rows = append(rows, layout.Rigid(layout.Spacer{Height: unit.Dp(8)}.Layout))
	}

	rows = append(rows, layout.Rigid(layout.Spacer{Height: unit.Dp(6)}.Layout))
	if confirming {
		newer := len(g.Entries) - 1
		rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			lbl := material.Label(th.Theme, unit.Sp(13),
				fmt.Sprintf("Move %d copies to the trash? The copy marked KEEP stays, with their favorite and face names.", newer))
			lbl.Color = th.Foreground
			lbl.Font.Weight = 600
			return lbl.Layout(gtx)
		}))
		rows = append(rows, layout.Rigid(layout.Spacer{Height: unit.Dp(6)}.Layout))
		rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			confirm := material.Button(th.Theme, &d.confirmBtn, fmt.Sprintf("Yes, delete %d", newer))
			confirm.Background = color.NRGBA{R: 0xc0, G: 0x40, B: 0x40, A: 0xff}
			cancel := material.Button(th.Theme, &d.cancelBtn, "Cancel")
			return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
				layout.Rigid(confirm.Layout),
				layout.Rigid(layout.Spacer{Width: unit.Dp(8)}.Layout),
				layout.Rigid(cancel.Layout),
			)
		}))
	} else if len(g.Entries) >= 2 {
		rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			btn := material.Button(th.Theme, &d.deleteBtn, fmt.Sprintf("Delete %d copies (keep marked)", len(g.Entries)-1))
			return btn.Layout(gtx)
		}))
	}

	return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)
}

// layoutEntryCard draws a single duplicate-entry row with thumbnail, path,
// mtime, and a "KEEP" tag on the copy to keep (Entries[0]).
func (d *DuplicatesView) layoutEntryCard(gtx layout.Context, th *Theme, e cache.Entry, oldest bool, thumbPx int) layout.Dimensions {
	pad := layout.Inset{Top: unit.Dp(6), Bottom: unit.Dp(6), Left: unit.Dp(8), Right: unit.Dp(8)}
	macro := op.Record(gtx.Ops)
	dims := pad.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
		return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Start}.Layout(gtx,
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return d.layoutThumbBox(gtx, th, e, thumbPx)
			}),
			layout.Rigid(layout.Spacer{Width: unit.Dp(12)}.Layout),
			layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
				return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								tag := "NEWER"
								col := color.NRGBA{R: 0xb0, G: 0x60, B: 0x40, A: 0xff}
								if oldest {
									tag = "KEEP"
									col = color.NRGBA{R: 0x40, G: 0x90, B: 0x50, A: 0xff}
								}
								return drawTagPill(gtx, th, tag, col)
							}),
							layout.Rigid(layout.Spacer{Width: unit.Dp(8)}.Layout),
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								lbl := material.Label(th.Theme, unit.Sp(12), e.ModTime.Format("2006-01-02 15:04:05"))
								lbl.Color = th.Foreground
								return lbl.Layout(gtx)
							}),
						)
					}),
					layout.Rigid(layout.Spacer{Height: unit.Dp(4)}.Layout),
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						lbl := material.Label(th.Theme, unit.Sp(12), e.Path)
						lbl.Color = th.Foreground
						lbl.MaxLines = 3
						return lbl.Layout(gtx)
					}),
				)
			}),
		)
	})
	call := macro.Stop()

	w := gtx.Constraints.Max.X
	h := dims.Size.Y
	rect := image.Rect(0, 0, w, h)
	ca := clip.Rect(rect).Push(gtx.Ops)
	bg := th.CellBG
	if oldest {
		bg = th.SelectionBG
	}
	paint.ColorOp{Color: bg}.Add(gtx.Ops)
	paint.PaintOp{}.Add(gtx.Ops)
	call.Add(gtx.Ops)
	ca.Pop()
	return layout.Dimensions{Size: image.Pt(w, h)}
}

// layoutThumbBox paints a fixed-size thumbnail box for entry e, falling back
// to a placeholder rectangle while the decode is pending or unavailable.
func (d *DuplicatesView) layoutThumbBox(gtx layout.Context, th *Theme, e cache.Entry, sizePx int) layout.Dimensions {
	rect := image.Rect(0, 0, sizePx, sizePx)
	paint.FillShape(gtx.Ops, th.CellBG, clip.Rect(rect).Op())
	if d.thumbs != nil {
		if img, sz, ok := d.thumbs.Get(e); ok {
			drawFitted(gtx, img, sz, rect)
		}
	}
	return layout.Dimensions{Size: image.Pt(sizePx, sizePx)}
}

// drawTagPill draws a small colored rectangle with white text inside —
// used for the KEEP / NEWER labels on duplicate entries.
func drawTagPill(gtx layout.Context, th *Theme, text string, bg color.NRGBA) layout.Dimensions {
	pad := layout.Inset{Top: unit.Dp(2), Bottom: unit.Dp(2), Left: unit.Dp(6), Right: unit.Dp(6)}
	macro := op.Record(gtx.Ops)
	dims := pad.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
		lbl := material.Label(th.Theme, unit.Sp(11), text)
		lbl.Color = color.NRGBA{R: 0xff, G: 0xff, B: 0xff, A: 0xff}
		lbl.Font.Weight = 700
		return lbl.Layout(gtx)
	})
	call := macro.Stop()
	rect := image.Rect(0, 0, dims.Size.X, dims.Size.Y)
	ca := clip.Rect(rect).Push(gtx.Ops)
	paint.ColorOp{Color: bg}.Add(gtx.Ops)
	paint.PaintOp{}.Add(gtx.Ops)
	call.Add(gtx.Ops)
	ca.Pop()
	return dims
}

// shortPath keeps a long path readable by trimming it to its trailing ~47 bytes,
// cut on a rune boundary and prefixed with an ellipsis; shorter paths pass
// through unchanged.
func shortPath(p string) string {
	if len(p) <= 48 {
		return p
	}
	// Keep (about) the last 47 bytes plus a leading ellipsis, cutting on a
	// rune boundary so a multi-byte name never renders as U+FFFD (U6-B5).
	cut := len(p) - 47
	for cut < len(p) && !utf8.RuneStart(p[cut]) {
		cut++
	}
	return "…" + p[cut:]
}
