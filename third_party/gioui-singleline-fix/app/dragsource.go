// SPDX-License-Identifier: Unlicense OR MIT

package app

import "image"

// Local fork addition: dragging data out of the window into other
// applications. Upstream Gio only supports drag and drop inside one window
// (io/transfer); this hands a drag to the platform instead.

// DragOffer is one representation of the data an outgoing drag carries, such
// as "text/uri-list" with "file:///a.jpg\r\n".
type DragOffer struct {
	MIME string
	Data []byte
}

// Drag describes an outgoing drag and drop.
type Drag struct {
	// Offers lists the representations of the data, most preferred first.
	Offers []DragOffer
	// Icon, when not nil, follows the pointer during the drag. It is shown
	// at the window's scale, so a 2x window draws a 128×128 icon as 64×64
	// logical pixels.
	Icon image.Image
}

// dragSourcer is implemented by drivers that can start a drag into other
// applications.
type dragSourcer interface {
	StartDrag(d Drag) bool
}

// StartDrag hands a drag and drop of d to the platform, so the data can be
// dropped into another application. It must be called from the goroutine
// that calls [Window.Event], while a pointer button that was pressed inside
// the window is still held, typically from a pointer.Drag event. The window
// then receives a pointer.Cancel for the press, since the drag consumes the
// release.
//
// StartDrag reports whether the drag started. Only the Wayland driver
// implements it; elsewhere it returns false.
func (w *Window) StartDrag(d Drag) bool {
	ds, ok := w.driver.(dragSourcer)
	if !ok || len(d.Offers) == 0 {
		return false
	}
	var started bool
	w.Run(func() { started = ds.StartDrag(d) })
	return started
}
