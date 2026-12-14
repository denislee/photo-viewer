package ui

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"gioui.org/layout"
	"gioui.org/unit"
	"gioui.org/widget"
	"gioui.org/widget/material"

	"github.com/dns/photo-viewer/internal/cache"
	"github.com/dns/photo-viewer/internal/format"
	"github.com/dns/photo-viewer/internal/fsutil"
	"github.com/dns/photo-viewer/internal/scan"
	"github.com/dns/photo-viewer/internal/workpool"
)

// Date probe and rewrite used by processBatch, indirected so tests can stub exiftool.
var (
	importDateProber   = scan.GetOldestMediaDate
	importSetMediaDate = scan.SetMediaDate
	// syncDir fsyncs a directory so its entries are durable; indirected so
	// tests can count Inbox fsyncs.
	syncDir = fsutil.SyncDir
	// sameContentFn is the byte-by-byte duplicate check; indirected so tests
	// can count full reads (OPT-11).
	sameContentFn = fsutil.SameContent
	// freeSpaceFn reports a filesystem's free and total bytes (IMP-23);
	// indirected so tests can fake a full disk.
	freeSpaceFn = fsutil.FreeSpace
	// verifyCopyFn re-reads a copy before its source is deleted (SAFE-01);
	// indirected so tests can fake a bad copy.
	verifyCopyFn = fsutil.VerifyCopy
)

// indexFlushEvery is how often a running import hands what it has filed so
// far to the indexer (OPT-14). A var so tests can flush after every unit.
var indexFlushEvery = 30 * time.Second

// mountDeviceFn / unmountDeviceFn are the udisksctl calls the device picker
// makes, and mountAsRootFn / unmountAsRootFn the sudo fallback for a device
// polkit will not mount without an administrator; indirected so tests can
// stub them.
var (
	mountDeviceFn   = mountDevice
	unmountDeviceFn = unmountDevice
	mountAsRootFn   = mountDeviceAsRoot
	unmountAsRootFn = unmountDeviceAsRoot
)

// stopper is the part of *time.Timer the unmount retry uses.
type stopper interface{ Stop() bool }

// importNow and unmountRetryAfterFn are the clock of the unmount retry
// (ML-56); tests swap in a fake one.
var (
	importNow           = time.Now
	unmountRetryAfterFn = func(d time.Duration, f func()) stopper { return time.AfterFunc(d, f) }
)

// inboxProbe reports whether the Inbox holds at least one importable file,
// indirected so tests can stall the probe.
var inboxProbe = inboxHasFiles

// ImportView is the modal "import media" overlay. It runs in three phases:
//   - phase 1: extract and file each user-supplied ZIP, one at a time
//   - phase 2: process anything currently in the inbox, one folder per batch
//   - phase 3: walk each user-supplied directory; copy and process each
//     subdirectory as its own batch.
//
// File-dialog gaps are filled with text inputs since Gio has no native
// folder/file picker.
type ImportView struct {
	Open    bool
	OnClose func()
	// OnFiled, when set, hands what the import filed to the indexer, on the
	// import goroutine. The window wires it to Controller.IndexImported so the
	// new photos appear without a manual rescan (I-03 step 4). dirs are the
	// date folders filed into since the last call, so only those are
	// re-indexed (OPT-07); dates maps each filed path to the capture date the
	// import read, so the index caches it as media_date (OPT-14). It runs
	// every indexFlushEvery while the import files (final=false), and once
	// more when an import that filed anything ends (final=true). Set once,
	// before the first Show.
	OnFiled func(outboxDir string, dirs []string, dates map[string]time.Time, final bool)

	// LibraryTwins, when set, lists the indexed library files of one size,
	// or nil when outboxDir is outside the library. The duplicate check uses
	// it to find a copy filed anywhere in the library, not only in the
	// destination date folder (IMP-21). Set once, before the first Show.
	LibraryTwins func(outboxDir string, size int64) []cache.SizedPath

	// Shared task plumbing (taskui.go): mu, statusMsg, log, progress, scope, invalidate, logList.
	taskView

	// spaceMsg is the Outbox's free space line shown in the dialog, "" when
	// unknown (IMP-23). Guarded by mu.
	spaceMsg string

	importDirs  []string
	zipFiles    []string
	statMoved   atomic.Int64
	statSkipped atomic.Int64
	statErrors  atomic.Int64
	running     bool
	starting    bool // a Start click's background inbox probe is in flight.
	// startAborted: Close ran while that probe was in flight, so the click
	// must not start the import when it returns (IM-5).
	startAborted bool
	finished     bool // at least one import has completed since the overlay opened
	deleteSource bool
	cancelImport context.CancelFunc
	// runDone is closed once the running import's cleanup (unmounts, final
	// OnFiled) has finished; nil before the first Start. Shutdown waits on
	// it. Guarded by mu.
	runDone chan struct{}
	// filedDirs is the set of Outbox date folders the running import filed
	// into since the last OnFiled call (OPT-07); filedDates the capture date
	// of each file filed since (OPT-14); lastFlush when OnFiled last ran.
	// Guarded by mu.
	filedDirs  map[string]bool
	filedDates map[string]time.Time
	lastFlush  time.Time

	// Per-run options read from the config by runImport; only the import
	// goroutine touches them.
	verifyTwins  bool // byte-compare every duplicate, even when the source is kept (OPT-11)
	verifyCopies bool // re-read a cross-device copy before deleting its source (SAFE-01)

	// showGen invalidates a background importDirsProblem check started by
	// Show: a newer Show (or one with dirs unset) must not be overwritten by
	// an older check landing late (U5-08). Guarded by mu.
	showGen int

	// Device picker state. sdShown toggles the inline device list under the
	// add row; sdDevices is the last lsblk snapshot; sdError surfaces a
	// detection or mount failure. sdMounts records devices we mounted
	// ourselves so they can be unmounted automatically when the import
	// finishes (or the overlay is closed). sdAuthDev is the device waiting for
	// an administrator password (polkit refused to mount it), nil otherwise.
	sdShown    bool
	sdDevices  []removableDevice
	sdError    string
	sdScanning bool
	sdBusyDev  string // device path currently being mounted, "" otherwise
	sdMounts   []sdMount
	sdBtns     []widget.Clickable
	sdAuthDev  *removableDevice

	// Mount lifecycle (ML-56, B-5), guarded by mu. mountOps counts the
	// mounts and releases in flight, so Shutdown can wait for them;
	// mountOpsIdle is closed when it drops to zero. opsCtx parents every
	// mount/unmount attempt and is cancelled when Shutdown's deadline passes.
	// shutDown is set when Shutdown starts (no new mounts, no retry timer);
	// shutDrained once it has taken the final sdMounts, after which a release
	// that fails abandons the mount (password wiped) instead of requeueing
	// it. retryTimer is the backoff retry of releases that failed.
	mountOps     int
	mountOpsIdle chan struct{}
	opsCtx       context.Context
	opsCancel    context.CancelFunc
	shutDown     bool
	shutDrained  bool
	retryTimer   stopper

	// UI state.
	closeBtn      widget.Clickable
	startBtn      widget.Clickable
	cancelBtn     widget.Clickable
	addDirBtn     widget.Clickable
	addZipBtn     widget.Clickable
	addSDBtn      widget.Clickable
	sdRefreshBtn  widget.Clickable
	sdHideBtn     widget.Clickable
	sdAuthBtn     widget.Clickable
	sdAuthCancel  widget.Clickable
	sdPassEditor  widget.Editor
	deleteCheck   widget.Bool
	addPathEditor widget.Editor
}

// sdMount tracks a device that the import view mounted itself. After the
// import completes (or the user closes the overlay) the mount is released —
// via udisksctl, or via sudo with the password it was mounted with (auth) —
// so the user can safely pull the card.
type sdMount struct {
	DevicePath string
	MountPath  string    // where it is mounted: the import source it backs
	auth       *rootAuth // non-nil when mounted with sudo
	tries      int       // failed unmount attempts so far (maxUnmountTries)
	failedAt   time.Time // first failed unmount (unmountPasswordDeadline)
}

// NewImportView wires the import overlay.
func NewImportView(invalidate func()) *ImportView {
	v := &ImportView{}
	v.initTaskView(invalidate)
	v.addPathEditor.SingleLine = true
	v.addPathEditor.Submit = true
	v.sdPassEditor.SingleLine = true
	v.sdPassEditor.Submit = true
	v.sdPassEditor.Mask = '•'
	return v
}

// Show opens the overlay. If an import is already running (because a
// previous Close just hid the window) the existing state — log, progress
// counters, SD mounts — is preserved so the user can keep watching it.
// Otherwise state is reset and the inbox/outbox status line refreshed from
// config. The per-run counters are not reset here: they keep showing the last
// run's totals until the next Start (resetStats in startImport).
func (v *ImportView) Show() {
	v.mu.Lock()
	if v.running {
		v.Open = true
		v.mu.Unlock()
		return
	}
	v.Open = true
	v.importDirs = nil
	v.zipFiles = nil
	v.log.reset()
	v.progress.reset()
	v.finished = false
	v.sdShown = false
	v.sdDevices = nil
	v.sdError = ""
	v.sdScanning = false
	v.sdBusyDev = ""
	v.sdAuthDev = nil
	// Nothing should be left here (Close and the run's cleanup release their
	// mounts), but a mount that landed after the overlay closed must still be
	// released rather than forgotten (IMP-18).
	stale := v.sdMounts
	v.sdMounts = nil
	v.sdBtns = nil
	if len(stale) > 0 {
		v.goUnmountAllLocked(stale)
	}
	cfg := GetConfig()
	v.deleteCheck.Value = cfg.ImportDeleteSource
	v.deleteSource = v.deleteCheck.Value
	// Invalidate any check a previous Show started, even when this one will
	// not launch a new one (dirs unset), so a late EvalSymlinks can't replace
	// the synchronous "Set InboxDir…" message below.
	v.showGen++
	gen := v.showGen
	if cfg.InboxDir == "" || cfg.OutboxDir == "" {
		v.statusMsg = "Set InboxDir and OutboxDir in " + configPath() + " before importing."
		v.spaceMsg = ""
		v.mu.Unlock()
		return
	}
	// importDirsProblem resolves symlinks (EvalSymlinks) and can block on an
	// autofs mount or a spun-down disk, so it must not run on the frame
	// goroutine (U5-08). Show the checking line now and let the result land
	// asynchronously if this show is still the current one.
	inbox, outbox := cfg.InboxDir, cfg.OutboxDir
	v.statusMsg = "Checking import folders…"
	v.mu.Unlock()
	go func() {
		p := importDirsProblem(inbox, outbox)
		v.mu.Lock()
		if v.Open && v.showGen == gen && !v.running {
			if p != "" {
				v.statusMsg = p + " Fix it in Settings before importing."
			} else {
				v.statusMsg = fmt.Sprintf("Inbox: %s   Outbox: %s", inbox, outbox)
			}
		}
		v.mu.Unlock()
		if p == "" {
			v.refreshSpace(outbox)
		} else {
			v.refreshSpace("") // a bad Outbox has no line, not a stale one
		}
		if v.invalidate != nil {
			v.invalidate()
		}
	}()
}

// ShowForDevice opens the overlay and queues the given removable device as
// the sole import source, optionally toggling "delete source after import"
// to the requested value. Used by the SD-card prompt to skip the manual
// "click Devices → click device" dance.
func (v *ImportView) ShowForDevice(dev removableDevice, deleteSource bool) {
	v.Show()
	v.mu.Lock()
	// The prompt's choice applies to this run only: it is not saved as the
	// Delete source default, so the next import (a NAS folder, say) still
	// starts from the setting the user picked in Settings (IM-7). Ticking
	// the checkbox in the overlay is what saves it.
	v.deleteCheck.Value = deleteSource
	v.deleteSource = deleteSource
	v.mu.Unlock()
	go v.handleSDDeviceClick(dev)
}

// Close hides the overlay. If an import is currently running it keeps going
// in the background — the user can reopen the overlay via the toolbar to
// watch progress or cancel — and SD-card unmounts are deferred to the
// import's natural completion. When the overlay is closed without a running
// import, any mounts that the view itself created (e.g. the user added an
// SD card but never hit Start) are unmounted now so cards can be pulled.
func (v *ImportView) Close() {
	v.mu.Lock()
	running := v.running
	var mounts []sdMount
	if !running {
		mounts = v.sdMounts
		v.sdMounts = nil
	}
	// A Start whose probe is still in flight must not start the import
	// once it returns: the mounts it would read were just released (IM-5).
	if v.starting {
		v.startAborted = true
	}
	// Written under mu so Show's background dir check (which reads it under
	// mu) can't see a torn/stale value.
	v.Open = false
	// A password request dies with the overlay (ML-24): nothing waits for the
	// editor any more, so a typed but unsubmitted password must not stay in it.
	v.sdAuthDev = nil
	if len(mounts) > 0 {
		// Registered before mu is released, so a Shutdown racing this Close
		// waits for the release instead of missing it (B-5).
		v.goUnmountAllLocked(mounts)
	}
	v.mu.Unlock()
	v.clearPassword()
	if v.OnClose != nil {
		v.OnClose()
	}
}

// clearPassword empties the sudo password editor. Gio's editor keeps its text
// in a gap buffer (widget/buffer.go) that SetText does not zero, and every
// keystroke also passed through an immutable key.EditEvent string, so the
// typed bytes can linger on the heap until the GC reuses that memory: this
// only drops the live reference (ML-24). The submitted copy is held in a
// rootAuth, which is wiped explicitly. Call it on the UI goroutine only (the
// editor is not goroutine-safe).
func (v *ImportView) clearPassword() {
	if v.sdPassEditor.Len() > 0 {
		v.sdPassEditor.SetText("")
	}
}

// shutdownMountGrace is how long Shutdown still waits, after its deadline
// cancelled them, for in-flight mounts and releases to return.
const shutdownMountGrace = time.Second

// maxUnmountTries bounds how often a mount whose release failed is retried
// before the app gives up on it, wipes its password and logs the path for
// manual cleanup. The view retries on its own after unmountRetryDelays
// (ML-56); a Show, Close or run cleanup in between retries it too.
const maxUnmountTries = 4

// unmountRetryDelays[i] is the wait before retrying a mount that has failed
// i+1 times: 15 s, 2 min, 10 min, then the fourth failure abandons it.
var unmountRetryDelays = []time.Duration{15 * time.Second, 2 * time.Minute, 10 * time.Minute}

// unmountPasswordDeadline is the longest a failed mount keeps its sudo
// password, counted from its first failed release, whatever its try count
// (ML-56: ML-24 keeps the password only as long as the mount needs it).
const unmountPasswordDeadline = 15 * time.Minute

func unmountRetryDelay(tries int) time.Duration {
	return unmountRetryDelays[min(max(tries-1, 0), len(unmountRetryDelays)-1)]
}

// beginMountOpLocked registers a mount or release in flight (B-5) and
// returns the context its attempts derive from, plus whether Shutdown has
// already taken the final sdMounts. Every call must be paired with
// endMountOp. mu must be held.
func (v *ImportView) beginMountOpLocked() (context.Context, bool) {
	if v.opsCtx == nil {
		v.opsCtx, v.opsCancel = context.WithCancel(context.Background())
	}
	v.mountOps++
	return v.opsCtx, v.shutDrained
}

func (v *ImportView) beginMountOp() (context.Context, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.beginMountOpLocked()
}

func (v *ImportView) endMountOp() {
	v.mu.Lock()
	v.mountOps--
	if v.mountOps == 0 && v.mountOpsIdle != nil {
		close(v.mountOpsIdle)
		v.mountOpsIdle = nil
	}
	v.mu.Unlock()
}

// waitMountOps waits until no mount or release is in flight, or ctx ends.
// It reports whether they all finished.
func (v *ImportView) waitMountOps(ctx context.Context) bool {
	v.mu.Lock()
	if v.mountOps == 0 {
		v.mu.Unlock()
		return true
	}
	if v.mountOpsIdle == nil {
		v.mountOpsIdle = make(chan struct{})
	}
	idle := v.mountOpsIdle
	v.mu.Unlock()
	select {
	case <-idle:
		return true
	case <-ctx.Done():
		return false
	}
}

// unmountAll releases mounts, 30 s per mount. A mount whose release fails
// (busy, a wedged udisks) is put back on sdMounts with its password kept and
// retried on a backoff timer (ML-56), instead of leaving it mounted with a
// credential the app has already wiped (ML-25). After maxUnmountTries
// failures, or unmountPasswordDeadline, it is abandoned and its password
// wiped.
func (v *ImportView) unmountAll(mounts []sdMount) {
	ctx, down := v.beginMountOp()
	defer v.endMountOp()
	v.releaseMounts(ctx, mounts, down)
}

// goUnmountAllLocked is unmountAll on its own goroutine, registered with the
// in-flight count before it returns so Shutdown cannot miss it (B-5). mu
// must be held.
func (v *ImportView) goUnmountAllLocked(mounts []sdMount) {
	ctx, down := v.beginMountOpLocked()
	go func() {
		defer v.endMountOp()
		v.releaseMounts(ctx, mounts, down)
	}()
}

// releaseMounts is the body of unmountAll for an already registered op.
func (v *ImportView) releaseMounts(ctx context.Context, mounts []sdMount, down bool) {
	failed := v.unmountEach(ctx, mounts)
	if len(failed) == 0 {
		return
	}
	now := importNow()
	var requeue []sdMount
	for _, m := range failed {
		if down || m.tries >= maxUnmountTries || now.Sub(m.failedAt) >= unmountPasswordDeadline {
			v.abandonMount(m)
			continue
		}
		requeue = append(requeue, m)
	}
	if len(requeue) == 0 {
		return
	}
	v.mu.Lock()
	if v.shutDrained {
		// Shutdown no longer looks at sdMounts. (Before it drains, the
		// mount is requeued and Shutdown retries it once.)
		v.mu.Unlock()
		for _, m := range requeue {
			v.abandonMount(m)
		}
		return
	}
	v.sdMounts = append(v.sdMounts, requeue...)
	v.armUnmountRetryLocked()
	v.mu.Unlock()
}

// armUnmountRetryLocked schedules the next retry of the failed mounts on
// sdMounts, unless one is already scheduled. mu must be held.
func (v *ImportView) armUnmountRetryLocked() {
	if v.retryTimer != nil || v.shutDown {
		return
	}
	now := importNow()
	delay := time.Duration(-1)
	for _, m := range v.sdMounts {
		if m.tries == 0 {
			continue
		}
		d := unmountRetryDelay(m.tries)
		if left := m.failedAt.Add(unmountPasswordDeadline).Sub(now); left < d {
			d = max(left, 0)
		}
		if delay < 0 || d < delay {
			delay = d
		}
	}
	if delay < 0 {
		return
	}
	v.retryTimer = unmountRetryAfterFn(delay, v.retryUnmounts)
}

// retryUnmounts is the retry timer's callback: it takes every mount whose
// release already failed off sdMounts and tries again. No Show or Close is
// needed, so a password never outlives the retries (ML-56).
func (v *ImportView) retryUnmounts() {
	v.mu.Lock()
	v.retryTimer = nil
	if v.shutDown {
		v.mu.Unlock()
		return
	}
	// A failed mount whose path is listed as a source again (re-added, or
	// being read by a running import) is not due: it is a source mount once
	// more, released by that run's cleanup or by Close (IM-6). A closed,
	// idle overlay has no sources to protect.
	if v.Open || v.running {
		reclaimRetryMountsLocked(v.sdMounts, v.importDirs...)
	}
	var due, keep []sdMount
	for _, m := range v.sdMounts {
		if m.tries > 0 {
			due = append(due, m)
		} else {
			keep = append(keep, m)
		}
	}
	if len(due) == 0 {
		v.mu.Unlock()
		return
	}
	v.sdMounts = keep
	ctx, down := v.beginMountOpLocked()
	v.mu.Unlock()
	defer v.endMountOp()
	v.releaseMounts(ctx, due, down)
}

// unmountEach tries to release each mount once, each attempt bounded by 30 s
// and by parent, and returns the ones that failed with their try count
// bumped and their password intact. Released mounts have their password
// wiped.
func (v *ImportView) unmountEach(parent context.Context, mounts []sdMount) (failed []sdMount) {
	for _, m := range mounts {
		ctx, cancel := context.WithTimeout(parent, 30*time.Second)
		var err error
		if m.auth != nil {
			err = unmountAsRootFn(ctx, m.MountPath, m.auth.pw)
		} else {
			err = unmountDeviceFn(ctx, m.DevicePath)
		}
		cancel()
		if err != nil {
			m.tries++
			if m.failedAt.IsZero() {
				m.failedAt = importNow()
			}
			v.appendLog("[WARN] Could not unmount " + m.DevicePath + ": " + err.Error())
			failed = append(failed, m)
			continue
		}
		if m.auth != nil {
			m.auth.wipe()
		}
		v.appendLog("Unmounted " + m.DevicePath + ".")
	}
	return failed
}

// abandonMount gives up on releasing m: its password is wiped and the mount
// point logged so the user can unmount it by hand.
func (v *ImportView) abandonMount(m sdMount) {
	if m.auth != nil {
		m.auth.wipe()
	}
	msg := fmt.Sprintf("%s is still mounted at %s: unmount it by hand (umount %q).", m.DevicePath, m.MountPath, m.MountPath)
	log.Printf("import: %s", msg)
	v.appendLog("[WARN] " + msg)
}

// Shutdown is the window's DestroyEvent hook (ML-25): it cancels a running
// import, waits for its cleanup (which releases the mounts it read from), then
// releases every mount the view still holds — all within timeout. A mount
// that cannot be released in time has its password wiped and its path logged.
//
// It also waits for mounts still being released by Close's goroutine or
// still being mounted by mountAndAdd (B-5), and its deadline bounds them:
// when it passes, opsCtx is cancelled, which cuts every attempt's own 30 s
// context short.
func (v *ImportView) Shutdown(timeout time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	v.mu.Lock()
	v.Open = false
	v.sdAuthDev = nil
	v.shutDown = true
	if v.retryTimer != nil {
		v.retryTimer.Stop()
		v.retryTimer = nil
	}
	if v.opsCtx == nil {
		v.opsCtx, v.opsCancel = context.WithCancel(context.Background())
	}
	opsCancel := v.opsCancel
	stop, done := v.cancelImport, v.runDone
	running := v.running
	v.mu.Unlock()
	defer opsCancel()
	stopOps := context.AfterFunc(ctx, opsCancel)
	defer stopOps()
	if running && stop != nil {
		stop()
	}
	if running && done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			log.Printf("import: exiting with the import still running")
		}
	}
	if !v.waitMountOps(ctx) {
		// The deadline cancelled opsCtx: the attempts' tools are being
		// killed, so they return (and abandon their mounts) promptly.
		grace, cancelGrace := context.WithTimeout(context.Background(), shutdownMountGrace)
		if !v.waitMountOps(grace) {
			log.Printf("import: exiting with a mount or unmount still in flight")
		}
		cancelGrace()
	}
	v.mu.Lock()
	mounts := v.sdMounts
	v.sdMounts = nil
	v.shutDrained = true
	v.mu.Unlock()
	for _, m := range v.unmountEach(ctx, mounts) {
		v.abandonMount(m)
	}
}

// refreshSDDevices runs lsblk and updates the picker state. Safe to call from
// any goroutine; the UI redraws once the result lands.
func (v *ImportView) refreshSDDevices() {
	v.mu.Lock()
	if v.sdScanning {
		v.mu.Unlock()
		return
	}
	v.sdScanning = true
	v.sdError = ""
	v.mu.Unlock()
	if v.invalidate != nil {
		v.invalidate()
	}
	devices, err := listMountableDevices()
	v.mu.Lock()
	v.sdScanning = false
	if err != nil {
		v.sdError = err.Error()
		v.sdDevices = nil
	} else {
		v.sdError = ""
		v.sdDevices = devices
	}
	v.mu.Unlock()
	if v.invalidate != nil {
		v.invalidate()
	}
}

// handleSDDeviceClick mounts the selected device (if not already mounted) and
// adds the mount path to importDirs. Devices we mounted ourselves are tracked
// in sdMounts so they get unmounted after the import finishes. When polkit
// refuses the mount the picker asks for an administrator password instead.
func (v *ImportView) handleSDDeviceClick(dev removableDevice) { v.mountAndAdd(dev, nil) }

// mountAndAdd is handleSDDeviceClick with an optional sudo password: nil
// mounts through udisks, non-nil through sudo. The password is kept (for the
// unmount) only when the mount succeeds, and wiped otherwise.
func (v *ImportView) mountAndAdd(dev removableDevice, password []byte) {
	auth := &rootAuth{pw: password}
	v.mu.Lock()
	// Registered so Shutdown waits for a mount in flight and releases it,
	// instead of exiting with the card mounted (B-5).
	opsCtx, _ := v.beginMountOpLocked()
	defer v.endMountOp()
	if v.sdBusyDev != "" || v.shutDown {
		v.mu.Unlock()
		auth.wipe()
		return
	}
	v.sdBusyDev = dev.Path
	v.sdError = ""
	v.sdAuthDev = nil
	v.mu.Unlock()
	if v.invalidate != nil {
		v.invalidate()
	}

	mountPath := dev.Mountpoint
	mountedByUs := false
	if mountPath == "" {
		ctx, cancel := context.WithTimeout(opsCtx, 30*time.Second)
		var path string
		var err error
		if password != nil {
			path, err = mountAsRootFn(ctx, dev, password)
		} else {
			path, err = mountDeviceFn(ctx, dev.Path)
		}
		cancel()
		if err != nil {
			auth.wipe()
			needsAuth := errors.Is(err, errMountNeedsAuth) || errors.Is(err, errBadPassword)
			v.mu.Lock()
			v.sdBusyDev = ""
			v.sdError = err.Error()
			if needsAuth {
				// Open the picker too: a card from the SD prompt
				// (ShowForDevice) gets here without it.
				d := dev
				v.sdAuthDev = &d
				v.sdShown = true
			}
			v.mu.Unlock()
			if needsAuth {
				v.appendLog(dev.Path + ": " + err.Error() + " — enter it above to mount with sudo.")
			} else {
				v.appendLog("[ERROR] Mount " + dev.Path + ": " + err.Error())
			}
			if v.invalidate != nil {
				v.invalidate()
			}
			return
		}
		mountPath = path
		mountedByUs = true
		how := ""
		if password != nil {
			how = " (with sudo)"
		}
		v.appendLog("Mounted " + dev.Path + " at " + mountPath + how + ".")
	} else {
		v.appendLog("Using already-mounted " + dev.Path + " at " + mountPath + ".")
	}

	m := sdMount{DevicePath: dev.Path, MountPath: mountPath}
	if mountedByUs && password != nil {
		m.auth = auth
	} else {
		auth.wipe()
	}
	v.mu.Lock()
	v.sdBusyDev = ""
	if mountedByUs && (v.shutDown || (!v.Open && !v.running)) {
		// The overlay was closed (or the app is exiting) while the mount was
		// in flight: Close / Shutdown has already released the mounts it knew
		// about, so release this one now instead of leaving the card mounted
		// (IMP-18, B-5).
		v.mu.Unlock()
		v.unmountAll([]sdMount{m})
		return
	}
	running := v.running
	already := slices.Contains(v.importDirs, mountPath)
	if !already {
		v.importDirs = append(v.importDirs, mountPath)
	}
	if mountedByUs {
		v.sdMounts = append(v.sdMounts, m)
	} else {
		// A card whose earlier release failed is still on sdMounts,
		// waiting for the retry timer: re-adding it makes it a source
		// again, so it must not be unmounted under the next run (IM-6).
		reclaimRetryMountsLocked(v.sdMounts, mountPath)
	}
	// Refresh the device's mount state in the picker.
	for i := range v.sdDevices {
		if v.sdDevices[i].Path == dev.Path {
			v.sdDevices[i].Mountpoint = mountPath
		}
	}
	v.mu.Unlock()
	if running && !already {
		// The running import walks the sources it snapshotted at Start, so
		// this card waits for the next one (IMP-07); it stays mounted until
		// then — the run's cleanup releases only the mounts it started with.
		v.appendLog("Queued " + mountPath + ": press Start again once the current import finishes.")
	}
	if v.invalidate != nil {
		v.invalidate()
	}
}

// Layout draws the overlay.
func (v *ImportView) Layout(gtx layout.Context, th *Theme) layout.Dimensions {
	v.log.drain()

	if v.closeBtn.Clicked(gtx) {
		v.Close()
	}
	if v.startBtn.Clicked(gtx) {
		v.onStartClicked()
	}
	if v.cancelBtn.Clicked(gtx) {
		v.mu.Lock()
		c := v.cancelImport
		v.mu.Unlock()
		if c != nil {
			c()
		}
	}
	if v.addDirBtn.Clicked(gtx) {
		if strings.TrimSpace(v.addPathEditor.Text()) != "" {
			v.commitAddPath(true)
		} else {
			go v.pickSources(true)
		}
	}
	if v.addZipBtn.Clicked(gtx) {
		if strings.TrimSpace(v.addPathEditor.Text()) != "" {
			v.commitAddPath(false)
		} else {
			go v.pickSources(false)
		}
	}
	if v.addSDBtn.Clicked(gtx) {
		v.mu.Lock()
		v.sdShown = true
		v.sdError = ""
		v.mu.Unlock()
		go v.refreshSDDevices()
	}
	if v.sdRefreshBtn.Clicked(gtx) {
		go v.refreshSDDevices()
	}
	if v.sdHideBtn.Clicked(gtx) {
		v.mu.Lock()
		v.sdShown = false
		v.sdAuthDev = nil
		v.mu.Unlock()
	}
	v.updateSDAuth(gtx)
	v.mu.Lock()
	devSnapshot := append([]removableDevice(nil), v.sdDevices...)
	if len(v.sdBtns) < len(devSnapshot) {
		v.sdBtns = append(v.sdBtns, make([]widget.Clickable, len(devSnapshot)-len(v.sdBtns))...)
	}
	v.mu.Unlock()
	for i := range devSnapshot {
		if v.sdBtns[i].Clicked(gtx) {
			dev := devSnapshot[i]
			go v.handleSDDeviceClick(dev)
		}
	}
	for {
		ev, ok := v.addPathEditor.Update(gtx)
		if !ok {
			break
		}
		if _, ok := ev.(widget.SubmitEvent); ok {
			text := strings.TrimSpace(v.addPathEditor.Text())
			if strings.HasSuffix(strings.ToLower(text), ".zip") {
				v.commitAddPath(false)
			} else {
				v.commitAddPath(true)
			}
		}
	}
	if v.deleteCheck.Update(gtx) {
		val := v.deleteCheck.Value
		UpdateConfig(func(c *Config) { c.ImportDeleteSource = val })
		v.mu.Lock()
		v.deleteSource = v.deleteCheck.Value
		v.mu.Unlock()
	}

	// Background.
	drawBackground(gtx, th.Background)

	logVisible := v.log.lines()
	progressDone, progressMax := v.progress.load()
	v.mu.Lock()
	statusMsg := v.statusMsg
	spaceMsg := v.spaceMsg
	importDirs := append([]string(nil), v.importDirs...)
	zipFiles := append([]string(nil), v.zipFiles...)
	moved := v.statMoved.Load()
	skipped := v.statSkipped.Load()
	errs := v.statErrors.Load()
	running := v.running
	starting := v.starting
	finished := v.finished
	sdShown := v.sdShown
	sdError := v.sdError
	sdScanning := v.sdScanning
	sdBusyDev := v.sdBusyDev
	sdAuthDev := v.sdAuthDev
	v.mu.Unlock()

	pad := layout.Inset{Top: unit.Dp(12), Bottom: unit.Dp(12), Left: unit.Dp(12), Right: unit.Dp(12)}
	return pad.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				title := material.H6(th.Theme, "Import")
				title.Color = th.Foreground
				return title.Layout(gtx)
			}),
			layout.Rigid(layout.Spacer{Height: unit.Dp(4)}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return v.layoutStatus(gtx, th, statusMsg, running, finished, errs)
			}),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				if spaceMsg == "" {
					return layout.Dimensions{}
				}
				lbl := material.Label(th.Theme, unit.Sp(11), spaceMsg)
				lbl.Color = th.Muted
				return layout.Inset{Top: unit.Dp(2)}.Layout(gtx, lbl.Layout)
			}),
			layout.Rigid(layout.Spacer{Height: unit.Dp(8)}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return v.layoutAddRow(gtx, th)
			}),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				if !sdShown {
					return layout.Dimensions{}
				}
				return layout.Inset{Top: unit.Dp(8)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
					return v.layoutSDPicker(gtx, th, devSnapshot, sdError, sdScanning, sdBusyDev, sdAuthDev)
				})
			}),
			layout.Rigid(layout.Spacer{Height: unit.Dp(8)}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return v.layoutSources(gtx, th, importDirs, zipFiles)
			}),
			layout.Rigid(layout.Spacer{Height: unit.Dp(8)}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				cb := material.CheckBox(th.Theme, &v.deleteCheck, "Delete source files (and fully-imported ZIPs) after import")
				cb.Color = th.Foreground
				return cb.Layout(gtx)
			}),
			layout.Rigid(layout.Spacer{Height: unit.Dp(8)}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return layoutProgressBar(gtx, th, progressDone, progressMax, unit.Dp(6))
			}),
			layout.Rigid(layout.Spacer{Height: unit.Dp(4)}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return v.layoutCounters(gtx, th, progressDone, progressMax, moved, skipped, errs)
			}),
			layout.Rigid(layout.Spacer{Height: unit.Dp(8)}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return v.layoutButtons(gtx, th, running, starting)
			}),
			layout.Rigid(layout.Spacer{Height: unit.Dp(10)}.Layout),
			layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
				return v.layoutLog(gtx, th, logVisible, unit.Sp(14))
			}),
		)
	})
}

func (v *ImportView) layoutAddRow(gtx layout.Context, th *Theme) layout.Dimensions {
	return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
		layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
			v.addPathEditor.SingleLine = true
			ed := material.Editor(th.Theme, &v.addPathEditor, "Path to source dir or .zip…")
			ed.Color = th.Foreground
			ed.HintColor = th.Muted
			return drawEditorBox(gtx, th.CellBG, layout.UniformInset(unit.Dp(8)), ed.Layout)
		}),
		layout.Rigid(layout.Spacer{Width: unit.Dp(8)}.Layout),
		layout.Rigid(material.Button(th.Theme, &v.addDirBtn, "Add Folder").Layout),
		layout.Rigid(layout.Spacer{Width: unit.Dp(6)}.Layout),
		layout.Rigid(material.Button(th.Theme, &v.addZipBtn, "Add ZIP").Layout),
		layout.Rigid(layout.Spacer{Width: unit.Dp(6)}.Layout),
		layout.Rigid(material.Button(th.Theme, &v.addSDBtn, "Devices").Layout),
	)
}

// updateSDAuth handles the password row: Mount (or Enter) hands the typed
// password to a sudo mount of the waiting device, Cancel drops the request.
// The editor is emptied as soon as nothing waits for it, so a typed password
// never outlives its request.
func (v *ImportView) updateSDAuth(gtx layout.Context) {
	submit := v.sdAuthBtn.Clicked(gtx)
	for {
		ev, ok := v.sdPassEditor.Update(gtx)
		if !ok {
			break
		}
		if _, ok := ev.(widget.SubmitEvent); ok {
			submit = true
		}
	}
	cancel := v.sdAuthCancel.Clicked(gtx)
	v.mu.Lock()
	dev := v.sdAuthDev
	if cancel {
		v.sdAuthDev, v.sdError, dev = nil, "", nil
	}
	v.mu.Unlock()
	if dev == nil {
		if v.sdPassEditor.Len() > 0 {
			v.sdPassEditor.SetText("")
		}
		return
	}
	if submit && v.sdPassEditor.Len() > 0 {
		pw := []byte(v.sdPassEditor.Text())
		v.sdPassEditor.SetText("")
		go v.mountAndAdd(*dev, pw)
	}
}

// layoutSDPicker renders the inline device picker shown after the user clicks
// the "Devices" button: removable cards and drives plus unmounted internal
// filesystems. Each device is a clickable row; clicking one mounts it (in the
// background) and adds the mount point as an import source. A device polkit
// will not mount without an administrator gets a password row (sudo). The
// header row exposes Refresh and Hide.
func (v *ImportView) layoutSDPicker(gtx layout.Context, th *Theme, devices []removableDevice, errMsg string, scanning bool, busyDev string, authDev *removableDevice) layout.Dimensions {
	header := func(gtx layout.Context) layout.Dimensions {
		return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
			layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
				msg := "Devices — click one to mount it and add it as a source."
				if scanning {
					msg = "Scanning for devices…"
				} else if errMsg != "" {
					msg = "Error: " + errMsg
				} else if len(devices) == 0 {
					msg = "No unmounted or removable devices found. Connect an SD card, phone or drive and click Refresh."
				}
				lbl := material.Label(th.Theme, unit.Sp(12), msg)
				lbl.Color = th.Foreground
				lbl.MaxLines = 2
				return lbl.Layout(gtx)
			}),
			layout.Rigid(material.Button(th.Theme, &v.sdRefreshBtn, "Refresh").Layout),
			layout.Rigid(layout.Spacer{Width: unit.Dp(6)}.Layout),
			layout.Rigid(material.Button(th.Theme, &v.sdHideBtn, "Hide").Layout),
		)
	}
	rows := []layout.FlexChild{layout.Rigid(header)}
	if authDev != nil {
		rows = append(rows,
			layout.Rigid(layout.Spacer{Height: unit.Dp(6)}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return v.layoutSDAuth(gtx, th, *authDev)
			}),
		)
	}
	for i, dev := range devices {
		if i >= len(v.sdBtns) {
			break
		}
		btn := &v.sdBtns[i]
		label := dev.Display()
		if dev.Path == busyDev {
			label = "⏳ " + label + " — mounting…"
		} else {
			label = "💾 " + label
		}
		rows = append(rows,
			layout.Rigid(layout.Spacer{Height: unit.Dp(4)}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				b := material.Button(th.Theme, btn, label)
				b.Background = th.CellBG
				b.Color = th.Foreground
				return b.Layout(gtx)
			}),
		)
	}
	return layout.UniformInset(unit.Dp(8)).Layout(gtx, func(gtx layout.Context) layout.Dimensions {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)
	})
}

// layoutSDAuth draws the password row for a device that needs an
// administrator to mount.
func (v *ImportView) layoutSDAuth(gtx layout.Context, th *Theme, dev removableDevice) layout.Dimensions {
	return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			lbl := material.Label(th.Theme, unit.Sp(12), "🔒 sudo password to mount "+dev.Path+":")
			lbl.Color = th.Foreground
			lbl.MaxLines = 1
			return lbl.Layout(gtx)
		}),
		layout.Rigid(layout.Spacer{Width: unit.Dp(8)}.Layout),
		layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
			ed := material.Editor(th.Theme, &v.sdPassEditor, "Password")
			ed.Color = th.Foreground
			ed.HintColor = th.Muted
			return drawEditorBox(gtx, th.CellBG, layout.UniformInset(unit.Dp(8)), ed.Layout)
		}),
		layout.Rigid(layout.Spacer{Width: unit.Dp(8)}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			b := material.Button(th.Theme, &v.sdAuthBtn, "Mount")
			b.Background = th.Accent
			return b.Layout(gtx)
		}),
		layout.Rigid(layout.Spacer{Width: unit.Dp(6)}.Layout),
		layout.Rigid(material.Button(th.Theme, &v.sdAuthCancel, "Cancel").Layout),
	)
}

func (v *ImportView) layoutSources(gtx layout.Context, th *Theme, dirs, zips []string) layout.Dimensions {
	if len(dirs) == 0 && len(zips) == 0 {
		lbl := material.Label(th.Theme, unit.Sp(12), "No sources added. The inbox alone is also a valid source.")
		lbl.Color = th.Foreground
		return lbl.Layout(gtx)
	}
	rows := []layout.FlexChild{}
	for _, p := range dirs {
		text := "📁 " + p
		rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			lbl := material.Label(th.Theme, unit.Sp(12), text)
			lbl.Color = th.Foreground
			lbl.MaxLines = 1
			return lbl.Layout(gtx)
		}))
	}
	for _, p := range zips {
		text := "🗜  " + p
		rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			lbl := material.Label(th.Theme, unit.Sp(12), text)
			lbl.Color = th.Foreground
			lbl.MaxLines = 1
			return lbl.Layout(gtx)
		}))
	}
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)
}

func (v *ImportView) layoutButtons(gtx layout.Context, th *Theme, running, starting bool) layout.Dimensions {
	startLabel := "Start Import"
	if running {
		startLabel = "Running…"
	} else if starting {
		startLabel = "Checking…"
	}
	// Closing never stops a run: the import keeps going in the background,
	// in the process bar, while the library stays usable.
	closeLabel := "Close (esc)"
	if running {
		closeLabel = "Continue in background (esc)"
	}
	return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
		layout.Rigid(material.Button(th.Theme, &v.closeBtn, closeLabel).Layout),
		layout.Rigid(layout.Spacer{Width: unit.Dp(6)}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			b := material.Button(th.Theme, &v.startBtn, startLabel)
			if running || starting {
				// Visually subdue the button while a run or a Start click's
				// probe is in flight; onStartClicked gates the click.
				b.Background = th.CellBG
				b.Color = th.Muted
			}
			return b.Layout(gtx)
		}),
		layout.Rigid(layout.Spacer{Width: unit.Dp(6)}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			b := material.Button(th.Theme, &v.cancelBtn, "Cancel")
			if !running {
				b.Background = th.CellBG
				b.Color = th.Muted
			}
			return b.Layout(gtx)
		}),
	)
}

// layoutStatus draws the prominent status row at the top of the overlay. It
// shows a colored dot indicating idle/running/done state and the latest phase
// message. Multi-line so a long path doesn't get truncated.
func (v *ImportView) layoutStatus(gtx layout.Context, th *Theme, msg string, running, finished bool, errs int64) layout.Dimensions {
	prefix := "● Idle  "
	color := th.Muted
	if running {
		prefix = "● Running  "
		color = th.Accent
	} else if finished {
		if errs > 0 {
			prefix = "● Finished (with errors)  "
		} else {
			prefix = "● Finished  "
		}
		color = th.Foreground
	}
	return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			lbl := material.Label(th.Theme, unit.Sp(12), prefix)
			lbl.Color = color
			lbl.Font.Weight = 700
			return lbl.Layout(gtx)
		}),
		layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
			lbl := material.Label(th.Theme, unit.Sp(12), msg)
			lbl.Color = th.Foreground
			lbl.MaxLines = 2
			return lbl.Layout(gtx)
		}),
	)
}

// layoutCounters draws the live counts under the progress bar so the user
// can tell at a glance whether anything is happening and what the outcome
// has been so far.
func (v *ImportView) layoutCounters(gtx layout.Context, th *Theme, done, max, moved, skipped, errs int64) layout.Dimensions {
	var msg string
	if max > 0 {
		msg = fmt.Sprintf("Batch: %d / %d   •   Moved: %d   •   Skipped: %d   •   Errors: %d",
			done, max, moved, skipped, errs)
	} else if moved+skipped+errs > 0 {
		msg = fmt.Sprintf("Moved: %d   •   Skipped: %d   •   Errors: %d", moved, skipped, errs)
	} else {
		msg = "No batch in progress."
	}
	lbl := material.Label(th.Theme, unit.Sp(11), msg)
	if errs > 0 {
		lbl.Color = th.Foreground
	} else {
		lbl.Color = th.Muted
	}
	return lbl.Layout(gtx)
}

// addSources appends each trimmed, non-empty path in paths that dst doesn't
// already hold, reporting whether anything was added. The caller holds v.mu.
func addSources(dst *[]string, paths ...string) bool {
	added := false
	for _, path := range paths {
		path = strings.TrimSpace(path)
		if path == "" {
			continue
		}
		if !slices.Contains(*dst, path) {
			*dst = append(*dst, path)
			added = true
		}
	}
	return added
}

// pickSources shells out to zenity for a folder picker (asDir) or a ZIP file
// picker, then adds the result to importDirs or zipFiles respectively. Runs on
// a goroutine since zenity blocks until the user dismisses the dialog. Falls
// back silently if zenity is missing — the user can still type a path into the
// editor.
func (v *ImportView) pickSources(asDir bool) {
	// zenity joins multiple picks with "|" by default, which is a legal
	// character in a folder name ("Trip|2024"): separate them with a
	// newline instead, which no picked path holds in practice (IM-8).
	args := []string{"--file-selection", "--multiple", "--separator=\n", "--directory", "--title=Select folder(s) to import"}
	prefix := "[ERROR] Folder picker failed: "
	if !asDir {
		args = []string{"--file-selection", "--multiple", "--separator=\n", "--title=Select ZIP(s) to import", "--file-filter=ZIP archives | *.zip *.ZIP"}
		prefix = "[ERROR] File picker failed: "
	}
	out, err := runZenity(args...)
	if err != nil || out == "" {
		if err != nil {
			v.appendLog(prefix + err.Error() + " (type a path into the field instead)")
		}
		return
	}
	v.mu.Lock()
	dst := &v.importDirs
	if !asDir {
		dst = &v.zipFiles
	}
	added := addSources(dst, strings.Split(out, "\n")...)
	v.mu.Unlock()
	if added && v.invalidate != nil {
		v.invalidate()
	}
}

// commitAddPath consumes the editor input. asDir=true treats it as a folder,
// asDir=false treats it as a ZIP file.
func (v *ImportView) commitAddPath(asDir bool) {
	text := strings.TrimSpace(v.addPathEditor.Text())
	if text == "" {
		return
	}
	v.addPathEditor.SetText("")
	v.mu.Lock()
	defer v.mu.Unlock()
	dst := &v.importDirs
	if !asDir {
		dst = &v.zipFiles
	}
	addSources(dst, text)
}

// onStartClicked handles a Start Import click without blocking the frame
// goroutine: the inbox probe (a WalkDir that can cover a whole media-free tree
// or a slow mount) and importDirsProblem's EvalSymlinks run on a goroutine, and
// the button shows "Checking…" meanwhile (U3-06). A click while a probe or an
// import is in flight is ignored.
func (v *ImportView) onStartClicked() {
	v.mu.Lock()
	if v.running || v.starting {
		v.mu.Unlock()
		return
	}
	v.starting = true
	v.startAborted = false
	v.mu.Unlock()
	if v.invalidate != nil {
		v.invalidate()
	}
	go func() {
		v.requestStart()
		v.mu.Lock()
		v.starting = false
		v.mu.Unlock()
		if v.invalidate != nil {
			v.invalidate()
		}
	}()
}

// requestStart decides a Start click: resolve importDirsProblem once, probe the
// inbox only when it is configured and valid, then start or explain why not.
func (v *ImportView) requestStart() {
	cfg := GetConfig()
	problem := importDirsProblem(cfg.InboxDir, cfg.OutboxDir)
	inboxHas := cfg.InboxDir != "" && cfg.OutboxDir != "" && problem == "" && inboxProbe(cfg.InboxDir)
	if reason := v.cannotStartReason(cfg, problem, inboxHas); reason != "" {
		v.setStatus(reason)
		v.appendLog("[ERROR] " + reason)
		return
	}
	v.startImportFromClick(cfg)
}

// cannotStartReason returns why a Start Import click cannot start, or "" when
// it can. cfg, problem and inboxHas are computed once by the Start-click
// handler (requestStart) and threaded in so this never re-reads config,
// re-runs importDirsProblem or re-walks the inbox (U3-06).
func (v *ImportView) cannotStartReason(cfg Config, problem string, inboxHas bool) string {
	if cfg.InboxDir == "" || cfg.OutboxDir == "" {
		return "Set Inbox and Outbox directories in Settings first (config: " + configPath() + ")."
	}
	if problem != "" {
		return problem + " Fix it in Settings before importing."
	}
	v.mu.Lock()
	dirs := slices.Clone(v.importDirs)
	hasZips := len(v.zipFiles) > 0
	v.mu.Unlock()
	if p := importSourcesProblem(dirs, cfg.InboxDir, cfg.OutboxDir); p != "" {
		return p
	}
	if len(dirs) == 0 && !hasZips && !inboxHas {
		return "Nothing to import — add a folder, ZIP, or SD card and try again."
	}
	return ""
}

// inboxHasFiles reports whether dir holds at least one importable media file.
// It walks with scan.WalkMediaPaths — the same rules as the indexer's walk —
// so hidden files and hidden directories (._* AppleDouble junk, .Trashes) don't
// count (U4-04). It short-circuits: the callback returns fs.SkipAll on the
// first hit, so a huge inbox costs O(1) in the common "has files" case instead
// of a full recursive count. Start clicks run it on a background goroutine
// (U3-06), so a slow walk cannot stall a frame. Only DetectType !=
// TypeUnknown files count, matching what phase-2 processing actually files, so
// a stray .DS_Store in an otherwise-empty inbox doesn't claim "something to
// import".
func inboxHasFiles(dir string) bool {
	found := false
	_ = scan.WalkMediaPaths(context.Background(), dir, func(string, scan.MediaType) error {
		found = true
		return fs.SkipAll
	})
	return found
}

// resetStats zeroes the per-run counters at the start of an import. Show does
// not reset them, so a closed-and-reopened overlay keeps showing the last run's
// counts until the next Start.
func (v *ImportView) resetStats() {
	v.statMoved.Store(0)
	v.statSkipped.Store(0)
	v.statErrors.Store(0)
	v.mu.Lock()
	v.filedDirs = nil
	v.mu.Unlock()
}

// startImport kicks off a background goroutine that runs the same three-phase
// import flow as ImportView. Progress and log lines go through the shared task
// model, which the UI polls at frame time. cfg is the already-validated config
// from the Start-click handler (requestStart), so no inbox/outbox checks run here.
func (v *ImportView) startImport(cfg Config) { v.startImportChecked(cfg, false) }

// startImportFromClick is startImport for a Start click whose probe ran off
// the frame goroutine: it does not start when the overlay was closed in the
// meantime, since Close already released the card mounts the run would read
// (IM-5).
func (v *ImportView) startImportFromClick(cfg Config) { v.startImportChecked(cfg, true) }

func (v *ImportView) startImportChecked(cfg Config, fromClick bool) {
	v.mu.Lock()
	if v.running {
		v.mu.Unlock()
		return
	}
	if fromClick && (v.startAborted || !v.Open) {
		v.startAborted = false
		v.mu.Unlock()
		v.setStatus("Import not started: the window was closed.")
		v.appendLog("Import not started: the window was closed before the checks finished.")
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	v.cancelImport = cancel
	v.running = true
	v.finished = false
	done := make(chan struct{})
	v.runDone = done
	importDirs := append([]string(nil), v.importDirs...)
	zipFiles := append([]string(nil), v.zipFiles...)
	// The mounts this run reads from. A card mounted while it runs is queued
	// for the next Start, so the cleanup must not unmount it (IMP-07).
	runMounts := append([]sdMount(nil), v.sdMounts...)
	deleteSrc := v.deleteSource
	v.mu.Unlock()
	// Register with the process bar (outside v.mu — beginProc takes the view
	// mutex itself) so the user can pause / cancel the import even when the
	// modal is closed.
	_, endProc := v.scope.beginProc(ctx, ProcImport, "Import", cancel, "", nil)
	v.resetStats()
	v.progress.reset()

	go func() {
		defer close(done)
		defer cancel()
		var retry []string
		defer func() {
			// A cancelled run keeps every source and mount it started with, so
			// Start resumes it (re-imports skip what is already filed); a source
			// that could not be fully read is kept for a retry too (IMP-17).
			cancelled := ctx.Err() != nil
			keep := func(src string) bool { return cancelled || slices.Contains(retry, src) }
			v.mu.Lock()
			v.running = false
			v.finished = true
			v.cancelImport = nil
			// Unmount the devices this run mounted now that we're done reading
			// from them, so the user can safely pull the card. A card queued
			// during the run stays mounted for the next Start — unless the
			// overlay is closed, which drops the queue anyway (Show resets it).
			var mounts []sdMount
			open := v.Open
			if open {
				var mine []sdMount
				mine, v.sdMounts = splitMounts(v.sdMounts, runMounts)
				for _, m := range mine {
					if keep(m.MountPath) {
						v.sdMounts = append(v.sdMounts, m)
					} else {
						mounts = append(mounts, m)
					}
				}
			} else {
				mounts, v.sdMounts = v.sdMounts, nil
			}
			// The sources this run imported are done: drop them so a second
			// Start doesn't silently re-import them, keeping anything queued
			// while it ran (IMP-07).
			drop := func(src string) bool { return !open || !keep(src) }
			v.importDirs = slices.DeleteFunc(v.importDirs, func(d string) bool { return slices.Contains(importDirs, d) && drop(d) })
			v.zipFiles = slices.DeleteFunc(v.zipFiles, func(z string) bool { return slices.Contains(zipFiles, z) && drop(z) })
			filed, dates := v.takeFiled()
			v.mu.Unlock()
			if open && cancelled {
				v.appendLog("Cancelled — the sources stay listed: press Start to resume.")
			} else if open && len(retry) > 0 {
				v.appendLog(fmt.Sprintf("Kept %d source(s) in the list: press Start to retry.", len(retry)))
			}
			endProc()
			v.refreshSpace(cfg.OutboxDir)
			if len(mounts) > 0 {
				v.unmountAll(mounts)
			}
			if v.OnFiled != nil && v.statMoved.Load() > 0 {
				v.OnFiled(cfg.OutboxDir, filed, dates, true)
			}
			if v.invalidate != nil {
				v.invalidate()
			}
		}()
		retry = v.runImport(ctx, cfg, importDirs, zipFiles, deleteSrc)
	}()
}

// noteFiled records that the running import filed it at dest, so the
// re-index covers only the date folders it touched (OPT-07) and caches the
// capture date the import already read (OPT-14). A file whose metadata date
// was rewritten passes no date: what the index would probe now is the
// rewritten one, not it.when.
func (v *ImportView) noteFiled(dest string, it fileItem) {
	v.mu.Lock()
	if v.filedDirs == nil {
		v.filedDirs = make(map[string]bool)
	}
	v.filedDirs[filepath.Dir(dest)] = true
	if !it.fix && !it.when.IsZero() {
		if v.filedDates == nil {
			v.filedDates = make(map[string]time.Time)
		}
		v.filedDates[dest] = it.when
	}
	v.mu.Unlock()
}

// takeFiled returns the sorted date folders and the capture dates filed since
// the last call, and clears both. The caller holds v.mu.
func (v *ImportView) takeFiled() ([]string, map[string]time.Time) {
	dirs := make([]string, 0, len(v.filedDirs))
	for d := range v.filedDirs {
		dirs = append(dirs, d)
	}
	slices.Sort(dirs)
	dates := v.filedDates
	v.filedDirs, v.filedDates = nil, nil
	return dirs, dates
}

// flushFiled hands what the import filed so far to OnFiled, at most every
// indexFlushEvery, so a long import shows up in the grid while it runs and
// the thumbnails are made while the files are still in the page cache
// (OPT-14). It is called between units of work: a ZIP, an Inbox folder, a
// source subfolder.
func (v *ImportView) flushFiled(outbox string) {
	if v.OnFiled == nil {
		return
	}
	v.mu.Lock()
	if len(v.filedDirs) == 0 || time.Since(v.lastFlush) < indexFlushEvery {
		v.mu.Unlock()
		return
	}
	dirs, dates := v.takeFiled()
	v.lastFlush = time.Now()
	v.mu.Unlock()
	v.OnFiled(outbox, dirs, dates, false)
}

// reclaimRetryMountsLocked turns every mount in mounts that sits at one of
// paths and is waiting for an unmount retry (tries > 0) back into an ordinary
// source mount: its retry count and failure time are cleared, so the retry
// timer no longer takes it (IM-6). The caller holds v.mu.
func reclaimRetryMountsLocked(mounts []sdMount, paths ...string) {
	for i := range mounts {
		if mounts[i].tries > 0 && slices.Contains(paths, mounts[i].MountPath) {
			mounts[i].tries, mounts[i].failedAt = 0, time.Time{}
		}
	}
}

// splitMounts partitions all into the mounts listed in owned and the rest.
// A mount is matched by device and mount point, not by its retry state,
// which reclaimRetryMountsLocked may reset while a run holds it (IM-6).
func splitMounts(all, owned []sdMount) (mine, rest []sdMount) {
	for _, m := range all {
		if slices.ContainsFunc(owned, func(o sdMount) bool {
			return o.DevicePath == m.DevicePath && o.MountPath == m.MountPath
		}) {
			mine = append(mine, m)
		} else {
			rest = append(rest, m)
		}
	}
	return mine, rest
}

// zipStageDirName is the hidden directory under the Outbox that ZIPs are
// extracted into when the Inbox lives on another filesystem (OPT-08): filing
// an entry from there is a rename instead of a second copy. Hidden, so the
// indexer never lists it.
const zipStageDirName = ".pv-import"

// zipStageRoot returns where ZIP entries are extracted: the Inbox when it
// shares the Outbox's filesystem, else the Outbox's hidden staging dir.
func zipStageRoot(cfg Config) string {
	if fsutil.SameDevice(cfg.InboxDir, cfg.OutboxDir) {
		return cfg.InboxDir
	}
	return filepath.Join(cfg.OutboxDir, zipStageDirName)
}

// zipJob is one ZIP extracted by this run.
type zipJob struct {
	zip      string
	stageDir string // the per-ZIP directory its entries went to ("" if none)
	complete bool   // every entry came out or was already in the library (extractZip)
	// mediaComplete: every media entry came out (or was already in the
	// library), whatever non-media entries the ZIP also holds (IMP-24).
	mediaComplete bool
	errsAt        int64 // statErrors before the extraction started
}

// runImport runs the three phases: extract zips → process inbox → walk dirs.
// It returns the sources that could not be fully read (walk errors), which
// the caller keeps listed for a retry (IMP-16, IMP-17).
func (v *ImportView) runImport(ctx context.Context, cfg Config, importDirs, zipFiles []string, deleteSrc bool) (retry []string) {
	v.setStatus("Starting…")
	v.appendLog("Starting import to " + cfg.OutboxDir)
	v.verifyTwins = cfg.ImportVerifyDuplicates
	v.verifyCopies = !cfg.ImportSkipCopyVerify
	v.mu.Lock()
	v.lastFlush = time.Now()
	v.mu.Unlock()
	stageRoot := zipStageRoot(cfg)
	seen := loadImportedZips()
	seenChanged := false
	defer func() {
		if seenChanged {
			saveImportedZips(seen)
		}
	}()
	// skipSeen reports (and counts) a ZIP already imported in full into this
	// Outbox (OPT-09, IMP-25). With Delete source only a ZIP that is never
	// deleted (it holds non-media entries) is skipped: any other goes through
	// the normal path, which re-checks every entry and then removes it.
	skipSeen := func(z string) bool {
		rec, ok := seen.lookup(z, cfg.OutboxDir)
		if !ok || (deleteSrc && !rec.NonMedia) {
			return false
		}
		v.statSkipped.Add(1)
		v.appendLog(fmt.Sprintf("[SKIP] %s was already imported on %s (unchanged since).", z, rec.Imported.Format("2006-01-02")))
		return true
	}
	// remember records a ZIP whose media all reached the library, unless
	// Delete source is about to remove it. Non-media entries (a Takeout
	// archive's .json sidecars) don't count: import never extracts them
	// (IMP-24).
	remember := func(j zipJob) {
		if !j.mediaComplete || ctx.Err() != nil || v.statErrors.Load() != j.errsAt {
			return
		}
		if deleteSrc && j.complete {
			return
		}
		if seen.add(j.zip, cfg.OutboxDir, !j.complete) {
			seenChanged = true
		}
	}
	// importZip extracts one ZIP and files its media before the next ZIP is
	// touched, so the staging area only ever holds one archive and a cancel
	// keeps what was already filed (OPT-12). With Delete source a ZIP is
	// removed only when every entry came out (IMP-02, IMP-11).
	importZip := func(z string) {
		if skipSeen(z) {
			return
		}
		v.setStatus("Extracting ZIP: " + filepath.Base(z))
		v.appendLog("Extracting " + z + " ...")
		j := zipJob{zip: z, errsAt: v.statErrors.Load()}
		res := v.extractZip(ctx, z, stageRoot, cfg.OutboxDir)
		j.stageDir, j.complete, j.mediaComplete = res.stageDir, res.complete, res.mediaComplete
		v.appendLog(fmt.Sprintf("Extracted %d media files from %s.", len(res.files), filepath.Base(z)))
		if len(res.files) > 0 {
			v.setStatus(fmt.Sprintf("Processing %d files from %s…", len(res.files), filepath.Base(z)))
			paths := make([]string, len(res.files))
			zipNames := make(map[string]string, len(res.files))
			for i, f := range res.files {
				paths[i] = f.path
				zipNames[f.path] = f.name
			}
			v.processBatchNamed(ctx, cfg.OutboxDir, paths, zipNames)
		}
		if j.stageDir != "" {
			pruneEmptyDirs(j.stageDir, true)
		}
		remember(j)
		// A partial extraction (failed entry, non-media entry, Cancel)
		// keeps the ZIP: it still holds what never reached the library.
		if deleteSrc && j.complete && ctx.Err() == nil {
			v.removeSourceZips(stageRoot, []zipJob{j})
		}
		v.flushFiled(cfg.OutboxDir)
	}

	v.setStatus("Checking free space…")
	if !v.preflightSpace(ctx, cfg, importDirs, zipFiles, deleteSrc, func(z string) bool {
		rec, ok := seen.lookup(z, cfg.OutboxDir)
		return ok && (!deleteSrc || rec.NonMedia)
	}) {
		// Keep every source listed so Start retries once there is room.
		return append(append([]string(nil), importDirs...), zipFiles...)
	}

	// Phase 1: the ZIPs the user added, one at a time.
	for _, z := range zipFiles {
		if ctx.Err() != nil {
			break
		}
		importZip(z)
	}

	// Phase 2: process whatever's in the Inbox (and the Outbox staging dir,
	// which also holds what a crashed or cancelled run left behind), one
	// folder at a time: a cancel keeps the folders already filed, and a
	// pairing group never spans folders (pairKey), so nothing is split
	// (OPT-12). A duplicate in a later folder is still caught, because the
	// earlier folder is already filed when it is checked.
	if ctx.Err() == nil {
		v.setStatus("Scanning Inbox…")
		roots := []string{cfg.InboxDir}
		if stageRoot != cfg.InboxDir {
			if _, err := os.Stat(stageRoot); err == nil {
				roots = append(roots, stageRoot)
			}
		}
		byDir := map[string][]string{}
		var dirOrder []string
		total := 0
		for _, root := range roots {
			_ = scan.WalkMediaPathsErr(ctx, root, v.walkErr(nil), func(p string, _ scan.MediaType) error {
				d := filepath.Dir(p)
				if _, ok := byDir[d]; !ok {
					dirOrder = append(dirOrder, d)
				}
				byDir[d] = append(byDir[d], p)
				total++
				return nil
			})
		}
		if total > 0 {
			v.appendLog(fmt.Sprintf("Processing %d files already in Inbox (%d folders)...", total, len(dirOrder)))
			for _, d := range dirOrder {
				if ctx.Err() != nil {
					break
				}
				v.setStatus(fmt.Sprintf("Processing %d files from Inbox folder %s…", len(byDir[d]), filepath.Base(d)))
				v.processBatchNamed(ctx, cfg.OutboxDir, byDir[d], nil)
				v.flushFiled(cfg.OutboxDir)
			}
		} else {
			v.appendLog("Inbox is empty — nothing to process.")
		}
		if stageRoot != cfg.InboxDir {
			pruneEmptyDirs(stageRoot, true)
		}
	}

	// Phase 3: walk source directories one subdir at a time.
	for _, src := range importDirs {
		if ctx.Err() != nil {
			break
		}
		v.setStatus("Scanning " + src + " …")
		v.appendLog("Scanning " + src + " ...")
		subdirFiles := map[string][]string{}
		var subdirOrder []string
		var zipsInDir []string
		// Hidden files and hidden directories are skipped, like the indexer
		// (U4-04). Read errors — a missing root, an unreadable folder, a
		// failing card — are counted, never taken as "nothing here" (IMP-16).
		readErrs := 0
		_ = scan.WalkVisibleFilesErr(ctx, src, v.walkErr(&readErrs), func(p string) error {
			if strings.EqualFold(filepath.Ext(p), ".zip") {
				zipsInDir = append(zipsInDir, p)
				return nil
			}
			if scan.DetectType(p) == scan.TypeUnknown {
				return nil
			}
			parent := filepath.Dir(p)
			if _, ok := subdirFiles[parent]; !ok {
				subdirOrder = append(subdirOrder, parent)
			}
			subdirFiles[parent] = append(subdirFiles[parent], p)
			return nil
		})
		if readErrs > 0 {
			retry = append(retry, src)
		}

		totalFound := 0
		for _, files := range subdirFiles {
			totalFound += len(files)
		}
		if totalFound == 0 && len(zipsInDir) == 0 {
			if readErrs == 0 {
				v.appendLog("[WARN] No supported media or ZIPs found under " + src + ".")
			}
		} else {
			v.appendLog(fmt.Sprintf("Found %d media files (and %d ZIPs) across %d subfolders in %s.",
				totalFound, len(zipsInDir), len(subdirOrder), src))
		}

		for _, z := range zipsInDir {
			if ctx.Err() != nil {
				break
			}
			importZip(z)
		}

		for _, sd := range subdirOrder {
			if ctx.Err() != nil {
				break
			}
			files := subdirFiles[sd]
			// Same filesystem and Delete source: the direct files are renamed
			// straight into Outbox/YYYY-MM-DD/, atomic and free. A group whose
			// metadata date must be rewritten still goes through the Inbox, so
			// the source is never modified in place and then left behind when
			// filing keeps it (IMP-19).
			if deleteSrc && fsutil.SameDevice(sd, cfg.OutboxDir) {
				v.appendLog(fmt.Sprintf("Same-device shortcut: renaming %d files from %s straight into the Outbox (only files whose date needs a rewrite go through the Inbox).", len(files), sd))
			}
			v.importSubdir(ctx, cfg, sd, files, deleteSrc)
			v.flushFiled(cfg.OutboxDir)
		}
	}
	if stageRoot != cfg.InboxDir {
		pruneEmptyDirs(stageRoot, true)
	}

	moved := v.statMoved.Load()
	skipped := v.statSkipped.Load()
	errs := v.statErrors.Load()
	if ctx.Err() != nil {
		summary := fmt.Sprintf("Cancelled. Moved %d • skipped %d • errors %d.", moved, skipped, errs)
		v.appendLog(summary)
		v.setStatus(summary)
	} else if moved == 0 && skipped == 0 && errs == 0 {
		summary := "Finished — nothing to import. Add a folder, ZIP, or SD card and try again."
		v.appendLog(summary)
		v.setStatus(summary)
	} else if errs > 0 {
		summary := fmt.Sprintf("Finished with errors. Moved %d • skipped %d (already in Outbox) • errors %d — see the log before deleting anything from the source.", moved, skipped, errs)
		v.appendLog(summary)
		v.setStatus(summary)
	} else {
		summary := fmt.Sprintf("Done. Moved %d • skipped %d (already in Outbox) • errors %d.", moved, skipped, errs)
		v.appendLog(summary)
		v.setStatus(summary)
	}
	return retry
}

// walkErr returns a walk error callback that counts and logs each error
// (IMP-16), and also counts it into *n when n is non-nil.
func (v *ImportView) walkErr(n *int) func(string, error) {
	return func(p string, err error) {
		if n != nil {
			*n++
		}
		v.statErrors.Add(1)
		v.appendLog("[ERROR] Could not read " + p + ": " + err.Error())
	}
}

// pruneEmptyDirs removes the empty directories under dir, bottom-up, and dir
// itself when withRoot is set and it ends up empty. Best effort: a directory
// that still holds anything (a file that could not be filed) is left alone.
func pruneEmptyDirs(dir string, withRoot bool) {
	var dirs []string
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() && (withRoot || p != dir) {
			dirs = append(dirs, p)
		}
		return nil
	})
	for i := len(dirs) - 1; i >= 0; i-- {
		_ = os.Remove(dirs[i]) // fails (and is ignored) unless empty
	}
}

// removeSourceZips deletes fully-imported source ZIPs (Delete source). What
// is left of their entries lives only in the staging area (or was filed from
// it), so every staging directory still holding entries is fsynced first, and
// the staging root last; if that fails every ZIP is kept.
func (v *ImportView) removeSourceZips(stageRoot string, jobs []zipJob) {
	if len(jobs) == 0 {
		return
	}
	var dirs []string
	for _, j := range jobs {
		if j.stageDir == "" {
			continue
		}
		_ = filepath.WalkDir(j.stageDir, func(p string, d fs.DirEntry, err error) error {
			if err == nil && d.IsDir() {
				dirs = append(dirs, p)
			}
			return nil
		})
	}
	dirs = append(dirs, stageRoot)
	for _, d := range dirs {
		// A staging directory that does not exist holds nothing to make
		// durable: the Outbox staging root is only created by the first
		// extracted entry, so an all-duplicate ZIP never makes one (IM-2).
		if err := syncDir(d); err != nil && !errors.Is(err, fs.ErrNotExist) {
			v.statErrors.Add(1)
			v.appendLog("[ERROR] Failed to fsync " + d + " before deleting source ZIPs: " + err.Error() + " (ZIPs kept)")
			return
		}
	}
	for _, j := range jobs {
		if err := os.Remove(j.zip); err != nil {
			v.statErrors.Add(1)
			v.appendLog("[ERROR] Failed to delete source ZIP " + j.zip + ": " + err.Error())
			continue
		}
		v.appendLog("Deleted source ZIP " + j.zip + ".")
	}
}

// importSubdir files one source subdirectory that is not simply renamed into
// the Outbox (the source is kept, or it lives on another filesystem).
//
// Dates are read on the source itself — exiftool reads headers only — so the
// filing pass can compare each file with what is already filed and skip a
// duplicate without copying it first (OPT-01), and copies everything else
// straight into Outbox/YYYY-MM-DD: one copy instead of source → Inbox → Outbox
// (OPT-02). Only pairing groups holding a file whose metadata date must be
// rewritten are staged through the Inbox, because the rewrite must never touch
// the source: the Inbox copy is rewritten and then filed.
func (v *ImportView) importSubdir(ctx context.Context, cfg Config, sd string, files []string, deleteSrc bool) {
	n := len(files)
	v.setProgress(0, int64(2*n))
	v.setStatus(fmt.Sprintf("Reading dates from %d files in %s…", n, sd))
	results, ok := v.probeDates(ctx, files)
	if !ok {
		return
	}
	items := foldDates(files, nil, results)

	staged := map[string]bool{}
	for _, it := range items {
		if it.fix {
			staged[it.group] = true
		}
	}
	var direct, viaInbox []fileItem
	for _, it := range items {
		if staged[it.group] {
			viaInbox = append(viaInbox, it)
		} else {
			direct = append(direct, it)
		}
	}
	// Progress: the date pass (n) is done; direct files tick once when filed,
	// staged ones once when copied and once when filed (fixItems adds the
	// rewrite ticks).
	v.setProgress(int64(n), int64(n+len(direct)+2*len(viaInbox)))
	v.setStatus(fmt.Sprintf("Filing %d files from %s into %s…", n, sd, filepath.Base(cfg.OutboxDir)))
	v.fileEntries(ctx, cfg.OutboxDir, direct, !deleteSrc)

	if len(viaInbox) == 0 || ctx.Err() != nil {
		return
	}
	paths := make([]string, len(viaInbox))
	for i, it := range viaInbox {
		paths[i] = it.path
	}
	v.appendLog(fmt.Sprintf("Copying %d files from %s to Inbox to rewrite their dates...", len(paths), sd))
	srcs, copies := v.copyToInboxPairs(ctx, paths, cfg.InboxDir, deleteSrc)
	// A failed copy never reaches the filing pass: give it its second tick
	// here so the bar still ends at 100% (IMP-20).
	if ctx.Err() == nil {
		for range len(paths) - len(copies) {
			v.bumpProgress()
		}
	}
	bySrc := make(map[string]fileItem, len(viaInbox))
	for _, it := range viaInbox {
		bySrc[it.path] = it
	}
	inboxItems := make([]fileItem, len(copies))
	for i, c := range copies {
		// The Inbox copy may carry a collision suffix; it.name keeps the
		// source's name for filing (IMP-14).
		it := bySrc[srcs[i]]
		it.path = c
		inboxItems[i] = it
	}
	if !v.fixItems(ctx, inboxItems) {
		return
	}
	v.fileEntries(ctx, cfg.OutboxDir, inboxItems, false)
}

// copyToInboxPairs copies files into inboxDir and returns the Inbox copies,
// index-aligned with the source each one was copied from. With deleteSrc the
// sources are removed only after ONE fsync of the Inbox directory makes every
// copy's entry durable (U4-05: it used to fsync the same directory once per
// file). The tail also runs after a cancel, for the files already copied; if
// the fsync fails every source is kept — the copies are already in the batch,
// so nothing is lost either way.
func (v *ImportView) copyToInboxPairs(ctx context.Context, files []string, inboxDir string, deleteSrc bool) (copied, batch []string) {
	var need uint64
	for _, f := range files {
		if fi, err := os.Stat(f); err == nil {
			need += uint64(fi.Size())
		}
	}
	if p := spaceProblem(inboxDir, need); p != "" {
		v.statErrors.Add(1)
		v.appendLog(fmt.Sprintf("[ERROR] Not enough space in the Inbox to stage %d files: %s (sources kept)", len(files), p))
		for range files {
			v.bumpProgress()
		}
		return nil, nil
	}
	// With Delete source each copy is hashed as it is written and re-read
	// from disk before its source goes (SAFE-01).
	verify := deleteSrc && v.verifyCopies
	var sums [][]byte
	bad := map[int]bool{}
	for _, srcFile := range files {
		v.waitIfPaused()
		if ctx.Err() != nil {
			break
		}
		var dest string
		var sum []byte
		var err error
		if verify {
			dest, sum, err = fsutil.CopyUniqueSum(ctx, srcFile, inboxDir, filepath.Base(srcFile))
		} else {
			dest, err = fsutil.CopyUnique(ctx, srcFile, inboxDir, filepath.Base(srcFile))
		}
		if err != nil {
			v.statErrors.Add(1)
			v.appendLog("[ERROR] Copy failed for " + srcFile + ": " + err.Error())
			v.bumpProgress()
			continue
		}
		batch = append(batch, dest)
		copied = append(copied, srcFile)
		sums = append(sums, sum)
		v.bumpProgress()
	}
	if deleteSrc && len(copied) > 0 {
		// CopyUnique fsynced each Inbox copy's data; one fsync of the Inbox
		// directory here makes every copy's entry durable before any source
		// (the only other copy) is removed.
		if err := syncDir(inboxDir); err != nil {
			v.statErrors.Add(1)
			v.appendLog("[ERROR] Failed to fsync Inbox before deleting sources: " + err.Error() + " (sources kept)")
		} else {
			for i, srcFile := range copied {
				if sums[i] != nil {
					if err := verifyCopyFn(batch[i], sums[i]); err != nil {
						// The source stays; the bad copy is filed no further.
						v.statErrors.Add(1)
						v.appendLog("[ERROR] The copy of " + srcFile + " failed verification: " + err.Error() + " (source kept, copy removed)")
						_ = os.Remove(batch[i])
						bad[i] = true
						continue
					}
				}
				if err := os.Remove(srcFile); err != nil {
					v.statErrors.Add(1)
					v.appendLog("[ERROR] Failed to delete source " + srcFile + ": " + err.Error())
				}
			}
		}
	}
	if len(bad) == 0 {
		return copied, batch
	}
	// Drop the copies that failed verification (removed above).
	var keptSrc, keptBatch []string
	for i := range batch {
		if !bad[i] {
			keptSrc = append(keptSrc, copied[i])
			keptBatch = append(keptBatch, batch[i])
		}
	}
	return keptSrc, keptBatch
}

// mtimeFix names one file whose mtime predates its declared EXIF/metadata
// date — rewrite the metadata to mtime after we've decided the destination so
// subsequent scans see consistent dates.
type mtimeFix struct {
	path string
	when time.Time
}

// dateResult is one file's date read, indexed by input position.
type dateResult struct {
	oldest     time.Time
	mtimeOlder bool
}

// fileItem is one file ready for the filing pass.
type fileItem struct {
	path  string    // the file to file
	name  string    // its original base name: the source's, or the ZIP entry's (IMP-14)
	group string    // pairing key of the original source (pairKey)
	date  time.Time // the group's oldest date: picks the YYYY-MM-DD folder
	fix   bool      // the metadata date must be rewritten to when
	when  time.Time
}

// pairKey groups siblings that must land in the same date folder: RAW+JPEG or
// photo+live-photo MOV share a base name in the same directory. The directory
// is part of the key (IMP-03): two cameras' IMG_0001.jpg in different folders
// are unrelated photos. name is the file's original base name, which a staged
// copy's path may not carry (IMP-14).
func pairKey(p, name string) string {
	return filepath.Join(filepath.Dir(p), strings.TrimSuffix(name, filepath.Ext(name)))
}

// pendingMove is a cross-device move whose destination entry still needs a
// directory fsync before its source is unlinked.
type pendingMove struct {
	src        string
	dest       string
	destDir    string
	baseName   string
	dateFolder string
	it         fileItem
	sum        []byte // SHA-256 of the bytes copied, when the copy is verified (SAFE-01)
}

// processBatch imports one batch of files that may be moved away (Inbox
// files, or same-device sources with Delete source): read dates, group by
// base name, rewrite stale metadata dates, then move into the outbox under
// YYYY-MM-DD folders.
func (v *ImportView) processBatch(ctx context.Context, outboxDir string, entries []string) {
	v.processBatchNamed(ctx, outboxDir, entries, nil)
}

// processBatchNamed is processBatch for staged files whose original base names
// (names[path]) differ from their staging names; a path missing from names
// keeps its own base name.
func (v *ImportView) processBatchNamed(ctx context.Context, outboxDir string, entries []string, names map[string]string) {
	if len(entries) == 0 {
		return
	}
	// The batch is visited twice — once to read every file's date, once to move
	// it — so the progress bar spans 2*len(entries), plus one extra tick per
	// file that needs its mtime fixed (U3-07).
	v.setProgress(0, int64(2*len(entries)))
	v.setStatus(fmt.Sprintf("Reading dates from %d files…", len(entries)))

	results, ok := v.probeDates(ctx, entries)
	if !ok {
		return
	}
	items := foldDates(entries, names, results)
	v.setStatus(fmt.Sprintf("Filing %d files into %s…", len(entries), filepath.Base(outboxDir)))
	if !v.fixItems(ctx, items) {
		return
	}
	v.fileEntries(ctx, outboxDir, items, false)
}

// probeDates reads every file's date concurrently. ok is false when the batch
// was cancelled.
func (v *ImportView) probeDates(ctx context.Context, entries []string) ([]dateResult, bool) {
	// The date probes fork exiftool per file (~50–200 ms each); running them
	// strictly sequentially stalled a multi-thousand-file card at 0% for
	// minutes, so they go through a small worker pool (mirroring
	// internal/ui/organize.go's scan pass) that bumps the bar as it reads.
	// Results are indexed by input position so the fold stays deterministic.
	results := make([]dateResult, len(entries))
	workpool.RunIndexed(ctx, len(entries), scan.ExiftoolPoolSize(), func(idx int) {
		v.waitIfPaused()
		if ctx.Err() != nil {
			return
		}
		oldest, _, mtimeOlder := importDateProber(entries[idx])
		results[idx] = dateResult{oldest: oldest, mtimeOlder: mtimeOlder}
		v.bumpProgress()
	})
	if ctx.Err() != nil {
		return nil, false
	}
	return results, true
}

// foldDates turns per-file date reads into fileItems: every file of a pairing
// group gets the group's oldest date. names maps a staged path to its original
// base name (nil, or a missing path: its own base name). The fold runs in
// input order so the result is deterministic.
func foldDates(paths []string, names map[string]string, results []dateResult) []fileItem {
	oldest := make(map[string]time.Time)
	keys := make([]string, len(paths))
	bases := make([]string, len(paths))
	for i, p := range paths {
		bases[i] = names[p]
		if bases[i] == "" {
			bases[i] = filepath.Base(p)
		}
		k := pairKey(p, bases[i])
		keys[i] = k
		if d, ok := oldest[k]; !ok || results[i].oldest.Before(d) {
			oldest[k] = results[i].oldest
		}
	}
	items := make([]fileItem, len(paths))
	for i, p := range paths {
		items[i] = fileItem{
			path:  p,
			name:  bases[i],
			group: keys[i],
			date:  oldest[keys[i]],
			fix:   results[i].mtimeOlder,
			when:  results[i].oldest,
		}
	}
	return items
}

// fixItems runs the metadata-rewrite pass for the items that need it, giving
// it its own slice of the progress bar. It returns false when the batch was
// cancelled.
func (v *ImportView) fixItems(ctx context.Context, items []fileItem) bool {
	var fixes []mtimeFix
	for _, it := range items {
		if it.fix {
			fixes = append(fixes, mtimeFix{path: it.path, when: it.when})
		}
	}
	if len(fixes) == 0 {
		return ctx.Err() == nil
	}
	// The mtime-fix pass gets its own slice of the bar so it doesn't freeze
	// mid-import while it shells out per file.
	done, max := v.progress.load()
	v.setProgress(done, max+int64(len(fixes)))
	return v.fixMtimes(ctx, fixes)
}

// fixMtimes is the mtime-fix pass (U5-06): rewrite each file's metadata date to
// its mtime. It returns false when the batch was cancelled.
func (v *ImportView) fixMtimes(ctx context.Context, fixes []mtimeFix) bool {
	// U5-06: each fix shells out to exiftool (~9 ms), so run them through the
	// same bounded, cancel-aware pool as the date-read pass — scan's exiftool
	// pool has 4 daemons, so cap there. Errors and "ran" flags are indexed by
	// input position; the log lines are emitted in input order after the pool
	// drains so the log stays deterministic.
	workers := scan.ExiftoolPoolSize()
	if len(fixes) < 4 {
		// A handful of fixes is cheaper serially than through the pool
		// (and keeps their progress ticks strictly ordered).
		workers = 1
	}
	fixErrs := make([]error, len(fixes))
	fixRan := make([]bool, len(fixes))
	workpool.RunIndexed(ctx, len(fixes), workers, func(idx int) {
		v.waitIfPaused()
		if ctx.Err() != nil {
			return
		}
		fixRan[idx] = true
		fixErrs[idx] = importSetMediaDate(fixes[idx].path, fixes[idx].when)
		v.bumpProgress()
	})
	// A cancelled batch logs only the fixes that actually ran; the move
	// pass still returns at its own ctx check.
	for i, fix := range fixes {
		if !fixRan[i] {
			continue
		}
		if err := fixErrs[i]; err != nil {
			v.appendLog("[WARN] Could not rewrite creation date on " + filepath.Base(fix.path) + ": " + err.Error())
		} else {
			v.appendLog("Rewrote creation date on " + filepath.Base(fix.path) + " to " + fix.when.Format("2006-01-02"))
		}
	}
	return ctx.Err() == nil
}

// filedNames indexes the names in each Outbox date folder touched by a batch,
// so the duplicate check finds every collision-suffixed copy of a name
// (IMP-06) with one ReadDir per folder instead of a stat per suffix.
type filedNames map[string]map[string][]string // destDir → lookup name → names

// suffixedRe matches a stem that ends in a collision suffix (_N, N ≥ 1).
var suffixedRe = regexp.MustCompile(`^(.*)_[1-9][0-9]*$`)

// lookupKeys returns the names a filed file can be a copy of: itself, and its
// name without a _N collision suffix.
func lookupKeys(name string) []string {
	ext := filepath.Ext(name)
	keys := []string{name}
	if m := suffixedRe.FindStringSubmatch(strings.TrimSuffix(name, ext)); m != nil {
		keys = append(keys, m[1]+ext)
	}
	return keys
}

func (f filedNames) load(dir string) (map[string][]string, error) {
	if m, ok := f[dir]; ok {
		return m, nil
	}
	ents, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	// A date folder that does not exist yet holds nothing filed: the filing
	// pass creates it only for a group it actually files (IM-9).
	m := make(map[string][]string)
	for _, e := range ents {
		for _, k := range lookupKeys(e.Name()) {
			m[k] = append(m[k], e.Name())
		}
	}
	f[dir] = m
	return m, nil
}

func (f filedNames) add(dir, name string) {
	m, ok := f[dir]
	if !ok {
		return // not loaded yet: the next load reads it from disk
	}
	for _, k := range lookupKeys(name) {
		m[k] = append(m[k], name)
	}
}

// twinKind is the outcome of findFiledTwin.
type twinKind int

const (
	noTwin   twinKind = iota
	twinSelf          // src IS a filed file (same inode)
	twinCopy          // a filed file holds identical bytes
)

// findFiledTwin looks for src among what is already filed in destDir under
// baseName or any of its _N collision names (IMP-06), always confirming a
// match byte by byte. See twinFinder.inFolder.
func findFiledTwin(src, destDir, baseName string, names filedNames) (twinKind, string, error) {
	srcInfo, err := os.Stat(src)
	if err != nil {
		return noTwin, "", err
	}
	return (&twinFinder{names: names}).inFolder(src, srcInfo, destDir, baseName)
}

// twinFinder is the filing pass's duplicate check: is src already in the
// library? One per fileEntries call.
type twinFinder struct {
	names filedNames
	// library lists the indexed files of one size (nil: no library lookup,
	// e.g. an Outbox outside the library). IMP-21.
	library func(size int64) []cache.SizedPath
	// quick allows the OPT-11 rule: with the source kept, a candidate with
	// the same name, size, mtime (±2 s) and quick hash is a twin without a
	// full read. Never set when the source may be deleted.
	quick    bool
	srcQuick map[string]string // memo: src → quick hash
}

// find checks destDir first, then the rest of the library.
func (f *twinFinder) find(src, destDir, baseName string) (twinKind, string, error) {
	srcInfo, err := os.Stat(src)
	if err != nil {
		return noTwin, "", err
	}
	kind, twin, err := f.inFolder(src, srcInfo, destDir, baseName)
	if err != nil || kind != noTwin {
		return kind, twin, err
	}
	kind, twin = f.inLibrary(src, srcInfo, destDir, baseName)
	return kind, twin, nil
}

// inFolder looks for src among what is already filed in destDir under
// baseName or any of its _N collision names (IMP-06). It reports twinSelf
// when src IS one of those files — an import folder inside the library, an
// Inbox symlinked into it — where removing it as a duplicate would delete the
// only copy (U-17); SameFile also matches hardlinks, and skipping those just
// leaves the source in place. Sizes are compared before any content is read.
// A read error is returned rather than taken as "different" (IMP-09).
func (f *twinFinder) inFolder(src string, srcInfo fs.FileInfo, destDir, baseName string) (twinKind, string, error) {
	m, err := f.names.load(destDir)
	if err != nil {
		return noTwin, "", err
	}
	// Every filed name this file can be a copy of, and — for a source that
	// itself carries a _N suffix (IMG_1234_1.jpg) — the unsuffixed name too.
	var cands []string
	for _, k := range lookupKeys(baseName) {
		for _, name := range m[k] {
			if !slices.Contains(cands, name) {
				cands = append(cands, name)
			}
		}
	}
	// Exact name first: it is the likeliest twin and the U-17 self case.
	slices.SortStableFunc(cands, func(a, b string) int {
		return cmpBool(a != baseName, b != baseName)
	})
	for _, name := range cands {
		cand := filepath.Join(destDir, name)
		info, err := os.Stat(cand)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return noTwin, "", err
		}
		if os.SameFile(srcInfo, info) {
			return twinSelf, cand, nil
		}
		if !info.Mode().IsRegular() || info.Size() != srcInfo.Size() {
			continue
		}
		same, err := f.sameBytes(src, srcInfo, cand, info, "")
		if err != nil {
			return noTwin, "", err
		}
		if same {
			return twinCopy, cand, nil
		}
	}
	return noTwin, "", nil
}

// inLibrary looks for src among the indexed library files of the same size
// and name family outside destDir (IMP-21): a file filed under another date
// by an older build, moved by Organize or pv-organize, or by hand. A source
// that is itself indexed (an import folder inside the library) is not its
// own twin: without another copy it is filed like any other source, and with
// one it is reported as twinSelf, so it is skipped but never deleted (safety
// rule 1: removing library duplicates is the Duplicates view's job, which
// keeps favorites and face names). Candidates that cannot be read — a stale
// row whose file is gone, an unreadable file — are skipped: filing another
// copy is the safe side.
func (f *twinFinder) inLibrary(src string, srcInfo fs.FileInfo, destDir, baseName string) (twinKind, string) {
	if f.library == nil {
		return noTwin, ""
	}
	cands := f.library(srcInfo.Size())
	indexed := slices.ContainsFunc(cands, func(c cache.SizedPath) bool { return c.Path == src })
	for _, c := range cands {
		if c.Path == src || filepath.Dir(c.Path) == destDir || !sameNameFamily(filepath.Base(c.Path), baseName) {
			continue
		}
		info, err := os.Stat(c.Path)
		if err != nil {
			continue
		}
		if os.SameFile(srcInfo, info) {
			return twinSelf, c.Path
		}
		if !info.Mode().IsRegular() || info.Size() != srcInfo.Size() {
			continue
		}
		if same, err := f.sameBytes(src, srcInfo, c.Path, info, c.QuickHash); err == nil && same {
			if indexed {
				return twinSelf, c.Path
			}
			return twinCopy, c.Path
		}
	}
	return noTwin, ""
}

// sameBytes reports whether src and cand (same size) hold the same bytes.
// A cached quick hash of cand that differs from src's rules it out without
// reading cand. Under the quick rule (OPT-11) a candidate with the same mtime
// (±2 s, FAT) and the same quick hash is taken as identical; everything else
// is compared byte by byte.
func (f *twinFinder) sameBytes(src string, srcInfo fs.FileInfo, cand string, candInfo fs.FileInfo, candQuick string) (bool, error) {
	if candQuick != "" || (f.quick && mtimeClose(srcInfo, candInfo)) {
		sq, err := f.quickOf(src, srcInfo.Size())
		if err != nil {
			return false, err
		}
		if candQuick == "" {
			if candQuick, err = cache.QuickHash(cand, candInfo.Size()); err != nil {
				return false, err
			}
		}
		if sq != candQuick {
			return false, nil
		}
		if f.quick && mtimeClose(srcInfo, candInfo) {
			return true, nil
		}
	}
	return sameContentFn(src, cand)
}

// quickOf returns src's quick hash, memoised for the batch.
func (f *twinFinder) quickOf(src string, size int64) (string, error) {
	if q, ok := f.srcQuick[src]; ok {
		return q, nil
	}
	q, err := cache.QuickHash(src, size)
	if err != nil {
		return "", err
	}
	if f.srcQuick == nil {
		f.srcQuick = make(map[string]string)
	}
	f.srcQuick[src] = q
	return q, nil
}

// mtimeClose reports mtimes equal within 2 s: CopyUnique keeps the source's
// mtime, and FAT stores it in 2 s steps.
func mtimeClose(a, b fs.FileInfo) bool {
	d := a.ModTime().Sub(b.ModTime())
	return d <= 2*time.Second && d >= -2*time.Second
}

// sameNameFamily reports whether a and b can be copies of each other by name:
// equal, or equal once a _N collision suffix is dropped (lookupKeys).
func sameNameFamily(a, b string) bool {
	ka := lookupKeys(a)
	for _, k := range lookupKeys(b) {
		if slices.Contains(ka, k) {
			return true
		}
	}
	return false
}

// libraryLookup returns the library lookup for a batch filed into outboxDir,
// or nil when there is none (IMP-21).
func (v *ImportView) libraryLookup(outboxDir string) func(size int64) []cache.SizedPath {
	if v.LibraryTwins == nil {
		return nil
	}
	return func(size int64) []cache.SizedPath { return v.LibraryTwins(outboxDir, size) }
}

// relToOutbox shortens a library path for the log: relative to the Outbox
// when it is inside it, else as is.
func relToOutbox(outboxDir, p string) string {
	if rel, err := filepath.Rel(outboxDir, p); err == nil && filepath.IsLocal(rel) {
		return rel
	}
	return p
}

func cmpBool(a, b bool) int {
	switch {
	case a == b:
		return 0
	case !a:
		return -1
	default:
		return 1
	}
}

// batchFile is an item a filing pass has accepted for filing.
type batchFile struct {
	path string
	size int64
}

// batchFiles indexes accepted items by destDir + lookup name (lookupKeys), the
// in-batch counterpart of filedNames (IMP-13).
type batchFiles map[string][]batchFile

// find returns an accepted item with the same bytes as src that would be
// filed under baseName (or one of its _N forms) in destDir, or "". Sizes are
// compared before any content is read.
func (b batchFiles) find(src, destDir, baseName string) (string, error) {
	var info fs.FileInfo
	var checked []string
	for _, k := range lookupKeys(baseName) {
		for _, bf := range b[destDir+"\x00"+k] {
			if bf.path == src || slices.Contains(checked, bf.path) {
				continue
			}
			checked = append(checked, bf.path)
			if info == nil {
				var err error
				if info, err = os.Stat(src); err != nil {
					return "", err
				}
			}
			if bf.size != info.Size() {
				continue
			}
			same, err := sameContentFn(src, bf.path)
			if err != nil {
				return "", err
			}
			if same {
				return bf.path, nil
			}
		}
	}
	return "", nil
}

// add records src as accepted for filing under baseName in destDir.
func (b batchFiles) add(src, destDir, baseName string) error {
	info, err := os.Stat(src)
	if err != nil {
		return err
	}
	for _, k := range lookupKeys(baseName) {
		key := destDir + "\x00" + k
		b[key] = append(b[key], batchFile{path: src, size: info.Size()})
	}
	return nil
}

// toFile is one item the filing pass will move or copy into destDir.
type toFile struct {
	it         fileItem
	destDir    string
	baseName   string
	dateFolder string
}

// groupSuffix returns the first collision suffix n that is free for every
// member of a pairing group, so RAW+JPEG siblings keep matching base names
// (IMP-10). A lone file gets its own first free suffix, as before.
func groupSuffix(group []toFile) int {
	for n := 0; n <= fsutil.MaxCollisionSuffix; n++ {
		free := true
		for _, tf := range group {
			if fsutil.Taken(fsutil.SuffixName(tf.destDir, tf.baseName, n)) {
				free = false
				break
			}
		}
		if free {
			return n
		}
	}
	return 0 // let the per-file name search pick
}

// fileEntries is the filing pass: file every item into outboxDir/YYYY-MM-DD.
// With keepSource the item is copied and its source left alone (an import
// folder without Delete source); otherwise it is moved.
func (v *ImportView) fileEntries(ctx context.Context, outboxDir string, items []fileItem, keepSource bool) {
	// Cross-device moves are copies first: MoveUniqueDeferred fsyncs nothing
	// and removes no source, so the copied entries are batched here and their
	// destination directories fsynced once each before any source is unlinked
	// (U5-09). pending is flushed every 64 files and by the deferred call on an
	// early return, so a cancelled run still makes what it copied durable and
	// removes the sources.
	var pending []pendingMove
	flush := func() {
		if len(pending) == 0 {
			return
		}
		byDir := make(map[string][]pendingMove)
		var dirOrder []string
		for _, pm := range pending {
			if _, ok := byDir[pm.destDir]; !ok {
				dirOrder = append(dirOrder, pm.destDir)
			}
			byDir[pm.destDir] = append(byDir[pm.destDir], pm)
		}
		for _, dir := range dirOrder {
			group := byDir[dir]
			if err := syncDir(dir); err != nil {
				// Without the directory fsync the new entries may not survive
				// a power loss, so keep every source of this directory.
				for _, pm := range group {
					v.statErrors.Add(1)
					v.appendLog("[ERROR] Could not move " + pm.baseName + ": " + err.Error())
				}
				continue
			}
			for _, pm := range group {
				// SAFE-01: re-read the copy from disk (not the page cache)
				// before the source, the only other copy, is unlinked.
				if pm.sum != nil {
					if err := verifyCopyFn(pm.dest, pm.sum); err != nil {
						v.statErrors.Add(1)
						v.appendLog("[ERROR] The copy of " + pm.src + " failed verification: " + err.Error() + " (source kept, copy removed)")
						_ = os.Remove(pm.dest)
						continue
					}
				}
				if err := os.Remove(pm.src); err != nil {
					v.statErrors.Add(1)
					v.appendLog("[ERROR] Could not remove source " + pm.src + " after copying to " + pm.dest + ": " + err.Error())
					continue
				}
				v.statMoved.Add(1)
				v.noteFiled(pm.dest, pm.it)
				v.appendLog(fmt.Sprintf("[OK] Moved %s -> %s", pm.baseName, filepath.Join(pm.dateFolder, filepath.Base(pm.dest))))
			}
		}
		pending = pending[:0]
	}
	defer flush()

	// Pass 1: skip what is already filed; collect the rest per pairing group.
	madeDirs := make(map[string]bool) // OPT-06: one MkdirAll per date folder
	names := make(filedNames)
	twins := &twinFinder{
		names:   names,
		library: v.libraryLookup(outboxDir),
		// The quick rule never applies when the source may be removed
		// (safety rule 2).
		quick: keepSource && !v.verifyTwins,
	}
	// accepted indexes the items pass 1 has already decided to file, so a
	// second identical file in the same batch (a Google Takeout photo in its
	// year folder and in an album) is caught before pass 2 files both (IMP-13).
	accepted := make(batchFiles)
	groups := make(map[string][]toFile)
	var groupOrder []string
	for _, it := range items {
		v.waitIfPaused()
		if ctx.Err() != nil {
			return
		}
		baseName := it.name
		if baseName == "" {
			baseName = filepath.Base(it.path)
		}
		dateFolder := it.date.Format("2006-01-02")
		destDir := filepath.Join(outboxDir, dateFolder)
		kind, twin, err := twins.find(it.path, destDir, baseName)
		inBatch := false
		if err == nil && kind == noTwin {
			twin, err = accepted.find(it.path, destDir, baseName)
			if twin != "" {
				kind, inBatch = twinCopy, true
			}
		}
		if err != nil {
			v.statErrors.Add(1)
			v.appendLog("[ERROR] Could not compare " + baseName + " with " + dateFolder + ": " + err.Error() + " (source kept)")
			v.bumpProgress()
			continue
		}
		switch kind {
		case twinSelf:
			v.statSkipped.Add(1)
			if filepath.Dir(twin) == destDir {
				v.appendLog(fmt.Sprintf("[SKIP] %s is already filed in %s", baseName, dateFolder))
			} else {
				v.appendLog(fmt.Sprintf("[SKIP] %s is already in the library at %s", it.path, twin))
			}
			v.bumpProgress()
			continue
		case twinCopy:
			if !keepSource {
				if err := os.Remove(it.path); err != nil {
					v.statErrors.Add(1)
					v.appendLog("[ERROR] Could not remove duplicate " + baseName + ": " + err.Error())
					v.bumpProgress()
					continue
				}
			}
			v.statSkipped.Add(1)
			switch {
			case inBatch:
				v.appendLog(fmt.Sprintf("[SKIP] %s is identical to %s, filed by this import", it.path, twin))
			case filepath.Dir(twin) != destDir:
				v.appendLog(fmt.Sprintf("[SKIP] %s already in the library as %s (identical)", baseName, relToOutbox(outboxDir, twin)))
			default:
				v.appendLog(fmt.Sprintf("[SKIP] %s already in %s as %s (identical)", baseName, dateFolder, filepath.Base(twin)))
			}
			v.bumpProgress()
			continue
		}
		if err := accepted.add(it.path, destDir, baseName); err != nil {
			v.statErrors.Add(1)
			v.appendLog("[ERROR] Could not read " + it.path + ": " + err.Error() + " (source kept)")
			v.bumpProgress()
			continue
		}
		key := destDir + "\x00" + it.group
		if _, ok := groups[key]; !ok {
			groupOrder = append(groupOrder, key)
		}
		groups[key] = append(groups[key], toFile{it: it, destDir: destDir, baseName: baseName, dateFolder: dateFolder})
	}

	// Copies need room on the Outbox's filesystem; renames don't (IMP-23).
	if !v.roomToFile(outboxDir, groupOrder, groups, keepSource) {
		return
	}

	// Pass 2: file each group under one shared collision suffix. A date
	// folder is created only here, for a group that is actually filed, so a
	// batch whose files all turn out to be copies of library files leaves
	// no empty date folders behind (IM-9).
	for _, key := range groupOrder {
		group := groups[key]
		if ctx.Err() != nil {
			return
		}
		if destDir := group[0].destDir; !madeDirs[destDir] {
			if err := os.MkdirAll(destDir, 0o755); err != nil {
				v.statErrors.Add(int64(len(group)))
				v.appendLog(fmt.Sprintf("[ERROR] mkdir %s: %v (%d files kept)", destDir, err, len(group)))
				for range group {
					v.bumpProgress()
				}
				continue
			}
			madeDirs[destDir] = true
		}
		n := groupSuffix(group)
		for _, tf := range group {
			v.waitIfPaused()
			if ctx.Err() != nil {
				return
			}
			src := tf.it.path
			base := filepath.Base(fsutil.SuffixName(tf.destDir, tf.baseName, n))
			var dest string
			var copied bool
			var sum []byte
			var err error
			switch {
			case keepSource:
				dest, err = fsutil.CopyUnique(ctx, src, tf.destDir, base)
			case v.verifyCopies:
				dest, copied, sum, err = fsutil.MoveUniqueDeferredSum(ctx, src, tf.destDir, base)
			default:
				dest, copied, err = fsutil.MoveUniqueDeferred(ctx, src, tf.destDir, base)
			}
			switch {
			case err != nil:
				v.statErrors.Add(1)
				v.appendLog("[ERROR] Could not file " + tf.baseName + ": " + err.Error())
			case keepSource:
				names.add(tf.destDir, filepath.Base(dest))
				v.statMoved.Add(1)
				v.noteFiled(dest, tf.it)
				v.appendLog(fmt.Sprintf("[OK] Copied %s -> %s", tf.baseName, filepath.Join(tf.dateFolder, filepath.Base(dest))))
			case copied:
				// Cross-device: the bytes are in destDir but its entry isn't
				// durable yet and src is still the only other copy, so defer the
				// fsync + remove to flush.
				names.add(tf.destDir, filepath.Base(dest))
				pending = append(pending, pendingMove{
					src:        src,
					dest:       dest,
					destDir:    tf.destDir,
					baseName:   tf.baseName,
					dateFolder: tf.dateFolder,
					it:         tf.it,
					sum:        sum,
				})
				if len(pending) >= 64 {
					flush()
				}
			default:
				names.add(tf.destDir, filepath.Base(dest))
				v.statMoved.Add(1)
				v.noteFiled(dest, tf.it)
				v.appendLog(fmt.Sprintf("[OK] Moved %s -> %s", tf.baseName, filepath.Join(tf.dateFolder, filepath.Base(dest))))
			}
			v.bumpProgress()
		}
	}
}

// spaceProblem says why need more bytes do not fit on dir's filesystem, or ""
// when they do. A reserve of max(1 GiB, 2 %) is kept free so a big import
// never starves the index, the thumbnail cache and the rest of the system on
// the same filesystem (IMP-23). An unknown free space is not a problem: a
// failing copy is still caught per file.
func spaceProblem(dir string, need uint64) string {
	if need == 0 {
		return ""
	}
	avail, total, err := freeSpaceFn(dir)
	if err != nil {
		return ""
	}
	reserve := max(uint64(1)<<30, total/50)
	if avail >= reserve && avail-reserve >= need {
		return ""
	}
	return fmt.Sprintf("needs %s, %s free of which %s is kept in reserve",
		format.Bytes(int64(need)), format.Bytes(int64(avail)), format.Bytes(int64(reserve)))
}

// spaceLine describes dir's filesystem for the import dialog: free bytes,
// total, and what is usable once the reserve spaceProblem keeps is set
// aside. "" when the free space cannot be read.
func spaceLine(dir string) string {
	avail, total, err := freeSpaceFn(dir)
	if err != nil || total == 0 {
		return ""
	}
	reserve := max(uint64(1)<<30, total/50)
	var usable uint64
	if avail > reserve {
		usable = avail - reserve
	}
	return fmt.Sprintf("Outbox free space: %s of %s (%s usable, %s kept in reserve)",
		format.Bytes(int64(avail)), format.Bytes(int64(total)), format.Bytes(int64(usable)), format.Bytes(int64(reserve)))
}

// refreshSpace re-reads the Outbox's free space for the dialog. It stats the
// filesystem, so call it off the frame goroutine.
func (v *ImportView) refreshSpace(outbox string) {
	line := ""
	if outbox != "" {
		line = spaceLine(outbox)
	}
	v.mu.Lock()
	v.spaceMsg = line
	v.mu.Unlock()
	if v.invalidate != nil {
		v.invalidate()
	}
}

// roomToFile checks, once per batch, that the files pass 2 will copy fit on
// the Outbox's filesystem (IMP-23). Renames need no room: only kept sources
// and sources on another filesystem count. When they don't fit, nothing is
// filed, every source is kept, and it reports false.
func (v *ImportView) roomToFile(outboxDir string, order []string, groups map[string][]toFile, keepSource bool) bool {
	var need uint64
	n := 0
	sameDev := map[string]bool{}
	for _, key := range order {
		for _, tf := range groups[key] {
			n++
			if !keepSource {
				dir := filepath.Dir(tf.it.path)
				same, ok := sameDev[dir]
				if !ok {
					same = fsutil.SameDevice(dir, outboxDir)
					sameDev[dir] = same
				}
				if same {
					continue
				}
			}
			if fi, err := os.Stat(tf.it.path); err == nil {
				need += uint64(fi.Size())
			}
		}
	}
	p := spaceProblem(outboxDir, need)
	if p == "" {
		return true
	}
	v.statErrors.Add(1)
	v.appendLog(fmt.Sprintf("[ERROR] Not enough space in %s to file %d files: %s (sources kept)", outboxDir, n, p))
	for range n {
		v.bumpProgress()
	}
	return false
}

// preflightSpace estimates, before anything is written, how many bytes this
// run will add to the Outbox's filesystem, leaving out files that probably are
// already in the library (same size and name family, IMP-21), and refuses the
// whole run before anything is written when they do not fit (IMP-23). Each ZIP
// and batch is still checked again before it is written (extractZip,
// roomToFile), since the estimate cannot see twins found later.
func (v *ImportView) preflightSpace(ctx context.Context, cfg Config, importDirs, zipFiles []string, deleteSrc bool, skipZip func(string) bool) bool {
	library := v.libraryLookup(cfg.OutboxDir)
	inLibrary := func(size int64, base string) bool {
		if library == nil {
			return false
		}
		for _, c := range library(size) {
			if sameNameFamily(filepath.Base(c.Path), base) {
				return true
			}
		}
		return false
	}
	sameDev := map[string]bool{}
	onOutboxFS := func(dir string) bool {
		same, ok := sameDev[dir]
		if !ok {
			same = fsutil.SameDevice(dir, cfg.OutboxDir)
			sameDev[dir] = same
		}
		return same
	}
	var need uint64
	addZip := func(z string) {
		if skipZip(z) {
			return
		}
		r, err := zip.OpenReader(z)
		if err != nil && (r == nil || !errors.Is(err, zip.ErrInsecurePath)) {
			return
		}
		defer r.Close() //nolint:errcheck // read-only archive
		for _, f := range r.File {
			if name, media := zipMedia(f); media && !inLibrary(int64(f.UncompressedSize64), path.Base(name)) {
				need += f.UncompressedSize64
			}
		}
	}
	for _, z := range zipFiles {
		addZip(z)
	}
	// The Inbox is filed onto the Outbox's filesystem, so every media file
	// already on another filesystem has to be copied there.
	_ = scan.WalkMediaPathsErr(ctx, cfg.InboxDir, func(string, error) {}, func(p string, _ scan.MediaType) error {
		if !onOutboxFS(filepath.Dir(p)) {
			if fi, err := os.Stat(p); err == nil && !inLibrary(fi.Size(), filepath.Base(p)) {
				need += uint64(fi.Size())
			}
		}
		return nil
	})
	for _, src := range importDirs {
		_ = scan.WalkVisibleFilesErr(ctx, src, func(string, error) {}, func(p string) error {
			if strings.EqualFold(filepath.Ext(p), ".zip") {
				addZip(p)
				return nil
			}
			if scan.DetectType(p) == scan.TypeUnknown {
				return nil
			}
			// Delete source renames a file already on the Outbox's
			// filesystem; anything else is a copy.
			if !deleteSrc || !onOutboxFS(filepath.Dir(p)) {
				if fi, err := os.Stat(p); err == nil && !inLibrary(fi.Size(), filepath.Base(p)) {
					need += uint64(fi.Size())
				}
			}
			return nil
		})
	}
	if ctx.Err() != nil {
		return false
	}
	v.refreshSpace(cfg.OutboxDir)
	if p := spaceProblem(cfg.OutboxDir, need); p != "" {
		v.statErrors.Add(1)
		msg := fmt.Sprintf("Not enough space in %s for this import: it %s. Nothing was imported; free some space and press Start again.", cfg.OutboxDir, p)
		v.appendLog("[ERROR] " + msg)
		v.setStatus(msg)
		return false
	}
	return true
}

// stagedFile is a file staged for filing, with the base name it had at its
// source (IMP-14).
type stagedFile struct {
	path string
	name string
}

// zipResult is what extractZip did with one ZIP.
type zipResult struct {
	files    []stagedFile // the staged media entries
	stageDir string       // the ZIP's staging directory ("" when nothing was extracted)
	// complete: every entry that is not a directory or macOS/hidden junk was
	// extracted or found in the library, so deleting the ZIP loses nothing
	// (IMP-02). mediaComplete: the same, counting media entries only (IMP-24).
	complete, mediaComplete bool
}

// zipMedia reports whether a ZIP entry is one import extracts, with its
// slash-separated name: not a directory, not hidden/macOS junk, a media type.
func zipMedia(f *zip.File) (name string, media bool) {
	// Windows tools may write "\" separators (IMP-12).
	name = strings.ReplaceAll(f.Name, `\`, "/")
	if f.FileInfo().IsDir() || strings.HasSuffix(name, "/") || zipJunkName(name) {
		return name, false
	}
	return name, scan.DetectType(path.Base(name)) != scan.TypeUnknown
}

// extractZip extracts the media entries of zipPath under stageRoot and
// returns the staged files. Each ZIP gets its own directory, <stageRoot>/<zip
// stem>[_N], and every entry keeps its directory inside it, so same-named
// files from different archive folders neither collide nor pair up (IMP-15).
// An entry directory that is not local (absolute, "..") falls back to the
// ZIP's directory, so nothing escapes it (IMP-12). A failed entry, a non-media
// entry (which import never extracts) or a cancel leaves something that exists
// only in the ZIP, so the caller must keep it (IMP-02).
//
// Before anything is written the ZIP's media must fit on stageRoot's
// filesystem (IMP-23), and an entry identical to a library file of the same
// size and name family is compared straight from the archive and skipped
// without being written (OPT-13). Every failure is counted in statErrors.
func (v *ImportView) extractZip(ctx context.Context, zipPath, stageRoot, outboxDir string) (res zipResult) {
	r, err := zip.OpenReader(zipPath)
	// Names that are absolute or contain ".." make OpenReader return
	// ErrInsecurePath alongside a usable reader (GODEBUG=zipinsecurepath=0);
	// such entry directories are dropped below, so that is harmless (IMP-12).
	if err != nil && (r == nil || !errors.Is(err, zip.ErrInsecurePath)) {
		v.statErrors.Add(1)
		v.appendLog("[ERROR] Failed to open ZIP " + zipPath + ": " + err.Error())
		return zipResult{}
	}
	defer r.Close() //nolint:errcheck // read-only archive
	library := v.libraryLookup(outboxDir)
	// libraryCands lists the library files an entry may already be: same
	// size and name family (OPT-13).
	libraryCands := func(f *zip.File, base string) []string {
		if library == nil {
			return nil
		}
		var out []string
		for _, c := range library(int64(f.UncompressedSize64)) {
			if sameNameFamily(filepath.Base(c.Path), base) {
				out = append(out, c.Path)
			}
		}
		return out
	}
	// The central directory is already loaded: sum what will be written,
	// leaving out entries that are probably in the library already. Each
	// entry's candidates are looked up once (an index query) and reused by
	// the extract loop below (U-6).
	var need uint64
	cands := make([][]string, len(r.File))
	for i, f := range r.File {
		if name, media := zipMedia(f); media {
			cands[i] = libraryCands(f, path.Base(name))
			if len(cands[i]) == 0 {
				need += f.UncompressedSize64
			}
		}
	}
	if p := spaceProblem(stageRoot, need); p != "" {
		v.statErrors.Add(1)
		v.appendLog(fmt.Sprintf("[ERROR] Not enough space to extract %s: %s (ZIP kept)", filepath.Base(zipPath), p))
		return zipResult{}
	}
	var extracted []stagedFile
	var stageDir string
	complete, mediaComplete := true, true
	nonMedia, hidden := 0, 0
	// The ZIP's directory is claimed on its first media entry, so an archive
	// with nothing to extract leaves nothing behind.
	claim := func() error {
		if stageDir != "" {
			return nil
		}
		if err := os.MkdirAll(stageRoot, 0o755); err != nil {
			return err
		}
		stem := strings.TrimSuffix(filepath.Base(zipPath), filepath.Ext(zipPath))
		if stem == "" || strings.HasPrefix(stem, ".") {
			stem = "zip" + stem // never a hidden dir: the Inbox walk would skip it
		}
		for n := 0; n <= fsutil.MaxCollisionSuffix; n++ {
			dir := filepath.Join(stageRoot, stem)
			if n > 0 {
				dir = filepath.Join(stageRoot, fmt.Sprintf("%s_%d", stem, n))
			}
			err := os.Mkdir(dir, 0o755)
			if err == nil {
				stageDir = dir
				return nil
			}
			if !errors.Is(err, fs.ErrExist) {
				return err
			}
		}
		return fmt.Errorf("no free folder name for %s in %s", stem, stageRoot)
	}
	for i, f := range r.File {
		// Honour Pause / Cancel between archive entries so a multi-GB ZIP
		// stops promptly instead of extracting to completion after the user
		// hit Cancel. (WriteUniqueAt below only publishes an entry via an
		// atomic rename after fsync, so an interrupted io.Copy leaves at most a
		// .tmp — never a truncated file at the final name — and an early return
		// here leaves nothing behind.)
		v.waitIfPaused()
		if ctx.Err() != nil {
			return zipResult{files: extracted, stageDir: stageDir}
		}
		name, media := zipMedia(f)
		if !media {
			if f.FileInfo().IsDir() || strings.HasSuffix(name, "/") || zipMetadataName(name) {
				continue
			}
			// A hidden entry that is not OS metadata (Android's
			// Pictures/.private/, .trashed-*) is never extracted — the
			// Inbox walk skips hidden paths — so it exists only in the
			// ZIP: keep the archive (IM-1). A hidden media entry also
			// means the ZIP's media did not all reach the library.
			if zipJunkName(name) {
				hidden++
				if scan.DetectType(path.Base(name)) != scan.TypeUnknown {
					mediaComplete = false
				}
			} else {
				nonMedia++
			}
			complete = false
			continue
		}
		base := path.Base(name)
		if twin := v.zipEntryInLibrary(ctx, f, cands[i]); twin != "" {
			v.statSkipped.Add(1)
			v.appendLog(fmt.Sprintf("[SKIP] %s (in %s) already in the library as %s (identical)", name, filepath.Base(zipPath), relToOutbox(outboxDir, twin)))
			continue
		}
		if err := claim(); err != nil {
			v.statErrors.Add(1)
			v.appendLog("[ERROR] Failed to create a staging folder for " + filepath.Base(zipPath) + ": " + err.Error())
			return zipResult{files: extracted, stageDir: stageDir}
		}
		dir := stageDir
		if d := filepath.FromSlash(path.Clean(path.Dir(name))); d != "." && filepath.IsLocal(d) {
			dir = filepath.Join(stageDir, d)
			if err := os.MkdirAll(dir, 0o755); err != nil {
				v.statErrors.Add(1)
				v.appendLog("[ERROR] Failed to extract " + name + " from " + filepath.Base(zipPath) + ": " + err.Error())
				complete, mediaComplete = false, false
				continue
			}
		}
		rc, err := f.Open()
		if err != nil {
			v.statErrors.Add(1)
			v.appendLog("[ERROR] Failed to open " + name + " in " + filepath.Base(zipPath) + ": " + err.Error())
			complete, mediaComplete = false, false
			continue
		}
		// Crash-safe extract: WriteUniqueAt streams into a temp, fsyncs, and
		// renames it onto a free name — so an interrupted extraction (cancel,
		// full disk, power loss) never leaves a truncated file that the next
		// import's inbox walk would file into the library as valid media. The
		// entry's archived time becomes the mtime, the dating fallback for
		// media without metadata (IMP-05).
		dest, err := fsutil.WriteUniqueAt(ctx, dir, base, rc, zipEntryTime(f))
		rc.Close()
		if err != nil {
			if ctx.Err() != nil {
				return zipResult{files: extracted, stageDir: stageDir}
			}
			v.statErrors.Add(1)
			v.appendLog("[ERROR] Failed to extract " + name + " from " + filepath.Base(zipPath) + ": " + err.Error())
			complete, mediaComplete = false, false
			continue
		}
		extracted = append(extracted, stagedFile{path: dest, name: base})
	}
	if nonMedia > 0 {
		v.appendLog(fmt.Sprintf("%s holds %d non-media entries; it is never deleted after import.", filepath.Base(zipPath), nonMedia))
	}
	if hidden > 0 {
		v.appendLog(fmt.Sprintf("%s holds %d entries in hidden folders or with hidden names that import does not extract; it is never deleted after import.", filepath.Base(zipPath), hidden))
	}
	return zipResult{files: extracted, stageDir: stageDir, complete: complete, mediaComplete: mediaComplete}
}

// zipEntryInLibrary stream-compares entry f with each candidate library file
// and returns the first identical one, or "" (OPT-13). Nothing is written: a
// duplicate costs one decompression instead of a write, an fsync and a second
// comparison. The CRC in the central directory is never trusted on its own,
// because Delete source may remove the ZIP afterwards; any read error just
// means "extract it".
func (v *ImportView) zipEntryInLibrary(ctx context.Context, f *zip.File, cands []string) string {
	for _, c := range cands {
		if ctx.Err() != nil {
			return ""
		}
		rc, err := f.Open()
		if err != nil {
			return ""
		}
		same, err := fsutil.SameReaderContent(fsutil.NewContextReader(ctx, rc), c, int64(f.UncompressedSize64))
		rc.Close()
		if err == nil && same {
			return c
		}
	}
	return ""
}

// zipEntryTime returns the time to stamp on an extracted entry, or zero for
// "unknown" (WriteUniqueAt then leaves the extraction time). Go reports an
// entry carrying only the MS-DOS timestamp in time.UTC, but that field is a
// naive local wall clock, so it is re-read in time.Local; an extended
// timestamp comes with a real offset and is kept. A zeroed DOS field (1979/80)
// or a time in the future is treated as unknown.
func zipEntryTime(f *zip.File) time.Time {
	t := f.Modified
	if t.IsZero() || t.Year() <= 1980 {
		return time.Time{}
	}
	if t.Location() == time.UTC {
		t = time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), 0, time.Local)
	}
	if t.After(time.Now().Add(24 * time.Hour)) {
		return time.Time{}
	}
	return t
}

// zipMetadataName reports archive entries that are operating-system metadata
// and hold nothing of the user's: macOS AppleDouble forks (._*), __MACOSX/,
// .DS_Store, Windows Thumbs.db / desktop.ini and Android's regenerated
// .thumbnails/ caches. Only these may be dropped without keeping the ZIP;
// any other hidden entry (zipJunkName) is user data import does not extract,
// so the archive is kept (IM-1).
func zipMetadataName(name string) bool {
	parts := strings.FieldsFunc(name, func(r rune) bool { return r == '/' || r == '\\' })
	for i, part := range parts {
		switch {
		case part == "__MACOSX", part == ".thumbnails" && i < len(parts)-1:
			return true
		case i == len(parts)-1:
			if strings.HasPrefix(part, "._") || part == ".DS_Store" ||
				strings.EqualFold(part, "Thumbs.db") || strings.EqualFold(part, "desktop.ini") {
				return true
			}
		}
	}
	return false
}

// zipJunkName reports archive entries that are hidden or macOS metadata: any
// path component that starts with "." (._IMG.jpg, .Trashes/…) or is __MACOSX.
// Both "/" and Windows "\" separators split components (IMP-12).
func zipJunkName(name string) bool {
	for _, part := range strings.FieldsFunc(name, func(r rune) bool { return r == '/' || r == '\\' }) {
		if part == "." {
			continue
		}
		if strings.HasPrefix(part, ".") || part == "__MACOSX" {
			return true
		}
	}
	return false
}
