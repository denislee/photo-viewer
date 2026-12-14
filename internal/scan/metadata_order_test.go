package scan

import (
	"errors"
	"image"
	"image/jpeg"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// TestParseExifDateZones covers SM-3 and the parser half of SM-2: a bare "Z"
// is UTC (the old literal-"Z" layout read it as local time), a numeric offset
// keeps the wall clock of the zone it names, and every result is in
// time.Local so the index's unix round trip keeps its calendar day.
func TestParseExifDateZones(t *testing.T) {
	setLocal(t, "America/Sao_Paulo")
	cases := []struct {
		in       string
		instant  time.Time // zero: check wall instead
		wantWall string
	}{
		{"2024:03:05 22:00:00Z", time.Date(2024, 3, 5, 22, 0, 0, 0, time.UTC), ""},
		{"2024:03:04 22:00:00-03:00", time.Date(2024, 3, 5, 1, 0, 0, 0, time.UTC), ""},
		{"2024:03:05 08:00:00+09:00", time.Time{}, "2024-03-05 08:00:00"},
		{"2024:03:05 12:00:05", time.Time{}, "2024-03-05 12:00:05"},
	}
	for _, c := range cases {
		got, ok := parseExifDate(c.in)
		if !ok {
			t.Errorf("parseExifDate(%q) ok = false", c.in)
			continue
		}
		if got.Location() != time.Local {
			t.Errorf("parseExifDate(%q) location = %v, want time.Local", c.in, got.Location())
		}
		if !c.instant.IsZero() && !got.Equal(c.instant) {
			t.Errorf("parseExifDate(%q) = %v, want the instant %v", c.in, got, c.instant)
		}
		if c.wantWall != "" {
			if w := got.Format("2006-01-02 15:04:05"); w != c.wantWall {
				t.Errorf("parseExifDate(%q) wall clock = %q, want %q", c.in, w, c.wantWall)
			}
			if d := time.Unix(got.Unix(), 0).Local().Format("2006-01-02"); d != c.wantWall[:10] {
				t.Errorf("parseExifDate(%q) day after a unix round trip = %s, want %s", c.in, d, c.wantWall[:10])
			}
		}
	}
}

func needTools(t *testing.T, names ...string) {
	t.Helper()
	for _, n := range names {
		if _, err := exec.LookPath(n); err != nil {
			t.Skipf("%s not installed", n)
		}
	}
}

func exiftoolWrite(t *testing.T, path string, args ...string) {
	t.Helper()
	out, err := exec.Command("exiftool", append(append([]string{"-q", "-overwrite_original"}, args...), path)...).CombinedOutput()
	if err != nil {
		t.Fatalf("exiftool %v: %v: %s", args, err, out)
	}
}

// TestDateTimeOriginalBeatsCreateDate is the SM-4 regression: a photo's EXIF
// CreateDate is the digitized time (a scanned print's scan date); the capture
// date is DateTimeOriginal, and it must win in both date readers.
func TestDateTimeOriginalBeatsCreateDate(t *testing.T) {
	needTools(t, "exiftool")
	path := filepath.Join(t.TempDir(), "scan.jpg")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := jpeg.Encode(f, image.NewRGBA(image.Rect(0, 0, 8, 8)), nil); err != nil {
		t.Fatal(err)
	}
	f.Close()
	exiftoolWrite(t, path, "-DateTimeOriginal=2020:01:02 03:04:05", "-CreateDate=2021:06:07 08:09:10")

	got, ok := readMetadataDate(path)
	if !ok {
		t.Fatal("readMetadataDate found no date")
	}
	if w := got.Format("2006-01-02 15:04:05"); w != "2020-01-02 03:04:05" {
		t.Errorf("readMetadataDate = %s, want DateTimeOriginal 2020-01-02 03:04:05", w)
	}
	if w := GetMediaInfo(path).Created.Format("2006-01-02 15:04:05"); w != "2020-01-02 03:04:05" {
		t.Errorf("GetMediaInfo.Created = %s, want DateTimeOriginal 2020-01-02 03:04:05", w)
	}
}

// TestVideoDateUsesCaptureZone is the SM-2 regression: a phone video's
// Keys:CreationDate carries the capture zone, while QuickTime CreateDate is
// UTC converted to this machine's zone. A clip shot in Tokyo on the morning of
// 5 March must not land on 4 March for a library kept in São Paulo.
func TestVideoDateUsesCaptureZone(t *testing.T) {
	needTools(t, "exiftool", "ffmpeg")
	t.Setenv("TZ", "America/Sao_Paulo") // exiftool's QuickTimeUTC conversion
	setLocal(t, "America/Sao_Paulo")
	resetExifPool() // daemons spawned under another TZ
	t.Cleanup(resetExifPool)

	clip := filepath.Join(t.TempDir(), "v.mov")
	out, err := exec.Command("ffmpeg", "-loglevel", "error", "-f", "lavfi",
		"-i", "color=c=black:s=64x64:d=0.2", "-metadata", "creation_time=2024-03-04T23:00:00Z", clip).CombinedOutput()
	if err != nil {
		t.Fatalf("ffmpeg: %v: %s", err, out)
	}
	exiftoolWrite(t, clip, "-Keys:CreationDate=2024:03:05 08:00:00+09:00")

	got, ok := readMetadataDate(clip)
	if !ok {
		t.Fatal("readMetadataDate found no date")
	}
	if d := got.Format("2006-01-02"); d != "2024-03-05" {
		t.Errorf("video day = %s (%v), want the capture-zone day 2024-03-05", d, got)
	}
	if d := GetMediaInfo(clip).Created.Format("2006-01-02"); d != "2024-03-05" {
		t.Errorf("GetMediaInfo day = %s, want 2024-03-05", d)
	}
}

// TestProbeMediaDateReportsFailedReads covers the scan half of IM-3: a read
// that failed must be told apart from a file that names no date, so the
// caller does not cache the mtime fallback as a capture date for good.
func TestProbeMediaDateReportsFailedReads(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "clip.mov") // goexif cannot decode it
	if err := os.WriteFile(path, []byte("not exif"), 0o644); err != nil {
		t.Fatal(err)
	}
	mtime := time.Date(2022, 2, 3, 4, 5, 6, 0, time.Local)
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}

	old := metaExiftool
	t.Cleanup(func() { metaExiftool = old })

	// exiftool fails (not installed, timeout): mtime, not found, error.
	metaExiftool = func(...string) ([]byte, error) { return nil, errors.New("exiftool not installed") }
	got, found, err := ProbeMediaDate(path)
	if err == nil || found || !got.Equal(mtime) {
		t.Errorf("failed read: ProbeMediaDate = %v, %v, %v; want mtime, false, an error", got, found, err)
	}
	if g := GetMediaDate(path); !g.Equal(mtime) {
		t.Errorf("GetMediaDate = %v, want the mtime fallback %v", g, mtime)
	}

	// exiftool worked, no date tag: mtime, not found, no error (cacheable).
	metaExiftool = func(...string) ([]byte, error) { return nil, nil }
	got, found, err = ProbeMediaDate(path)
	if err != nil || found || !got.Equal(mtime) {
		t.Errorf("no tag: ProbeMediaDate = %v, %v, %v; want mtime, false, nil", got, found, err)
	}

	// A date tag: that date.
	metaExiftool = func(...string) ([]byte, error) { return []byte("2020:01:02 03:04:05\n"), nil }
	got, found, err = ProbeMediaDate(path)
	if err != nil || !found || got.Format("2006-01-02 15:04:05") != "2020-01-02 03:04:05" {
		t.Errorf("tagged: ProbeMediaDate = %v, %v, %v; want 2020-01-02 03:04:05, true, nil", got, found, err)
	}

	// A file that cannot be opened: the daemon's empty answer must not pass
	// for "no date".
	metaExiftool = func(...string) ([]byte, error) { return nil, nil }
	if _, _, err := ProbeMediaDate(filepath.Join(dir, "gone.mov")); err == nil {
		t.Error("missing file: ProbeMediaDate err = nil, want an error")
	}
}
