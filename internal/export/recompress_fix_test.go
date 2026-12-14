package export

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// needX264 skips unless ffmpeg with libx264 and ffprobe are installed.
func needX264(t *testing.T) {
	t.Helper()
	if !haveFfmpeg() {
		t.Skip("ffmpeg not installed")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not installed")
	}
	if out, err := exec.Command("ffmpeg", "-hide_banner", "-encoders").Output(); err != nil || !strings.Contains(string(out), "libx264") {
		t.Skip("ffmpeg lacks libx264")
	}
}

func probeStream(t *testing.T, path, entries string) string {
	t.Helper()
	out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0",
		"-show_entries", "stream="+entries, "-of", "csv=p=0", path).Output()
	if err != nil {
		t.Fatalf("ffprobe %s: %v", path, err)
	}
	return strings.TrimSpace(string(out))
}

// TestRecompressVideoIsEightBit420 is the SM-5 regression: a 10-bit 4:2:2
// source (camera/drone footage) used to come out as H.264 High 4:2:2 10-bit,
// which most players cannot decode. The export must be 8-bit 4:2:0 High; an
// HDR (PQ) source must also come out tagged BT.709.
func TestRecompressVideoIsEightBit420(t *testing.T) {
	needX264(t)
	dir := t.TempDir()
	for _, c := range []struct {
		name string
		args []string
		hdr  bool
	}{
		{"10bit-422", []string{"-pix_fmt", "yuv422p10le"}, false},
		{"hdr-pq", []string{"-pix_fmt", "yuv420p10le",
			"-vf", "setparams=color_primaries=bt2020:color_trc=smpte2084:colorspace=bt2020nc"}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			src := filepath.Join(dir, c.name+".mov")
			gen := append([]string{"-loglevel", "error", "-f", "lavfi", "-i", "testsrc=size=320x240:rate=10",
				"-t", "0.5", "-c:v", "libx264"}, c.args...)
			if out, err := exec.Command("ffmpeg", append(gen, src)...).CombinedOutput(); err != nil {
				t.Skipf("cannot synthesize fixture: %v: %s", err, out)
			}
			dst := filepath.Join(dir, c.name+".mp4")
			if err := recompressVideo(context.Background(), src, dst, 160, 30); err != nil {
				t.Fatalf("recompressVideo: %v", err)
			}
			if got := probeStream(t, dst, "pix_fmt,profile"); got != "High,yuv420p" {
				t.Errorf("output profile,pix_fmt = %q, want High,yuv420p", got)
			}
			if c.hdr {
				if got := probeStream(t, dst, "color_transfer"); got != "bt709" {
					t.Errorf("HDR source exported with color_transfer %q, want bt709", got)
				}
			}
		})
	}
}

// TestRecompressNeverReplacesDestination is the SM-8 regression: the
// recompressing export published with a plain rename, so a file that appeared
// at the destination after planning (another export into the same folder) was
// silently replaced. Copy and move already refuse; recompress must too.
func TestRecompressNeverReplacesDestination(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "in.png")
	writePNG(t, src, 64, 48)
	dst := filepath.Join(dir, "out.jpg")
	writeFile(t, dst, "someone else's export")

	err := recompressImage(context.Background(), src, dst, 32, 82)
	if !errors.Is(err, fs.ErrExist) {
		t.Fatalf("recompressImage onto an existing file: err = %v, want fs.ErrExist", err)
	}
	if got := mustRead(t, dst); got != "someone else's export" {
		t.Errorf("existing destination replaced: %q", got)
	}
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if strings.Contains(e.Name(), ".tmp") {
			t.Errorf("temp left behind: %s", e.Name())
		}
	}

	// publishTemp (the ffmpeg paths) refuses the same way.
	tmp, err := claimTemp(dst)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, tmp, "encoded")
	if err := publishTemp(tmp, dst); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("publishTemp onto an existing file: err = %v, want fs.ErrExist", err)
	}
	if got := mustRead(t, dst); got != "someone else's export" {
		t.Errorf("existing destination replaced by publishTemp: %q", got)
	}
	if _, err := os.Stat(tmp); !os.IsNotExist(err) {
		t.Errorf("temp left behind after refused publish: %v", err)
	}
}

// TestClaimTempIsExclusive pins the other half of SM-8: two exports aiming at
// the same destination get distinct temp files instead of sharing (and
// truncating) one.
func TestClaimTempIsExclusive(t *testing.T) {
	dst := filepath.Join(t.TempDir(), "clip.mp4")
	a, err := claimTemp(dst)
	if err != nil {
		t.Fatal(err)
	}
	b, err := claimTemp(dst)
	if err != nil {
		t.Fatal(err)
	}
	if a == b {
		t.Errorf("claimTemp returned the same temp twice: %s", a)
	}
}
