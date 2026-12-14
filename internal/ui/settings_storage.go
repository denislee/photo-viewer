package ui

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"

	"gioui.org/layout"
	"gioui.org/unit"
	"gioui.org/widget"
	"gioui.org/widget/material"

	"github.com/dns/photo-viewer/internal/cache"
	"github.com/dns/photo-viewer/internal/format"
)

// storageSection: the trash (status + Empty Trash) and the read-only list of
// where the config, index, cache and trash live.
type storageSection struct {
	host *SettingsView

	emptyTrashBtn   widget.Clickable
	emptyConfirmBtn widget.Clickable
	emptyCancelBtn  widget.Clickable
	clearThumbBtn   widget.Clickable

	// emptyConfirm is the pending "Permanently delete …?" prompt of Empty
	// Trash ("" = none): emptying is irreversible, so it takes two clicks
	// (UV-3). Reset by show. UI goroutine only.
	emptyConfirm string

	mu       sync.Mutex
	trashMsg string
	thumbMsg string
	hlsMsg   string // the web server's HLS segment cache size, "" until measured
	hlsGen   int    // bumps per show, so a late measurement can't overwrite a newer one
	// emptying is true while an EmptyTrash is in flight; clicks are ignored
	// meanwhile so a double click cannot start two (UV-3).
	emptying bool
}

func (s *storageSection) id() string { return "storage" }

func (s *storageSection) show(Config) {
	s.emptyConfirm = ""
	s.setTrashMsg(s.trashStatus())
	s.setThumbMsg("Thumbnails are kept across Rebuild and regenerated when a file changes")
	s.measureHLS()
}

// measureHLS sizes the web server's HLS segment cache (<cacheDir>/hls) off
// the UI goroutine — a long viewing session can leave many segments, and the
// walk must not stall the frame (I-13 step 3) — and shows it under the
// thumbnail row.
func (s *storageSection) measureHLS() {
	if s.host == nil || s.host.ctrl == nil {
		return
	}
	_, cacheDir, _ := s.host.ctrl.StoragePaths()
	s.mu.Lock()
	s.hlsGen++
	gen := s.hlsGen
	s.hlsMsg = ""
	s.mu.Unlock()
	if cacheDir == "" {
		return
	}
	go func() {
		msg := hlsCacheStatus(filepath.Join(cacheDir, cache.HLSDir))
		s.mu.Lock()
		if s.hlsGen == gen {
			s.hlsMsg = msg
		}
		s.mu.Unlock()
		s.host.redraw()
	}()
}

// hlsCacheStatus formats the file count and size of the HLS segment cache
// at dir; "" when it does not exist.
func hlsCacheStatus(dir string) string {
	if _, err := os.Stat(dir); err != nil {
		return ""
	}
	var files int
	var bytes int64
	err := filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, err := d.Info(); err == nil {
			files++
			bytes += info.Size()
		}
		return nil
	})
	if err != nil {
		return ""
	}
	if files == 0 {
		return "Web video stream cache is empty"
	}
	return fmt.Sprintf("Web video stream cache: %d file(s), %s", files, format.Bytes(bytes))
}

func (s *storageSection) setThumbMsg(msg string) {
	s.mu.Lock()
	s.thumbMsg = msg
	s.mu.Unlock()
}

func (s *storageSection) setTrashMsg(msg string) {
	s.mu.Lock()
	s.trashMsg = msg
	s.mu.Unlock()
}

// trashStatus formats the current trash usage. Returns "" when no
// controller is wired.
func (s *storageSection) trashStatus() string {
	if s.host.ctrl == nil {
		return ""
	}
	count, bytes := s.host.ctrl.TrashStats()
	if count == 0 {
		return "Trash is empty"
	}
	return fmt.Sprintf("Trash: %d item(s), %s", count, format.Bytes(bytes))
}

func (s *storageSection) layout(gtx layout.Context, th *Theme) layout.Dimensions {
	ctrl := s.host.ctrl
	if ctrl == nil {
		return layout.Dimensions{}
	}
	if s.emptyTrashBtn.Clicked(gtx) {
		s.requestEmpty(ctrl.TrashStats)
	}
	if s.emptyCancelBtn.Clicked(gtx) {
		s.emptyConfirm = ""
	}
	if s.emptyConfirmBtn.Clicked(gtx) {
		s.confirmEmpty(ctrl.EmptyTrash)
	}
	if s.clearThumbBtn.Clicked(gtx) {
		s.setThumbMsg("Clearing thumbnail cache...")
		ctrl.ClearThumbnailCache(func(err error) {
			if err != nil {
				s.setThumbMsg(fmt.Sprintf("Clear thumbnail cache failed: %v", err))
			} else {
				s.setThumbMsg("Thumbnail cache cleared; thumbnails regenerate as they are shown")
			}
			s.host.redraw()
		})
	}
	s.mu.Lock()
	msg, thumbMsg, hlsMsg := s.trashMsg, s.thumbMsg, s.hlsMsg
	s.mu.Unlock()

	indexPath, cacheDir, trashDir := ctrl.StoragePaths()
	rows := []layout.FlexChild{
		layout.Rigid(sectionHeader(th, "Storage & maintenance",
			"Deleted files go to the trash first, so they can be restored until it is emptied.")),
		vspace(8),
		layout.Rigid(s.trashRow(th, msg)),
		vspace(6),
		layout.Rigid(statusLine(th, thumbMsg, &s.clearThumbBtn, "Clear thumbnail cache")),
	}
	if hlsMsg != "" {
		rows = append(rows, vspace(4), layout.Rigid(mutedText(th, hlsMsg)))
	}
	rows = append(rows,
		vspace(10),
		layout.Rigid(subHeader(th, "Locations")),
		vspace(2),
	)
	for _, p := range storagePathRows(configPath(), indexPath, cacheDir, trashDir) {
		rows = append(rows, layout.Rigid(mutedText(th, p)))
	}
	return column(gtx, rows...)
}

// requestEmpty is the first Empty Trash click: it arms the confirmation
// with what would be deleted. Ignored while an empty is in flight.
func (s *storageSection) requestEmpty(stats func() (int, int64)) {
	s.mu.Lock()
	busy := s.emptying
	s.mu.Unlock()
	if busy {
		return
	}
	count, bytes := stats()
	if count == 0 {
		s.emptyConfirm = ""
		s.setTrashMsg("Trash is empty")
		return
	}
	s.emptyConfirm = fmt.Sprintf("Permanently delete %d item(s) (%s)? This cannot be undone.", count, format.Bytes(bytes))
}

// confirmEmpty is the second click: it empties the trash once, provided the
// confirmation is armed and no empty is already running.
func (s *storageSection) confirmEmpty(empty func(done func(count int, bytes int64, err error))) {
	if s.emptyConfirm == "" {
		return
	}
	s.emptyConfirm = ""
	s.mu.Lock()
	if s.emptying {
		s.mu.Unlock()
		return
	}
	s.emptying = true
	s.trashMsg = "Emptying trash..."
	s.mu.Unlock()
	empty(func(count int, bytes int64, err error) {
		var msg string
		switch {
		case err != nil:
			msg = fmt.Sprintf("Empty trash failed: %v", err)
		case count == 0:
			msg = "Trash is empty"
		default:
			msg = fmt.Sprintf("Wiped %d item(s), freed %s", count, format.Bytes(bytes))
		}
		s.mu.Lock()
		s.emptying = false
		s.trashMsg = msg
		s.mu.Unlock()
		if s.host != nil {
			s.host.redraw()
		}
	})
}

// trashRow is the trash status with Empty Trash, or the armed confirmation
// with its Delete / Cancel buttons.
func (s *storageSection) trashRow(th *Theme, msg string) layout.Widget {
	if s.emptyConfirm == "" {
		return statusLine(th, msg, &s.emptyTrashBtn, "Empty Trash")
	}
	prompt := s.emptyConfirm
	return func(gtx layout.Context) layout.Dimensions {
		return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
			layout.Flexed(1, bodyText(th, prompt)),
			layout.Rigid(layout.Spacer{Width: unit.Dp(6)}.Layout),
			layout.Rigid(material.Button(th.Theme, &s.emptyConfirmBtn, "Delete permanently").Layout),
			layout.Rigid(layout.Spacer{Width: unit.Dp(6)}.Layout),
			layout.Rigid(material.Button(th.Theme, &s.emptyCancelBtn, "Cancel").Layout),
		)
	}
}

// storagePathRows labels the resolved locations, skipping unknown ones.
func storagePathRows(config, index, cacheDir, trash string) []string {
	var out []string
	for _, r := range [][2]string{
		{"Config file", config}, {"Index", index}, {"Cache", cacheDir}, {"Trash", trash},
	} {
		if r[1] != "" {
			out = append(out, r[0]+": "+r[1])
		}
	}
	return out
}
