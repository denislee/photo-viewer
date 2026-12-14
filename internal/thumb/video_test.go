package thumb

import (
	"context"
	"image"
	_ "image/jpeg"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// TestFfmpegThumbArgsThreadCap pins C-06: every single-frame grab must carry
// `-threads 1` and place it before `-i` so it caps the *decoder* thread count
// (a decoder-context option). Placed after -i it would size only the trivial
// single-frame encoder and leave decode uncapped — the whole point being to keep
// a warm-up from spawning NumCPU decode threads per concurrent ffmpeg. All
// callers' input args are covered: the video fast-seek and shorter-than-1s
// retry paths, the image/HEIC path, RAW, and the preview pipe.
func TestFfmpegThumbArgsThreadCap(t *testing.T) {
	cases := []struct {
		name   string
		inArgs []string
	}{
		{"video-seek", []string{"-ss", "1", "-i", "in.mp4"}},
		{"video-retry", []string{"-i", "in.mp4"}},
		{"image/HEIC", []string{"-i", "in.heic"}},
		{"RAW", []string{"-i", "in.cr2"}},
		{"preview-pipe", []string{"-f", "image2pipe", "-i", "pipe:0"}},
	}
	for _, tc := range cases {
		args := ffmpegThumbArgsFilter("out.jpg", []string{"-vf", ffmpegScaleFilter(256)}, tc.inArgs...)

		ti := indexOfThreadsOne(args)
		if ti < 0 {
			t.Fatalf("%s: args missing `-threads 1`: %v", tc.name, args)
		}
		ii := indexOf(args, "-i")
		if ii < 0 {
			t.Fatalf("%s: args missing `-i`: %v", tc.name, args)
		}
		if ti > ii {
			t.Errorf("%s: `-threads 1` at %d must precede `-i` at %d to cap decode: %v", tc.name, ti, ii, args)
		}
		if last := args[len(args)-1]; last != "out.jpg" {
			t.Errorf("%s: last arg = %q, want %q: %v", tc.name, last, "out.jpg", args)
		}
	}
}

// indexOfThreadsOne returns the index of "-threads" when immediately followed by
// "1", or -1 if no such pair exists.
func indexOfThreadsOne(args []string) int {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "-threads" && args[i+1] == "1" {
			return i
		}
	}
	return -1
}

func indexOf(args []string, want string) int {
	for i := range args {
		if args[i] == want {
			return i
		}
	}
	return -1
}

// TestVideoFrameGrabWithThreadCap confirms the frame grab still succeeds end to
// end with the C-06 thread cap: it synthesizes a short clip, thumbnails it, and
// checks a bounded, decodable JPEG lands. Skips cleanly when ffmpeg (or the
// lavfi/mjpeg pieces it needs to build the clip) is unavailable.
func TestVideoFrameGrabWithThreadCap(t *testing.T) {
	if !haveFfmpeg() {
		t.Skip("ffmpeg not installed; skipping video frame-grab test")
	}
	dir := t.TempDir()
	// mjpeg-in-AVI uses only ffmpeg's built-in encoder (no libx264 dependency)
	// and is all-keyframe, so the -ss 1 seek in the grab resolves cleanly.
	src := filepath.Join(dir, "clip.avi")
	gen := exec.Command("ffmpeg", "-y", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc=duration=2:size=320x240:rate=10",
		"-c:v", "mjpeg", "-q:v", "5", src)
	if out, err := gen.CombinedOutput(); err != nil {
		t.Skipf("could not synthesize test clip (lavfi/mjpeg unavailable): %v: %s", err, out)
	}

	dst := filepath.Join(dir, "thumb.jpg")
	if err := Video(context.Background(), src, dst, 128); err != nil {
		t.Fatalf("Video() frame grab failed: %v", err)
	}

	f, err := os.Open(dst)
	if err != nil {
		t.Fatalf("open thumb: %v", err)
	}
	defer f.Close()
	cfg, _, err := image.DecodeConfig(f)
	if err != nil {
		t.Fatalf("thumb is not a decodable image: %v", err)
	}
	if cfg.Width > 128 || cfg.Height > 128 {
		t.Errorf("thumb %dx%d exceeds the 128px bound", cfg.Width, cfg.Height)
	}
}

// TestVideoShortClipRetriesFromStart pins TH-1: a sub-second clip seeked past
// its end makes ffmpeg exit 0 having encoded nothing. dst is pre-created (the
// store's temp), so a bare existence check counted that as success and left a
// 0-byte thumbnail; Video must instead take its -i retry and write a frame.
func TestVideoShortClipRetriesFromStart(t *testing.T) {
	if !haveFfmpeg() {
		t.Skip("ffmpeg not installed")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "short.avi")
	gen := exec.Command("ffmpeg", "-y", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc=duration=0.5:size=320x240:rate=10",
		"-c:v", "mjpeg", "-pix_fmt", "yuvj420p", "-q:v", "5", src)
	if out, err := gen.CombinedOutput(); err != nil {
		t.Skipf("could not synthesize test clip: %v: %s", err, out)
	}
	dst := filepath.Join(dir, "thumb.tmp")
	if err := os.WriteFile(dst, nil, 0o644); err != nil { // the store's pre-created temp
		t.Fatal(err)
	}
	if err := Video(context.Background(), src, dst, 128); err != nil {
		t.Fatalf("Video: %v", err)
	}
	info, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() == 0 {
		t.Fatal("Video left an empty thumbnail for a sub-second clip (retry never ran)")
	}
}

// TestFfmpegThumbPercentInPath pins TH-5: image2 treats its output name as a
// frame-number pattern unless -update 1 is given, so a "%d" in the cache path
// (a library folder named "Trip 50%d") broke every ffmpeg rendition.
func TestFfmpegThumbPercentInPath(t *testing.T) {
	if !haveFfmpeg() {
		t.Skip("ffmpeg not installed")
	}
	dir := filepath.Join(t.TempDir(), "Trip 50%d")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(dir, "clip.avi")
	gen := exec.Command("ffmpeg", "-y", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc=duration=2:size=320x240:rate=10",
		"-c:v", "mjpeg", "-q:v", "5", src)
	if out, err := gen.CombinedOutput(); err != nil {
		t.Skipf("could not synthesize test clip: %v: %s", err, out)
	}
	dst := filepath.Join(dir, "x.tmp")
	if err := Video(context.Background(), src, dst, 128); err != nil {
		t.Fatalf("Video into a %%d path: %v", err)
	}
	if info, err := os.Stat(dst); err != nil || info.Size() == 0 {
		t.Fatalf("thumbnail not written at the literal path: %v", err)
	}
}
