package thumb

import (
	"image"
	stddraw "image/draw"
	"image/jpeg"
	"io"
	"sync"

	"golang.org/x/image/draw"

	"github.com/dns/photo-viewer/internal/jpegturbo"
)

// EncodeJPEG writes img to w as a JPEG at the given quality. When img is an
// *image.RGBA and libjpeg-turbo was linked in, it encodes through
// jpegturbo.EncodeRGBA — roughly 10× faster than image/jpeg (T5-03). The
// libjpeg-turbo path is an optimisation only: any compression error falls
// through to image/jpeg, so callers get a working JPEG either way.
func EncodeJPEG(w io.Writer, img image.Image, quality int) error {
	if rgba, ok := img.(*image.RGBA); ok && jpegturbo.Available() {
		if data, err := jpegturbo.EncodeRGBA(rgba, quality); err == nil {
			_, err = w.Write(data)
			return err
		}
	}
	return jpeg.Encode(w, img, &jpeg.Options{Quality: quality})
}

// scalerKey identifies a cached CatmullRom scaler by the dimensions it was
// built for; the source and destination rectangles passed to Scale must match
// them for the cached scratch buffers to be the right size.
type scalerKey struct {
	dw, dh, sw, sh int
}

// scalers caches one draw.Scaler per size combination. draw.CatmullRom.Scale
// builds a fresh, un-pooled scaler on every call and allocates dw*sh*32 bytes
// of float64 scratch — 124 MB for a 2048 px display rendition (T5-04). A scaler
// from Kernel.NewScaler pools that scratch internally, so repeated same-size
// resamples (every display rendition of a 12 MP camera) stop reallocating it.
// The map is small and bounded; a Scaler is safe for concurrent use.
var (
	scalerMu sync.Mutex
	scalers  = make(map[scalerKey]draw.Scaler)
)

// ScaleCatmullRom scales the sr region of src into the dr region of dst with
// CatmullRom. An *image.RGBA source (everything libjpeg-turbo decodes) takes
// the fixed-point resampler (TC-06), which matches
// draw.CatmullRom.Scale(dst, dr, src, sr, draw.Src, nil) within ±1 per
// channel at several times the speed; any other source type goes through
// x/image/draw, reusing a cached scaler for the given size combination.
func ScaleCatmullRom(dst *image.RGBA, dr image.Rectangle, src image.Image, sr image.Rectangle) {
	if rgba, ok := src.(*image.RGBA); ok && sr.In(rgba.Rect) && dr.In(dst.Rect) {
		resampleRGBA(dst, dr, rgba, sr)
		return
	}
	// x/image/draw's scaler keeps a dw×sh plane of [4]float64 (32 bytes per
	// sample), the fixed-point resampler one row. Converting the source region
	// to RGBA first costs 4 bytes per source pixel, so it is the smaller peak
	// whenever sw < 8·dw — every display rendition and export of a non-RGBA
	// source (PNG, TIFF, a CMYK or non-turbo JPEG), where the draw scratch of
	// a 100 MP source at 2048 px is ~570 MB (ML-04). A large downscale (a 256 px
	// thumbnail) keeps the draw path, whose plane is then the smaller one.
	if dr.In(dst.Rect) && sr.In(src.Bounds()) && sr.Dx() < 8*dr.Dx() && !sr.Empty() {
		rgba := image.NewRGBA(image.Rect(0, 0, sr.Dx(), sr.Dy()))
		stddraw.Draw(rgba, rgba.Rect, src, sr.Min, stddraw.Src)
		resampleRGBA(dst, dr, rgba, rgba.Rect)
		return
	}
	key := scalerKey{dw: dr.Dx(), dh: dr.Dy(), sw: sr.Dx(), sh: sr.Dy()}
	scalerMu.Lock()
	scaler, ok := scalers[key]
	if !ok {
		// Display renditions come in a handful of sizes; if the map grows past
		// that, drop it rather than hold scratch buffers for one-off sizes
		// (thumbnails are all one size, exports a few). Rebuilding costs one
		// allocation.
		if len(scalers) > 64 {
			scalers = make(map[scalerKey]draw.Scaler)
		}
		scaler = draw.CatmullRom.NewScaler(key.dw, key.dh, key.sw, key.sh)
		scalers[key] = scaler
	}
	scalerMu.Unlock()
	scaler.Scale(dst, dr, src, sr, draw.Src, nil)
}
