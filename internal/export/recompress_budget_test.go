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
	"testing"

	"github.com/dns/photo-viewer/internal/tools"
)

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
