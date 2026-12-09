package thumb

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"golang.org/x/image/tiff"

	"github.com/dns/photo-viewer/internal/jpegturbo"
)

// tiffTrailingIFD returns an uncompressed 8-bit gray TIFF declaring w×h whose
// body is bodyLen zero bytes and whose IFD comes after it, at the end of the
// file, where libtiff writers (and tiff.Encode) put it.
func tiffTrailingIFD(w, h, bodyLen int) []byte {
	le := binary.LittleEndian
	out := make([]byte, 8+bodyLen, 8+bodyLen+2+9*12+4)
	copy(out, "II*\x00")
	le.PutUint32(out[4:], uint32(8+bodyLen))
	entries := [][3]uint32{ // tag, type (3 SHORT, 4 LONG), value
		{256, 4, uint32(w)},
		{257, 4, uint32(h)},
		{258, 3, 8},
		{259, 3, 1},
		{262, 3, 1},
		{273, 4, 8},
		{277, 3, 1},
		{278, 4, uint32(h)},
		{279, 4, uint32(bodyLen)},
	}
	out = le.AppendUint16(out, uint16(len(entries)))
	for _, e := range entries {
		out = le.AppendUint16(out, uint16(e[0]))
		out = le.AppendUint16(out, uint16(e[1]))
		out = le.AppendUint32(out, 1)
		out = le.AppendUint32(out, e[2])
	}
	return le.AppendUint32(out, 0)
}

// allocDuring returns the bytes allocated while f runs.
func allocDuring(f func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// TestDecodeFitFuncTIFFHeaderInPlace pins ML-35: refusing an over-budget TIFF
// whose IFD sits at the end of a 24 MB file reads the header in place
// instead of buffering the file up to the IFD.
func TestDecodeFitFuncTIFFHeaderInPlace(t *testing.T) {
	data := tiffTrailingIFD(20000, 20000, 24<<20)
	var err error
	alloc := allocDuring(func() { _, _, err = DecodeFitFunc(context.Background(), data, nil) })
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("20000x20000 TIFF: err = %v, want ErrTooLarge", err)
	}
	if alloc > 1<<20 {
		t.Errorf("refusing a 24 MB TIFF allocated %d MB, want < 1 MB", alloc>>20)
	}
}

// TestImageTIFFHeaderInPlace: the thumbnailer's Go fallback refuses the same
// TIFF from the open file without buffering it (ML-35).
func TestImageTIFFHeaderInPlace(t *testing.T) {
	oldFF := haveFfmpeg
	t.Cleanup(func() { haveFfmpeg = oldFF })
	haveFfmpeg = func() bool { return false }
	src := filepath.Join(t.TempDir(), "scan.tif")
	if err := os.WriteFile(src, tiffTrailingIFD(20000, 20000, 24<<20), 0o644); err != nil {
		t.Fatal(err)
	}
	var err error
	alloc := allocDuring(func() { err = Image(context.Background(), src, src+".jpg", 256) })
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("Image(20000x20000 TIFF) = %v, want ErrTooLarge", err)
	}
	if alloc > 1<<20 {
		t.Errorf("refusing a 24 MB TIFF allocated %d MB, want < 1 MB", alloc>>20)
	}
}

// TestDecodeFitFuncTIFFDecodeInPlace: a TIFF within budget (tiff.Encode puts
// its IFD last) decodes correctly, reading strips in place: about the image
// plus one strip, not several buffered copies of the file (ML-35).
func TestDecodeFitFuncTIFFDecodeInPlace(t *testing.T) {
	src := image.NewRGBA64(image.Rect(0, 0, 1000, 1000))
	src.SetRGBA64(999, 999, color.RGBA64{R: 0xffff, A: 0xffff})
	var buf bytes.Buffer
	if err := tiff.Encode(&buf, src, nil); err != nil {
		t.Fatal(err)
	}
	data := buf.Bytes()
	var img image.Image
	var err error
	alloc := allocDuring(func() { img, _, err = DecodeFitFunc(context.Background(), data, nil) })
	if err != nil {
		t.Fatal(err)
	}
	if r, _, _, _ := img.At(999, 999).RGBA(); img.Bounds() != src.Bounds() || r != 0xffff {
		t.Fatalf("decoded %v with (999,999).R = %#x", img.Bounds(), r)
	}
	if limit := 3 * uint64(len(data)); alloc > limit {
		t.Errorf("decoding an %d MB TIFF allocated %d MB, want < %d MB", len(data)>>20, alloc>>20, limit>>20)
	}
}

// TestDecodeFitFuncTIFFCancelled: the in-place TIFF decode still stops on a
// cancelled context.
func TestDecodeFitFuncTIFFCancelled(t *testing.T) {
	var buf bytes.Buffer
	if err := tiff.Encode(&buf, image.NewGray(image.Rect(0, 0, 64, 64)), nil); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := DecodeFitFunc(ctx, buf.Bytes(), nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled TIFF decode: err = %v, want context.Canceled", err)
	}
}

// encodeOpaquePNG returns a w×h opaque PNG, 16-bit per channel when deep.
func encodeOpaquePNG(t *testing.T, w, h int, deep bool) []byte {
	t.Helper()
	var img image.Image = image.NewRGBA(image.Rect(0, 0, w, h))
	if deep {
		img = image.NewRGBA64(image.Rect(0, 0, w, h))
	}
	// Opaque, so png encodes RGB and decodes to *image.RGBA / *image.RGBA64.
	switch m := img.(type) {
	case *image.RGBA:
		for i := 3; i < len(m.Pix); i += 4 {
			m.Pix[i] = 0xff
		}
	case *image.RGBA64:
		for i := 6; i < len(m.Pix); i += 8 {
			m.Pix[i], m.Pix[i+1] = 0xff, 0xff
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// TestDecodeBudgetCountsBytes pins ML-36: the budget is in bytes, so a 16-bit
// PNG (8 B/px decoded, plus the 4 B/px RGBA copy) is refused where an 8-bit
// PNG of the same size (4 B/px, decoded straight to RGBA) is accepted.
func TestDecodeBudgetCountsBytes(t *testing.T) {
	old := maxDecodeBytes
	t.Cleanup(func() { maxDecodeBytes = old })
	maxDecodeBytes = 8 << 20 // a 1000×1000 image: 4 MB at 8 bits, 12 MB at 16
	shallow := encodeOpaquePNG(t, 1000, 1000, false)
	deep := encodeOpaquePNG(t, 1000, 1000, true)

	if _, _, err := DecodeFitFunc(context.Background(), shallow, nil); err != nil {
		t.Fatalf("1 MP 8-bit PNG within an 8 MB budget: %v", err)
	}
	if _, _, err := DecodeFitFunc(context.Background(), deep, nil); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("1 MP 16-bit PNG over an 8 MB budget: err = %v, want ErrTooLarge", err)
	}
}

// TestDecodeCost pins the byte estimate's terms (ML-36, ML-37).
func TestDecodeCost(t *testing.T) {
	const w, h = 1000, 800
	px := int64(w * h)
	cfg := func(m color.Model) image.Config { return image.Config{ColorModel: m, Width: w, Height: h} }
	// 4:4:4 CMYK: 4 full components of 125×100 blocks.
	cmyk := jpegFrame{blocks: 4 * 125 * 100}
	for _, tc := range []struct {
		name  string
		c     image.Config
		frame jpegFrame
		dw    int
		want  int64
	}{
		{"8-bit RGB, no copy", cfg(color.RGBAModel), jpegFrame{}, 0, 4 * px},
		{"16-bit, RGBA copy", cfg(color.RGBA64Model), jpegFrame{}, 0, 12 * px},
		{"16-bit, draw scratch", cfg(color.RGBA64Model), jpegFrame{}, 100, 8*px + 100*h*32},
		{"CMYK baseline", cfg(color.CMYKModel), cmyk, 0, 4*px + 4*px},
		{"CMYK progressive", cfg(color.CMYKModel), jpegFrame{blocks: cmyk.blocks, progressive: true}, 0, 4*px + 16*px + 4*px},
	} {
		if got := decodeCost(tc.c, tc.frame, tc.dw); got != tc.want {
			t.Errorf("%s: decodeCost = %d, want %d", tc.name, got, tc.want)
		}
	}
}

// TestReadJPEGFrame: the SOF walk finds the block count and progressive flag.
func TestReadJPEGFrame(t *testing.T) {
	var buf bytes.Buffer
	// image/jpeg encodes RGB as 4:2:0: 2×2 Y blocks + Cb + Cr per 16×16 MCU.
	if err := jpeg.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 100, 60)), nil); err != nil {
		t.Fatal(err)
	}
	data := buf.Bytes()
	f := readJPEGFrame(bytes.NewReader(data), int64(len(data)))
	if mcus := int64(7 * 4); f.blocks != mcus*6 || f.progressive {
		t.Errorf("baseline 100x60: %+v, want %d blocks, not progressive", f, mcus*6)
	}
	prog := setSOF(t, data, 100, 60, true, false)
	if f := readJPEGFrame(bytes.NewReader(prog), int64(len(prog))); !f.progressive {
		t.Errorf("SOF2 frame: %+v, want progressive", f)
	}
}

// TestCheckDecodeBudgetUnparsedJPEGFailsClosed: a JPEG whose marker walk cannot
// reach the SOF is charged at the worst case for its size instead of being let
// through uncharged. Fill bytes do not defeat the walk (they are not marker
// segments), so an unread frame is built from more marker segments than the
// walk's 4096 cap, all of which image.DecodeConfig skips.
func TestCheckDecodeBudgetUnparsedJPEGFailsClosed(t *testing.T) {
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 64, 64)), nil); err != nil {
		t.Fatal(err)
	}
	orig := buf.Bytes()
	cfg, _, err := image.DecodeConfig(bytes.NewReader(orig))
	if err != nil {
		t.Skipf("image.DecodeConfig on the tiny JPEG: %v", err)
	}
	if f := readJPEGFrame(bytes.NewReader(orig), int64(len(orig))); f.blocks == 0 {
		t.Skip("readJPEGFrame cannot parse the tiny JPEG")
	}

	inside := func(pad []byte) []byte {
		return append(append(append([]byte{}, orig[:2]...), pad...), orig[2:]...)
	}
	fillPadded := inside(bytes.Repeat([]byte{0xFF}, 5000))
	if _, _, err := image.DecodeConfig(bytes.NewReader(fillPadded)); err != nil {
		t.Skipf("image.DecodeConfig on the fill-padded JPEG: %v", err)
	}
	var manyMarkers []byte
	for range 5000 {
		manyMarkers = append(manyMarkers, 0xFF, 0xE0, 0x00, 0x02) // empty APP0
	}
	markerPadded := inside(manyMarkers)
	if _, _, err := image.DecodeConfig(bytes.NewReader(markerPadded)); err != nil {
		t.Skipf("image.DecodeConfig on the marker-padded JPEG: %v", err)
	}

	parsed := decodeCost(cfg, readJPEGFrame(bytes.NewReader(orig), int64(len(orig))), 0)
	worst := decodeCost(cfg, jpegFrame{blocks: worstJPEGBlocks(cfg), progressive: true}, 0)
	old := maxDecodeBytes
	t.Cleanup(func() { maxDecodeBytes = old })
	maxDecodeBytes = (parsed + worst) / 2

	if err := checkDecodeBudget(bytes.NewReader(orig), int64(len(orig)), nil); err != nil {
		t.Fatalf("original JPEG within the parsed budget: %v", err)
	}
	if err := checkDecodeBudget(bytes.NewReader(fillPadded), int64(len(fillPadded)), nil); err != nil {
		t.Fatalf("fill-padded JPEG is parsed and within the parsed budget: %v", err)
	}
	if err := checkDecodeBudget(bytes.NewReader(markerPadded), int64(len(markerPadded)), nil); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("unparsed-frame JPEG: err = %v, want ErrTooLarge", err)
	}
}

// setSOF rewrites data's SOF marker: frame size w×h, SOF2 (progressive) when
// prog, and every component at 1×1 sampling (4:4:4) when full. The scan data
// is left alone, so the result only has a valid header.
func setSOF(t *testing.T, data []byte, w, h int, prog, full bool) []byte {
	t.Helper()
	out := bytes.Clone(data)
	for i := 2; i+9 < len(out); {
		m := out[i+1]
		seg := int(out[i+2])<<8 | int(out[i+3])
		if m == 0xC0 || m == 0xC1 || m == 0xC2 {
			if prog {
				out[i+1] = 0xC2
			}
			out[i+5], out[i+6] = byte(h>>8), byte(h)
			out[i+7], out[i+8] = byte(w>>8), byte(w)
			if full {
				for c := range int(out[i+9]) {
					out[i+10+3*c+1] = 0x11
				}
			}
			return out
		}
		i += 2 + seg
	}
	t.Fatal("no SOF marker")
	return nil
}

// TestImageProgressiveTooLargeUsesFfmpeg pins ML-37's thumbnailer fallback: a
// small file declaring a progressive 4:4:4 JPEG within the pixel budget but
// beyond libjpeg-turbo's coefficient budget goes to ffmpeg, even below the
// 2 MB ffmpeg threshold, instead of image/jpeg.
func TestImageProgressiveTooLargeUsesFfmpeg(t *testing.T) {
	if !jpegturbo.Available() {
		t.Skip("built without libjpeg-turbo")
	}
	oldFF := haveFfmpeg
	t.Cleanup(func() { haveFfmpeg = oldFF })
	haveFfmpeg = func() bool { return true }

	dir := t.TempDir()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 64, 48)), nil); err != nil {
		t.Fatal(err)
	}
	fixture := filepath.Join(dir, "fixture.jpg")
	if err := os.WriteFile(fixture, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	// The fake ffmpeg writes the fixture to its last argument (the output).
	script := "#!/bin/sh\nfor a; do out=$a; done; exec /bin/cp \"" + fixture + "\" \"$out\"\n"
	if err := os.WriteFile(filepath.Join(bin, "ffmpeg"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)

	// 12000×12000 = 144 MP (within the 150 MP budget); progressive 4:4:4 is
	// 864 MB of coefficients for libjpeg-turbo, over its 600 MB budget.
	buf.Reset()
	if err := jpeg.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 256, 256)), nil); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(dir, "pano.jpg")
	if err := os.WriteFile(src, setSOF(t, buf.Bytes(), 12000, 12000, true, true), 0o644); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "out.jpg")
	if err := Image(context.Background(), src, dst, 256); err != nil {
		t.Fatalf("Image(progressive panorama) = %v, want the ffmpeg fallback", err)
	}
	got, _ := os.ReadFile(dst)
	if want, _ := os.ReadFile(fixture); !bytes.Equal(got, want) {
		t.Error("output is not what ffmpeg wrote: the JPEG was decoded in process")
	}
}

// TestScaleCatmullRomKeepsNoScalers pins ML-51: resampling non-RGBA sources
// of 65 distinct sizes on the draw path retains nothing once collected.
func TestScaleCatmullRomKeepsNoScalers(t *testing.T) {
	src := image.NewNRGBA(image.Rect(0, 0, 3200, 100))
	dst := image.NewRGBA(image.Rect(0, 0, 32, 4))
	var before, after runtime.MemStats
	runtime.GC()
	runtime.GC()
	runtime.ReadMemStats(&before)
	for i := range 65 {
		ScaleCatmullRom(dst, dst.Rect, src, image.Rect(0, 0, 3200-i, 100-i%8))
	}
	runtime.GC()
	runtime.GC()
	runtime.ReadMemStats(&after)
	runtime.KeepAlive(src)
	if d := int64(after.HeapInuse) - int64(before.HeapInuse); d > 5<<20 {
		t.Errorf("65 distinct-size resamples kept %d MB in use after GC, want < 5 MB", d>>20)
	}
}
