package export

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dns/photo-viewer/internal/cache"
	"github.com/dns/photo-viewer/internal/fsutil"
	"github.com/dns/photo-viewer/internal/scan"
)

func writeFile(t *testing.T, p, content string) {
	t.Helper()
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
}

func mustRead(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read %s: %v", p, err)
	}
	return string(b)
}

// TestCopyFileDurableAndAtomic covers the happy path of the crash-safe copy:
// the destination gets the exact source bytes, no ".tmp" is left behind, and
// the source is untouched (fsutil.CopyTo never removes it — fsutil.MoveTo
// does).
func TestCopyFileDurableAndAtomic(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "photo.jpg")
	writeFile(t, src, "PIXELS")
	dst := filepath.Join(dir, "out", "photo.jpg")
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := fsutil.CopyTo(context.Background(), src, dst); err != nil {
		t.Fatalf("CopyTo: %v", err)
	}
	if b := mustRead(t, dst); b != "PIXELS" {
		t.Fatalf("copied bytes = %q, want PIXELS", b)
	}
	if b := mustRead(t, src); b != "PIXELS" {
		t.Fatalf("source mutated by copy: %q", b)
	}
	if _, err := os.Stat(dst + ".tmp"); !os.IsNotExist(err) {
		t.Fatalf("leftover temp after copy: %v", err)
	}
}

// TestMoveFileSameFilesystem exercises the fast path: within one filesystem the
// rename succeeds, the destination holds the bytes, and the source is gone.
func TestMoveFileSameFilesystem(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "clip.mp4")
	writeFile(t, src, "BYTES")
	dst := filepath.Join(dir, "dst", "clip.mp4")
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := fsutil.MoveTo(context.Background(), src, dst); err != nil {
		t.Fatalf("MoveTo: %v", err)
	}
	if b := mustRead(t, dst); b != "BYTES" {
		t.Fatalf("moved bytes = %q", b)
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Fatalf("source still present after move: %v", err)
	}
}

// TestAvoidCollisionSuffixes: an occupied base name must resolve to the "_1"
// variant, and a free name must be returned unchanged.
func TestAvoidCollisionSuffixes(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, "a.jpg")
	writeFile(t, base, "OLD")

	got, err := avoidCollision(base, fsutil.Taken)
	if err != nil {
		t.Fatalf("avoidCollision: %v", err)
	}
	if want := filepath.Join(dir, "a_1.jpg"); got != want {
		t.Fatalf("collision resolved to %s, want %s", got, want)
	}

	free := filepath.Join(dir, "b.jpg")
	got, err = avoidCollision(free, fsutil.Taken)
	if err != nil {
		t.Fatalf("avoidCollision(free): %v", err)
	}
	if got != free {
		t.Fatalf("free path changed: got %s want %s", got, free)
	}
}

// TestAvoidCollisionTerminates is the anti-hang guarantee: a predicate that
// always reports "taken" (the stand-in for an unreadable destination directory
// whose stat keeps erroring) must make avoidCollision give up with an error
// instead of looping forever.
func TestAvoidCollisionTerminates(t *testing.T) {
	alwaysTaken := func(string) bool { return true }
	if _, err := avoidCollision("/nowhere/x.jpg", alwaysTaken); err == nil {
		t.Fatalf("expected avoidCollision to fail (not hang) when every name is taken")
	}
}

// TestDryRunPlanDistinctForSameNamedSources: the dry-run planner (claimed map
// OR on-disk stat) must resolve two identically-named favorites to distinct
// destinations — base, then _1 — exactly as a real run's on-disk collision
// check would. This is what makes -dry-run's printed plan match a real run
// instead of printing the same path twice.
func TestDryRunPlanDistinctForSameNamedSources(t *testing.T) {
	dir := t.TempDir()
	claimed := map[string]bool{}
	taken := func(p string) bool { return claimed[p] || fsutil.Taken(p) }

	first, err := avoidCollision(filepath.Join(dir, "img.jpg"), taken)
	if err != nil {
		t.Fatal(err)
	}
	claimed[first] = true
	second, err := avoidCollision(filepath.Join(dir, "img.jpg"), taken)
	if err != nil {
		t.Fatal(err)
	}
	claimed[second] = true

	if first == second {
		t.Fatalf("two same-named sources planned to the same destination %s", first)
	}
	if want := filepath.Join(dir, "img.jpg"); first != want {
		t.Fatalf("first = %s, want %s", first, want)
	}
	if want := filepath.Join(dir, "img_1.jpg"); second != want {
		t.Fatalf("second = %s, want %s", second, want)
	}
}

// TestDryRunPlanMatchesRealCopy: the destination the dry-run planner picks for a
// collision must be the one a real copy actually lands on, so -dry-run never
// lies about the outcome.
func TestDryRunPlanMatchesRealCopy(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "a.jpg"), "OLD")

	// Dry-run planning path.
	claimed := map[string]bool{}
	taken := func(p string) bool { return claimed[p] || fsutil.Taken(p) }
	planned, err := avoidCollision(filepath.Join(dir, "a.jpg"), taken)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	claimed[planned] = true

	// Real run: collision-resolve against the disk, then copy there.
	src := filepath.Join(dir, "src.jpg")
	writeFile(t, src, "NEW")
	real, err := avoidCollision(filepath.Join(dir, "a.jpg"), fsutil.Taken)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if planned != real {
		t.Fatalf("dry-run planned %s but real run resolved %s", planned, real)
	}
	if err := fsutil.CopyTo(context.Background(), src, real); err != nil {
		t.Fatalf("CopyTo: %v", err)
	}
	if want := filepath.Join(dir, "a_1.jpg"); real != want {
		t.Fatalf("destination = %s, want %s", real, want)
	}
	if b := mustRead(t, real); b != "NEW" {
		t.Fatalf("copied bytes = %q", b)
	}
	if b := mustRead(t, filepath.Join(dir, "a.jpg")); b != "OLD" {
		t.Fatalf("pre-existing file clobbered: %q", b)
	}
}

// writePNG writes a small solid-colour PNG to p, giving recompressImage a real
// decodable source that needs no external tools.
func writePNG(t *testing.T, p string, w, h int) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.Set(x, y, color.RGBA{R: uint8(x), G: uint8(y), B: 0x40, A: 0xff})
		}
	}
	f, err := os.Create(p)
	if err != nil {
		t.Fatalf("create %s: %v", p, err)
	}
	if err := png.Encode(f, img); err != nil {
		f.Close()
		t.Fatalf("encode %s: %v", p, err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close %s: %v", p, err)
	}
}

// TestRecompressImagePreservesMtime is the S-09 guarantee: a recompressed image
// export carries the source's mtime (capture time), not the encode time, so it
// sorts correctly in date-ordered browsers. Uses the pure-Go image path (PNG →
// JPEG), so it needs no external tools and runs unconditionally.
func TestRecompressImagePreservesMtime(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "in.png")
	writePNG(t, src, 64, 48)

	// A distinctive, whole-second past mtime: whole seconds dodge sub-second
	// truncation on coarser filesystems, and being years in the past makes the
	// "stamped with now" regression impossible to pass the tolerance below.
	want := time.Date(2019, 3, 14, 9, 26, 53, 0, time.UTC)
	if err := os.Chtimes(src, want, want); err != nil {
		t.Fatalf("chtimes src: %v", err)
	}

	dst := filepath.Join(dir, "out.jpg")
	if err := recompressImage(context.Background(), src, dst, 32, 82); err != nil {
		t.Fatalf("recompressImage: %v", err)
	}

	info, err := os.Stat(dst)
	if err != nil {
		t.Fatalf("stat dst: %v", err)
	}
	// Tolerance covers coarse mtime resolution (e.g. FAT's 2 s) without admitting
	// an encode-time (~now) mtime, which would be years off.
	if d := info.ModTime().Sub(want); d < -2*time.Second || d > 2*time.Second {
		t.Fatalf("recompressed mtime = %v, want ~%v (delta %v)", info.ModTime(), want, d)
	}
}

// exifAPP1 builds a minimal EXIF APP1 segment carrying a single Orientation
// tag (big-endian TIFF, one-entry IFD0 with the SHORT value in the high bytes).
// Copied verbatim from internal/thumb/orient_test.go; goexif reads only the
// Orientation tag from it, which is all imgorient consults.
func exifAPP1(orientation byte) []byte {
	payload := []byte{
		'E', 'x', 'i', 'f', 0, 0, // EXIF identifier
		'M', 'M', // big-endian
		0x00, 0x2A, // TIFF magic 42
		0x00, 0x00, 0x00, 0x08, // offset to IFD0
		0x00, 0x01, // one directory entry
		0x01, 0x12, // tag = Orientation
		0x00, 0x03, // type = SHORT
		0x00, 0x00, 0x00, 0x01, // count = 1
		0x00, orientation, 0x00, 0x00, // value (SHORT in high bytes)
		0x00, 0x00, 0x00, 0x00, // next-IFD offset = 0
	}
	segLen := len(payload) + 2 // +2 for the length field itself
	seg := []byte{0xFF, 0xE1, byte(segLen >> 8), byte(segLen)}
	return append(seg, payload...)
}

// jpegWithOrientation encodes a w×h gradient JPEG into memory and splices an
// EXIF APP1 Orientation segment right after the 2-byte SOI, so the file
// exercises the orientation path without needing exiftool.
func jpegWithOrientation(t *testing.T, w, h int, orientation byte) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			i := y*img.Stride + x*4
			img.Pix[i] = uint8(x)
			img.Pix[i+1] = uint8(y)
			img.Pix[i+2] = 0
			img.Pix[i+3] = 255
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	enc := buf.Bytes()
	exif := exifAPP1(orientation)
	out := make([]byte, 0, len(enc)+len(exif))
	out = append(out, enc[:2]...) // SOI
	out = append(out, exif...)
	out = append(out, enc[2:]...)
	return out
}

// TestRecompressImageOrientedFit is the E4-01 guarantee in one pass: a portrait
// 4000×3000 JPEG (EXIF Orientation 6) decodes through the fitted/DCT-scaled
// path, is downscaled to fit 2048, has its rotation baked into the pixels (so
// the output axes swap to 1536×2048), and still carries the source mtime.
func TestRecompressImageOrientedFit(t *testing.T) {
	srcDir := t.TempDir()
	src := filepath.Join(srcDir, "in.jpg")
	if err := os.WriteFile(src, jpegWithOrientation(t, 4000, 3000, 6), 0o644); err != nil {
		t.Fatalf("write src: %v", err)
	}
	stamped := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := os.Chtimes(src, stamped, stamped); err != nil {
		t.Fatalf("chtimes src: %v", err)
	}

	dst := filepath.Join(t.TempDir(), "out.jpg")
	if err := recompressImage(context.Background(), src, dst, 2048, 82); err != nil {
		t.Fatalf("recompressImage: %v", err)
	}

	f, err := os.Open(dst)
	if err != nil {
		t.Fatalf("open dst: %v", err)
	}
	cfg, _, err := image.DecodeConfig(f)
	f.Close()
	if err != nil {
		t.Fatalf("decode config: %v", err)
	}
	if cfg.Width != 1536 || cfg.Height != 2048 {
		t.Fatalf("output = %dx%d, want 1536x2048 (orientation 6 baked in after the 2048 fit)", cfg.Width, cfg.Height)
	}

	info, err := os.Stat(dst)
	if err != nil {
		t.Fatalf("stat dst: %v", err)
	}
	if !info.ModTime().Equal(stamped) {
		t.Fatalf("mtime = %v, want %v", info.ModTime(), stamped)
	}
	if _, err := os.Stat(dst + ".tmp"); !os.IsNotExist(err) {
		t.Fatalf("leftover temp after recompress: %v", err)
	}
}

// TestRecompressImageCancelled pins the cancellation contract: an already
// cancelled ctx makes recompressImage fail with context.Canceled and leaves
// neither the destination nor a ".tmp" behind, so an interrupted export can't
// masquerade as a finished file.
func TestRecompressImageCancelled(t *testing.T) {
	src := filepath.Join(t.TempDir(), "in.jpg")
	if err := os.WriteFile(src, jpegWithOrientation(t, 400, 300, 1), 0o644); err != nil {
		t.Fatalf("write src: %v", err)
	}
	dst := filepath.Join(t.TempDir(), "out.jpg")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := recompressImage(ctx, src, dst, 256, 82)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("recompressImage with cancelled ctx = %v, want context.Canceled", err)
	}
	if _, err := os.Stat(dst); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("destination exists after cancelled recompress: %v", err)
	}
	if _, err := os.Stat(dst + ".tmp"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("temp left behind after cancelled recompress: %v", err)
	}
}

// TestMjpegQScaleMapping pins the S-19 libjpeg-quality → ffmpeg-mjpeg-qscale
// remap: monotonically decreasing (higher fidelity ⇒ lower qscale), pinned
// endpoints, and out-of-range inputs clamped into the valid [2, 31] range.
func TestMjpegQScaleMapping(t *testing.T) {
	if got := mjpegQScale(100); got != 2 {
		t.Errorf("mjpegQScale(100) = %d, want 2 (best)", got)
	}
	if got := mjpegQScale(1); got != 31 {
		t.Errorf("mjpegQScale(1) = %d, want 31 (worst)", got)
	}
	if got := mjpegQScale(0); got < 2 || got > 31 {
		t.Errorf("mjpegQScale(0) = %d, want a value clamped into [2,31]", got)
	}
	if got := mjpegQScale(1000); got != 2 {
		t.Errorf("mjpegQScale(1000) = %d, want 2 (clamped to best)", got)
	}
	prev := mjpegQScale(1)
	for q := 2; q <= 100; q++ {
		cur := mjpegQScale(q)
		if cur > prev {
			t.Fatalf("mjpegQScale not monotonic: q=%d gave %d > q=%d's %d", q, cur, q-1, prev)
		}
		prev = cur
	}
}

// makeHEIC synthesizes a real HEIC fixture at path by encoding a Go-generated
// PNG with heif-enc (libheif). The test that calls it is SKIPPED (not failed)
// when heif-enc is missing or can't produce a file, so HEIC coverage degrades
// cleanly in environments without the libheif encoder.
func makeHEIC(t *testing.T, path string, w, h int) {
	t.Helper()
	if _, err := exec.LookPath("heif-enc"); err != nil {
		t.Skipf("heif-enc not installed; cannot synthesize a HEIC fixture (%v)", err)
	}
	pngPath := path + ".src.png"
	writePNG(t, pngPath, w, h)
	defer os.Remove(pngPath)
	if out, err := exec.Command("heif-enc", pngPath, "-o", path).CombinedOutput(); err != nil {
		t.Skipf("heif-enc failed to build fixture: %v: %s", err, out)
	}
	if _, err := os.Stat(path); err != nil {
		t.Skipf("heif-enc produced no output: %v", err)
	}
}

// assertJPEGWithin fails unless path is a JPEG whose longest edge is ≤ maxEdge.
// The format check is the load-bearing assertion for S-19's recompressFile fix:
// a silently plain-copied HEIC would not decode as a JPEG at all.
func assertJPEGWithin(t *testing.T, path string, maxEdge int) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer f.Close()
	cfg, format, err := image.DecodeConfig(f)
	if err != nil {
		t.Fatalf("decode %s: %v (a plain HEIC copy would not decode as an image)", path, err)
	}
	if format != "jpeg" {
		t.Fatalf("output format = %q, want jpeg", format)
	}
	if cfg.Width > maxEdge || cfg.Height > maxEdge {
		t.Fatalf("output %dx%d exceeds maxEdge %d", cfg.Width, cfg.Height, maxEdge)
	}
}

// TestRecompressHEICSinglePass exercises the S-19 ffmpeg single-pass HEIC
// recompression: a real HEIC in, a size-bounded JPEG out, the source mtime
// preserved (S-09), and no atomic-write temp left behind. Gated on ffmpeg (the
// single-pass decoder) and heif-enc (fixture synthesis).
func TestRecompressHEICSinglePass(t *testing.T) {
	if !haveFfmpeg() {
		t.Skip("ffmpeg not installed; HEIC single-pass path unavailable")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "photo.heic")
	makeHEIC(t, src, 640, 480)

	want := time.Date(2020, 6, 1, 12, 0, 0, 0, time.UTC)
	if err := os.Chtimes(src, want, want); err != nil {
		t.Fatalf("chtimes src: %v", err)
	}

	dst := filepath.Join(dir, "out.jpg")
	if err := recompressHEIC(context.Background(), src, dst, 256, 82); err != nil {
		t.Fatalf("recompressHEIC: %v", err)
	}
	assertJPEGWithin(t, dst, 256)
	if _, err := os.Stat(dst + ".tmp.jpg"); !os.IsNotExist(err) {
		t.Fatalf("leftover ffmpeg temp after atomic write: %v", err)
	}
	info, err := os.Stat(dst)
	if err != nil {
		t.Fatalf("stat dst: %v", err)
	}
	if d := info.ModTime().Sub(want); d < -2*time.Second || d > 2*time.Second {
		t.Fatalf("recompressed mtime = %v, want ~%v (delta %v)", info.ModTime(), want, d)
	}
}

// TestRecompressFileHEICReencodesNotPlainCopy is the S-19 tool-selection
// guarantee: with a HEIC decoder present (ffmpeg and/or heif-convert),
// recompressFile must REPORT the HEIC handled and emit a real JPEG, never
// silently fall back to plain-copying the unrenderable HEIC.
func TestRecompressFileHEICReencodesNotPlainCopy(t *testing.T) {
	if !haveFfmpeg() && !haveHeifConvert() {
		t.Skip("no HEIC decoder installed; recompressFile would legitimately plain-copy")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "photo.heic")
	makeHEIC(t, src, 320, 240)

	dst := filepath.Join(dir, "out.jpg")
	handled, err := recompressFile(context.Background(), scan.TypeHEIC, src, dst, 256, 82, 26)
	if err != nil {
		t.Fatalf("recompressFile: %v", err)
	}
	if !handled {
		t.Fatalf("recompressFile reported HEIC unhandled (plain-copy) despite a decoder being present")
	}
	assertJPEGWithin(t, dst, 256)
}

// TestPublishTemp pins the S-22 publish step shared by the ffmpeg export
// paths: success moves the temp to dst; any failure leaves no temp behind.
func TestPublishTemp(t *testing.T) {
	dir := t.TempDir()
	tmp := filepath.Join(dir, "out.mp4.tmp.mp4")
	dst := filepath.Join(dir, "out.mp4")
	writeFile(t, tmp, "encoded")
	if err := publishTemp(tmp, dst); err != nil {
		t.Fatalf("publishTemp: %v", err)
	}
	if got, _ := os.ReadFile(dst); string(got) != "encoded" {
		t.Errorf("dst = %q, want encoded", got)
	}
	if _, err := os.Stat(tmp); !os.IsNotExist(err) {
		t.Errorf("temp left behind: %v", err)
	}

	// Rename onto a directory fails: the temp must be cleaned up.
	writeFile(t, tmp, "encoded again")
	if err := publishTemp(tmp, dir); err == nil {
		t.Fatal("publishTemp onto a directory: want error")
	}
	if _, err := os.Stat(tmp); !os.IsNotExist(err) {
		t.Errorf("temp left behind after failed publish: %v", err)
	}
}

// TestRecompressVideo round-trips a tiny clip through the ffmpeg transcode:
// output fits maxEdge, carries the source mtime, and leaves no temp. Gated
// on an ffmpeg build with libx264 (the export's video encoder).
func TestRecompressVideo(t *testing.T) {
	if !haveFfmpeg() {
		t.Skip("ffmpeg not installed")
	}
	if out, err := exec.Command("ffmpeg", "-hide_banner", "-encoders").Output(); err != nil || !strings.Contains(string(out), "libx264") {
		t.Skip("ffmpeg lacks libx264")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "clip.mov")
	gen := exec.Command("ffmpeg", "-loglevel", "error", "-f", "lavfi", "-i", "testsrc=size=320x240:rate=10",
		"-f", "lavfi", "-i", "sine=frequency=440", "-t", "1", "-c:v", "mpeg4", "-c:a", "aac", src)
	if out, err := gen.CombinedOutput(); err != nil {
		t.Skipf("cannot synthesize fixture: %v: %s", err, out)
	}
	want := time.Date(2019, 7, 4, 9, 0, 0, 0, time.UTC)
	if err := os.Chtimes(src, want, want); err != nil {
		t.Fatal(err)
	}

	dst := filepath.Join(dir, "clip.mp4")
	if err := recompressVideo(context.Background(), src, dst, 160, 30); err != nil {
		t.Fatalf("recompressVideo: %v", err)
	}
	if _, err := os.Stat(dst + ".tmp.mp4"); !os.IsNotExist(err) {
		t.Errorf("temp left behind: %v", err)
	}
	info, err := os.Stat(dst)
	if err != nil {
		t.Fatalf("stat dst: %v", err)
	}
	if !info.ModTime().Equal(want) {
		t.Errorf("mtime = %v, want %v", info.ModTime(), want)
	}
	probe, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0",
		"-show_entries", "stream=width,height", "-of", "csv=p=0", dst).Output()
	if err != nil {
		t.Skipf("ffprobe unavailable: %v", err)
	}
	if got := strings.TrimSpace(string(probe)); got != "160,120" {
		t.Errorf("output dims = %s, want 160,120", got)
	}
}

// TestEntriesExportsOnlyGivenEntries: Entries exports exactly the entries it is
// handed, keeping each path's layout under the root — not the whole favorites
// listing.
func TestEntriesExportsOnlyGivenEntries(t *testing.T) {
	root, dst := t.TempDir(), t.TempDir()
	for _, rel := range []string{"a/x.jpg", "b/y.jpg", "c/z.jpg"} {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		writeFile(t, p, rel)
	}

	res, err := Entries(context.Background(), []cache.Entry{
		{Path: filepath.Join(root, "a/x.jpg"), Type: scan.TypePhoto},
		{Path: filepath.Join(root, "c/z.jpg"), Type: scan.TypePhoto},
	}, Options{Root: root, Dst: dst}, nil)
	if err != nil {
		t.Fatalf("Entries: %v", err)
	}
	if res.Done != 2 {
		t.Fatalf("Done = %d, want 2", res.Done)
	}
	for _, rel := range []string{"a/x.jpg", "c/z.jpg"} {
		if _, err := os.Stat(filepath.Join(dst, rel)); err != nil {
			t.Errorf("%s not exported: %v", rel, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dst, "b/y.jpg")); !os.IsNotExist(err) {
		t.Errorf("b/y.jpg must not be exported: %v", err)
	}
}
