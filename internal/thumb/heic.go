package thumb

import (
	"context"
	"errors"
	"fmt"
	"image/jpeg"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/dns/photo-viewer/internal/tools"
)

// ffmpegNoHEIC latches true once ffmpeg has failed ffmpegNoHEICAfter HEICs in a
// row that the heif-convert fallback then decoded fine, with no ffmpeg success
// in between — strong evidence this ffmpeg build simply lacks a HEIC/HEVC
// decoder (a corrupt file would have failed the fallback too). Once set,
// HEIC() skips the ffmpeg attempt so a HEIC-heavy library doesn't pay one
// doomed fork per file forever. One-way; a process restart re-probes.
//
// A single such failure is not enough (TH-7): one overlay/alpha or slightly
// damaged HEIF that only heif-convert reads used to switch every later HEIC
// to the several-times-slower full-resolution heif-convert path.
var ffmpegNoHEIC atomic.Bool

// ffmpegHEICMisses counts the consecutive ffmpeg-failed / fallback-decoded
// HEICs since the last ffmpeg success (see ffmpegNoHEIC).
var ffmpegHEICMisses atomic.Int32

// ffmpegNoHEICAfter is how many consecutive misses latch ffmpegNoHEIC.
const ffmpegNoHEICAfter = 3

// HEIC converts a HEIC/HEIF file to JPEG and resamples it.
//
// Strategy: prefer ffmpeg (one subprocess does the HEIC decode + downscale +
// JPEG encode in a single pass — same trick the video thumbnailer uses), using
// the stream-group filter form for tiled grid HEICs and falling back to
// `-vf scale` for everything else. Fall back to `heif-convert` + an in-process
// scale when ffmpeg can't open the file (HEIC support depends on how ffmpeg was
// built). The previous implementation always wrote a full-resolution JPEG then
// re-decoded + re-scaled + re-encoded it, paying for two JPEG codec passes.
func HEIC(ctx context.Context, src, dst string, size int) error {
	ffmpegTried := false
	if !ffmpegNoHEIC.Load() {
		if haveFfmpeg() {
			ffmpegTried = true
			if err := heicViaFfmpeg(ctx, src, dst, size); err == nil {
				ffmpegHEICMisses.Store(0)
				return nil
			}
			// fall through — ffmpeg either lacks HEIC or refused this file.
		}
	}

	tmpDir, err := os.MkdirTemp("", "photo-viewer-heic-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)
	jpg, lastErr := HEICToJPEG(ctx, src, tmpDir, ffmpegTried)
	if lastErr != nil {
		return lastErr
	}
	// The fallback decoded a file ffmpeg had just refused: after enough of
	// those in a row, latch that ffmpeg can't do HEIC so future files skip the
	// wasted fork (see ffmpegNoHEIC).
	if ffmpegTried && ffmpegHEICMisses.Add(1) >= ffmpegNoHEICAfter {
		ffmpegNoHEIC.Store(true)
	}
	// jpg is a freshly written JPEG of unknown size. Skip the os.Stat /
	// ffmpeg-threshold branch inside Image() (we know exactly where the
	// file came from) and just decode + writeThumb directly. heif-convert /
	// ffmpeg already baked in the HEIF rotation, so it's upright (orientation 1).
	data, err := ReadFile(ctx, jpg)
	if err != nil {
		return err
	}
	img, err := DecodeFit(ctx, data, size)
	if err != nil {
		return err
	}
	return writeThumb(img, dst, size, 1)
}

// heicViaFfmpeg thumbnails a HEIC through ffmpeg, handling both container
// layouts. Tiled grid HEIC (every iPhone photo) needs the stream-group form on
// ffmpeg >= 7.1: -vf then fails with "Simple and complex filtering cannot be
// used together", while -filter_complex "[0:g:0]<scale>" works. Non-grid HEIC
// has no stream group and needs -vf instead, and older ffmpeg rejects `g:` —
// both fall through to -vf (T5-01).
func heicViaFfmpeg(ctx context.Context, src, dst string, size int) error {
	// The embedded thumbnail (320×240 on an iPhone) is enough for any tier it
	// covers, and decoding it skips the 48-tile grid: 43 vs 99 ms on a 12 MP
	// file (TC-05). Any doubt — no thumbnail, an item layout the stream model
	// doesn't cover, an output of the wrong shape — falls through to the grid.
	if th, err := readHEIFThumb(src); err == nil && size <= max(th.w, th.h) {
		if err := heicThumbViaFfmpeg(ctx, src, dst, size, th); err == nil {
			return nil
		} else if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
	}
	gridFilter := []string{"-filter_complex", "[0:g:0]" + ffmpegScaleFilter(size)}
	err := runFfmpegThumbFilter(ctx, dst, gridFilter, nil, "-i", src)
	if err == nil {
		return nil
	}
	if cerr := ctx.Err(); cerr != nil {
		return cerr
	}
	// Retry with -vf only when ffmpeg rejected the stream-group specifier (a
	// non-grid file, or an ffmpeg without stream groups). Any other failure —
	// a corrupt file, no HEVC decoder — would fail -vf too, so it costs one
	// fork, not two (T4-03).
	if !IsStreamSpecifierError(err) {
		return err
	}
	return imageViaFfmpeg(ctx, src, dst, size)
}

// heicThumbViaFfmpeg thumbnails a HEIC from its embedded thumbnail item,
// mapping the ffmpeg stream readHEIFThumb found. The output's shape is
// checked against the item's: a stream model that picked the wrong stream
// must not leave a wrong thumbnail behind.
func heicThumbViaFfmpeg(ctx context.Context, src, dst string, size int, th heifThumb) error {
	args := []string{"-vf", ffmpegScaleFilter(size), "-map", "0:" + strconv.Itoa(th.stream)}
	if err := runFfmpegThumbFilter(ctx, dst, args, nil, "-i", src); err != nil {
		return err
	}
	f, err := os.Open(dst)
	if err != nil {
		return err
	}
	cfg, err := jpeg.DecodeConfig(f)
	f.Close()
	long, short := max(th.w, th.h), min(th.w, th.h)
	gotLong, gotShort := max(cfg.Width, cfg.Height), min(cfg.Width, cfg.Height)
	want := min(size, long)
	// ffmpeg rounds the short edge to even (-2), so allow 2 px there.
	if err != nil || gotLong != want || absInt(gotShort-short*want/long) > 2 {
		os.Remove(dst)
		return fmt.Errorf("heic thumbnail stream %d gave %dx%d, want ~%d on the long edge of a %dx%d item", th.stream, cfg.Width, cfg.Height, want, th.w, th.h)
	}
	return nil
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

// IsStreamSpecifierError reports whether an ffmpeg error says the `[0:g:0]`
// stream-group specifier matched nothing or was not understood; shared with
// export (X6-04). A *tools.Error carries the tool's stderr, so the check reads
// that; failing that, the error text itself keeps test fakes that return plain
// errors working.
func IsStreamSpecifierError(err error) bool {
	if err == nil {
		return false
	}
	var te *tools.Error
	if errors.As(err, &te) {
		return strings.Contains(te.Stderr, "pecifier")
	}
	return strings.Contains(err.Error(), "pecifier")
}

// HEICToJPEG decodes a HEIC/HEIF file to a full-resolution JPEG written under
// tmpDir. Returns the path of the produced JPEG; the caller is responsible for
// removing tmpDir. skipFfmpeg skips the ffmpeg fallback; HEIC sets it when its
// own ffmpeg attempt just failed on this file, so a machine whose ffmpeg lacks
// HEIC and has no heif-convert pays one doomed fork per file, not two (T4-03).
// The fallback is also skipped once ffmpegNoHEIC has latched.
func HEICToJPEG(ctx context.Context, src, tmpDir string, skipFfmpeg bool) (string, error) {
	var heifErr error
	if haveHeifConvert() {
		intermediate := filepath.Join(tmpDir, "out.jpg")
		_, errRun := tools.Run(ctx, nil, "heif-convert", "-q", "90", "--quiet", src, intermediate)
		// For multi-image HEIC (Apple live photos, HDR pairs, image stacks)
		// heif-convert writes out-1.jpg, out-2.jpg, ... and never creates the
		// requested name. Pick whichever JPEG it actually produced; ignore
		// errRun if any usable output landed since heif-convert sometimes
		// exits non-zero after successfully writing the primary image.
		if jpg, err := pickHeifOutput(tmpDir, intermediate); err == nil {
			return jpg, nil
		}
		if errRun != nil {
			heifErr = errRun
		} else {
			heifErr = errors.New("heif-convert produced no jpeg output")
		}
	} else {
		heifErr = errors.New("heif-convert not installed")
	}

	// Fallback: ffmpeg can decode HEIC via libheif/HEVC and write a JPEG.
	// Both failure reasons are reported, so a missing heif-convert no longer
	// hides why ffmpeg failed (S6-04).
	if !skipFfmpeg && !ffmpegNoHEIC.Load() && haveFfmpeg() {
		out := filepath.Join(tmpDir, "ff-out.jpg")
		// -threads 1 (before -i) caps the HEVC-intra decoder — a single-frame
		// HEIC decode needs no parallel threads, and this path runs under the
		// store's oversized extSem (C-06).
		_, err := tools.Run(ctx, nil, "ffmpeg", "-y", "-loglevel", "error",
			"-threads", "1", "-i", src, "-frames:v", "1", "-update", "1", out)
		if err == nil {
			_, statErr := os.Stat(out)
			if statErr == nil {
				return out, nil
			}
			err = fmt.Errorf("ffmpeg: %w", statErr)
		}
		return "", errors.Join(heifErr, err)
	}
	return "", heifErr
}

func pickHeifOutput(dir, preferred string) (string, error) {
	if _, err := os.Stat(preferred); err == nil {
		return preferred, nil
	}
	// Handle sequences and potential extension differences (case/jpeg vs jpg)
	for _, ext := range []string{"*.jpg", "*.jpeg", "*.JPG", "*.JPEG", "*.png"} {
		matches, _ := filepath.Glob(filepath.Join(dir, ext))
		if len(matches) > 0 {
			return matches[0], nil
		}
	}
	return "", fmt.Errorf("heif-convert produced no jpeg output")
}
