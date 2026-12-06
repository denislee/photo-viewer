package thumb

import (
	"encoding/binary"
	"errors"
	"io"
	"os"
)

// heifThumb describes the embedded thumbnail item of a HEIF file's primary
// image, as found by readHEIFThumb (TC-05).
type heifThumb struct {
	// stream is the index of the ffmpeg stream that carries the thumbnail.
	stream int
	// w, h are the thumbnail's coded size (ispe), before any rotation.
	w, h int
}

// heifMetaMax bounds how much of a file readHEIFThumb reads looking for the
// meta box; an iPhone photo's is a few KB, and the box precedes mdat.
const heifMetaMax = 1 << 20

var errNoHEIFThumb = errors.New("heif: no usable thumbnail item")

// streamItemTypes are the item types ffmpeg's mov demuxer (>= 7.1) turns into
// a stream each, in iinf order; derivedItemTypes become stream groups or are
// skipped, and metadataItemTypes are not streams. A file with any other item
// type is not modelled, so readHEIFThumb gives up rather than guess a stream
// index.
var (
	streamItemTypes   = map[string]bool{"hvc1": true, "av01": true, "jpeg": true}
	derivedItemTypes  = map[string]bool{"grid": true, "iovl": true}
	metadataItemTypes = map[string]bool{"Exif": true, "mime": true, "uri ": true}
)

// readHEIFThumb finds the thumbnail item ('thmb' reference to the primary
// item) of the HEIF file at path and the ffmpeg stream that carries it. It
// reads only the meta box: no fork, about a millisecond. It refuses (returns
// errNoHEIFThumb) whenever the answer could be wrong: no thumbnail, a
// thumbnail that is itself a derived image, an item type the stream model
// doesn't cover, or a thumbnail whose rotation/mirroring differs from the
// primary's (ffmpeg orients each stream by its own properties, and the grid
// path orients by the primary's).
func readHEIFThumb(path string) (heifThumb, error) {
	f, err := os.Open(path)
	if err != nil {
		return heifThumb{}, err
	}
	defer f.Close()
	meta, err := findMetaBox(f)
	if err != nil {
		return heifThumb{}, err
	}
	return parseHEIFMeta(meta)
}

// box is one ISOBMFF box: its type and payload (after the header).
type box struct {
	typ  string
	data []byte
}

// parseBoxes splits b into consecutive boxes. A malformed size ends the list.
func parseBoxes(b []byte) []box {
	var out []box
	for len(b) >= 8 {
		size := uint64(binary.BigEndian.Uint32(b))
		typ := string(b[4:8])
		hdr := uint64(8)
		switch size {
		case 0:
			size = uint64(len(b))
		case 1:
			if len(b) < 16 {
				return out
			}
			size = binary.BigEndian.Uint64(b[8:])
			hdr = 16
		}
		if size < hdr || size > uint64(len(b)) {
			return out
		}
		out = append(out, box{typ, b[hdr:size]})
		b = b[size:]
	}
	return out
}

// findMetaBox reads the top-level boxes of f up to heifMetaMax and returns the
// meta box's payload.
func findMetaBox(f *os.File) ([]byte, error) {
	var off int64
	var hdr [16]byte
	for off < heifMetaMax {
		if _, err := f.ReadAt(hdr[:8], off); err != nil {
			return nil, errNoHEIFThumb
		}
		size := int64(binary.BigEndian.Uint32(hdr[:]))
		typ := string(hdr[4:8])
		h := int64(8)
		if size == 1 {
			if _, err := f.ReadAt(hdr[8:16], off+8); err != nil {
				return nil, errNoHEIFThumb
			}
			size = int64(binary.BigEndian.Uint64(hdr[8:]))
			h = 16
		}
		if size < h {
			return nil, errNoHEIFThumb
		}
		if typ == "meta" {
			if size > heifMetaMax {
				return nil, errNoHEIFThumb
			}
			buf := make([]byte, size-h)
			if _, err := f.ReadAt(buf, off+h); err != nil && !errors.Is(err, io.EOF) {
				return nil, errNoHEIFThumb
			}
			return buf, nil
		}
		off += size
	}
	return nil, errNoHEIFThumb
}

// fullBox strips a FullBox's version/flags header.
func fullBox(b []byte) (version uint8, flags uint32, rest []byte, ok bool) {
	if len(b) < 4 {
		return 0, 0, nil, false
	}
	return b[0], uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3]), b[4:], true
}

// reader is a bounds-checked big-endian cursor.
type reader struct {
	b   []byte
	bad bool
}

func (r *reader) n(size int) uint32 {
	if len(r.b) < size {
		r.bad = true
		return 0
	}
	var v uint32
	for _, c := range r.b[:size] {
		v = v<<8 | uint32(c)
	}
	r.b = r.b[size:]
	return v
}

func (r *reader) id(version uint8, wide uint8) uint32 {
	if version >= wide {
		return r.n(4)
	}
	return r.n(2)
}

// heifItemProps is what readHEIFThumb needs of an item's properties.
type heifItemProps struct {
	w, h     int
	rot, mir int // irot angle (0-3), imir axis+1 (0 = none)
}

func parseHEIFMeta(meta []byte) (heifThumb, error) {
	_, _, body, ok := fullBox(meta)
	if !ok {
		return heifThumb{}, errNoHEIFThumb
	}
	var primary uint32
	var items []struct {
		id  uint32
		typ string
	}
	thumbOf := map[uint32]uint32{} // thumbnail item → item it describes
	var ipco []box
	assoc := map[uint32][]int{} // item → 1-based ipco indexes

	for _, bx := range parseBoxes(body) {
		switch bx.typ {
		case "pitm":
			v, _, rest, ok := fullBox(bx.data)
			if !ok {
				return heifThumb{}, errNoHEIFThumb
			}
			r := reader{b: rest}
			primary = r.id(v, 1)
		case "iinf":
			v, _, rest, ok := fullBox(bx.data)
			if !ok {
				return heifThumb{}, errNoHEIFThumb
			}
			r := reader{b: rest}
			if v == 0 {
				r.n(2)
			} else {
				r.n(4)
			}
			for _, infe := range parseBoxes(r.b) {
				if infe.typ != "infe" {
					continue
				}
				iv, _, ib, ok := fullBox(infe.data)
				if !ok || iv < 2 {
					return heifThumb{}, errNoHEIFThumb
				}
				ir := reader{b: ib}
				id := ir.id(iv, 3)
				ir.n(2) // item_protection_index
				if ir.bad || len(ir.b) < 4 {
					return heifThumb{}, errNoHEIFThumb
				}
				items = append(items, struct {
					id  uint32
					typ string
				}{id, string(ir.b[:4])})
			}
		case "iref":
			v, _, rest, ok := fullBox(bx.data)
			if !ok {
				return heifThumb{}, errNoHEIFThumb
			}
			for _, ref := range parseBoxes(rest) {
				r := reader{b: ref.data}
				from := r.id(v, 1)
				n := int(r.n(2))
				for range n {
					to := r.id(v, 1)
					if ref.typ == "thmb" && !r.bad {
						thumbOf[from] = to
					}
				}
				if r.bad {
					return heifThumb{}, errNoHEIFThumb
				}
			}
		case "iprp":
			for _, p := range parseBoxes(bx.data) {
				switch p.typ {
				case "ipco":
					ipco = parseBoxes(p.data)
				case "ipma":
					v, flags, rest, ok := fullBox(p.data)
					if !ok {
						return heifThumb{}, errNoHEIFThumb
					}
					r := reader{b: rest}
					n := int(r.n(4))
					for range n {
						id := r.id(v, 1)
						cnt := int(r.n(1))
						for range cnt {
							var idx uint32
							if flags&1 != 0 {
								idx = r.n(2) & 0x7fff
							} else {
								idx = r.n(1) & 0x7f
							}
							assoc[id] = append(assoc[id], int(idx))
						}
						if r.bad {
							return heifThumb{}, errNoHEIFThumb
						}
					}
				}
			}
		}
	}

	props := func(id uint32) heifItemProps {
		var p heifItemProps
		for _, i := range assoc[id] {
			if i < 1 || i > len(ipco) {
				continue
			}
			bx := ipco[i-1]
			switch bx.typ {
			case "ispe":
				if _, _, rest, ok := fullBox(bx.data); ok && len(rest) >= 8 {
					p.w = int(binary.BigEndian.Uint32(rest))
					p.h = int(binary.BigEndian.Uint32(rest[4:]))
				}
			case "irot":
				if len(bx.data) >= 1 {
					p.rot = int(bx.data[0] & 3)
				}
			case "imir":
				if len(bx.data) >= 1 {
					p.mir = int(bx.data[0]&1) + 1
				}
			}
		}
		return p
	}

	stream := 0
	best := heifThumb{stream: -1}
	for _, it := range items {
		switch {
		case streamItemTypes[it.typ]:
			if thumbOf[it.id] == primary && primary != 0 {
				tp := props(it.id)
				if tp.w*tp.h > best.w*best.h {
					best = heifThumb{stream: stream, w: tp.w, h: tp.h}
					if pp := props(primary); pp.rot != tp.rot || pp.mir != tp.mir {
						return heifThumb{}, errNoHEIFThumb
					}
				}
			}
			stream++
		case derivedItemTypes[it.typ], metadataItemTypes[it.typ]:
			if thumbOf[it.id] == primary && primary != 0 {
				// A derived (gridded) thumbnail: not one stream.
				return heifThumb{}, errNoHEIFThumb
			}
		default:
			return heifThumb{}, errNoHEIFThumb
		}
	}
	if best.stream < 0 || best.w <= 0 || best.h <= 0 {
		return heifThumb{}, errNoHEIFThumb
	}
	return best, nil
}
