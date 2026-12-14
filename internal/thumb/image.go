package thumb

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"io"
	"os"
	"sync"

	_ "golang.org/x/image/bmp"
	_ "golang.org/x/image/tiff"
	_ "golang.org/x/image/webp"

	"github.com/dns/photo-viewer/internal/imgfit"
	"github.com/dns/photo-viewer/internal/imgorient"
	"github.com/dns/photo-viewer/internal/jpegturbo"
	"github.com/dns/photo-viewer/internal/tools"
)

// imageFfmpegThreshold is the source-size watershed above which we shell out
// to ffmpeg (which uses libjpeg-turbo's DCT-scaled decode for JPEGs and is
// dramatically faster on multi-MP files). Smaller images are handled by Go's
// in-process decoder to avoid the fork+exec overhead.
const imageFfmpegThreshold = 2 * 1024 * 1024

// External-tool availability probes are cached in internal/tools, since a
// LookPath stats every $PATH entry and this pipeline runs the guards on every
// file. Kept as vars so tests can reassign them.
var (
	haveFfmpeg      = tools.Ffmpeg
	haveExiftool    = tools.Exiftool
	haveHeifConvert = tools.HeifConvert
)

// errFfmpegNotInstalled is returned by the ffmpeg-dependent paths when the
// cached haveFfmpeg probe reports ffmpeg missing.
var errFfmpegNotInstalled = errors.New("ffmpeg not installed")

// Image decodes src, resamples it to fit within size×size, and writes a JPEG
// to dst. Aspect ratio is preserved.
func Image(ctx context.Context, src, dst string, size int) error {
	// In-process libjpeg-turbo with DCT scaling is the fastest path for JPEGs
	// (a 12 MP photo decodes at 1/8 scale in ~15 ms) and needs no fork. It
	// also reads the EXIF orientation from the same bytes.
	var tooLarge error
	if jpegturbo.Available() {
		if data, err := readJPEG(ctx, src); err == nil && data != nil {
			orientation := imgorient.ReadOrientationFrom(bytes.NewReader(data))
			// A JPEG that already fits the tier and needs no rotation is the
			// thumbnail: copying it skips a resample at 1:1 and one generation
			// of JPEG loss.
			if orientation == 1 && fitsAsIs(data, size) {
				return os.WriteFile(dst, data, 0o644)
			}
			img, err := DecodeFit(ctx, data, size)
			if err == nil {
				return writeThumb(img, dst, size, orientation)
			}
			if errors.Is(err, ErrTooLarge) {
				tooLarge = err
			}
		}
	}
	ffmpegTried := false
	if info, err := os.Stat(src); err == nil && (info.Size() >= imageFfmpegThreshold || tooLarge != nil) {
		if haveFfmpeg() {
			ffmpegTried = true
			if err := imageViaFfmpeg(ctx, src, dst, size); err == nil {
				return nil
			}
			// fall through to the Go decoder on ffmpeg failure (e.g. format
			// it can't read); the in-process path is more permissive.
		}
	}
	// A JPEG beyond the decode budget (a progressive panorama, ML-37) goes
	// to ffmpeg whatever its file size, never to image/jpeg, which would keep
	// twice libjpeg-turbo's coefficient memory.
	if tooLarge != nil {
		return tooLarge
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	// Read the header first and refuse a decode beyond the budget (ML-04,
	// ML-36): a small PNG declaring 50000×50000 would otherwise ask for 10 GB.
	// ffmpeg scales while decoding, in its own process, so it gets the file if
	// it has not refused it already. Both the check and the decode read the
	// open file through its ReadAt, so a TIFF is not buffered whole (ML-35).
	fit := func(w, h int) (int, int) { return imgfit.Within(w, h, size) }
	if err := checkDecodeBudget(in, info.Size(), fit); err != nil {
		if !ffmpegTried && haveFfmpeg() {
			if ferr := imageViaFfmpeg(ctx, src, dst, size); ferr == nil {
				return nil
			}
		}
		return err
	}
	img, err := decodeAt(ctx, in, info.Size())
	if err != nil {
		return err
	}
	// Go's image decoders ignore the EXIF Orientation tag (and jpeg.Encode
	// writes none), so a rotated small JPEG would thumbnail sideways here — the
	// ffmpeg path above already auto-applies orientation, so only this
	// in-process fallback passes a non-identity value. writeThumb bakes it in
	// after the downscale (S-04).
	return writeThumb(img, dst, size, imgorient.ReadOrientation(src))
}

// copyAsIsMax bounds the size of a JPEG fitsAsIs accepts: a small-dimension
// file this large carries metadata (ICC, maker notes, an embedded preview)
// that a re-encode would drop, and is better re-encoded than cached whole.
const copyAsIsMax = 256 << 10

// fitsAsIs reports whether the JPEG data is small enough, in bytes and in
// pixels, to serve as a size×size rendition unchanged.
func fitsAsIs(data []byte, size int) bool {
	if len(data) > copyAsIsMax {
		return false
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(data))
	return err == nil && cfg.Width <= size && cfg.Height <= size
}

// Derive writes a size×size rendition to dst from data, the JPEG bytes of a
// larger rendition of the same source (TC-04). That rendition is already
// upright, so no orientation is applied, and it DCT-scales down, so this
// takes about a millisecond where the source may need a fork or a RAW/HEIC
// decode.
func Derive(ctx context.Context, data []byte, dst string, size int) error {
	img, err := DecodeFit(ctx, data, size)
	if err != nil {
		return err
	}
	return writeThumb(img, dst, size, 1)
}

// ffmpegScaleFilter builds the `-vf` scale expression that fits the longest
// edge to size while preserving aspect ratio, never upscaling: a source
// already smaller than the tier keeps its own size, as imgfit.Within does on
// the in-process paths. Shared by every ffmpeg thumbnail run (see
// ffmpegThumbArgsFilter).
func ffmpegScaleFilter(size int) string {
	return fmt.Sprintf("scale='if(gt(iw,ih),min(iw,%d),-2)':'if(gt(iw,ih),-2,min(ih,%d))'", size, size)
}

// ffmpegThumbArgsFilter builds the argument list of a single-frame thumbnail
// run: inArgs (input options ending in -i <input>), then one frame through
// filterArgs written as a JPEG to dst. The filter is the caller's because tiled
// HEIC (see heicViaFfmpeg) can't use -vf at all: ffmpeg >= 7.1 exposes the grid
// as a stream group, so the filter must be -filter_complex "[0:g:0]…" instead.
// -threads 1 sits before the input so it caps the *decoder* (C-06): a one-frame
// grab needs no parallel decode, yet without the cap each child defaults to
// ~NumCPU threads, and the store runs an extSem-worth (3×NumCPU) at once.
func ffmpegThumbArgsFilter(dst string, filterArgs []string, inArgs ...string) []string {
	args := []string{"-loglevel", "error", "-y", "-threads", "1"}
	args = append(args, inArgs...)
	args = append(args, "-frames:v", "1")
	args = append(args, filterArgs...)
	// -update 1 writes dst as one file instead of treating it as an image2
	// frame-number pattern: a '%d'-style sequence in the cache path (a library
	// folder named "Trip 50%d") would otherwise be expanded (TH-5).
	return append(args,
		"-f", "image2", "-update", "1",
		dst,
	)
}

// runFfmpegThumb runs a -vf scale-to-size thumbnail, feeding stdin when non-nil.
// On failure it removes any partial dst and returns ffmpeg's stderr as the
// error; on success it confirms dst exists and is non-empty.
func runFfmpegThumb(ctx context.Context, dst string, size int, stdin io.Reader, inArgs ...string) error {
	return runFfmpegThumbFilter(ctx, dst, []string{"-vf", ffmpegScaleFilter(size)}, stdin, inArgs...)
}

// runFfmpegThumbFilter is runFfmpegThumb with the output-filter arguments
// supplied by the caller (see ffmpegThumbArgsFilter).
func runFfmpegThumbFilter(ctx context.Context, dst string, filterArgs []string, stdin io.Reader, inArgs ...string) error {
	if _, err := tools.Run(ctx, stdin, "ffmpeg", ffmpegThumbArgsFilter(dst, filterArgs, inArgs...)...); err != nil {
		os.Remove(dst)
		return err
	}
	// dst is usually the store's pre-created temp, so it always exists: ffmpeg
	// can exit 0 having encoded nothing ("Output file is empty") when no frame
	// reaches the encoder (a sub-second clip seeked past its end, no keyframe
	// after -ss with -skip_frame nokey). An empty dst is a failure, so Video's
	// retry runs and the store never stamps a 0-byte rendition (TH-1).
	info, err := os.Stat(dst)
	if err != nil {
		return err
	}
	if info.Size() == 0 {
		os.Remove(dst)
		return errFfmpegEmptyOutput
	}
	return nil
}

// errFfmpegEmptyOutput reports an ffmpeg run that exited 0 without writing a
// frame (see runFfmpegThumbFilter).
var errFfmpegEmptyOutput = errors.New("ffmpeg wrote no frame")

// imageViaFfmpeg uses ffmpeg's hardware-accelerated decoder + scale filter to
// produce a JPEG thumbnail directly, sidestepping a full pixel-buffer decode
// in Go. The scale filter matches the one used for video thumbs. ffmpeg
// auto-applies EXIF orientation, so the output is already upright.
func imageViaFfmpeg(ctx context.Context, src, dst string, size int) error {
	return runFfmpegThumb(ctx, dst, size, nil, "-i", src)
}

// imageBytesViaFfmpeg DCT-scales an in-memory JPEG straight to dst, streaming
// it to ffmpeg over stdin so no temp file is needed. It exists for RAW embedded
// previews, which are full-resolution JPEGs (10–45 MP) that are far cheaper to
// scale through libjpeg-turbo's DCT decode than to expand into a huge RGBA in
// Go. ffmpeg auto-applies whatever orientation the preview JPEG carries; on any
// ffmpeg error the caller falls back to the Go decoder, so a build that can't
// read from a pipe degrades to (slower) correctness rather than failure.
func imageBytesViaFfmpeg(ctx context.Context, data []byte, dst string, size int) error {
	return runFfmpegThumb(ctx, dst, size, bytes.NewReader(data), "-f", "image2pipe", "-i", "pipe:0")
}

// rgbaClasses are the pooled destination-buffer sizes of FitEncode, in bytes:
// the 256 px and 512 px grid tiers and the 2048 px display tier (cache
// ThumbSize, the 512 tier, DisplaySize). Each class has its own pool and
// every buffer in it has exactly the class's capacity, so a display-sized
// buffer is never handed to a 256 px thumbnail: one shared pool used to drift
// to the largest size ever requested (an export at Max edge 4096 is 64 MB)
// and keep a dozen of those for 256 KB jobs (ML-05). Larger requests (export
// at a big Max edge) are allocated per call and left to the GC.
var rgbaClasses = [...]int{4 * 256 * 256, 4 * 512 * 512, 4 * 2048 * 2048}

var rgbaPools [len(rgbaClasses)]sync.Pool

// getRGBA returns an RGBA of tw×th from the smallest size class that holds it,
// or a fresh one when it is larger than every class. Its Pix is not zeroed.
func getRGBA(tw, th int) *image.RGBA {
	needed := 4 * tw * th
	for i, c := range rgbaClasses {
		if needed > c {
			continue
		}
		img, _ := rgbaPools[i].Get().(*image.RGBA)
		if img == nil {
			img = &image.RGBA{Pix: make([]uint8, c)}
		}
		img.Pix = img.Pix[:needed]
		img.Stride = 4 * tw
		img.Rect = image.Rect(0, 0, tw, th)
		return img
	}
	return image.NewRGBA(image.Rect(0, 0, tw, th))
}

// putRGBA returns img to the pool of its size class. A buffer whose capacity
// is not exactly a class's (an oversize one-off) is dropped.
func putRGBA(img *image.RGBA) {
	for i, c := range rgbaClasses {
		if cap(img.Pix) == c {
			rgbaPools[i].Put(img)
			return
		}
	}
}

// FitEncode resamples src to fit within maxEdge×maxEdge, bakes in the given
// EXIF orientation, and writes a JPEG at the requested quality to w. It is
// shared by thumbnails (writeThumb) and export recompression, so both paths
// produce identically scaled and oriented pixels (X6-05). orientation must be
// one of [1, 8] (1 = already upright / identity); callers that decoded through
// a tool which already auto-rotates (ffmpeg, heif-convert) pass 1.
func FitEncode(w io.Writer, src image.Image, maxEdge, orientation, quality int) error {
	b := src.Bounds()
	w0, h0 := b.Dx(), b.Dy()
	tw, th := imgfit.Within(w0, h0, maxEdge)
	thumb := getRGBA(tw, th)
	defer putRGBA(thumb)
	// draw.Src overwrites every destination pixel, so reusing the buffer
	// without zeroing is safe. CatmullRom (a 4×4 cubic kernel) is used over
	// ApproxBiLinear because bilinear aliases badly at the large downscale
	// factors thumbnails hit (a multi-MP source → 256 px); it costs more CPU,
	// but this runs once per thumbnail under the store's cpuSem/extSem bound.
	// ScaleCatmullRom resamples an RGBA source in fixed point with one row of
	// scratch, and copies any other source to RGBA unless the downscale is
	// large enough for x/image/draw's dw×sh plane to be the smaller peak.
	ScaleCatmullRom(thumb, thumb.Rect, src, b)

	// Bake EXIF orientation in *after* the downscale (S-04): rotation commutes
	// with scaling, so remapping the small thumbnail costs (src/dst)² less than
	// orienting the full-resolution source. imgfit.Within was fed the stored dims,
	// so for the transpose orientations (5–8) the output's axes swap here —
	// both edges stay ≤ maxEdge, so it still fits. orientation==1 returns thumb
	// untouched (the common case), so the pooled buffer is reused as-is.
	oriented := imgorient.Apply(thumb, orientation)

	// The pooled buffer is only returned to the pool by the deferred Put once
	// the encode has finished, so it never escapes this call.
	return EncodeJPEG(w, oriented, quality)
}

// writeThumb resamples src to fit within size×size, bakes in the given EXIF
// orientation, and writes a JPEG to dst. orientation must be one of [1, 8]
// (1 = already upright / identity); callers that decoded through a tool which
// already auto-rotates (ffmpeg, heif-convert) pass 1.
func writeThumb(src image.Image, dst string, size, orientation int) error {
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()
	return FitEncode(out, src, size, orientation, 82)
}
