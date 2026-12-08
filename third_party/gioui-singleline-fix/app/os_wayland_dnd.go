// SPDX-License-Identifier: Unlicense OR MIT

//go:build ((linux && !android) || freebsd) && !nowayland
// +build linux,!android freebsd
// +build !nowayland

package app

// Local fork addition: the Wayland side of Window.StartDrag (dragsource.go).
// A drag is a wl_data_source handed to wl_data_device.start_drag with the
// serial of the pointer press that is still held; the compositor then owns
// the pointer until the drop, and asks for the data through the same
// wl_data_source listener the clipboard uses (gio_onDataSourceSend), which
// routes drag sources here.

/*
#include <stdlib.h>
#include <wayland-client.h>

extern const struct wl_data_source_listener gio_data_source_listener;
*/
import "C"

import (
	"errors"
	"image"
	"image/draw"
	"os"
	"time"
	"unsafe"

	syscall "golang.org/x/sys/unix"
)

// wlDrag is one outgoing drag, alive from start_drag until the compositor
// reports it finished or cancelled.
type wlDrag struct {
	offers []DragOffer
	icon   *C.struct_wl_surface
	buf    *C.struct_wl_buffer
}

// StartDrag implements dragSourcer.
func (w *window) StartDrag(d Drag) bool {
	disp := w.disp
	if disp == nil || disp.dataDeviceManager == nil {
		return false
	}
	s := disp.seat
	if s == nil || s.dataDev == nil || s.pointerFocus != w || w.pointerBtns == 0 || w.inCompositor {
		return false
	}
	src := C.wl_data_device_manager_create_data_source(disp.dataDeviceManager)
	if src == nil {
		return false
	}
	// Only one drag runs per seat, and a new one can start only once the
	// compositor gave the pointer back, so any drag still recorded is stale:
	// its cancelled/dnd_finished never came (a compositor that ignored the
	// start_drag, a target that kept the offer). Free it now rather than at
	// seat teardown.
	s.endStaleDrags()
	C.wl_data_source_add_listener(src, &C.gio_data_source_listener, unsafe.Pointer(s.seat))
	for _, o := range d.Offers {
		mime := C.CString(o.MIME)
		C.wl_data_source_offer(src, mime)
		C.free(unsafe.Pointer(mime))
	}
	// Version 3 data sources must declare their actions, or the compositor
	// cancels the drop. Copy: the files stay where they are.
	C.wl_data_source_set_actions(src, C.WL_DATA_DEVICE_MANAGER_DND_ACTION_COPY)

	drag := &wlDrag{offers: d.Offers}
	if d.Icon != nil {
		drag.icon, drag.buf = w.dragIcon(d.Icon)
	}
	C.wl_data_device_start_drag(s.dataDev, src, w.surf, drag.icon, s.buttonSerial)
	if drag.icon != nil {
		C.wl_surface_commit(drag.icon)
	}
	if s.drags == nil {
		s.drags = make(map[*C.struct_wl_data_source]*wlDrag)
	}
	s.drags[src] = drag
	// The drag grab swallows the release, and the compositor moves pointer
	// focus away: treat it like a compositor move so the pointer leave turns
	// into a pointer.Cancel for the press that began the drag.
	w.inCompositor = true
	w.pointerBtns = 0
	return true
}

// dragIcon uploads img into a new surface usable as a drag icon, centred on
// the pointer. It returns nils when the image cannot be uploaded; the drag
// then runs without an icon.
func (w *window) dragIcon(img image.Image) (*C.struct_wl_surface, *C.struct_wl_buffer) {
	disp := w.disp
	b := img.Bounds()
	width, height := b.Dx(), b.Dy()
	if disp.shm == nil || disp.compositor == nil || width <= 0 || height <= 0 || width > 1024 || height > 1024 {
		return nil, nil
	}
	// wl_shm's ARGB8888 is premultiplied, native-endian (little-endian on
	// every platform Gio's Wayland driver runs on): B, G, R, A in memory.
	rgba := image.NewRGBA(image.Rect(0, 0, width, height))
	draw.Draw(rgba, rgba.Bounds(), img, b.Min, draw.Src)
	pix := rgba.Pix
	for i := 0; i+3 < len(pix); i += 4 {
		pix[i], pix[i+2] = pix[i+2], pix[i]
	}
	f, err := os.CreateTemp(os.Getenv("XDG_RUNTIME_DIR"), "gio-drag-icon-")
	if err != nil {
		return nil, nil
	}
	os.Remove(f.Name())
	defer f.Close()
	if _, err := f.Write(pix); err != nil {
		return nil, nil
	}
	size := C.int32_t(len(pix))
	// libwayland duplicates the descriptor while sending the request, so the
	// file can be closed as soon as the pool exists.
	pool := C.wl_shm_create_pool(disp.shm, C.int32_t(f.Fd()), size)
	if pool == nil {
		return nil, nil
	}
	buf := C.wl_shm_pool_create_buffer(pool, 0, C.int32_t(width), C.int32_t(height), C.int32_t(rgba.Stride), C.WL_SHM_FORMAT_ARGB8888)
	C.wl_shm_pool_destroy(pool)
	if buf == nil {
		return nil, nil
	}
	surf := C.wl_compositor_create_surface(disp.compositor)
	if surf == nil {
		C.wl_buffer_destroy(buf)
		return nil, nil
	}
	scale := max(w.scale, 1)
	C.wl_surface_set_buffer_scale(surf, C.int32_t(scale))
	// wl_compositor is bound at version 3, where attach's x/y offset the
	// surface from the pointer hotspot.
	C.wl_surface_attach(surf, buf, C.int32_t(-width/scale/2), C.int32_t(-height/scale/2))
	C.wl_surface_damage(surf, 0, 0, C.int32_t(width/scale), C.int32_t(height/scale))
	return surf, buf
}

// dragSend writes the data of the drag source src in the type mime to fd. It
// reports false when src is not a drag (it is the clipboard source).
func (s *wlSeat) dragSend(src *C.struct_wl_data_source, mime string, fd int) bool {
	drag, ok := s.drags[src]
	if !ok {
		return false
	}
	var data []byte
	for _, o := range drag.offers {
		if o.MIME == mime {
			data = o.Data
			break
		}
	}
	go func() {
		defer syscall.Close(fd)
		writeDragData(fd, data, dragSendStall)
	}()
	return true
}

// dragSendStall is how long a drop target may leave its pipe full before the
// transfer is abandoned. A target that keeps the fd open without reading
// would otherwise park the writer, and the payload, for the process lifetime.
const dragSendStall = 10 * time.Second

// errDragStalled reports a drop target that stopped reading.
var errDragStalled = errors.New("drag: receiver stopped reading")

// writeDragData writes data to fd, which it switches to non-blocking mode,
// waiting at most stall for the receiver to make room each time the pipe is
// full.
func writeDragData(fd int, data []byte, stall time.Duration) error {
	if err := syscall.SetNonblock(fd, true); err != nil {
		return err
	}
	for len(data) > 0 {
		n, err := syscall.Write(fd, data)
		switch {
		case err == syscall.EINTR:
			continue
		case err == syscall.EAGAIN:
			pfd := []syscall.PollFd{{Fd: int32(fd), Events: syscall.POLLOUT}}
			ready, err := syscall.Poll(pfd, int(stall/time.Millisecond))
			if err == syscall.EINTR {
				continue
			}
			if err != nil {
				return err
			}
			if ready == 0 {
				return errDragStalled
			}
			continue
		case err != nil:
			return err
		}
		data = data[n:]
	}
	return nil
}

// endStaleDrags frees every drag still recorded on the seat.
func (s *wlSeat) endStaleDrags() {
	for src := range s.drags {
		s.dragEnd(src)
	}
}

// dragEnd frees the drag source src once the drop finished or was cancelled.
// It reports false when src is not a drag.
func (s *wlSeat) dragEnd(src *C.struct_wl_data_source) bool {
	drag, ok := s.drags[src]
	if !ok {
		return false
	}
	delete(s.drags, src)
	drag.destroy()
	C.wl_data_source_destroy(src)
	return true
}

// keepDNDOffer records the offer of a drag that entered one of our surfaces.
// Upstream Gio destroyed it at once, since it accepts no drops; but wlroots
// cancels a drag whose offer is destroyed, so a drag started here (which
// begins over our own window) or passing over the window from another
// application was cancelled on the spot. The offer is now kept, never
// accepted, until the drag leaves or drops.
func (s *wlSeat) keepDNDOffer(o *C.struct_wl_data_offer) {
	if o != nil {
		s.dndOffer = o
	}
}

// dropDNDOffer destroys the offer kept by keepDNDOffer.
func (s *wlSeat) dropDNDOffer() {
	o := s.dndOffer
	if o == nil {
		return
	}
	s.dndOffer = nil
	delete(s.offers, o)
	callbackDelete(unsafe.Pointer(o))
	C.wl_data_offer_destroy(o)
}

// destroyDrags frees every drag still in flight, when the seat goes away.
func (s *wlSeat) destroyDrags() {
	for src, drag := range s.drags {
		drag.destroy()
		C.wl_data_source_destroy(src)
	}
	s.drags = nil
}

func (d *wlDrag) destroy() {
	if d.icon != nil {
		C.wl_surface_destroy(d.icon)
		d.icon = nil
	}
	if d.buf != nil {
		C.wl_buffer_destroy(d.buf)
		d.buf = nil
	}
}
