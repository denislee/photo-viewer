package thumb

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// writeJPEG encodes a tiny solid JPEG at path.
func writeJPEG(t *testing.T, path string, c color.Color) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	img.Set(0, 0, c)
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := jpeg.Encode(f, img, nil); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()
}

// TestPresentPreviewTags checks the single-daemon-call probe that replaced the
// old "fork exiftool -b once per candidate tag" loop: it must report only the
// preview tags the file actually carries, in the caller's priority order.
func TestPresentPreviewTags(t *testing.T) {
	if _, err := exec.LookPath("exiftool"); err != nil {
		t.Skip("exiftool not installed; skipping preview-tag probe test")
	}

	dir := t.TempDir()
	src := filepath.Join(dir, "photo.jpg")
	thumbSrc := filepath.Join(dir, "thumb.jpg")
	writeJPEG(t, src, color.RGBA{10, 20, 30, 255})
	writeJPEG(t, thumbSrc, color.RGBA{90, 90, 90, 255})

	// Graft an embedded EXIF ThumbnailImage (a binary preview tag) onto src.
	cmd := exec.Command("exiftool", "-overwrite_original",
		"-ThumbnailImage<="+thumbSrc, src)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("exiftool embed failed: %v: %s", err, out)
	}

	tags := []string{"PreviewImage", "JpgFromRaw", "ThumbnailImage", "PreviewTIFF", "OtherImage"}
	got, _, _ := probeRAWPreview(src, tags)
	want := []string{"ThumbnailImage"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("probeRAWPreview = %v, want %v", got, want)
	}

	// A file with no embedded previews yields an empty set (caller then falls
	// back to trying every tag).
	plain := filepath.Join(dir, "plain.jpg")
	writeJPEG(t, plain, color.RGBA{5, 5, 5, 255})
	if got, _, _ := probeRAWPreview(plain, tags); len(got) != 0 {
		t.Errorf("probeRAWPreview(plain) = %v, want empty", got)
	}
}

// TestExtractEmbeddedCapturesStderr checks that a failed embedded-preview
// extraction (S-17) surfaces the reason instead of a bare "exit status 1".
func TestExtractEmbeddedCapturesStderr(t *testing.T) {
	if _, err := exec.LookPath("exiftool"); err != nil {
		t.Skip("exiftool not installed; skipping stderr-capture test")
	}

	missing := filepath.Join(t.TempDir(), "nope.cr2")
	_, err := extractEmbedded(context.Background(), missing, "-PreviewImage")
	if err == nil {
		t.Fatal("expected an error for a nonexistent RAW file")
	}
	if !strings.Contains(err.Error(), "exiftool:") {
		t.Errorf("error should carry the exiftool prefix, got: %v", err)
	}
	// The reason must survive into the error, not be dropped for a bare
	// "exit status 1" or a misleading "not present". Since S6-10 the
	// unreadable-source case reports the stat error rather than forking a
	// second, one-shot exiftool for its stderr.
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("error should say the file does not exist, got: %v", err)
	}
}

// TestPreviewByOffset covers TC-09: the probe reports where the embedded
// preview sits, and preading that range yields exactly the bytes
// "exiftool -b" extracts, without a second daemon round trip or a temp file.
func TestPreviewByOffset(t *testing.T) {
	if _, err := exec.LookPath("exiftool"); err != nil {
		t.Skip("exiftool not installed")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "photo.jpg")
	thumbSrc := filepath.Join(dir, "thumb.jpg")
	writeJPEG(t, src, color.RGBA{10, 20, 30, 255})
	writeJPEG(t, thumbSrc, color.RGBA{90, 90, 90, 255})
	if out, err := exec.Command("exiftool", "-overwrite_original", "-ThumbnailImage<="+thumbSrc, src).CombinedOutput(); err != nil {
		t.Fatalf("exiftool embed: %v: %s", err, out)
	}
	tags := []string{"PreviewImage", "JpgFromRaw", "ThumbnailImage", "PreviewTIFF", "OtherImage"}
	_, _, ranges := probeRAWPreview(src, tags)
	r, ok := ranges["ThumbnailImage"]
	if !ok {
		t.Fatalf("probe reported no ThumbnailImage range: %v", ranges)
	}
	got, err := readPreviewRange(src, r)
	if err != nil {
		t.Fatalf("readPreviewRange: %v", err)
	}
	want, err := exec.Command("exiftool", "-b", "-ThumbnailImage", src).Output()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("preview by offset (%d bytes) differs from exiftool -b (%d bytes)", len(got), len(want))
	}

	// An offset that does not land on a complete JPEG is rejected, so the
	// caller falls back to exiftool -b.
	if _, err := readPreviewRange(src, previewRange{r.start + 1, r.length}); err == nil {
		t.Error("a misaligned range was accepted")
	}
}

// TestParseRAWProbeWithoutOffsets is TC-09's negative control: probe output
// without the Start/Length lines yields the present tags but no ranges, so
// loadRAWPreview takes the exiftool -b path.
func TestParseRAWProbeWithoutOffsets(t *testing.T) {
	tags := []string{"PreviewImage", "ThumbnailImage"}
	with := "PreviewImage: (Binary data 123 bytes, use -b option to extract)\nPreviewImageStart: 4096\nPreviewImageLength: 123\nOrientation: 6\n"
	present, orient, ranges := parseRAWProbe(with, tags)
	if !reflect.DeepEqual(present, []string{"PreviewImage"}) || orient != 6 {
		t.Fatalf("parse = %v, %d", present, orient)
	}
	if ranges["PreviewImage"] != (previewRange{4096, 123}) {
		t.Fatalf("ranges = %v", ranges)
	}
	without := "PreviewImage: (Binary data 123 bytes, use -b option to extract)\nOrientation: 6\n"
	present, _, ranges = parseRAWProbe(without, tags)
	if !reflect.DeepEqual(present, []string{"PreviewImage"}) || len(ranges) != 0 {
		t.Fatalf("without offsets: present %v, ranges %v; want the tag and no range", present, ranges)
	}
}
