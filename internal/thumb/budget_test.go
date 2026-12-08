package thumb

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// encodePNG returns a w×h PNG.
func encodePNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for i := range img.Pix {
		img.Pix[i] = uint8(i)
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// pngBomb returns a tiny 8-bit grayscale PNG whose IHDR declares w×h — a
// decompression bomb: image.Decode would allocate w·h bytes for it.
func pngBomb(t *testing.T, w, h int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewGray(image.Rect(0, 0, 8, 8))); err != nil {
		t.Fatal(err)
	}
	data := buf.Bytes()
	// Signature (8) + IHDR length (4) + "IHDR" (4), then width and height.
	binary.BigEndian.PutUint32(data[16:], uint32(w))
	binary.BigEndian.PutUint32(data[20:], uint32(h))
	binary.BigEndian.PutUint32(data[29:], crc32.ChecksumIEEE(data[12:29]))
	return data
}

// TestDecodeFitFuncRefusesOverBudget pins ML-04: a non-JPEG beyond the pixel
// budget returns ErrTooLarge from its header, without a full decode.
func TestDecodeFitFuncRefusesOverBudget(t *testing.T) {
	old := maxDecodePixels
	t.Cleanup(func() { maxDecodePixels = old })
	data := encodePNG(t, 300, 200)

	if _, _, err := DecodeFitFunc(context.Background(), data, nil); err != nil {
		t.Fatalf("300x200 PNG within the default budget: %v", err)
	}
	maxDecodePixels = 300*200 - 1
	img, _, err := DecodeFitFunc(context.Background(), data, nil)
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("300x200 PNG over a %d px budget = %v, %v; want ErrTooLarge", maxDecodePixels, img != nil, err)
	}
}

// TestDecodeFitFuncRefusesPNGBomb: a 70-byte PNG declaring 16000×16000 (256 MP,
// over the 150 MP budget) is refused without allocating its 256 MB.
func TestDecodeFitFuncRefusesPNGBomb(t *testing.T) {
	bomb := pngBomb(t, 16000, 16000)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, _, err := DecodeFitFunc(context.Background(), bomb, nil)
	runtime.ReadMemStats(&after)
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("PNG bomb: err = %v, want ErrTooLarge", err)
	}
	if alloc := after.TotalAlloc - before.TotalAlloc; alloc > 16<<20 {
		t.Errorf("PNG bomb allocated %d MB before being refused", alloc>>20)
	}
}

// TestImageRefusesOverBudget pins the thumbnailer's Go fallback (ML-04): a
// small PNG over the budget, with ffmpeg unavailable, fails with ErrTooLarge
// instead of being decoded, and writes nothing.
func TestImageRefusesOverBudget(t *testing.T) {
	old, oldFF := maxDecodePixels, haveFfmpeg
	t.Cleanup(func() { maxDecodePixels, haveFfmpeg = old, oldFF })
	haveFfmpeg = func() bool { return false }
	dir := t.TempDir()
	src := filepath.Join(dir, "a.png")
	if err := os.WriteFile(src, encodePNG(t, 300, 200), 0o644); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "out.jpg")
	if err := Image(context.Background(), src, dst, 64); err != nil {
		t.Fatalf("Image within budget: %v", err)
	}
	os.Remove(dst)
	maxDecodePixels = 1000
	if err := Image(context.Background(), src, dst, 64); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("Image over budget: err = %v, want ErrTooLarge", err)
	}
}

// TestImageHonoursCancelledContext: a cancelled generation fails instead of
// running the in-process decode to completion.
func TestImageHonoursCancelledContext(t *testing.T) {
	oldFF := haveFfmpeg
	t.Cleanup(func() { haveFfmpeg = oldFF })
	haveFfmpeg = func() bool { return false }
	dir := t.TempDir()
	src := filepath.Join(dir, "a.png")
	if err := os.WriteFile(src, encodePNG(t, 300, 200), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := Image(ctx, src, filepath.Join(dir, "out.jpg"), 64); !errors.Is(err, context.Canceled) {
		t.Fatalf("Image with a cancelled ctx: err = %v, want context.Canceled", err)
	}
}

// TestRGBAPoolSizeClasses pins ML-05: a display-sized buffer returned to the
// pool is never handed to a 256 px thumbnail, and every pooled buffer keeps
// its class's capacity.
func TestRGBAPoolSizeClasses(t *testing.T) {
	for range 4 {
		putRGBA(getRGBA(2048, 1536))
		putRGBA(getRGBA(3000, 3000)) // beyond every class: dropped
	}
	for range 8 {
		img := getRGBA(256, 192)
		if c := cap(img.Pix); c > 4*256*256 {
			t.Fatalf("256x192 buffer has cap %d (%d MB): a larger buffer was recycled into the thumbnail class", c, c>>20)
		}
		if img.Rect != image.Rect(0, 0, 256, 192) || img.Stride != 4*256 || len(img.Pix) != 4*256*192 {
			t.Fatalf("getRGBA(256,192) = rect %v stride %d len %d", img.Rect, img.Stride, len(img.Pix))
		}
		defer putRGBA(img)
	}
}

// TestFitEncodeAfterLargeEncodes: FitEncode still produces correct output
// through the class pools after a larger encode.
func TestFitEncodeAfterLargeEncodes(t *testing.T) {
	big := image.NewRGBA(image.Rect(0, 0, 3000, 2000))
	var buf bytes.Buffer
	if err := FitEncode(&buf, big, 2048, 1, 80); err != nil {
		t.Fatal(err)
	}
	small := image.NewRGBA(image.Rect(0, 0, 600, 400))
	for i := range small.Pix {
		small.Pix[i] = 0x80
	}
	small.Set(0, 0, color.RGBA{A: 0xff})
	buf.Reset()
	if err := FitEncode(&buf, small, 256, 1, 80); err != nil {
		t.Fatal(err)
	}
	cfg, _, err := image.DecodeConfig(&buf)
	if err != nil || cfg.Width != 256 || cfg.Height != 170 {
		t.Fatalf("FitEncode 600x400 → %dx%d, %v; want 256x170", cfg.Width, cfg.Height, err)
	}
}

// TestReadPreviewRangeChecksFileSize pins ML-23: a preview range reaching past
// the end of a truncated RAW is refused before its buffer is allocated.
func TestReadPreviewRangeChecksFileSize(t *testing.T) {
	src := filepath.Join(t.TempDir(), "trunc.cr2")
	if err := os.WriteFile(src, make([]byte, 4096), 0o644); err != nil {
		t.Fatal(err)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err := readPreviewRange(src, previewRange{start: 1024, length: maxPreviewBytes - 1})
	runtime.ReadMemStats(&after)
	if err == nil {
		t.Fatal("readPreviewRange past EOF succeeded")
	}
	if alloc := after.TotalAlloc - before.TotalAlloc; alloc > 1<<20 {
		t.Fatalf("readPreviewRange past EOF allocated %d MB before failing", alloc>>20)
	}
}
