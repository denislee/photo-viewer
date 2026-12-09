// Package jpegturbo decodes and encodes JPEGs with libjpeg-turbo's TurboJPEG 3
// API in process. Decoding is 2.5–3× faster than image/jpeg, can decode straight
// to a reduced size through DCT scaling (1/2, 1/4, 1/8 …), and writes RGBA
// directly, so the result needs no further conversion before it is handed to
// Gio. Encoding is roughly 10× faster than image/jpeg (T5-03).
//
// The cgo binding is built by default. Building with the nojpegturbo tag (or
// with cgo disabled) swaps in a stub whose Available reports false, so callers
// fall back to image/jpeg and the binary no longer links libturbojpeg.
package jpegturbo

import (
	"errors"
	"image"
)

// ErrUnavailable is returned by DecodeFit and EncodeRGBA when the package was
// built without libjpeg-turbo.
var ErrUnavailable = errors.New("jpegturbo: built without libjpeg-turbo")

// MaxPixels is the decode pixel budget (ML-04): no decode in this program
// produces an image of more pixels than this. 150 MP covers every camera
// sensor (the largest medium-format backs are ~100–150 MP) while keeping one
// RGBA decode under ~600 MB; anything larger is a panorama, a scan or a
// decompression bomb, and callers fall back to a smaller rendition or ffmpeg.
const MaxPixels = 150_000_000

// MaxSourcePixels bounds the stored size of a JPEG handed to libjpeg-turbo at
// all. It is larger than MaxPixels because DCT scaling decodes a big JPEG
// straight to a fraction of its size, but libjpeg still keeps per-component
// state proportional to the stored size (the whole coefficient image for a
// progressive JPEG), so a header declaring 60000×60000 is refused before any
// of it is allocated. It is also set as TJPARAM_MAXPIXELS.
const MaxSourcePixels = 4 * MaxPixels

// ErrTooLarge is returned when an image exceeds the decode pixel budget
// (MaxPixels, or MaxSourcePixels for a JPEG's stored size). Callers that can
// fall back to a smaller rendition or an external tool test for it with
// errors.Is.
var ErrTooLarge = errors.New("image exceeds the decode pixel budget")

// MaxCoefBytes bounds the coefficient buffer libjpeg-turbo keeps while
// decoding a progressive JPEG (ML-37): 2 bytes per DCT coefficient of every
// component at the *stored* size, whatever the DCT scale of the output, so a
// 150 MP 4:4:4 progressive JPEG needs 900 MB to make a 256 px thumbnail. A
// baseline JPEG decodes one MCU row at a time and is not bound by it.
const MaxCoefBytes = 600 << 20

// The budgets decodeFit enforces; vars so tests can lower them.
var (
	maxOutPixels = int64(MaxPixels)
	maxSrcPixels = int64(MaxSourcePixels)
	maxCoefBytes = int64(MaxCoefBytes)
)

// coefBytes is the size of libjpeg's whole-image coefficient buffer for a
// w×h JPEG with ncomp components whose MCU is mcuW×mcuH pixels: the first
// component is full size, the others subsampled by the MCU's 8×8 blocks
// (a 4:4:4 MCU is 8×8, so no subsampling), and every plane is MCU-padded.
func coefBytes(w, h, mcuW, mcuH, ncomp int) int64 {
	pw := int64((w + mcuW - 1) / mcuW * mcuW)
	ph := int64((h + mcuH - 1) / mcuH * mcuH)
	luma := pw * ph
	chroma := luma / int64((mcuW/8)*(mcuH/8))
	return 2 * (luma + int64(ncomp-1)*chroma)
}

// needsFullCoefBuffer reports whether libjpeg would buffer the whole
// coefficient image for data: a progressive frame (SOF2/6/10/14), or a
// sequential one whose first scan carries fewer components than the frame
// (non-interleaved, so libjpeg sets has_multiple_scans). A stream it cannot
// walk to the first SOS returns true: fail closed.
func needsFullCoefBuffer(data []byte) bool {
	frameComps := 0
	off := 2
	for off+4 <= len(data) {
		if data[off] != 0xFF {
			return true
		}
		m := data[off+1]
		if m == 0xFF { // fill byte
			off++
			continue
		}
		if m == 0xD8 || (m >= 0xD0 && m <= 0xD7) || m == 0x01 {
			off += 2
			continue
		}
		n := int(data[off+2])<<8 | int(data[off+3])
		if n < 2 {
			return true
		}
		switch {
		case m >= 0xC0 && m <= 0xCF && m != 0xC4 && m != 0xC8 && m != 0xCC:
			if m&0x03 == 0x02 {
				return true
			}
			if off+4+6 > len(data) {
				return true
			}
			frameComps = int(data[off+4+5])
		case m == 0xDA: // SOS
			if frameComps == 0 {
				return true
			}
			if off+4 >= len(data) {
				return true
			}
			ns := int(data[off+4])
			return ns < frameComps
		case m == 0xD9: // EOI before any frame header
			return true
		}
		off += 2 + n
	}
	return true
}

// budgetScale returns num/denom unchanged when the scaled w×h fits maxPix
// pixels, else the largest factor from factors whose output does; ok is false
// when even the strongest factor exceeds it. A caller asking for full size of
// a 200 MP JPEG thus gets the largest DCT scale within the budget instead of a
// 800 MB buffer.
func budgetScale(factors [][2]int, w, h, num, denom int, maxPix int64) (int, int, bool) {
	pix := func(n, d int) int64 { return int64(scaledSize(w, n, d)) * int64(scaledSize(h, n, d)) }
	if pix(num, denom) <= maxPix {
		return num, denom, true
	}
	bestN, bestD, best := 0, 0, int64(-1)
	for _, f := range factors {
		n, d := f[0], f[1]
		if n > d {
			continue
		}
		if p := pix(n, d); p <= maxPix && p > best {
			bestN, bestD, best = n, d, p
		}
	}
	return bestN, bestD, best >= 0
}

// IsJPEG reports whether data starts with a JPEG SOI marker.
func IsJPEG(data []byte) bool {
	return len(data) >= 3 && data[0] == 0xFF && data[1] == 0xD8 && data[2] == 0xFF
}

// Config is a JPEG's stored (unrotated) pixel size.
type Config struct {
	Width, Height int
}

// scaledSize mirrors libjpeg-turbo's TJSCALED: ceil(dim × num / denom).
func scaledSize(dim, num, denom int) int {
	return (dim*num + denom - 1) / denom
}

// pickScale returns the smallest num/denom from factors (all assumed ≤ 1, any
// order) whose scaled w×h is at least minW×minH. A zero minimum on both axes,
// or one larger than the image, selects the full size (1/1).
func pickScale(factors [][2]int, w, h, minW, minH int) (num, denom int) {
	num, denom = 1, 1
	if minW <= 0 && minH <= 0 {
		return
	}
	bestW := w
	for _, f := range factors {
		n, d := f[0], f[1]
		if n > d {
			continue
		}
		sw, sh := scaledSize(w, n, d), scaledSize(h, n, d)
		if sw >= minW && sh >= minH && sw < bestW {
			num, denom, bestW = n, d, sw
		}
	}
	return
}

// DecodeFit decodes a JPEG into an origin-anchored *image.RGBA, applying the
// strongest DCT downscale that still keeps the output at least minW×minH (in
// stored orientation), so a 12 MP photo shown in a 1080p window decodes at 3/8
// scale and costs a fraction of a full decode. The output is never upscaled.
//
// fit receives the image's stored width and height and returns the minimum
// output size; a nil fit, or a zero minimum on both axes, means full size. The
// scale is chosen from the image's own stored size with a single header parse.
//
// The output never exceeds MaxPixels: when the requested scale would, the
// largest DCT scale within the budget is used instead, and a JPEG that cannot
// fit (or whose stored size exceeds MaxSourcePixels, or a progressive one
// whose coefficients exceed MaxCoefBytes) returns ErrTooLarge with
// its Config set, before any pixel buffer is allocated (ML-04).
//
// DecodeFit returns ErrUnavailable when built without libjpeg-turbo, and an
// error for anything libjpeg-turbo can't convert to RGBA (for example CMYK
// JPEGs); callers then fall back to image/jpeg. The returned Config is the
// stored size whenever the header could be read, even when the decode itself
// then fails (for example a CMYK JPEG), so a caller falling back to
// image/jpeg still knows the native size.
func DecodeFit(data []byte, fit func(w, h int) (minW, minH int)) (*image.RGBA, Config, error) {
	return decodeFit(data, fit)
}

// EncodeRGBA compresses img as a JPEG with 4:2:0 chroma subsampling at the
// given quality (1..100; values outside the range are clamped). libjpeg-turbo
// encodes roughly 10× faster than image/jpeg (T5-03), which matters because
// every display rendition and export is re-encoded.
//
// EncodeRGBA returns ErrUnavailable when built without libjpeg-turbo; callers
// then fall back to image/jpeg.
func EncodeRGBA(img *image.RGBA, quality int) ([]byte, error) {
	return encodeRGBA(img, quality)
}

// Available reports whether libjpeg-turbo was linked in.
func Available() bool { return available }
