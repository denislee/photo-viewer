package thumb

import (
	"image"
	stddraw "image/draw"
	"image/jpeg"
	"io"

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

// ScaleCatmullRom scales the sr region of src into the dr region of dst with
// CatmullRom. An *image.RGBA source (everything libjpeg-turbo decodes) takes
// the fixed-point resampler (TC-06), which matches
// draw.CatmullRom.Scale(dst, dr, src, sr, draw.Src, nil) within ±1 per
// channel at several times the speed; any other source type goes through
// x/image/draw.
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
	// No scaler is cached for this path (ML-51): it only takes non-RGBA
	// sources at a large downscale, whose sizes rarely repeat, and a cached
	// scaler keeps its contributor tables (~1 MB for a 6000 px source) for
	// good. Building them costs a fraction of the decode that came before.
	draw.CatmullRom.Scale(dst, dr, src, sr, draw.Src, nil)
}
