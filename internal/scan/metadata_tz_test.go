package scan

import (
	"image"
	"image/jpeg"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// setLocal points time.Local at the named zone for the test and restores the
// previous zone on cleanup, so a zone-sensitive test can't leak into others.
func setLocal(t *testing.T, name string) {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatalf("LoadLocation(%q): %v", name, err)
	}
	old := time.Local
	time.Local = loc
	t.Cleanup(func() { time.Local = old })
}

// stubExiftool replaces the metadata-read/write seam with one that returns out
// and restores it on cleanup.
func stubExiftool(t *testing.T, out string) {
	t.Helper()
	old := metaExiftool
	metaExiftool = func(args ...string) ([]byte, error) {
		return []byte(out), nil
	}
	t.Cleanup(func() { metaExiftool = old })
}

// TestGetOldestMediaDateTimezones is the IMP-01 regression: a naive EXIF date
// is a camera wall clock and must be parsed in time.Local, so it compares with
// mtime as the same kind of instant in every zone. The old UTC parse made a
// UTC+ file's metadata date look hours "newer" than its mtime, and the
// MtimeOlderMargin absorbs the remaining sub-day noise.
func TestGetOldestMediaDateTimezones(t *testing.T) {
	for _, zone := range []string{"UTC", "Europe/Berlin", "Asia/Tokyo", "America/Sao_Paulo"} {
		t.Run(zone, func(t *testing.T) {
			setLocal(t, zone)
			stubExiftool(t, "2024:03:05 12:00:05\n")

			path := filepath.Join(t.TempDir(), "IMG_0001.jpg")
			if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
				t.Fatalf("write: %v", err)
			}
			base := time.Date(2024, 3, 5, 12, 0, 5, 0, time.Local)

			cases := []struct {
				name      string
				mtime     time.Time
				wantOlder bool
				wantWall  string
			}{
				{"mtime == wall clock", base, false, "2024-03-05 12:00:05"},
				{"FAT -1s", base.Add(-time.Second), false, "2024-03-05 12:00:05"},
				{"+30s", base.Add(30 * time.Second), false, "2024-03-05 12:00:05"},
				{"2h older", base.Add(-2 * time.Hour), false, "2024-03-05 12:00:05"},
				// Negative control: the metadata really is days ahead of mtime.
				{"3 days older", base.Add(-72 * time.Hour), true, ""},
			}
			for _, c := range cases {
				t.Run(c.name, func(t *testing.T) {
					if err := os.Chtimes(path, c.mtime, c.mtime); err != nil {
						t.Fatalf("chtimes: %v", err)
					}
					oldest, _, mtimeOlder := GetOldestMediaDate(path)
					if mtimeOlder != c.wantOlder {
						t.Fatalf("mtimeOlder = %v, want %v", mtimeOlder, c.wantOlder)
					}
					if c.wantOlder {
						if !oldest.Equal(c.mtime) {
							t.Errorf("oldest = %v, want mtime %v", oldest, c.mtime)
						}
						return
					}
					if got := oldest.Format("2006-01-02 15:04:05"); got != c.wantWall {
						t.Errorf("oldest wall clock = %q, want %q", got, c.wantWall)
					}
				})
			}
		})
	}
}

// TestParseExifDateNaiveIsLocal is the IMP-01 parser half: a naive exiftool
// value is a local wall clock, while a zoned value keeps its own offset.
func TestParseExifDateNaiveIsLocal(t *testing.T) {
	setLocal(t, "America/Sao_Paulo")

	got, ok := parseExifDate("2024:03:05 12:00:05")
	if !ok {
		t.Fatal("parseExifDate(naive) ok = false, want true")
	}
	if got.Location() != time.Local {
		t.Errorf("naive date location = %v, want time.Local", got.Location())
	}
	want := time.Date(2024, 3, 5, 12, 0, 5, 0, time.Local)
	if !got.Equal(want) {
		t.Errorf("naive date = %v, want %v", got, want)
	}

	zoned, ok := parseExifDate("2024:03:04 22:00:00-03:00")
	if !ok {
		t.Fatal("parseExifDate(zoned) ok = false, want true")
	}
	wantUTC := time.Date(2024, 3, 5, 1, 0, 0, 0, time.UTC)
	if !zoned.Equal(wantUTC) {
		t.Errorf("zoned date = %v, want the instant %v", zoned, wantUTC)
	}
}

// TestQuickTimeDatesAreUTC is the IMP-04 regression: QuickTime/MP4 dates are
// UTC by spec, so a read must name the right instant regardless of zone, a
// naive write must round-trip, and non-QuickTime tags (a JPEG's
// DateTimeOriginal) must keep their naive wall clock.
func TestQuickTimeDatesAreUTC(t *testing.T) {
	for _, tool := range []string{"ffmpeg", "exiftool"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}

	dir := t.TempDir()
	clip := filepath.Join(dir, "v.mp4")
	cmd := exec.Command("ffmpeg", "-loglevel", "error",
		"-f", "lavfi", "-i", "color=c=black:s=64x64:d=0.2",
		"-metadata", "creation_time=2024-03-05T01:00:00Z",
		clip)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v: %s", err, out)
	}

	got, ok := readMetadataDate(clip)
	if !ok {
		t.Fatal("readMetadataDate(mp4) ok = false, want true")
	}
	wantUTC := time.Date(2024, 3, 5, 1, 0, 0, 0, time.UTC)
	if !got.Equal(wantUTC) {
		t.Errorf("mp4 date = %v, want the instant %v", got, wantUTC)
	}

	// Round trip: a naive local want must read back as that same instant.
	want := time.Date(2023, 7, 8, 23, 30, 0, 0, time.Local)
	if err := SetMediaDate(clip, want); err != nil {
		t.Fatalf("SetMediaDate: %v", err)
	}
	got, ok = readMetadataDate(clip)
	if !ok {
		t.Fatal("readMetadataDate after write ok = false, want true")
	}
	if !got.Equal(want) {
		t.Errorf("round-trip date = %v, want %v", got, want)
	}

	// Negative control: a JPEG's naive DateTimeOriginal is untouched by the
	// QuickTimeUTC flag and still reads back as the same wall clock.
	jpg := filepath.Join(dir, "still.jpg")
	f, err := os.Create(jpg)
	if err != nil {
		t.Fatalf("create jpeg: %v", err)
	}
	if err := jpeg.Encode(f, image.NewRGBA(image.Rect(0, 0, 8, 8)), nil); err != nil {
		f.Close()
		t.Fatalf("encode jpeg: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close jpeg: %v", err)
	}
	cmd = exec.Command("exiftool", "-overwrite_original", "-DateTimeOriginal=2024:05:04 12:34:56", jpg)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("exiftool write: %v: %s", err, out)
	}
	got, ok = readMetadataDate(jpg)
	if !ok {
		t.Fatal("readMetadataDate(jpeg) ok = false, want true")
	}
	if wall := got.Format("2006-01-02 15:04:05"); wall != "2024-05-04 12:34:56" {
		t.Errorf("jpeg wall clock = %q, want %q", wall, "2024-05-04 12:34:56")
	}
}

// TestMetadataReadsPassQuickTimeUTC covers the read half of IMP-04: every
// metadata read must pass "-api QuickTimeUTC" to exiftool.
func TestMetadataReadsPassQuickTimeUTC(t *testing.T) {
	old := metaExiftool
	t.Cleanup(func() { metaExiftool = old })

	var recorded [][]string
	metaExiftool = func(args ...string) ([]byte, error) {
		recorded = append(recorded, append([]string(nil), args...))
		return []byte("2024:03:05 12:00:05\n"), nil
	}

	if _, ok := readMetadataDate(tempFile(t, "x.jpg")); !ok {
		t.Fatal("readMetadataDate ok = false, want true")
	}
	if len(recorded) != 1 {
		t.Fatalf("metaExiftool called %d times, want 1", len(recorded))
	}
	args := recorded[0]
	found := false
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "-api" && args[i+1] == "QuickTimeUTC" {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("args = %v, want a consecutive \"-api\", \"QuickTimeUTC\" pair", args)
	}
}
