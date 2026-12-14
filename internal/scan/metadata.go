package scan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/rwcarlsen/goexif/exif"
	"github.com/rwcarlsen/goexif/tiff"

	"github.com/dns/photo-viewer/internal/tools"
)

// MediaInfo holds extended metadata for a file.
type MediaInfo struct {
	Created      time.Time
	Camera       string
	Lens         string
	Aperture     string
	ShutterSpeed string
	ISO          string
	FocalLength  string
}

// dateLayouts are the timestamp formats exiftool emits for creation-date tags:
// naive local time and the zoned form. "Z07:00" accepts both a numeric offset
// and a bare "Z" (UTC, how exiftool prints XMP dates); a literal "Z" in the
// layout would have read "…22:00:00Z" as 22:00 local time (SM-3). Shared by
// every date reader.
var dateLayouts = []string{
	"2006:01:02 15:04:05",
	"2006:01:02 15:04:05Z07:00",
}

// metaExiftool and openExifFile are seams so tests can prove a successful
// exiftool read never opens the file for the goexif fallback; production never
// reassigns them. Writes go through metaWriteExiftool instead.
var metaExiftool = RunExiftool
var openExifFile = os.Open

// parseExifDate parses one exiftool creation-date value in any of the
// dateLayouts. Shared by GetMediaInfo and readMetadataDate. The result is
// always in time.Local, so its calendar day is the same whether a caller
// formats it directly (import) or round-trips it through the index's unix
// seconds (ProbedMediaDate reconstructs in time.Local).
//
// A naive value (no offset) is a camera wall clock, so it is parsed in
// time.Local: that makes it the same kind of instant as a file's mtime, which
// GetOldestMediaDate compares it with (IMP-01: parsing it as UTC made every
// file look hours "newer" than its mtime in UTC+ zones). Format still prints
// the same wall clock, so the YYYY-MM-DD folder a date maps to is unchanged.
//
// A value with a numeric offset names the zone it was recorded in, so its wall
// clock there is the capture-local time, the same clock a naive EXIF date
// records: it is kept as that wall clock in time.Local, so a phone video's
// CreationDate (+09:00) files on the same day as the photos shot with it
// (SM-2). QuickTime dates read with QuickTimeUTC carry this machine's own
// offset, so for them that is the same instant. A bare "Z" only says UTC, not
// where the file was made, so it stays that instant, shown in time.Local (SM-3).
func parseExifDate(s string) (time.Time, bool) {
	for _, layout := range dateLayouts {
		t, err := time.ParseInLocation(layout, s, time.Local)
		if err != nil {
			continue
		}
		switch {
		case layout == dateLayouts[0]:
			return t, true
		case strings.HasSuffix(s, "Z"):
			return t.In(time.Local), true
		default:
			return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), time.Local), true
		}
	}
	return time.Time{}, false
}

// quickTimeUTC makes exiftool treat QuickTime/MP4 date tags as the UTC the spec
// says they are: reads come back converted to local time with an offset
// ("2024:03:04 22:00:00-03:00"), and naive writes are converted from local
// time to UTC. Without it a phone video shot at 22:00 in Brazil read as 01:00
// the next day and was filed under the wrong date (IMP-04). Non-QuickTime
// tags are unaffected.
var quickTimeUTC = []string{"-api", "QuickTimeUTC"}

// withQuickTimeUTC prefixes args with quickTimeUTC in a fresh slice.
func withQuickTimeUTC(args ...string) []string {
	return append(append(make([]string, 0, len(quickTimeUTC)+len(args)), quickTimeUTC...), args...)
}

// MtimeOlderMargin is how much older than its metadata date a file's mtime
// must be before GetOldestMediaDate reports mtimeOlder. Smaller differences
// are clock noise, not an edited capture date: FAT stores mtime with 2 s
// resolution, cameras stamp mtime at close rather than at capture, and FAT has
// no timezone, so a card read under another zone setting skews every mtime by
// whole hours (IMP-01). A day absorbs all of that.
const MtimeOlderMargin = 24 * time.Hour

// GetMediaInfo returns extended metadata found in the file's metadata.
func GetMediaInfo(path string) MediaInfo {
	var info MediaInfo
	dateFound := false

	// Try exiftool first for everything. The reader goes through a shared
	// -stay_open daemon (see exiftool.go) so bulk reads avoid one fork per
	// file; first-failure falls back to per-call exec under the hood, and it
	// errors out cleanly when exiftool is absent — so no exec.LookPath guard is
	// needed here (S-06).
	//
	// Read the settings tags as JSON. The old "-s -S" + "Tag: value" parse
	// was a silent no-op: "-s -S" is short-format level 3 (bare values, no
	// tag names), so every line failed the "Tag: value" split and nothing
	// was ever extracted — camera info came only from the goexif fallback
	// below (JPEG/TIFF only, never LensModel; nothing for HEIC/RAW/video).
	// "-j" gives an unambiguous tag→value map that covers all those formats.
	// (readMetadataDate below deliberately keeps the values-only short format
	// and must not be switched — don't "fix" it to match this.)
	out, exifErr := metaExiftool(withQuickTimeUTC("-j",
		"-Model", "-LensModel",
		"-DateTimeOriginal", "-Keys:CreationDate", "-QuickTime:CreationDate",
		"-CreateDate", "-MediaCreateDate", "-EXIF:ModifyDate",
		"-FNumber", "-ExposureTime", "-ISO", "-FocalLength",
		path)...)
	if exifErr == nil {
		var records []map[string]json.RawMessage
		if json.Unmarshal(out, &records) == nil && len(records) > 0 {
			rec := records[0]
			info.Camera = exifJSONString(rec, "Model")
			info.Lens = exifJSONString(rec, "LensModel")
			if v := exifJSONString(rec, "FNumber"); v != "" {
				info.Aperture = "f/" + v
			}
			if v := exifJSONString(rec, "ExposureTime"); v != "" {
				info.ShutterSpeed = v + "s"
			}
			info.ISO = exifJSONString(rec, "ISO")
			info.FocalLength = exifJSONString(rec, "FocalLength")
			for _, tag := range dateTagPriority {
				v := exifJSONString(rec, tag)
				if v == "" {
					continue
				}
				if t, ok := parseExifDate(v); ok {
					info.Created = t
					dateFound = true
					break
				}
			}
		}
	}

	// Fallback 1: goexif, only when exiftool itself failed (absent, or the
	// request errored). A successful exiftool read already asked for a superset
	// of these tags — -EXIF:ModifyDate covers goexif's DateTime fallback — so
	// re-reading the file would only repeat the miss (every video, most PNGs)
	// and, on TIFF-family RAWs, cost a whole-file ReadAll (S4-04).
	if exifErr != nil {
		info, dateFound = goexifInfo(path)
	}

	// Fallback 2: File modification time if no date found yet.
	if !dateFound {
		if fi, err := os.Stat(path); err == nil {
			info.Created = fi.ModTime()
		} else {
			info.Created = time.Now()
		}
	}

	return info
}

// exifScanLimit caps how much of a file the goexif fallback may read. goexif
// ReadAlls a TIFF-family file (most RAWs) before parsing it, so an unbounded
// read held about twice the whole RAW in memory per call (ML-32). EXIF IFDs
// sit near the start of every format we index, well inside this prefix; a file
// whose EXIF lies beyond it falls back to its mtime. A var only for tests.
var exifScanLimit int64 = 8 << 20

// decodeExifLimited runs goexif over at most exifScanLimit bytes of r.
func decodeExifLimited(r io.Reader) (*exif.Exif, error) {
	return exif.Decode(io.LimitReader(r, exifScanLimit))
}

// goexifInfo reads path with goexif, the fallback GetMediaInfo uses when
// exiftool itself failed. Nothing has been filled in at that point, so every
// tag is read unconditionally.
func goexifInfo(path string) (info MediaInfo, dateFound bool) {
	f, err := openExifFile(path)
	if err != nil {
		return info, false
	}
	defer f.Close()
	x, err := decodeExifLimited(f)
	if err != nil {
		return info, false
	}
	if tm, err := x.DateTime(); err == nil {
		info.Created = tm
		dateFound = true
	}
	if cam, err := x.Get(exif.Model); err == nil {
		info.Camera = strings.Trim(cam.String(), "\"")
	}
	// Basic manual extraction for settings if exiftool missed them.
	if fnum, err := x.Get(exif.FNumber); err == nil {
		if rat := safeRat(fnum); rat != nil {
			v, _ := rat.Float64()
			info.Aperture = fmt.Sprintf("f/%.1f", v)
		}
	}
	if exp, err := x.Get(exif.ExposureTime); err == nil {
		info.ShutterSpeed = strings.Trim(exp.String(), "\"") + "s"
	}
	if iso, err := x.Get(exif.ISOSpeedRatings); err == nil {
		info.ISO = strings.Trim(iso.String(), "\"")
	}
	if fl, err := x.Get(exif.FocalLength); err == nil {
		if rat := safeRat(fl); rat != nil {
			v, _ := rat.Float64()
			info.FocalLength = fmt.Sprintf("%.1f mm", v)
		}
	}
	return info, dateFound
}

// exifJSONString returns rec[key] as a plain string whether exiftool encoded it
// as a JSON string ("1/250", "50.0 mm") or a bare JSON number (FNumber 2.8,
// ISO 400). A missing key yields "".
func exifJSONString(rec map[string]json.RawMessage, key string) string {
	raw, ok := rec[key]
	if !ok {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	// Non-string JSON scalar (number/bool): the raw token is the value.
	return strings.TrimSpace(string(raw))
}

func safeRat(tag *tiff.Tag) (rat *big.Rat) {
	defer func() {
		_ = recover()
	}()
	if r, err := tag.Rat(0); err == nil {
		return r
	}
	return nil
}

// GetOldestMediaDate returns the oldest of the file's metadata creation date
// and its filesystem modification time, alongside the metadata date itself.
// mtimeOlder is true when mtime predates the EXIF/metadata date by more than
// MtimeOlderMargin (in which case the caller may want to rewrite the metadata
// date back to mtime); a smaller difference is clock noise and the metadata
// date wins. When no metadata date is available, the metadata return value is
// the zero time and mtimeOlder is false.
func GetOldestMediaDate(path string) (oldest time.Time, metaDate time.Time, mtimeOlder bool) {
	metaDate, hasMeta := readMetadataDate(path)
	var mtime time.Time
	if fi, err := os.Stat(path); err == nil {
		mtime = fi.ModTime()
	}
	switch {
	case hasMeta && !mtime.IsZero():
		if metaDate.Sub(mtime) > MtimeOlderMargin {
			return mtime, metaDate, true
		}
		return metaDate, metaDate, false
	case hasMeta:
		return metaDate, metaDate, false
	case !mtime.IsZero():
		return mtime, time.Time{}, false
	default:
		return time.Now(), time.Time{}, false
	}
}

// SetMediaDate writes the given time into the file's EXIF/QuickTime
// creation tags via exiftool. It also updates the filesystem mtime so the
// two stay in sync. Returns an error if exiftool is missing or the write
// fails. It is SetMediaDateCtx without a caller context.
func SetMediaDate(path string, t time.Time) error {
	return SetMediaDateCtx(context.Background(), path, t)
}

// exiftoolWriteBase and exiftoolWriteRate size a metadata write's timeout
// (exiftoolWriteTimeout). Vars only so tests can shrink them.
var (
	exiftoolWriteBase = 2 * time.Minute
	// exiftoolWriteRate is the slowest throughput a write is allowed: exiftool
	// rewrites the whole file (read + write) into <file>_exiftool_tmp, so a
	// 3 GB MOV on a USB 2 card needs minutes, not seconds.
	exiftoolWriteRate int64 = 5 << 20 // bytes per second
)

// exiftoolWriteTimeout is how long a metadata write of a size-byte file may run.
func exiftoolWriteTimeout(size int64) time.Duration {
	return exiftoolWriteBase + time.Duration(size/exiftoolWriteRate)*time.Second
}

// metaWriteExiftool runs one exiftool metadata write. A seam so tests can stub
// the write; production execs exiftool directly (never the daemon, SM-1).
var metaWriteExiftool = func(ctx context.Context, args ...string) ([]byte, error) {
	if !haveExiftool() {
		return nil, errors.New("exiftool not installed")
	}
	return tools.Run(ctx, nil, "exiftool", args...)
}

// exiftoolTempSuffix is what exiftool appends to a file it rewrites in place
// (-overwrite_original writes <file>_exiftool_tmp, then renames it over).
const exiftoolTempSuffix = "_exiftool_tmp"

// SetMediaDateCtx is SetMediaDate under ctx: cancelling ctx kills the write.
//
// The write never rides the pooled -stay_open daemon (SM-1). A rewrite costs
// time proportional to the file — a multi-GB video takes far longer than the
// daemon's 15 s read timeout, whose kill left a GB-sized <file>_exiftool_tmp
// behind and made every retry fail with "Temporary file already exists". It
// runs one exiftool per file with a size-scaled timeout instead, and a stale
// temp file from an earlier killed write is removed before and after it.
func SetMediaDateCtx(ctx context.Context, path string, t time.Time) error {
	stamp := t.Format("2006:01:02 15:04:05")
	var size int64
	if fi, err := os.Stat(path); err == nil {
		size = fi.Size()
	}
	tmp := path + exiftoolTempSuffix
	// A temp file left by a write that was killed mid-way (crash, timeout)
	// makes exiftool refuse to write at all. Only exiftool creates this name,
	// so it is safe to drop.
	_ = os.Remove(tmp)
	ctx, cancel := context.WithTimeout(ctx, exiftoolWriteTimeout(size))
	defer cancel()
	out, err := metaWriteExiftool(ctx, withQuickTimeUTC(
		"-overwrite_original",
		"-P",
		"-DateTimeOriginal="+stamp,
		"-CreateDate="+stamp,
		"-ModifyDate="+stamp,
		"-MediaCreateDate="+stamp,
		"-MediaModifyDate="+stamp,
		"-TrackCreateDate="+stamp,
		"-TrackModifyDate="+stamp,
		path)...)
	if err != nil {
		// A killed write (timeout or cancel) can leave a partial temp file.
		_ = os.Remove(tmp)
		// tools.Run already reports why, folding exiftool's first stderr line
		// into the error; a missing tool arrives as "exiftool not installed".
		return err
	}
	// exiftool exits 0 with "0 image files updated" in some no-op cases;
	// require the stdout summary to acknowledge the update.
	if exiftoolWriteFailed(out) {
		return fmt.Errorf("exiftool: write failed: %s", strings.TrimSpace(string(out)))
	}
	_ = os.Chtimes(path, t, t)
	return nil
}

// exiftoolWriteFailed reports whether exiftool's stdout write summary indicates
// the update did not complete. On success exiftool prints "N image files
// updated"; on failure it prints "0 image files updated" plus "M files weren't
// updated due to errors" — both on stdout, which the -stay_open daemon
// captures. The absence of any "files updated" acknowledgement is treated as a
// failure too, guarding against an empty or unexpected response.
func exiftoolWriteFailed(out []byte) bool {
	s := string(out)
	return strings.Contains(s, "weren't updated") || !strings.Contains(s, "files updated")
}

// dateTagPriority is the order date tags win in (GetMediaInfo's JSON read;
// readMetadataDate requests dateTagArgs, the same order, because exiftool's
// values-only output follows the command line). DateTimeOriginal comes first:
// a photo's CreateDate is the digitized time, i.e. the scan date of a scanned
// print (SM-4). A video's QuickTime CreationDate (Keys or UserData) carries the
// capture zone's offset, while QuickTime CreateDate is UTC that QuickTimeUTC
// converts to this machine's zone, so a clip shot abroad would land on another
// day than the photos shot with it (SM-2). ModifyDate is the last resort,
// mirroring goexif's DateTime fallback to IFD0 DateTime.
var dateTagPriority = []string{"DateTimeOriginal", "CreationDate", "CreateDate", "MediaCreateDate", "ModifyDate"}

// dateTagArgs requests dateTagPriority's tags, in that order.
var dateTagArgs = []string{
	"-DateTimeOriginal", "-Keys:CreationDate", "-QuickTime:CreationDate",
	"-CreateDate", "-MediaCreateDate", "-EXIF:ModifyDate",
}

// readMetadataDate is the shared implementation used by GetMediaDate and
// GetOldestMediaDate. It returns the metadata creation date (if any) and a
// flag indicating whether one was found.
func readMetadataDate(path string) (time.Time, bool) {
	t, ok, _ := probeMetadataDate(path)
	return t, ok
}

// probeMetadataDate is readMetadataDate plus whether the read itself worked:
// err is non-nil when the file could not be read or exiftool failed and the
// goexif fallback found no date either, so "no date" is not an answer worth
// caching (IM-3).
func probeMetadataDate(path string) (time.Time, bool, error) {
	// exiftool's -stay_open daemon reports a file it could not open only on
	// its discarded stderr, which reads as "no date tag" (SM-6), so check the
	// file is readable first.
	if err := checkReadable(path); err != nil {
		return time.Time{}, false, err
	}
	// No exec.LookPath guard: RunExiftool errors out cleanly when exiftool is
	// absent, so the err != nil path below skips straight to the goexif
	// fallback (S-06), which only runs when exiftool errored.
	out, err := metaExiftool(withQuickTimeUTC(append(append([]string{"-s", "-S"}, dateTagArgs...), path)...)...)
	if err == nil {
		lines := strings.SplitSeq(strings.TrimSpace(string(out)), "\n")
		for line := range lines {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			if t, ok := parseExifDate(line); ok {
				return t, true, nil
			}
		}
		return time.Time{}, false, nil
	}
	if f, ferr := openExifFile(path); ferr == nil {
		defer f.Close()
		if x, xerr := decodeExifLimited(f); xerr == nil {
			if tm, terr := x.DateTime(); terr == nil {
				return tm, true, nil
			}
		}
	}
	return time.Time{}, false, err
}

// checkReadable reports why path cannot be opened for reading, or nil. The
// -stay_open exiftool daemon answers an unreadable file with an empty,
// successful response (its error goes to the discarded stderr), so callers that
// cache "no tag" check this first (SM-6). It is deliberately not the
// openExifFile seam: that one counts goexif decodes.
func checkReadable(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	return f.Close()
}

// GetCameraModel returns the camera model the file's metadata names (EXIF or
// QuickTime Model, trimmed), "" when it names none. ok is false only when the
// metadata could not be read at all (exiftool failed and goexif could not
// decode the file), so the caller can leave the row unprobed instead of
// recording "no camera". Like readMetadataDate it reads the values-only short
// format: -Model is one tag, so the first line is the value.
func GetCameraModel(path string) (model string, ok bool) {
	// The -stay_open daemon reports a file it could not open (missing,
	// permission denied) only on its discarded stderr, which would read as
	// "no camera" and be cached for good (SM-6): check it opens first.
	if checkReadable(path) != nil {
		return "", false
	}
	out, err := metaExiftool("-s", "-S", "-Model", path)
	if err == nil {
		first, _, _ := strings.Cut(string(out), "\n")
		return strings.TrimSpace(first), true
	}
	f, err := openExifFile(path)
	if err != nil {
		return "", false
	}
	defer f.Close()
	x, err := decodeExifLimited(f)
	if err != nil {
		return "", false
	}
	if cam, err := x.Get(exif.Model); err == nil {
		return strings.TrimSpace(strings.Trim(cam.String(), "\"")), true
	}
	return "", true
}

// GetMediaDate returns the best creation date found in the file's metadata.
// It delegates to readMetadataDate — exiftool first (for videos, RAW, and
// photos), then goexif decoding when exiftool is unavailable — and, when no
// metadata date is found, falls back to the file's modification time and
// finally the current time.
func GetMediaDate(path string) time.Time {
	t, _, _ := ProbeMediaDate(path)
	return t
}

// ProbeMediaDate is GetMediaDate that says where its answer came from. t is
// what GetMediaDate returns; found reports a metadata date (false: t is the
// file's mtime, or the current time when even the stat failed); err is
// non-nil when the metadata could not be read at all — the file is unreadable,
// or exiftool failed (absent, timed out) and goexif found nothing — so the
// caller must not cache t as the file's capture date: once exiftool works the
// file may well have one (IM-3). err is nil when the read worked and the file
// simply names no date.
func ProbeMediaDate(path string) (t time.Time, found bool, err error) {
	t, found, err = probeMetadataDate(path)
	if found {
		return t, true, nil
	}
	// Fallback 1: File modification time.
	fi, serr := os.Stat(path)
	if serr != nil {
		// Fallback 2: current time.
		if err == nil {
			err = serr
		}
		return time.Now(), false, err
	}
	return fi.ModTime(), false, err
}

// SameDateFolder reports whether path already sits in the folder for date. It
// accepts both layouts the tools write: the GUI's Organize/Import files into
// .../YYYY-MM-DD/, pv-organize into .../YYYY/MM/DD/. Accepting only the first
// made everything pv-organize filed look misplaced, and Organize then nested it
// as .../YYYY/MM/DD/YYYY-MM-DD/ (S6-03).
func SameDateFolder(path string, date time.Time) bool {
	dir := filepath.Dir(path)
	if filepath.Base(dir) == date.Format("2006-01-02") {
		return true
	}
	day := filepath.Base(dir)
	month := filepath.Base(filepath.Dir(dir))
	year := filepath.Base(filepath.Dir(filepath.Dir(dir)))
	return year+"/"+month+"/"+day == date.Format("2006/01/02")
}
