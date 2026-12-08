package thumb

import (
	"context"
	"fmt"
	"image"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/dns/photo-viewer/internal/leakcheck"
	"github.com/dns/photo-viewer/internal/scan"
	"github.com/dns/photo-viewer/internal/tools"
)

// heifFixtures builds HEIC files with heif-enc, skipping when the tools are
// missing: a tiled grid with a 320 px thumbnail, the same with EXIF (an item
// that is not a stream), one with an alpha plane (an aux image that is), one
// rotated by EXIF orientation 6 (irot), and a grid without a thumbnail.
// The fixtures are encoded once per test binary (heif-enc is slow), into a
// temp directory that TestMain removes.
var (
	heifOnce     sync.Once
	heifFiles    map[string]string
	heifFixErr   error
	heifSkipTool string
)

func heifFixtures(t *testing.T) map[string]string {
	t.Helper()
	heifOnce.Do(func() { heifFiles, heifSkipTool, heifFixErr = buildHEIFFixtures() })
	if heifSkipTool != "" {
		t.Skipf("%s not installed", heifSkipTool)
	}
	if heifFixErr != nil {
		t.Fatal(heifFixErr)
	}
	return heifFiles
}

func buildHEIFFixtures() (map[string]string, string, error) {
	for _, tool := range []string{"ffmpeg", "heif-enc", "exiftool", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			return nil, tool, nil
		}
	}
	dir, err := os.MkdirTemp("", "pv-heif-fixtures-")
	if err != nil {
		return nil, "", err
	}
	var runErr error
	run := func(args ...string) {
		if runErr != nil {
			return
		}
		if out, err := exec.Command(args[0], args[1:]...).CombinedOutput(); err != nil {
			runErr = fmt.Errorf("%v: %v\n%s", args, err, out)
		}
	}
	png := filepath.Join(dir, "src.png")
	run("ffmpeg", "-loglevel", "error", "-y", "-f", "lavfi", "-i", "testsrc2=size=1600x1200", "-frames:v", "1", png)
	jpg := filepath.Join(dir, "exif.jpg")
	run("ffmpeg", "-loglevel", "error", "-y", "-f", "lavfi", "-i", "testsrc2=size=1600x1200", "-frames:v", "1", jpg)
	run("exiftool", "-q", "-overwrite_original", "-Make=Test", jpg)
	rot := filepath.Join(dir, "rot.jpg")
	run("cp", jpg, rot)
	run("exiftool", "-q", "-overwrite_original", "-Orientation#=6", rot)
	alpha := filepath.Join(dir, "alpha.png")
	run("ffmpeg", "-loglevel", "error", "-y", "-f", "lavfi", "-i", "testsrc2=size=1600x1200,format=rgba,colorchannelmixer=aa=0.5", "-frames:v", "1", alpha)

	out := map[string]string{
		"grid":    filepath.Join(dir, "grid.heic"),
		"exif":    filepath.Join(dir, "exif.heic"),
		"alpha":   filepath.Join(dir, "alpha.heic"),
		"rotated": filepath.Join(dir, "rotated.heic"),
		"nothumb": filepath.Join(dir, "nothumb.heic"),
	}
	run("heif-enc", "-q", "40", "-t", "320", "--cut-tiles", "512", "-o", out["grid"], png)
	run("heif-enc", "-q", "40", "-t", "320", "--cut-tiles", "512", "-o", out["exif"], jpg)
	run("heif-enc", "-q", "40", "-t", "320", "-o", out["alpha"], alpha)
	run("heif-enc", "-q", "40", "-t", "320", "--cut-tiles", "512", "-o", out["rotated"], rot)
	run("heif-enc", "-q", "40", "--cut-tiles", "512", "-o", out["nothumb"], png)
	return out, "", runErr
}

// ffprobeThumbStream returns the index of the one 320-px stream ffprobe lists,
// the ground truth readHEIFThumb's stream model must reproduce.
func ffprobeThumbStream(t *testing.T, path string) int {
	t.Helper()
	out, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "stream=index,width,height", "-of", "csv=p=0", path).Output()
	if err != nil {
		t.Fatalf("ffprobe %s: %v", path, err)
	}
	for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		f := strings.Split(line, ",")
		if len(f) >= 3 && f[1] == "320" && f[2] == "240" {
			n, _ := strconv.Atoi(f[0])
			return n // the first 320x240 stream: the thumbnail, not its alpha
		}
	}
	t.Fatalf("ffprobe found no 320x240 stream in %s:\n%s", path, out)
	return -1
}

// TestReadHEIFThumbMatchesFfprobe covers TC-05's stream model: the stream index
// derived from the meta box equals the one ffprobe reports, across item
// layouts (tiles, EXIF, alpha aux images, rotation).
func TestReadHEIFThumbMatchesFfprobe(t *testing.T) {
	fx := heifFixtures(t)
	for _, name := range []string{"grid", "exif", "alpha", "rotated"} {
		th, err := readHEIFThumb(fx[name])
		if err != nil {
			t.Fatalf("%s: readHEIFThumb: %v", name, err)
		}
		if want := ffprobeThumbStream(t, fx[name]); th.stream != want {
			t.Errorf("%s: stream %d, ffprobe says %d", name, th.stream, want)
		}
		if th.w != 320 || th.h != 240 {
			t.Errorf("%s: thumbnail %dx%d, want 320x240", name, th.w, th.h)
		}
	}
	if _, err := readHEIFThumb(fx["nothumb"]); err == nil {
		t.Error("nothumb: readHEIFThumb found a thumbnail")
	}
}

// recordFfmpeg captures the arguments of every ffmpeg run until restore.
func recordFfmpeg(t *testing.T) func() [][]string {
	var mu sync.Mutex
	var runs [][]string
	restore := tools.SetRunHook(func(name string, args []string) {
		if name == "ffmpeg" {
			mu.Lock()
			runs = append(runs, slices.Clone(args))
			mu.Unlock()
		}
	})
	t.Cleanup(restore)
	return func() [][]string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(runs)
	}
}

func mapsStream(args []string, n int) bool {
	i := slices.Index(args, "-map")
	return i >= 0 && i+1 < len(args) && args[i+1] == "0:"+strconv.Itoa(n)
}

func heicOutSize(t *testing.T, path string) image.Point {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	cfg, _, err := image.DecodeConfig(f)
	if err != nil {
		t.Fatal(err)
	}
	return image.Pt(cfg.Width, cfg.Height)
}

// TestHEICUsesEmbeddedThumbnail covers TC-05: a 256 px HEIC thumbnail is taken
// from the embedded thumbnail stream in one ffmpeg run; a HEIC without one, or
// a tier larger than the thumbnail, takes the grid path; a rotated HEIC comes
// out upright (portrait) either way.
func TestHEICUsesEmbeddedThumbnail(t *testing.T) {
	fx := heifFixtures(t)
	dir := t.TempDir()
	ctx := context.Background()

	runs := recordFfmpeg(t)
	dst := filepath.Join(dir, "grid.jpg")
	if err := heicViaFfmpeg(ctx, fx["grid"], dst, 256); err != nil {
		t.Fatal(err)
	}
	want := ffprobeThumbStream(t, fx["grid"])
	if r := runs(); len(r) != 1 || !mapsStream(r[0], want) {
		t.Fatalf("grid: ffmpeg runs %v, want one mapping stream 0:%d", r, want)
	}
	if sz := heicOutSize(t, dst); sz != image.Pt(256, 192) {
		t.Errorf("grid thumbnail %v, want 256x192", sz)
	}

	for _, c := range []struct {
		name string
		size int
	}{{"nothumb", 256}, {"grid", 512}} {
		before := len(runs())
		dst := filepath.Join(dir, c.name+strconv.Itoa(c.size)+".jpg")
		if err := heicViaFfmpeg(ctx, fx[c.name], dst, c.size); err != nil {
			t.Fatal(err)
		}
		for _, args := range runs()[before:] {
			if slices.Contains(args, "-map") {
				t.Errorf("%s at %d px mapped a thumbnail stream: %v", c.name, c.size, args)
			}
		}
	}

	rot := filepath.Join(dir, "rot.jpg")
	if err := heicViaFfmpeg(ctx, fx["rotated"], rot, 256); err != nil {
		t.Fatal(err)
	}
	if sz := heicOutSize(t, rot); sz.X >= sz.Y {
		t.Errorf("rotated HEIC thumbnail %v is not portrait", sz)
	}
}

// TestHEICThumbStreamShapeCheck is the negative control: pointed at the wrong
// stream (a 512x512 tile instead of the 320x240 thumbnail), the shape check
// rejects the output and leaves no file behind, so HEIC falls back to the grid.
func TestHEICThumbStreamShapeCheck(t *testing.T) {
	fx := heifFixtures(t)
	dst := filepath.Join(t.TempDir(), "wrong.jpg")
	err := heicThumbViaFfmpeg(context.Background(), fx["grid"], dst, 256, heifThumb{stream: 0, w: 320, h: 240})
	if err == nil {
		t.Fatal("a tile stream passed the thumbnail shape check")
	}
	if _, serr := os.Stat(dst); serr == nil {
		t.Fatal("rejected output left on disk")
	}
}

// TestMain removes the shared HEIF fixtures after the package's tests, closes
// the exiftool daemon pool the RAW tests used (ML-01) and checks for leaked
// goroutines (ML-34).
func TestMain(m *testing.M) {
	leakcheck.Main(m, func() {
		if heifFiles != nil {
			os.RemoveAll(filepath.Dir(heifFiles["grid"]))
		}
		scan.CloseExiftoolPool()
	}, leakcheck.ExiftoolSpawner())
}
