package ui

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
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
)

// mountDeviceFn / unmountDeviceFn are the udisksctl calls the SD-card picker
// makes, indirected so tests can stub them.
var (
	mountDeviceFn   = mountDevice
	unmountDeviceFn = unmountDevice
)

// inboxProbe reports whether the Inbox holds at least one importable file,
// indirected so tests can stall the probe.
var inboxProbe = inboxHasFiles

// ImportView is the modal "import media" overlay. It runs in three phases:
//   - phase 1: extract user-supplied ZIPs into the inbox
//   - phase 2: process anything currently in the inbox as one batch
//   - phase 3: walk each user-supplied directory; copy and process each
//     subdirectory as its own batch.
//
// File-dialog gaps are filled with text inputs since Gio has no native
// folder/file picker.
type ImportView struct {
	Open    bool
	OnClose func()
	// OnFinished, when set, runs on the import goroutine once an import that
	// filed at least one file has ended, with the outbox it filed into. The
	// window wires it to Controller.IndexImported so the new photos appear
	// without a manual rescan (I-03 step 4). Set once, before the first Show.
	OnFinished func(outboxDir string)

	// Shared task plumbing (taskui.go): mu, statusMsg, log, progress, scope, invalidate, logList.
	taskView

	importDirs   []string
	zipFiles     []string
	statMoved    atomic.Int64
	statSkipped  atomic.Int64
	statErrors   atomic.Int64
	running      bool
	starting     bool // a Start click's background inbox probe is in flight.
	finished     bool // at least one import has completed since the overlay opened
	deleteSource bool
	cancelImport context.CancelFunc

	// showGen invalidates a background importDirsProblem check started by
	// Show: a newer Show (or one with dirs unset) must not be overwritten by
	// an older check landing late (U5-08). Guarded by mu.
	showGen int

	// SD-card picker state. sdShown toggles the inline device list under the
	// add row; sdDevices is the last lsblk snapshot; sdError surfaces a
	// detection or mount failure. sdMounts records devices we mounted
	// ourselves so they can be unmounted automatically when the import
	// finishes (or the overlay is closed).
	sdShown    bool
	sdDevices  []removableDevice
	sdError    string
	sdScanning bool
	sdBusyDev  string // device path currently being mounted, "" otherwise
	sdMounts   []sdMount
	sdBtns     []widget.Clickable

	// UI state.
	closeBtn      widget.Clickable
	startBtn      widget.Clickable
	cancelBtn     widget.Clickable
	addDirBtn     widget.Clickable
	addZipBtn     widget.Clickable
	addSDBtn      widget.Clickable
	sdRefreshBtn  widget.Clickable
	sdHideBtn     widget.Clickable
	deleteCheck   widget.Bool
	addPathEditor widget.Editor
}

// sdMount tracks a removable device that the import view mounted itself.
// After the import completes (or the user closes the overlay) the mount is
// released via udisksctl so the user can safely pull the card.
type sdMount struct {
	DevicePath string
}

// NewImportView wires the import overlay.
func NewImportView(invalidate func()) *ImportView {
	v := &ImportView{}
	v.initTaskView(invalidate)
	v.addPathEditor.SingleLine = true
	v.addPathEditor.Submit = true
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
	v.sdMounts = nil
	v.sdBtns = nil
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
		if v.invalidate != nil {
			v.invalidate()
		}
	}()
}

// ShowForDevice opens the overlay and queues the given removable device as
// the sole import source, optionally toggling "delete source after import"
// to the requested value. Used by the SD-card prompt to skip the manual
// "click SD Card → click device" dance.
func (v *ImportView) ShowForDevice(dev removableDevice, deleteSource bool) {
	v.Show()
	v.mu.Lock()
	v.deleteCheck.Value = deleteSource
	v.deleteSource = deleteSource
	v.mu.Unlock()
	if GetConfig().ImportDeleteSource != deleteSource {
		UpdateConfig(func(c *Config) { c.ImportDeleteSource = deleteSource })
	}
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
	// Written under mu so Show's background dir check (which reads it under
	// mu) can't see a torn/stale value.
	v.Open = false
	v.mu.Unlock()
	if len(mounts) > 0 {
		go v.unmountAll(mounts)
	}
	if v.OnClose != nil {
		v.OnClose()
	}
}

func (v *ImportView) unmountAll(mounts []sdMount) {
	for _, m := range mounts {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		if err := unmountDeviceFn(ctx, m.DevicePath); err != nil {
			v.appendLog("[WARN] Could not unmount " + m.DevicePath + ": " + err.Error())
		} else {
			v.appendLog("Unmounted " + m.DevicePath + ".")
		}
		cancel()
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
	devices, err := listRemovableDevices()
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
// in sdMounts so they get unmounted after the import finishes.
func (v *ImportView) handleSDDeviceClick(dev removableDevice) {
	v.mu.Lock()
	if v.sdBusyDev != "" {
		v.mu.Unlock()
		return
	}
	v.sdBusyDev = dev.Path
	v.sdError = ""
	v.mu.Unlock()
	if v.invalidate != nil {
		v.invalidate()
	}

	mountPath := dev.Mountpoint
	mountedByUs := false
	if mountPath == "" {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		path, err := mountDeviceFn(ctx, dev.Path)
		cancel()
		if err != nil {
			v.mu.Lock()
			v.sdBusyDev = ""
			v.sdError = err.Error()
			v.mu.Unlock()
			v.appendLog("[ERROR] Mount " + dev.Path + ": " + err.Error())
			if v.invalidate != nil {
				v.invalidate()
			}
			return
		}
		mountPath = path
		mountedByUs = true
		v.appendLog("Mounted " + dev.Path + " at " + mountPath + ".")
	} else {
		v.appendLog("Using already-mounted " + dev.Path + " at " + mountPath + ".")
	}

	v.mu.Lock()
	v.sdBusyDev = ""
	running := v.running
	already := slices.Contains(v.importDirs, mountPath)
	if !already {
		v.importDirs = append(v.importDirs, mountPath)
	}
	if mountedByUs {
		v.sdMounts = append(v.sdMounts, sdMount{DevicePath: dev.Path})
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
		v.mu.Unlock()
	}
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
			layout.Rigid(layout.Spacer{Height: unit.Dp(8)}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return v.layoutAddRow(gtx, th)
			}),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				if !sdShown {
					return layout.Dimensions{}
				}
				return layout.Inset{Top: unit.Dp(8)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
					return v.layoutSDPicker(gtx, th, devSnapshot, sdError, sdScanning, sdBusyDev)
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
		layout.Rigid(material.Button(th.Theme, &v.addSDBtn, "SD Card").Layout),
	)
}

// layoutSDPicker renders the inline removable-device picker shown after the
// user clicks the "SD Card" button. Each device is a clickable row; clicking
// one mounts it (in the background) and adds the mount point as an import
// source. The header row exposes Refresh and Hide.
func (v *ImportView) layoutSDPicker(gtx layout.Context, th *Theme, devices []removableDevice, errMsg string, scanning bool, busyDev string) layout.Dimensions {
	header := func(gtx layout.Context) layout.Dimensions {
		return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
			layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
				msg := "Removable devices — click one to mount and add as a source."
				if scanning {
					msg = "Scanning for removable devices…"
				} else if errMsg != "" {
					msg = "Error: " + errMsg
				} else if len(devices) == 0 {
					msg = "No removable devices found. Insert an SD card or USB drive and click Refresh."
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
	for i, dev := range devices {
		if i >= len(v.sdBtns) {
			break
		}
		btn := &v.sdBtns[i]
		dev := dev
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
	return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
		layout.Rigid(material.Button(th.Theme, &v.closeBtn, "Close (esc)").Layout),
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
	args := []string{"--file-selection", "--multiple", "--directory", "--title=Select folder(s) to import"}
	prefix := "[ERROR] Folder picker failed: "
	if !asDir {
		args = []string{"--file-selection", "--multiple", "--title=Select ZIP(s) to import", "--file-filter=ZIP archives | *.zip *.ZIP"}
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
	added := addSources(dst, strings.Split(out, "|")...)
	v.mu.Unlock()
	if added && v.invalidate != nil {
		v.invalidate()
	}
}

// runZenity invokes zenity with the given args and returns the trimmed stdout.
// Exit code 1 is "user cancelled" — return empty string with no error.
func runZenity(args ...string) (string, error) {
	cmd := exec.Command("zenity", args...)
	out, err := cmd.Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok && ee.ExitCode() == 1 {
			return "", nil
		}
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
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
	v.startImport(cfg)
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
}

// startImport kicks off a background goroutine that runs the same three-phase
// import flow as ImportView. Progress and log lines go through the shared task
// model, which the UI polls at frame time. cfg is the already-validated config
// from the Start-click handler (requestStart), so no inbox/outbox checks run here.
func (v *ImportView) startImport(cfg Config) {
	v.mu.Lock()
	if v.running {
		v.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	v.cancelImport = cancel
	v.running = true
	v.finished = false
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
		defer cancel()
		defer func() {
			v.mu.Lock()
			v.running = false
			v.finished = true
			v.cancelImport = nil
			// Unmount the devices this run mounted now that we're done reading
			// from them, so the user can safely pull the card. A card queued
			// during the run stays mounted for the next Start — unless the
			// overlay is closed, which drops the queue anyway (Show resets it).
			var mounts []sdMount
			if v.Open {
				mounts, v.sdMounts = splitMounts(v.sdMounts, runMounts)
			} else {
				mounts, v.sdMounts = v.sdMounts, nil
			}
			// The sources this run imported are done: drop them so a second
			// Start doesn't silently re-import them, keeping anything queued
			// while it ran (IMP-07).
			v.importDirs = slices.DeleteFunc(v.importDirs, func(d string) bool { return slices.Contains(importDirs, d) })
			v.zipFiles = slices.DeleteFunc(v.zipFiles, func(z string) bool { return slices.Contains(zipFiles, z) })
			v.mu.Unlock()
			endProc()
			if len(mounts) > 0 {
				v.unmountAll(mounts)
			}
			if v.OnFinished != nil && v.statMoved.Load() > 0 {
				v.OnFinished(cfg.OutboxDir)
			}
			if v.invalidate != nil {
				v.invalidate()
			}
		}()
		v.runImport(ctx, cfg, importDirs, zipFiles, deleteSrc)
	}()
}

// splitMounts partitions all into the mounts listed in owned and the rest.
func splitMounts(all, owned []sdMount) (mine, rest []sdMount) {
	for _, m := range all {
		if slices.Contains(owned, m) {
			mine = append(mine, m)
		} else {
			rest = append(rest, m)
		}
	}
	return mine, rest
}

// runImport runs the three phases: extract zips → process inbox → walk dirs.
func (v *ImportView) runImport(ctx context.Context, cfg Config, importDirs, zipFiles []string, deleteSrc bool) {
	v.setStatus("Starting…")
	v.appendLog("Starting import to " + cfg.OutboxDir)

	// Phase 1: extract zips into the inbox. With deleteSrc a ZIP is removed
	// only after phase 2 has filed the Inbox it was extracted into, and only
	// when every entry came out (IMP-02, IMP-11).
	var doneZips []string
	for _, z := range zipFiles {
		if ctx.Err() != nil {
			break
		}
		v.setStatus("Extracting ZIP: " + filepath.Base(z))
		v.appendLog("Extracting " + z + " ...")
		extracted, complete := v.extractZipToInbox(ctx, z, cfg.InboxDir)
		v.appendLog(fmt.Sprintf("Extracted %d media files from %s.", len(extracted), filepath.Base(z)))
		if complete {
			doneZips = append(doneZips, z)
		}
	}

	// Phase 2: process whatever's in the inbox.
	if ctx.Err() == nil {
		v.setStatus("Scanning Inbox…")
		var inbox []string
		_ = scan.WalkMediaPaths(ctx, cfg.InboxDir, func(p string, _ scan.MediaType) error {
			inbox = append(inbox, p)
			return nil
		})
		if len(inbox) > 0 {
			v.setStatus(fmt.Sprintf("Processing %d files from Inbox…", len(inbox)))
			v.appendLog(fmt.Sprintf("Processing %d files already in Inbox...", len(inbox)))
			v.processBatch(ctx, cfg.OutboxDir, inbox)
		} else {
			v.appendLog("Inbox is empty — nothing to process.")
		}
	}
	if deleteSrc && ctx.Err() == nil {
		v.removeSourceZips(cfg.InboxDir, doneZips)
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
		// (U4-04).
		_ = scan.WalkVisibleFiles(ctx, src, func(p string) error {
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

		totalFound := 0
		for _, files := range subdirFiles {
			totalFound += len(files)
		}
		if totalFound == 0 && len(zipsInDir) == 0 {
			v.appendLog("[WARN] No supported media or ZIPs found under " + src + ".")
		} else {
			v.appendLog(fmt.Sprintf("Found %d media files (and %d ZIPs) across %d subfolders in %s.",
				totalFound, len(zipsInDir), len(subdirOrder), src))
		}

		for _, z := range zipsInDir {
			if ctx.Err() != nil {
				break
			}
			v.setStatus("Extracting ZIP: " + filepath.Base(z))
			v.appendLog("Extracting " + z + " ...")
			extracted, complete := v.extractZipToInbox(ctx, z, cfg.InboxDir)
			if len(extracted) > 0 {
				v.setStatus(fmt.Sprintf("Processing %d files from %s…", len(extracted), filepath.Base(z)))
				v.processBatch(ctx, cfg.OutboxDir, extracted)
			}
			// A partial extraction (failed entry, non-media entry, Cancel)
			// keeps the ZIP: it still holds what never reached the Inbox.
			if deleteSrc && complete && ctx.Err() == nil {
				v.removeSourceZips(cfg.InboxDir, []string{z})
			}
		}

		for _, sd := range subdirOrder {
			if ctx.Err() != nil {
				break
			}
			files := subdirFiles[sd]
			// Fast path: when the source subdirectory and the Outbox live on
			// the same filesystem AND the user wants the source gone,
			// processBatch os.Renames each source straight into
			// Outbox/YYYY-MM-DD/, which is atomic and free on the same device.
			if deleteSrc && fsutil.SameDevice(sd, cfg.OutboxDir) {
				v.setStatus(fmt.Sprintf("Filing %d files from %s directly into %s…", len(files), sd, filepath.Base(cfg.OutboxDir)))
				v.appendLog(fmt.Sprintf("Same-device shortcut: moving %d files from %s straight to Outbox (no Inbox copy).", len(files), sd))
				v.processBatch(ctx, cfg.OutboxDir, files)
				continue
			}
			v.importSubdir(ctx, cfg, sd, files, deleteSrc)
		}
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
	} else {
		summary := fmt.Sprintf("Done. Moved %d • skipped %d (already in Outbox) • errors %d.", moved, skipped, errs)
		v.appendLog(summary)
		v.setStatus(summary)
	}
}

// removeSourceZips deletes fully-imported source ZIPs (Delete source). Their
// entries now live only in the Inbox (or were filed from it), so the Inbox
// directory is fsynced first; if that fails every ZIP is kept.
func (v *ImportView) removeSourceZips(inboxDir string, zips []string) {
	if len(zips) == 0 {
		return
	}
	if err := syncDir(inboxDir); err != nil {
		v.statErrors.Add(1)
		v.appendLog("[ERROR] Failed to fsync Inbox before deleting source ZIPs: " + err.Error() + " (ZIPs kept)")
		return
	}
	for _, z := range zips {
		if err := os.Remove(z); err != nil {
			v.statErrors.Add(1)
			v.appendLog("[ERROR] Failed to delete source ZIP " + z + ": " + err.Error())
			continue
		}
		v.appendLog("Deleted source ZIP " + z + ".")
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
	items := foldDates(files, results)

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
	bySrc := make(map[string]fileItem, len(viaInbox))
	for _, it := range viaInbox {
		bySrc[it.path] = it
	}
	inboxItems := make([]fileItem, len(copies))
	for i, c := range copies {
		it := bySrc[srcs[i]]
		it.path = c
		inboxItems[i] = it
	}
	if !v.fixItems(ctx, inboxItems) {
		return
	}
	v.fileEntries(ctx, cfg.OutboxDir, inboxItems, false)
}

// copyToInbox copies files into inboxDir and returns the Inbox copies. With
// deleteSrc the sources are removed only after ONE fsync of the Inbox directory
// makes every copy's entry durable (U4-05: it used to fsync the same directory
// once per file). The tail also runs after a cancel, for the files already
// copied; if the fsync fails every source is kept — the copies are already in
// the batch, so nothing is lost either way.
func (v *ImportView) copyToInbox(ctx context.Context, files []string, inboxDir string, deleteSrc bool) []string {
	_, batch := v.copyToInboxPairs(ctx, files, inboxDir, deleteSrc)
	return batch
}

// copyToInboxPairs is copyToInbox that also returns, index-aligned with the
// copies, the source each one was copied from.
func (v *ImportView) copyToInboxPairs(ctx context.Context, files []string, inboxDir string, deleteSrc bool) (copied, batch []string) {
	for _, srcFile := range files {
		v.waitIfPaused()
		if ctx.Err() != nil {
			break
		}
		dest, err := fsutil.CopyUnique(ctx, srcFile, inboxDir, filepath.Base(srcFile))
		if err != nil {
			v.statErrors.Add(1)
			v.appendLog("[ERROR] Copy failed for " + srcFile + ": " + err.Error())
			v.bumpProgress()
			continue
		}
		batch = append(batch, dest)
		copied = append(copied, srcFile)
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
			for _, srcFile := range copied {
				if err := os.Remove(srcFile); err != nil {
					v.statErrors.Add(1)
					v.appendLog("[ERROR] Failed to delete source " + srcFile + ": " + err.Error())
				}
			}
		}
	}
	return copied, batch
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
	group string    // pairing key of the original source (pairKey)
	date  time.Time // the group's oldest date: picks the YYYY-MM-DD folder
	fix   bool      // the metadata date must be rewritten to when
	when  time.Time
}

// pairKey groups siblings that must land in the same date folder: RAW+JPEG or
// photo+live-photo MOV share a base name in the same directory. The directory
// is part of the key (IMP-03): two cameras' IMG_0001.jpg in different folders
// are unrelated photos.
func pairKey(p string) string {
	base := filepath.Base(p)
	return filepath.Join(filepath.Dir(p), strings.TrimSuffix(base, filepath.Ext(base)))
}

// pendingMove is a cross-device move whose destination entry still needs a
// directory fsync before its source is unlinked.
type pendingMove struct {
	src        string
	dest       string
	destDir    string
	baseName   string
	dateFolder string
}

// processBatch imports one batch of files that may be moved away (Inbox
// files, or same-device sources with Delete source): read dates, group by
// base name, rewrite stale metadata dates, then move into the outbox under
// YYYY-MM-DD folders.
func (v *ImportView) processBatch(ctx context.Context, outboxDir string, entries []string) {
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
	items := foldDates(entries, results)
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
// group gets the group's oldest date. The fold runs in input order so the
// result is deterministic.
func foldDates(paths []string, results []dateResult) []fileItem {
	oldest := make(map[string]time.Time)
	keys := make([]string, len(paths))
	for i, p := range paths {
		k := pairKey(p)
		keys[i] = k
		if d, ok := oldest[k]; !ok || results[i].oldest.Before(d) {
			oldest[k] = results[i].oldest
		}
	}
	items := make([]fileItem, len(paths))
	for i, p := range paths {
		items[i] = fileItem{
			path:  p,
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
	if err != nil {
		return nil, err
	}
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
// baseName or any of its _N collision names (IMP-06). It reports twinSelf when
// src IS one of those files — an import folder inside the library, an Inbox
// symlinked into it — where removing it as a duplicate would delete the only
// copy (U-17); SameFile also matches hardlinks, and skipping those just leaves
// the source in place. Sizes are compared before any content is read. A
// read error is returned rather than taken as "different" (IMP-09).
func findFiledTwin(src, destDir, baseName string, names filedNames) (twinKind, string, error) {
	srcInfo, err := os.Stat(src)
	if err != nil {
		return noTwin, "", err
	}
	m, err := names.load(destDir)
	if err != nil {
		return noTwin, "", err
	}
	cands := m[baseName]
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
		same, err := fsutil.SameContent(src, cand)
		if err != nil {
			return noTwin, "", err
		}
		if same {
			return twinCopy, cand, nil
		}
	}
	return noTwin, "", nil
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
				if err := os.Remove(pm.src); err != nil {
					v.statErrors.Add(1)
					v.appendLog("[ERROR] Could not remove source " + pm.src + " after copying to " + pm.dest + ": " + err.Error())
					continue
				}
				v.statMoved.Add(1)
				v.appendLog(fmt.Sprintf("[OK] Moved %s -> %s", pm.baseName, filepath.Join(pm.dateFolder, filepath.Base(pm.dest))))
			}
		}
		pending = pending[:0]
	}
	defer flush()

	// Pass 1: skip what is already filed; collect the rest per pairing group.
	madeDirs := make(map[string]bool) // OPT-06: one MkdirAll per date folder
	names := make(filedNames)
	groups := make(map[string][]toFile)
	var groupOrder []string
	for _, it := range items {
		v.waitIfPaused()
		if ctx.Err() != nil {
			return
		}
		baseName := filepath.Base(it.path)
		dateFolder := it.date.Format("2006-01-02")
		destDir := filepath.Join(outboxDir, dateFolder)
		if !madeDirs[destDir] {
			if err := os.MkdirAll(destDir, 0o755); err != nil {
				v.statErrors.Add(1)
				v.appendLog(fmt.Sprintf("[ERROR] mkdir %s: %v", destDir, err))
				v.bumpProgress()
				continue
			}
			madeDirs[destDir] = true
		}
		kind, twin, err := findFiledTwin(it.path, destDir, baseName, names)
		if err != nil {
			v.statErrors.Add(1)
			v.appendLog("[ERROR] Could not compare " + baseName + " with " + dateFolder + ": " + err.Error() + " (source kept)")
			v.bumpProgress()
			continue
		}
		switch kind {
		case twinSelf:
			v.statSkipped.Add(1)
			v.appendLog(fmt.Sprintf("[SKIP] %s is already filed in %s", baseName, dateFolder))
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
			v.appendLog(fmt.Sprintf("[SKIP] %s already in %s as %s (identical)", baseName, dateFolder, filepath.Base(twin)))
			v.bumpProgress()
			continue
		}
		key := destDir + "\x00" + it.group
		if _, ok := groups[key]; !ok {
			groupOrder = append(groupOrder, key)
		}
		groups[key] = append(groups[key], toFile{it: it, destDir: destDir, baseName: baseName, dateFolder: dateFolder})
	}

	// Pass 2: file each group under one shared collision suffix.
	for _, key := range groupOrder {
		group := groups[key]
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
			var err error
			if keepSource {
				dest, err = fsutil.CopyUnique(ctx, src, tf.destDir, base)
			} else {
				dest, copied, err = fsutil.MoveUniqueDeferred(ctx, src, tf.destDir, base)
			}
			switch {
			case err != nil:
				v.statErrors.Add(1)
				v.appendLog("[ERROR] Could not file " + tf.baseName + ": " + err.Error())
			case keepSource:
				names.add(tf.destDir, filepath.Base(dest))
				v.statMoved.Add(1)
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
				})
				if len(pending) >= 64 {
					flush()
				}
			default:
				names.add(tf.destDir, filepath.Base(dest))
				v.statMoved.Add(1)
				v.appendLog(fmt.Sprintf("[OK] Moved %s -> %s", tf.baseName, filepath.Join(tf.dateFolder, filepath.Base(dest))))
			}
			v.bumpProgress()
		}
	}
}

// extractZipToInbox extracts the media entries of zipPath into inboxDir and
// returns the Inbox copies. complete is true only when every entry that is
// not a directory or macOS/hidden junk was extracted: a failed entry, a
// non-media entry (which import never extracts) or a cancel leaves something
// that exists only in the ZIP, so the caller must keep it (IMP-02). Every
// failure is counted in statErrors.
func (v *ImportView) extractZipToInbox(ctx context.Context, zipPath, inboxDir string) (extracted []string, complete bool) {
	r, err := zip.OpenReader(zipPath)
	// Names that are absolute or contain ".." make OpenReader return
	// ErrInsecurePath alongside a usable reader (GODEBUG=zipinsecurepath=0);
	// entries are written by base name only, so that is harmless here (IMP-12).
	if err != nil && (r == nil || !errors.Is(err, zip.ErrInsecurePath)) {
		v.statErrors.Add(1)
		v.appendLog("[ERROR] Failed to open ZIP " + zipPath + ": " + err.Error())
		return nil, false
	}
	defer r.Close() //nolint:errcheck // read-only archive
	complete = true
	nonMedia := 0
	for _, f := range r.File {
		// Honour Pause / Cancel between archive entries so a multi-GB ZIP
		// stops promptly instead of extracting to completion after the user
		// hit Cancel. (WriteUniqueAt below only publishes an entry via an
		// atomic rename after fsync, so an interrupted io.Copy leaves at most a
		// .tmp — never a truncated file at the final name — and an early return
		// here leaves nothing behind.)
		v.waitIfPaused()
		if ctx.Err() != nil {
			return extracted, false
		}
		// Windows tools may write "\" separators (IMP-12).
		name := strings.ReplaceAll(f.Name, `\`, "/")
		if f.FileInfo().IsDir() || strings.HasSuffix(name, "/") {
			continue
		}
		if zipJunkName(name) {
			continue
		}
		base := path.Base(name)
		if scan.DetectType(base) == scan.TypeUnknown {
			nonMedia++
			complete = false
			continue
		}
		rc, err := f.Open()
		if err != nil {
			v.statErrors.Add(1)
			v.appendLog("[ERROR] Failed to open " + name + " in " + filepath.Base(zipPath) + ": " + err.Error())
			complete = false
			continue
		}
		// Crash-safe extract: WriteUniqueAt streams into a temp, fsyncs, and
		// renames it onto a free name — so an interrupted extraction (cancel,
		// full disk, power loss) never leaves a truncated file that the next
		// import's inbox walk would file into the library as valid media. The
		// entry's archived time becomes the mtime, the dating fallback for
		// media without metadata (IMP-05).
		dest, err := fsutil.WriteUniqueAt(ctx, inboxDir, base, rc, zipEntryTime(f))
		rc.Close()
		if err != nil {
			if ctx.Err() != nil {
				return extracted, false
			}
			v.statErrors.Add(1)
			v.appendLog("[ERROR] Failed to extract " + name + " from " + filepath.Base(zipPath) + ": " + err.Error())
			complete = false
			continue
		}
		extracted = append(extracted, dest)
	}
	if nonMedia > 0 {
		v.appendLog(fmt.Sprintf("%s holds %d non-media entries; it is never deleted after import.", filepath.Base(zipPath), nonMedia))
	}
	return extracted, complete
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
