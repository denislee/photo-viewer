package thumb

import (
	"context"
	"image/color"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestHEICMissingDecoderForksFfmpegOnce pins T4-03: on a machine whose ffmpeg
// lacks HEIC and that has no heif-convert, each HEIC must pay one doomed fork,
// not two. HEIC() tries imageViaFfmpeg first; HEICToJPEG then receives
// skipFfmpeg=true and must not fork its own ffmpeg fallback for the same file.
// The ffmpegNoHEIC latch only sets after a successful fallback decode, so it
// stays clear here and cannot mask a second fork.
func TestHEICMissingDecoderForksFfmpegOnce(t *testing.T) {
	oldFfmpeg := haveFfmpeg
	oldHeifConvert := haveHeifConvert
	haveFfmpeg = func() bool { return true }
	haveHeifConvert = func() bool { return false }
	t.Cleanup(func() {
		haveFfmpeg = oldFfmpeg
		haveHeifConvert = oldHeifConvert
	})
	oldNoHEIC := ffmpegNoHEIC.Load()
	ffmpegNoHEIC.Store(false)
	t.Cleanup(func() { ffmpegNoHEIC.Store(oldNoHEIC) })

	dir := t.TempDir()
	count := filepath.Join(dir, "count")
	script := "#!/bin/sh\necho x >> \"$PV_FAKE_FFMPEG_COUNT\"\nexit 1\n"
	if err := os.WriteFile(filepath.Join(dir, "ffmpeg"), []byte(script), 0o755); err != nil {
		t.Fatalf("write fake ffmpeg: %v", err)
	}
	t.Setenv("PV_FAKE_FFMPEG_COUNT", count)
	t.Setenv("PATH", dir)

	src := filepath.Join(t.TempDir(), "a.heic")
	if err := os.WriteFile(src, []byte("not really a heic"), 0o644); err != nil {
		t.Fatalf("write dummy heic: %v", err)
	}
	dst := filepath.Join(t.TempDir(), "out.jpg")

	for i := 0; i < 3; i++ {
		if err := HEIC(context.Background(), src, dst, 64); err == nil {
			t.Fatalf("HEIC() call %d: want an error with no decoder available", i+1)
		}
	}

	data, err := os.ReadFile(count)
	if err != nil {
		t.Fatalf("read fork count: %v", err)
	}
	forks := 0
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line != "" {
			forks++
		}
	}
	if forks != 3 {
		t.Errorf("ffmpeg forked %d times for 3 HEIC files, want exactly 3 (one per file): %q", forks, data)
	}
	if ffmpegNoHEIC.Load() {
		t.Errorf("ffmpegNoHEIC latched without a successful fallback decode")
	}
}

// TestHEICToJPEGKeepsFfmpegReason covers S6-04: with heif-convert missing,
// the ffmpeg fallback's failure reason must reach the caller.
func TestHEICToJPEGKeepsFfmpegReason(t *testing.T) {
	oldFfmpeg, oldHeifConvert := haveFfmpeg, haveHeifConvert
	haveFfmpeg = func() bool { return true }
	haveHeifConvert = func() bool { return false }
	t.Cleanup(func() { haveFfmpeg, haveHeifConvert = oldFfmpeg, oldHeifConvert })
	oldNoHEIC := ffmpegNoHEIC.Load()
	ffmpegNoHEIC.Store(false)
	t.Cleanup(func() { ffmpegNoHEIC.Store(oldNoHEIC) })

	dir := t.TempDir()
	script := "#!/bin/sh\necho 'boom: no hevc decoder' >&2\nexit 1\n"
	if err := os.WriteFile(filepath.Join(dir, "ffmpeg"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)

	_, err := HEICToJPEG(context.Background(), "/nonexistent.heic", t.TempDir(), false)
	if err == nil {
		t.Fatal("HEICToJPEG = nil error, want failure")
	}
	for _, want := range []string{"heif-convert not installed", "ffmpeg: boom: no hevc decoder"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
}

// TestHEICLatchNeedsConsecutiveFfmpegMisses pins TH-7: one HEIC that ffmpeg
// can't decode but heif-convert can (an overlay/alpha or damaged HEIF) must
// not switch the ffmpeg path off for the session; only ffmpegNoHEICAfter such
// misses in a row, with no ffmpeg success in between, latch ffmpegNoHEIC.
func TestHEICLatchNeedsConsecutiveFfmpegMisses(t *testing.T) {
	oldFfmpeg, oldHeifConvert := haveFfmpeg, haveHeifConvert
	haveFfmpeg = func() bool { return true }
	haveHeifConvert = func() bool { return true }
	t.Cleanup(func() { haveFfmpeg, haveHeifConvert = oldFfmpeg, oldHeifConvert })
	oldNoHEIC, oldMisses := ffmpegNoHEIC.Load(), ffmpegHEICMisses.Load()
	ffmpegNoHEIC.Store(false)
	ffmpegHEICMisses.Store(0)
	t.Cleanup(func() { ffmpegNoHEIC.Store(oldNoHEIC); ffmpegHEICMisses.Store(oldMisses) })

	dir := t.TempDir()
	jpg := filepath.Join(dir, "decoded.jpg")
	writeJPEG(t, jpg, color.RGBA{9, 9, 9, 255})
	cpPath, err := exec.LookPath("cp")
	if err != nil {
		t.Skip("cp not found")
	}
	// ffmpeg refuses files named bad*.heic and "decodes" the others by copying
	// the fixture JPEG to its last argument; heif-convert always succeeds.
	ff := "#!/bin/sh\ncase \"$*\" in *bad*) exit 1;; esac\nfor a; do last=$a; done\n" + cpPath + " \"$PV_FIXTURE_JPG\" \"$last\"\n"
	hc := "#!/bin/sh\nfor a; do last=$a; done\n" + cpPath + " \"$PV_FIXTURE_JPG\" \"$last\"\n"
	for name, script := range map[string]string{"ffmpeg": ff, "heif-convert": hc} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PV_FIXTURE_JPG", jpg)
	t.Setenv("PATH", dir)

	run := func(name string) {
		t.Helper()
		src := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(src, []byte("heic"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := HEIC(context.Background(), src, filepath.Join(t.TempDir(), "out.jpg"), 32); err != nil {
			t.Fatalf("HEIC(%s): %v", name, err)
		}
	}
	run("bad1.heic")
	if ffmpegNoHEIC.Load() {
		t.Fatal("one ffmpeg miss latched ffmpegNoHEIC")
	}
	run("good.heic") // an ffmpeg success resets the run of misses
	for i := 1; i < ffmpegNoHEICAfter; i++ {
		run("bad-again.heic")
	}
	if ffmpegNoHEIC.Load() {
		t.Fatal("misses separated by an ffmpeg success latched ffmpegNoHEIC")
	}
	run("bad-last.heic")
	if !ffmpegNoHEIC.Load() {
		t.Fatalf("%d consecutive misses did not latch ffmpegNoHEIC", ffmpegNoHEICAfter)
	}
}
