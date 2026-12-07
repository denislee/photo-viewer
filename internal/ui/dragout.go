package ui

import (
	"context"
	"image"
	"io"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"

	"gioui.org/app"
	"gioui.org/f32"
	xdraw "golang.org/x/image/draw"

	"github.com/dns/photo-viewer/internal/cache"
	"github.com/dns/photo-viewer/internal/imgfit"
	"github.com/dns/photo-viewer/internal/thumb"
)

// Dragging files out of the window into other applications (a browser
// upload area, a file manager, a chat window). The grid and the viewer detect
// the gesture with dragOut; the window hands it to the platform through
// app.Window.StartDrag (a local Gio fork addition, Wayland only).

// dragOutSlopDp is how far, in dp, the pointer must move with the button held
// before a press turns into a drag out of the window. Below it the press stays
// a click.
const dragOutSlopDp = 8

// dragIconDp is the longest edge of the thumbnail that follows the pointer.
const dragIconDp = 96

// dragOut turns a primary-button press followed by enough movement into one
// drag start. UI goroutine only.
type dragOut struct {
	armed   bool
	started bool
	start   f32.Point
}

// press arms the detector at p.
func (d *dragOut) press(p f32.Point) {
	d.armed, d.started, d.start = true, false, p
}

// drag reports whether the pointer, now at p, has moved more than slop pixels
// from the press: true once per press, so the drag is handed off only once.
func (d *dragOut) drag(p f32.Point, slop float32) bool {
	if !d.armed || d.started {
		return false
	}
	dx, dy := p.X-d.start.X, p.Y-d.start.Y
	if dx*dx+dy*dy <= slop*slop {
		return false
	}
	d.started = true
	return true
}

// release disarms the detector (button released or the press cancelled).
func (d *dragOut) release() {
	d.armed, d.started = false, false
}

// fileURI returns the file:// URI of the absolute path p, percent-encoded the
// way text/uri-list consumers expect.
func fileURI(p string) string {
	return (&url.URL{Scheme: "file", Path: p}).String()
}

// dragOffers returns the data of a drag of entries: a text/uri-list of file
// URIs (RFC 2483: CRLF-terminated lines), which browsers turn into file
// uploads and file managers into copies, then the paths as shell words for
// text targets such as a terminal. A terminal types a drop as input in a shell
// we cannot know, so the text offer is only made when every path passes
// shellSafe, and then each is single-quoted; otherwise the drag carries the
// uri-list alone (a newline in a file name would otherwise press Enter).
func dragOffers(entries []cache.Entry) []app.DragOffer {
	var uris, words strings.Builder
	safe := true
	for i, e := range entries {
		uris.WriteString(fileURI(e.Path))
		uris.WriteString("\r\n")
		if i > 0 {
			words.WriteByte(' ')
		}
		words.WriteString("'" + e.Path + "'")
		safe = safe && shellSafe(e.Path)
	}
	offers := []app.DragOffer{{MIME: "text/uri-list", Data: []byte(uris.String())}}
	if safe {
		offers = append(offers, app.DragOffer{MIME: "text/plain;charset=utf-8", Data: []byte(words.String())})
	}
	return offers
}

// shellSafe reports whether s, wrapped in single quotes, is one literal word
// in every common shell (sh, bash, zsh, fish, csh) and types no terminal
// control: valid UTF-8 of printable runes (no C0/C1 controls, DEL, or format
// characters such as bidi overrides), without ' (ends the quote), \ (an
// escape inside fish's single quotes) or ! (csh history expansion).
func shellSafe(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if !unicode.IsPrint(r) || r == '\'' || r == '\\' || r == '!' {
			return false
		}
	}
	return true
}

// dragIcon returns e's grid thumbnail scaled to fit maxPx, or nil when the
// thumbnail is not on disk and fresh: the drag then runs without an icon
// rather than generating one on the UI goroutine.
func dragIcon(store *cache.ThumbStore, e cache.Entry, maxPx int) image.Image {
	if store == nil || maxPx <= 0 {
		return nil
	}
	f, info, err := store.OpenFresh(e)
	if err != nil {
		return nil
	}
	data := make([]byte, info.Size())
	_, err = io.ReadFull(f, data)
	f.Close()
	if err != nil {
		return nil
	}
	src, _, err := thumb.DecodeFitFunc(context.Background(), data, func(w, h int) (int, int) {
		return imgfit.Within(w, h, maxPx)
	})
	if err != nil {
		return nil
	}
	b := src.Bounds()
	w, h := imgfit.Within(b.Dx(), b.Dy(), maxPx)
	if w == b.Dx() && h == b.Dy() {
		return src
	}
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	xdraw.ApproxBiLinear.Scale(dst, dst.Bounds(), src, b, xdraw.Src, nil)
	return dst
}

// startDragOut hands a drag of entries to the window, with the first entry's
// thumbnail as the icon. It reports whether the platform started the drag.
func startDragOut(w *app.Window, store *cache.ThumbStore, entries []cache.Entry, iconPx int) bool {
	if w == nil || len(entries) == 0 {
		return false
	}
	return w.StartDrag(app.Drag{
		Offers: dragOffers(entries),
		Icon:   dragIcon(store, entries[0], iconPx),
	})
}
