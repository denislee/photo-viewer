package thumb

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"io"
	"os"

	"github.com/dns/photo-viewer/internal/fsutil"
	"github.com/dns/photo-viewer/internal/imgfit"
	"github.com/dns/photo-viewer/internal/jpegturbo"
)

// DecodeScaled decodes an in-memory image. A JPEG goes through libjpeg-turbo
// with the strongest DCT downscale that keeps the result at least minW×minH
// (stored orientation; zero means full size), which is several times faster
// than image/jpeg and returns an *image.RGBA ready for Gio. Anything else, or a
// JPEG libjpeg-turbo can't handle (CMYK, built with nojpegturbo), falls back to
// image.Decode at full size, reading through a context-aware reader so a
// cancelled ctx aborts the decode early instead of running it to completion.
func DecodeScaled(ctx context.Context, data []byte, minW, minH int) (image.Image, error) {
	img, _, err := DecodeFitFunc(ctx, data, func(int, int) (int, int) { return minW, minH })
	return img, err
}

// ErrTooLarge is returned instead of decoding an image beyond the decode pixel
// budget (MaxDecodePixels; ML-04). Callers fall back to a smaller rendition
// or to ffmpeg, which scales while decoding in its own process.
var ErrTooLarge = jpegturbo.ErrTooLarge

// MaxDecodePixels is the largest image (in pixels) any in-process decode may
// produce: a 100 MP PNG is 400 MB once decoded, and a small file declaring
// 50000×50000 would ask for 10 GB.
const MaxDecodePixels = jpegturbo.MaxPixels

// maxDecodePixels is the budget checkDecodeBudget enforces; a var so tests
// can lower it.
var maxDecodePixels = int64(MaxDecodePixels)

// checkDecodeBudget reads only the image header from r and returns
// ErrTooLarge when a full decode would exceed the pixel budget. An unreadable
// header is not this check's business: the decode that follows reports it.
func checkDecodeBudget(r io.Reader) error {
	c, format, err := image.DecodeConfig(r)
	if err != nil {
		return nil
	}
	if int64(c.Width)*int64(c.Height) > maxDecodePixels {
		return fmt.Errorf("%w: %dx%d %s", ErrTooLarge, c.Width, c.Height, format)
	}
	return nil
}

// DecodeFitFunc is DecodeScaled with the DCT minimum chosen by fit from the
// JPEG's stored size, in one header parse (jpegturbo.DecodeFit). cfg is the
// stored size whenever the JPEG header could be read (also when libjpeg-turbo
// then failed and image.Decode took over), zero otherwise. An image beyond
// the decode pixel budget returns ErrTooLarge without being decoded (ML-04);
// a JPEG within it is DCT-scaled to fit it instead.
func DecodeFitFunc(ctx context.Context, data []byte, fit func(w, h int) (minW, minH int)) (image.Image, jpegturbo.Config, error) {
	var cfg jpegturbo.Config
	if jpegturbo.Available() && jpegturbo.IsJPEG(data) {
		img, c, err := jpegturbo.DecodeFit(data, fit)
		if err == nil {
			return img, c, nil
		}
		cfg = c
		if errors.Is(err, ErrTooLarge) {
			return nil, cfg, err
		}
	}
	if err := checkDecodeBudget(bytes.NewReader(data)); err != nil {
		return nil, cfg, err
	}
	img, _, err := image.Decode(fsutil.NewContextReader(ctx, bytes.NewReader(data)))
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return nil, cfg, cerr
		}
		return nil, cfg, err
	}
	return img, cfg, nil
}

// DecodeFit decodes data just large enough to be resampled to fit a size×size
// box: the DCT scale only ever reduces to the fitted size, never below it.
func DecodeFit(ctx context.Context, data []byte, size int) (image.Image, error) {
	img, _, err := DecodeFitFunc(ctx, data, func(w, h int) (int, int) { return imgfit.Within(w, h, size) })
	return img, err
}

// readAllSized reads the rest of f into one buffer, prefixed by prefix, sizing
// the buffer up front from f's Stat so a known-length file is read in one pass.
func readAllSized(ctx context.Context, f *os.File, prefix []byte) ([]byte, error) {
	var buf bytes.Buffer
	if info, err := f.Stat(); err == nil {
		// +MinRead: ReadFrom grows the buffer by MinRead once it is exactly
		// full, before it sees EOF; without the slack that reallocation
		// doubles the buffer and copies the whole file (T5-02).
		buf.Grow(int(info.Size()) + bytes.MinRead)
	}
	buf.Write(prefix)
	if _, err := buf.ReadFrom(fsutil.NewContextReader(ctx, f)); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// readJPEG returns src's contents when it starts with a JPEG SOI marker, and
// (nil, nil) for any other format so the caller can take its usual path.
func readJPEG(ctx context.Context, src string) ([]byte, error) {
	f, err := os.Open(src)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var head [3]byte
	if _, err := io.ReadFull(f, head[:]); err != nil || !jpegturbo.IsJPEG(head[:]) {
		return nil, nil
	}
	return readAllSized(ctx, f, head[:])
}

// ReadFile reads path fully, aborting with ctx.Err() once ctx is cancelled.
func ReadFile(ctx context.Context, path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return readAllSized(ctx, f, nil)
}
