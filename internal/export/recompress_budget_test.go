package export

import (
	"bytes"
	"context"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/dns/photo-viewer/internal/tools"
)

// tiffTrailingIFD returns an uncompressed 8-bit gray TIFF declaring w×h whose
// body is bodyLen zero bytes and whose IFD comes last, where libtiff writers
// put it.
func tiffTrailingIFD(w, h, bodyLen int) []byte {
	le := binary.LittleEndian
	out := make([]byte, 8+bodyLen, 8+bodyLen+2+9*12+4)
	copy(out, "II*\x00")
	le.PutUint32(out[4:], uint32(8+bodyLen))
	entries := [][3]uint32{ // tag, type (3 SHORT, 4 LONG), value
		{256, 4, uint32(w)}, {257, 4, uint32(h)}, {258, 3, 8}, {259, 3, 1}, {262, 3, 1},
		{273, 4, 8}, {277, 3, 1}, {278, 4, uint32(h)}, {279, 4, uint32(bodyLen)},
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

// TestRecompressImageTIFFBudgetBeforeRead pins ML-35's export path: an
// over-budget TIFF (IFD at the end of a 24 MB file) is handed to ffmpeg from
// its header, without reading the file into memory first.
func TestRecompressImageTIFFBudgetBeforeRead(t *testing.T) {
	oldFF := haveFfmpeg
	t.Cleanup(func() { haveFfmpeg = oldFF })
	haveFfmpeg = func() bool { return true }

	dir := t.TempDir()
	fixture := filepath.Join(dir, "fixture.jpg")
	fixtureJPEG(t, fixture, 64, 48)
	fakeTool(t, "ffmpeg", `for a; do out=$a; done; exec /bin/cp "`+fixture+`" "$out"`+"\n")
	src := filepath.Join(dir, "scan.tif")
	if err := os.WriteFile(src, tiffTrailingIFD(20000, 20000, 24<<20), 0o644); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "out.jpg")

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	err := recompressImage(context.Background(), src, dst, 2048, 85)
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatalf("recompressImage(over-budget TIFF) = %v, want the ffmpeg fallback", err)
	}
	if got, want := mustRead(t, dst), mustRead(t, fixture); got != want {
		t.Error("output is not what the ffmpeg fallback wrote")
	}
	if alloc := after.TotalAlloc - before.TotalAlloc; alloc > 2<<20 {
		t.Errorf("handing a 24 MB TIFF to ffmpeg allocated %d MB, want < 2 MB", alloc>>20)
	}
}

// fixtureJPEG writes a w×h JPEG to p.
func fixtureJPEG(t *testing.T, p string, w, h int) {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, image.NewRGBA(image.Rect(0, 0, w, h)), nil); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

// fakeTool installs an executable shell script called name as the only entry
// on PATH.
func fakeTool(t *testing.T, name, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
}

// TestRecompressImageOverBudgetUsesFfmpeg pins ML-04's export fallback: an
// image whose header is beyond the in-process decode budget (a 16000×16000 PNG
// bomb) is recompressed through ffmpeg instead of failing or being decoded.
func TestRecompressImageOverBudgetUsesFfmpeg(t *testing.T) {
	oldFF := haveFfmpeg
	t.Cleanup(func() { haveFfmpeg = oldFF })
	haveFfmpeg = func() bool { return true }

	dir := t.TempDir()
	fixture := filepath.Join(dir, "fixture.jpg")
	fixtureJPEG(t, fixture, 64, 48)
	// The fake ffmpeg writes the fixture to its last argument (the output).
	fakeTool(t, "ffmpeg", `for a; do out=$a; done; exec /bin/cp "`+fixture+`" "$out"`+"\n")

	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewGray(image.Rect(0, 0, 8, 8))); err != nil {
		t.Fatal(err)
	}
	bomb := buf.Bytes()
	binary.BigEndian.PutUint32(bomb[16:], 16000)
	binary.BigEndian.PutUint32(bomb[20:], 16000)
	binary.BigEndian.PutUint32(bomb[29:], crc32.ChecksumIEEE(bomb[12:29]))
	src := filepath.Join(dir, "bomb.png")
	if err := os.WriteFile(src, bomb, 0o644); err != nil {
		t.Fatal(err)
	}

	dst := filepath.Join(dir, "out.jpg")
	if err := recompressImage(context.Background(), src, dst, 2048, 85); err != nil {
		t.Fatalf("recompressImage(over-budget PNG) = %v, want the ffmpeg fallback", err)
	}
	if got, want := mustRead(t, dst), mustRead(t, fixture); got != want {
		t.Error("output is not what the ffmpeg fallback wrote")
	}
}

// TestRecompressHEICFallbackCleansMultiImageTemps pins ML-21: heif-convert on
// a multi-image HEIC writes <stem>-1.jpg, <stem>-2.jpg and never the requested
// name. The export must use one of them and leave nothing behind in $TMPDIR.
func TestRecompressHEICFallbackCleansMultiImageTemps(t *testing.T) {
	oldFF, oldHC := haveFfmpeg, haveHeifConvert
	t.Cleanup(func() { haveFfmpeg, haveHeifConvert = oldFF, oldHC })
	haveFfmpeg = func() bool { return false }
	haveHeifConvert = func() bool { return true }

	dir := t.TempDir()
	fixture := filepath.Join(dir, "fixture.jpg")
	fixtureJPEG(t, fixture, 640, 480)
	fakeTool(t, "heif-convert", `for a; do out=$a; done
stem=${out%.*}
/bin/cp "`+fixture+`" "$stem-1.jpg" && /bin/cp "`+fixture+`" "$stem-2.jpg"
`)
	if !tools.HeifConvert() {
		t.Skip("heif-convert probe already cached as missing in this process")
	}
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)

	src := filepath.Join(dir, "burst.heic")
	writeFile(t, src, "not really a heic")
	dst := filepath.Join(dir, "out.jpg")
	if err := recompressHEIC(context.Background(), src, dst, 256, 85); err != nil {
		t.Fatalf("recompressHEIC: %v", err)
	}
	f, err := os.Open(dst)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := jpeg.DecodeConfig(f)
	f.Close()
	if err != nil || cfg.Width != 256 {
		t.Errorf("output = %dx%d, %v; want a 256 px JPEG", cfg.Width, cfg.Height, err)
	}
	left, _ := os.ReadDir(tmp)
	for _, e := range left {
		t.Errorf("left behind in $TMPDIR: %s", e.Name())
	}
}
