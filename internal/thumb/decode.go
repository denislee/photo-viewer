package thumb

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"io"
	"os"

	"golang.org/x/image/tiff"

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

// ErrTooLarge is returned instead of decoding an image beyond the decode
// budget (MaxDecodePixels and MaxDecodeBytes; ML-04, ML-36). Callers fall back to a smaller rendition
// or to ffmpeg, which scales while decoding in its own process.
var ErrTooLarge = jpegturbo.ErrTooLarge

// MaxDecodePixels is the largest image (in pixels) any in-process decode may
// produce: a 100 MP PNG is 400 MB once decoded, and a small file declaring
// 50000×50000 would ask for 10 GB.
const MaxDecodePixels = jpegturbo.MaxPixels

// maxDecodePixels is the pixel budget checkDecodeBudget enforces; a var so
// tests can lower it.
var maxDecodePixels = int64(MaxDecodePixels)

// MaxDecodeBytes is the memory budget of one in-process decode (ML-36): the
// decoded image at its color model's depth, plus the RGBA copy or resampler
// scratch the scale to the output needs, plus image/jpeg's coefficient
// buffers for a progressive JPEG. Pixels alone undercount it: a 150 MP 16-bit
// PNG is 1.2 GB decoded, and a CMYK progressive JPEG costs ~24 B/px.
const MaxDecodeBytes = 600 << 20

// maxDecodeBytes is the byte budget checkDecodeBudget enforces; a var so
// tests can lower it.
var maxDecodeBytes = int64(MaxDecodeBytes)

// isTIFF reports whether head starts with a TIFF header ("II*\0" or "MM\0*").
func isTIFF(head []byte) bool {
	return len(head) >= 4 && (string(head[:4]) == "II*\x00" || string(head[:4]) == "MM\x00*")
}

// isTIFFAt reports whether the image in ra is a TIFF.
func isTIFFAt(ra io.ReaderAt) bool {
	var head [4]byte
	n, _ := ra.ReadAt(head[:], 0)
	return isTIFF(head[:n])
}

// headerAt reads only the header of the size-byte image in ra. A TIFF goes to
// tiff.DecodeConfig with an io.ReaderAt: image.DecodeConfig would wrap the
// reader in a bufio.Reader, hiding its ReadAt, and x/image/tiff would then
// buffer the file up to the IFD, which libtiff writers put at the end, so the
// header check used to copy the whole file several times over (ML-35).
func headerAt(ra io.ReaderAt, size int64) (image.Config, string, error) {
	sr := io.NewSectionReader(ra, 0, size)
	if isTIFFAt(ra) {
		c, err := tiff.DecodeConfig(sr)
		return c, "tiff", err
	}
	return image.DecodeConfig(sr)
}

// contextReaderAt is an io.Reader + io.ReaderAt over a section that fails
// once ctx is done: x/image/tiff reads in place (strip by strip, no buffered
// copy of the file) only when its input is an io.ReaderAt, which
// fsutil.NewContextReader would hide.
type contextReaderAt struct {
	ctx context.Context
	sr  *io.SectionReader
}

func (r contextReaderAt) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.sr.Read(p)
}

func (r contextReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.sr.ReadAt(p, off)
}

// decodeAt decodes the size-byte image in ra, aborting with ctx.Err() once
// ctx is cancelled. A TIFF is decoded from ra in place (ML-35).
func decodeAt(ctx context.Context, ra io.ReaderAt, size int64) (image.Image, error) {
	sr := io.NewSectionReader(ra, 0, size)
	var img image.Image
	var err error
	if isTIFFAt(ra) {
		img, err = tiff.Decode(contextReaderAt{ctx: ctx, sr: sr})
	} else {
		img, _, err = image.Decode(fsutil.NewContextReader(ctx, sr))
	}
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return nil, cerr
		}
		return nil, err
	}
	return img, nil
}

// jpegFrame is what decodeCost needs from a JPEG's SOF segment: the number of
// 8×8 blocks image/jpeg allocates across all components (MCU-padded), and
// whether the frame is progressive.
type jpegFrame struct {
	blocks      int64
	progressive bool
}

// readJPEGFrame walks the JPEG markers in ra up to the first SOF and returns
// its block count; a zero jpegFrame when the stream can't be parsed.
func readJPEGFrame(ra io.ReaderAt, size int64) jpegFrame {
	var seg [4]byte
	off := int64(2)
	markers := 0
	for markers < 4096 {
		if off+4 > size {
			return jpegFrame{}
		}
		if _, err := ra.ReadAt(seg[:], off); err != nil || seg[0] != 0xFF {
			return jpegFrame{}
		}
		m := seg[1]
		if m == 0xFF { // fill byte
			off++
			continue
		}
		n := int64(seg[2])<<8 | int64(seg[3])
		switch {
		case m == 0xD9 || m == 0xDA: // EOI or SOS before any frame header
			return jpegFrame{}
		case m >= 0xC0 && m <= 0xCF && m != 0xC4 && m != 0xC8 && m != 0xCC:
			return parseSOF(ra, off+4, n-2, m)
		}
		off += 2 + n
		markers++
	}
	return jpegFrame{}
}

// parseSOF reads the n-byte body of an SOFn segment at off.
func parseSOF(ra io.ReaderAt, off, n int64, marker byte) jpegFrame {
	if n < 6 || n > 6+3*255 {
		return jpegFrame{}
	}
	b := make([]byte, n)
	if _, err := ra.ReadAt(b, off); err != nil {
		return jpegFrame{}
	}
	h, w, nc := int64(b[1])<<8|int64(b[2]), int64(b[3])<<8|int64(b[4]), int(b[5])
	if nc == 0 || n < 6+3*int64(nc) {
		return jpegFrame{}
	}
	hmax, vmax := int64(1), int64(1)
	for i := range nc {
		hv := b[6+3*i+1]
		hmax, vmax = max(hmax, int64(hv>>4)), max(vmax, int64(hv&0x0F))
	}
	mxx, myy := (w+8*hmax-1)/(8*hmax), (h+8*vmax-1)/(8*vmax)
	var blocks int64
	for i := range nc {
		hv := b[6+3*i+1]
		blocks += mxx * myy * int64(hv>>4) * int64(hv&0x0F)
	}
	// SOF2, SOF6, SOF10 and SOF14 are the progressive frames.
	return jpegFrame{blocks: blocks, progressive: marker&0x03 == 0x02}
}

// worstJPEGBlocks is the 8×8 block count of a w×h JPEG with every component
// at full resolution, the most c's components can carry: the cost an SOF
// readJPEGFrame could not parse is charged at (fail closed).
func worstJPEGBlocks(c image.Config) int64 {
	nc := int64(3)
	switch c.ColorModel {
	case color.GrayModel:
		nc = 1
	case color.CMYKModel:
		nc = 4
	}
	return (int64(c.Width) + 7) / 8 * ((int64(c.Height) + 7) / 8) * nc
}

// bytesPerPixel is the decoded size of one pixel of an image of color model m.
func bytesPerPixel(m color.Model) int64 {
	if _, ok := m.(color.Palette); ok {
		return 1
	}
	switch m {
	case color.RGBA64Model, color.NRGBA64Model:
		return 8
	case color.YCbCrModel:
		return 3
	case color.Gray16Model, color.Alpha16Model:
		return 2
	case color.GrayModel, color.AlphaModel:
		return 1
	}
	return 4 // RGBA, NRGBA, CMYK, and anything unknown
}

// decodeCost estimates the peak bytes of decoding the image c describes (with
// frame, for a JPEG) and resampling it to dw pixels wide (0: unknown, taken as
// full size), mirroring ScaleCatmullRom's choice between a full RGBA copy and
// the x/image/draw scratch plane (ML-36).
func decodeCost(c image.Config, frame jpegFrame, dw int) int64 {
	px := int64(c.Width) * int64(c.Height)
	cost := px * bytesPerPixel(c.ColorModel)
	if frame.blocks > 0 {
		// image/jpeg's planes are MCU-padded, one byte per sample; a
		// progressive frame also keeps every coefficient, 4 B each (ML-37).
		cost = frame.blocks * 64
		if frame.progressive {
			cost += frame.blocks * 64 * 4
		}
	}
	if c.ColorModel != color.RGBAModel {
		if dw <= 0 || c.Width < 8*dw {
			cost += px * 4
		} else {
			cost += int64(dw) * int64(c.Height) * 32
		}
	}
	return cost
}

// checkDecodeBudget reads only the header of the size-byte image in ra and
// returns ErrTooLarge when decoding it in process and resampling it to the
// width fit returns (nil: full size) would exceed the pixel or the byte
// budget. An unreadable header is not this check's business: the decode that
// follows reports it.
func checkDecodeBudget(ra io.ReaderAt, size int64, fit func(w, h int) (int, int)) error {
	c, format, err := headerAt(ra, size)
	if err != nil {
		return nil
	}
	if int64(c.Width)*int64(c.Height) > maxDecodePixels {
		return fmt.Errorf("%w: %dx%d %s", ErrTooLarge, c.Width, c.Height, format)
	}
	var frame jpegFrame
	if format == "jpeg" {
		frame = readJPEGFrame(ra, size)
		if frame.blocks == 0 {
			// An SOF the walk could not reach is charged at the worst case
			// (fail closed) rather than let through uncharged.
			frame = jpegFrame{blocks: worstJPEGBlocks(c), progressive: true}
		}
	}
	dw := 0
	if fit != nil {
		dw, _ = fit(c.Width, c.Height)
	}
	if cost := decodeCost(c, frame, dw); cost > maxDecodeBytes {
		return fmt.Errorf("%w: %dx%d %s needs ~%d MB", ErrTooLarge, c.Width, c.Height, format, cost>>20)
	}
	return nil
}

// CheckFileBudget reads only the header of the image at path and returns
// ErrTooLarge when DecodeFitFunc with fit would refuse it, so a caller can
// hand the file to ffmpeg without reading it into memory first (ML-35). A
// JPEG libjpeg-turbo will decode is left to DecodeFitFunc, whose DCT scaling
// fits most of them into the budget. Any other error returns nil: the read
// and decode that follow report it.
func CheckFileBudget(path string, fit func(w, h int) (minW, minH int)) error {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil
	}
	var head [3]byte
	if n, _ := f.ReadAt(head[:], 0); jpegturbo.Available() && jpegturbo.IsJPEG(head[:n]) {
		return nil
	}
	return checkDecodeBudget(f, info.Size(), fit)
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
	if err := checkDecodeBudget(bytes.NewReader(data), int64(len(data)), fit); err != nil {
		return nil, cfg, err
	}
	img, err := decodeAt(ctx, bytes.NewReader(data), int64(len(data)))
	if err != nil {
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
