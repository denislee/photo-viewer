package thumb

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/dns/photo-viewer/internal/imgorient"
	"github.com/dns/photo-viewer/internal/jpegturbo"
	"github.com/dns/photo-viewer/internal/scan"
	"github.com/dns/photo-viewer/internal/tools"
)

// RAW extracts an embedded JPEG preview from a camera RAW file and resamples
// it into a thumbnail. Falls back to decoding the full RAW via ffmpeg.
func RAW(ctx context.Context, src, dst string, size int) error {
	data, orientation, previewErr := loadRAWPreview(ctx, src)
	if previewErr == nil && len(data) > 0 {
		turbo := jpegturbo.Available() && jpegturbo.IsJPEG(data)
		// Without libjpeg-turbo's DCT scaling, a full-resolution embedded
		// preview (often 10–45 MP) that is not a turbo-decodable JPEG is
		// cheaper to scale through ffmpeg than to expand into a huge RGBA in
		// Go: the same >=imageFfmpegThreshold watershed the plain-image path
		// uses. On ffmpeg failure fall through to DecodeFit.
		if !turbo && len(data) >= imageFfmpegThreshold && haveFfmpeg() {
			if err := imageBytesViaFfmpeg(ctx, data, dst, size); err == nil {
				return nil
			}
		}
		if img, err := DecodeFit(ctx, data, size); err == nil {
			// DecodeFit/image.Decode ignore EXIF orientation; the preview is
			// stored in sensor orientation, so pass the RAW's Orientation tag to
			// writeThumb, which bakes it in after the downscale (S-04). (The
			// ffmpeg fast path above relies on ffmpeg's autorotate instead — a
			// large preview that lacks its own tag is no worse than the pre-I-12
			// behaviour, which never rotated at all.)
			return writeThumb(img, dst, size, orientation)
		}
	}

	// Fallback: ffmpeg decodes the full RAW, scales it and writes the thumbnail
	// in one pass (T4-02), autorotating as it goes — the same imageViaFfmpeg path
	// large plain images take, instead of a full-resolution MJPEG round trip
	// through Go's decoder.
	err := errFfmpegNotInstalled
	if haveFfmpeg() {
		err = imageViaFfmpeg(ctx, src, dst, size)
	}
	if err != nil {
		if previewErr != nil {
			return previewErr
		}
		return err
	}
	return nil
}

// LoadRAWImage returns a decoded image.Image from a RAW file. It tries
// embedded previews first (via exiftool) and falls back to decoding the
// full RAW via ffmpeg. Used by the full-resolution viewer path; the thumbnail
// path (RAW) has its own ffmpeg fast/orientation handling.
//
// The returned orientation is the EXIF Orientation still to be applied with
// imgorient.Apply: the embedded preview is stored in sensor orientation, so it
// carries the RAW's tag, while the ffmpeg fallback autorotates and reports 1.
// Orientation is returned rather than applied so the caller can rotate after
// downscaling — previews are often full-resolution (S-21).
//
// fit, when non-nil, receives the decoded JPEG's stored size and the
// orientation still to be applied, and returns the minimum stored-orientation
// size to DCT-scale to (T4-05): a viewer window smaller than a 24–45 MP preview
// then decodes only what it shows. nil decodes at full size.
func LoadRAWImage(ctx context.Context, src string, fit func(w, h, orientation int) (minW, minH int)) (img image.Image, orientation int, err error) {
	data, orientation, err := loadRAWPreview(ctx, src)
	var derr error
	if err == nil {
		img, _, derr = DecodeFitFunc(ctx, data, bindFit(fit, orientation))
		if derr == nil {
			return img, orientation, nil
		}
	}

	img, ferr := decodeRAWViaFfmpeg(ctx, src, bindFit(fit, 1))
	if ferr == nil {
		return img, 1, nil
	}
	if err != nil {
		return nil, 1, err
	}
	// Both the in-process decode and the ffmpeg fallback failed; carry their
	// causes so the caller can see why instead of a bare "could not decode".
	// errors.Join drops nil operands (derr is nil when no preview ever loaded).
	return nil, 1, errors.Join(errors.New("could not decode RAW file"), derr, ferr)
}

// bindFit fixes the orientation argument of a LoadRAWImage fit, giving the
// two-argument form DecodeFitFunc takes. A nil fit stays nil (full size).
func bindFit(fit func(w, h, orientation int) (int, int), orientation int) func(w, h int) (int, int) {
	if fit == nil {
		return nil
	}
	return func(w, h int) (int, int) { return fit(w, h, orientation) }
}

// decodeRAWViaFfmpeg decodes the full RAW via ffmpeg (which handles DNG, CR2,
// etc. and auto-applies orientation) and DCT-scales the single MJPEG frame it
// emits with libjpeg-turbo. It is the viewer's fallback (LoadRAWImage) only —
// the thumbnail path (RAW) has imageViaFfmpeg to write straight to disk.
// -threads 1 keeps the fork inside the C-06 cap and -loglevel error leaves
// stderr carrying only the failure reason.
func decodeRAWViaFfmpeg(ctx context.Context, src string, fit func(w, h int) (int, int)) (image.Image, error) {
	if !haveFfmpeg() {
		return nil, errFfmpegNotInstalled
	}
	out, err := tools.Run(ctx, nil, "ffmpeg", "-loglevel", "error", "-threads", "1", "-i", src, "-frames:v", "1", "-f", "image2pipe", "-vcodec", "mjpeg", "-")
	if err != nil {
		return nil, err
	}
	img, _, err := DecodeFitFunc(ctx, out, fit)
	return img, err
}

// loadRAWPreview returns the bytes of an embedded JPEG/TIFF preview together
// with the EXIF Orientation still to be applied to it. The orientation rides
// the same daemon probe that classifies the preview tags, so the common path
// costs no extra file open; when the probe can't report it (daemon missing, no
// such tag) it falls back to imgorient.ReadOrientation, and it is only computed
// on a path that actually returns preview bytes.
func loadRAWPreview(ctx context.Context, src string) (data []byte, orientation int, err error) {
	// If it's already a JPEG, return it whole.
	data, err = readJPEG(ctx, src)
	if err != nil {
		return nil, 0, err
	}
	if data != nil {
		return data, imgorient.ReadOrientation(src), nil
	}

	if !haveExiftool() {
		return nil, 0, errors.New("exiftool not installed")
	}

	// Common preview tags in descending order of typical quality/size.
	tags := []string{"PreviewImage", "JpgFromRaw", "ThumbnailImage", "PreviewTIFF", "OtherImage"}

	// One shared-daemon metadata read reports which of those tags this file
	// actually carries, plus the Orientation tag, so we run "exiftool -b" only
	// for previews that exist instead of forking it once per candidate tag (up
	// to five sequential processes per RAW). Probe and extraction both ride the
	// -stay_open daemon (T5-05). When the probe can't classify the file (daemon
	// missing, unusual layout) it returns nil and we fall back to trying every
	// tag, so no format regresses.
	candidates, orientation, ranges := probeRAWPreview(src, tags)
	if len(candidates) == 0 {
		candidates = tags
	}
	for _, tag := range candidates {
		// TC-09: the probe also reported where the preview sits in the file,
		// so read it straight from there — no second daemon round trip and no
		// temp file the size of the preview. readPreviewRange validates the
		// bytes as a complete JPEG; anything else takes the -b path below.
		if r, ok := ranges[tag]; ok {
			if b, err := readPreviewRange(src, r); err == nil {
				if orientation == 0 {
					orientation = imgorient.ReadOrientation(src)
				}
				return b, orientation, nil
			}
		}
		b, err := extractEmbedded(ctx, src, "-"+tag)
		if err == nil && len(b) > 0 {
			// Quick check: is this actually an image?
			if _, _, err := image.DecodeConfig(bytes.NewReader(b)); err == nil {
				if orientation == 0 {
					orientation = imgorient.ReadOrientation(src)
				}
				return b, orientation, nil
			}
		}
	}

	return nil, 0, errors.New("no embedded preview found")
}

// previewRange is where an embedded preview's bytes sit in the file, as
// exiftool reports it.
type previewRange struct {
	start, length int64
}

// previewOffsetTags maps a preview tag to the exiftool tags reporting its
// absolute file offset and length. PreviewTIFF has none: it is not a JPEG.
var previewOffsetTags = map[string][2]string{
	"PreviewImage":   {"PreviewImageStart", "PreviewImageLength"},
	"JpgFromRaw":     {"JpgFromRawStart", "JpgFromRawLength"},
	"ThumbnailImage": {"ThumbnailOffset", "ThumbnailLength"},
	"OtherImage":     {"OtherImageStart", "OtherImageLength"},
}

// probeRAWPreview returns the subset of candidate preview tags that src
// actually contains, preserving the caller's priority order, plus the file's
// EXIF Orientation (0 when it has none, or an out-of-range value) and, per
// present tag, where its bytes sit in the file when exiftool reports that
// (TC-09). It issues a single textual exiftool read through the shared
// -stay_open daemon (no per-tag fork): with "-S", a present binary tag prints
// "TagName: (Binary data N bytes ...)" while absent tags print nothing,
// "-Orientation#" prints "Orientation: <n>" when the tag exists, and the "#"
// offset/length tags print plain numbers. Returns (nil, 0, nil) on any error
// so the caller can fall back to trying every tag and reading the orientation
// itself.
func probeRAWPreview(src string, candidates []string) (present []string, orientation int, ranges map[string]previewRange) {
	args := make([]string, 0, 3*len(candidates)+3)
	args = append(args, "-S")
	for _, t := range candidates {
		args = append(args, "-"+t)
	}
	for _, t := range candidates {
		if o, ok := previewOffsetTags[t]; ok {
			args = append(args, "-"+o[0]+"#", "-"+o[1]+"#")
		}
	}
	args = append(args, "-Orientation#", src)
	out, err := scan.RunExiftool(args...)
	if err != nil {
		return nil, 0, nil
	}
	present, orientation, ranges = parseRAWProbe(string(out), candidates)
	return present, orientation, ranges
}

// parseRAWProbe parses probeRAWPreview's exiftool output.
func parseRAWProbe(out string, candidates []string) (present []string, orientation int, ranges map[string]previewRange) {
	found := make(map[string]bool, len(candidates))
	nums := map[string]int64{}
	for line := range strings.SplitSeq(out, "\n") {
		tag, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		tag, value = strings.TrimSpace(tag), strings.TrimSpace(value)
		// The orientation is not a preview candidate: it reports a value, not
		// the presence of a binary preview, so keep it out of the tag set.
		if tag == "Orientation" {
			if n, err := strconv.Atoi(value); err == nil && n >= 1 && n <= 8 {
				orientation = n
			}
			continue
		}
		if n, err := strconv.ParseInt(value, 10, 64); err == nil {
			nums[tag] = n
			continue
		}
		found[tag] = true
	}
	for _, t := range candidates {
		if !found[t] {
			continue
		}
		present = append(present, t)
		if o, ok := previewOffsetTags[t]; ok {
			start, sok := nums[o[0]]
			length, lok := nums[o[1]]
			if sok && lok && start > 0 && length > 0 {
				if ranges == nil {
					ranges = map[string]previewRange{}
				}
				ranges[t] = previewRange{start, length}
			}
		}
	}
	return present, orientation, ranges
}

// maxPreviewBytes bounds a preview read by offset; the largest camera
// previews (full-size JpgFromRaw of a 100 MP sensor) stay well below it.
const maxPreviewBytes = 64 << 20

// errBadPreviewRange is readPreviewRange's "not a JPEG at that offset".
var errBadPreviewRange = errors.New("raw: no complete JPEG at the reported preview offset")

// readPreviewRange preads r from src and returns it if it is a complete JPEG
// (SOI at the start, EOI at the end, ignoring trailing zero padding). Some
// formats report offsets relative to an inner structure rather than the file;
// those fail the check and take the exiftool -b path instead.
func readPreviewRange(src string, r previewRange) ([]byte, error) {
	if r.length < 4 || r.length > maxPreviewBytes {
		return nil, errBadPreviewRange
	}
	f, err := os.Open(src)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	// A RAW truncated by an interrupted copy still carries the preview's
	// offset and length in its header: check them against the real size
	// before allocating up to maxPreviewBytes for a read that must fail (ML-23).
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if r.start < 0 || r.start > info.Size() || r.length > info.Size()-r.start {
		return nil, errBadPreviewRange
	}
	b := make([]byte, r.length)
	if _, err := f.ReadAt(b, r.start); err != nil {
		return nil, errBadPreviewRange
	}
	if !jpegturbo.IsJPEG(b) {
		return nil, errBadPreviewRange
	}
	end := len(b)
	for end > 2 && b[end-1] == 0 && len(b)-end < 64 {
		end--
	}
	if end < 4 || b[end-2] != 0xFF || b[end-1] != 0xD9 {
		return nil, errBadPreviewRange
	}
	return b[:end], nil
}

// extractEmbedded returns the bytes of one embedded tag (tag carries its own
// leading '-'). (T5-05) It hands the request to the shared -stay_open daemon
// and has exiftool write the binary value to a temp file with "-W!" instead of
// to stdout, so a RAW preview costs a daemon round trip (~4-8 ms) rather than a
// one-shot fork (~70-81 ms). RunExiftool itself falls back to a one-shot exec
// with the same args, which writes the same file, so the daemon is not a
// hard requirement.
func extractEmbedded(ctx context.Context, src, tag string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "pv-rawprev-")
	if err != nil {
		return extractEmbeddedOneShot(ctx, src, tag)
	}
	defer os.RemoveAll(dir)

	out := filepath.Join(dir, "preview.bin")
	// exiftool reads '%' in the -W argument as a format code, so escape it: a
	// temp dir path is normally '%'-free, but $TMPDIR is caller-controlled.
	// RunExiftool already falls back to a one-shot exiftool with the same
	// arguments when the daemon fails, so a second fork here would fail the
	// same way (S6-10).
	if _, err := scan.RunExiftool("-b", tag, "-W!", strings.ReplaceAll(out, "%", "%%"), src); err != nil {
		return nil, err
	}
	if data, err := os.ReadFile(out); err == nil {
		return data, nil
	}
	// The daemon discards exiftool's stderr, so a missing output file means
	// either "this file has no such tag" or "the source couldn't be read at
	// all". The stat error explains the second case.
	if _, statErr := os.Stat(src); statErr != nil {
		return nil, fmt.Errorf("exiftool: %w", statErr)
	}
	// No file means the tag is absent from this file rather than a failure.
	return nil, fmt.Errorf("exiftool: %s not present", tag)
}

// extractEmbeddedOneShot is the original fork-per-tag extraction: exiftool
// writes the tag's bytes to stdout. It is the fallback for when the temp dir
// the daemon's -W output needs can't be created.
func extractEmbeddedOneShot(ctx context.Context, src, tag string) ([]byte, error) {
	return tools.Run(ctx, nil, "exiftool", "-b", tag, src)
}
