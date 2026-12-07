package ui

import (
	"archive/zip"
	"bytes"
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// zipAuditDay is the fixed capture day the import audit tests file under.
var zipAuditDay = time.Date(2024, 3, 5, 12, 0, 0, 0, time.Local)

// mtimeProber stubs the import date probe to report each file's mtime as its
// oldest date with no mtime fix, and the metadata writer as a no-op, so the
// filing pass runs without exiftool.
func mtimeProber(t *testing.T) {
	t.Helper()
	stubImportDates(t, func(p string) (time.Time, time.Time, bool) {
		fi, err := os.Stat(p)
		if err != nil {
			return time.Now(), time.Time{}, false
		}
		return fi.ModTime(), time.Time{}, false
	}, func(string, time.Time) error { return nil })
}

// writeAt writes content to path (creating parents) and stamps its mtime.
func writeAt(t *testing.T, path, content string, when time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	if err := os.Chtimes(path, when, when); err != nil {
		t.Fatalf("chtimes %s: %v", path, err)
	}
}

// outboxFiles returns the sorted slash-relative paths of every file under
// outbox.
func outboxFiles(t *testing.T, outbox string) []string {
	t.Helper()
	var files []string
	err := filepath.WalkDir(outbox, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(outbox, p)
		if err != nil {
			return err
		}
		files = append(files, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", outbox, err)
	}
	slices.Sort(files)
	return files
}

// zipEntry is one entry makeZip writes.
type zipEntry struct {
	name     string
	body     string
	modified time.Time
}

// makeZip writes a stored (uncompressed) ZIP of entries at path.
func makeZip(t *testing.T, path string, entries []zipEntry) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("create zip %s: %v", path, err)
	}
	zw := zip.NewWriter(f)
	for _, e := range entries {
		w, err := zw.CreateHeader(&zip.FileHeader{
			Name:     e.name,
			Method:   zip.Store,
			Modified: e.modified,
		})
		if err != nil {
			t.Fatalf("zip header %s: %v", e.name, err)
		}
		if _, err := w.Write([]byte(e.body)); err != nil {
			t.Fatalf("zip body %s: %v", e.name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("close zip writer: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close zip file: %v", err)
	}
}

// TestRunImportKeepsZipAfterPartialExtraction is the IMP-02 guard: a ZIP whose
// extraction is incomplete (one entry's CRC no longer matches) still holds data
// that never reached the Inbox, so it must not be deleted even with Delete
// source — the good entry is filed and the failure is counted.
func TestRunImportKeepsZipAfterPartialExtraction(t *testing.T) {
	mtimeProber(t)

	src := t.TempDir()
	zipPath := filepath.Join(src, "photos.zip")
	makeZip(t, zipPath, []zipEntry{
		{name: "one.jpg", body: "first-payload", modified: zipAuditDay},
		{name: "two.jpg", body: "second-payload", modified: zipAuditDay},
	})
	raw, err := os.ReadFile(zipPath)
	if err != nil {
		t.Fatalf("read zip: %v", err)
	}
	// Same length, different bytes: the entry's stored CRC no longer matches.
	raw = bytes.Replace(raw, []byte("second-payload"), []byte("SECOND-payload"), 1)
	if err := os.WriteFile(zipPath, raw, 0o644); err != nil {
		t.Fatalf("rewrite zip: %v", err)
	}

	inbox, outbox := t.TempDir(), t.TempDir()
	v := &ImportView{}
	v.runImport(context.Background(), Config{InboxDir: inbox, OutboxDir: outbox}, []string{src}, nil, true)

	if _, err := os.Stat(zipPath); err != nil {
		t.Errorf("ZIP should be kept after a partial extraction, stat err = %v", err)
	}
	if e := v.statErrors.Load(); e < 1 {
		t.Errorf("statErrors = %d, want >= 1 (failed entry)", e)
	}
	if got, want := outboxFiles(t, outbox), []string{"2024-03-05/one.jpg"}; !slices.Equal(got, want) {
		t.Errorf("outbox files = %v, want %v", got, want)
	}

	// Negative control: a clean ZIP is fully extracted, deleted, and both
	// entries are filed.
	t.Run("clean zip is deleted", func(t *testing.T) {
		src := t.TempDir()
		zipPath := filepath.Join(src, "photos.zip")
		makeZip(t, zipPath, []zipEntry{
			{name: "one.jpg", body: "first-payload", modified: zipAuditDay},
			{name: "two.jpg", body: "second-payload", modified: zipAuditDay},
		})
		inbox, outbox := t.TempDir(), t.TempDir()
		v := &ImportView{}
		v.runImport(context.Background(), Config{InboxDir: inbox, OutboxDir: outbox}, []string{src}, nil, true)

		if _, err := os.Stat(zipPath); !os.IsNotExist(err) {
			t.Errorf("fully-imported ZIP should be deleted, stat err = %v", err)
		}
		if e := v.statErrors.Load(); e != 0 {
			t.Errorf("statErrors = %d, want 0", e)
		}
		want := []string{"2024-03-05/one.jpg", "2024-03-05/two.jpg"}
		if got := outboxFiles(t, outbox); !slices.Equal(got, want) {
			t.Errorf("outbox files = %v, want %v", got, want)
		}
	})
}

// TestExtractZipCancelledIsIncomplete is the IMP-02 cancel guard: a cancelled
// context, a non-media entry, or any failed entry leaves something that exists
// only in the ZIP, so complete is false; a clean all-media archive is complete.
func TestExtractZipCancelledIsIncomplete(t *testing.T) {
	zipWith := func(t *testing.T, entries []zipEntry) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "a.zip")
		makeZip(t, path, entries)
		return path
	}

	t.Run("cancelled", func(t *testing.T) {
		zipPath := zipWith(t, []zipEntry{{name: "one.jpg", body: "x", modified: zipAuditDay}})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		v := &ImportView{}
		if v.extractZip(ctx, zipPath, t.TempDir(), "").complete {
			t.Error("complete = true for a cancelled extraction, want false")
		}
	})

	t.Run("non-media entry", func(t *testing.T) {
		zipPath := zipWith(t, []zipEntry{
			{name: "one.jpg", body: "x", modified: zipAuditDay},
			{name: "notes.txt", body: "y", modified: zipAuditDay},
		})
		v := &ImportView{}
		if v.extractZip(context.Background(), zipPath, t.TempDir(), "").complete {
			t.Error("complete = true with a non-media entry, want false")
		}
	})

	t.Run("all media", func(t *testing.T) {
		zipPath := zipWith(t, []zipEntry{{name: "one.jpg", body: "x", modified: zipAuditDay}})
		v := &ImportView{}
		if !v.extractZip(context.Background(), zipPath, t.TempDir(), "").complete {
			t.Error("complete = false for an all-media ZIP, want true")
		}
	})
}

// TestRunImportPhase1ZipDeletedOnlyWithDeleteSource is the IMP-11 guard: phase
// 1 deletes a ZIP it fully extracted only when Delete source is on, and never
// when the archive held a non-media entry.
func TestRunImportPhase1ZipDeletedOnlyWithDeleteSource(t *testing.T) {
	mtimeProber(t)

	run := func(t *testing.T, entries []zipEntry, deleteSrc bool) (zipPath, outbox string, v *ImportView) {
		t.Helper()
		zipPath = filepath.Join(t.TempDir(), "photos.zip")
		makeZip(t, zipPath, entries)
		inbox, outbox := t.TempDir(), t.TempDir()
		v = &ImportView{}
		v.runImport(context.Background(), Config{InboxDir: inbox, OutboxDir: outbox}, nil, []string{zipPath}, deleteSrc)
		return zipPath, outbox, v
	}
	good := []zipEntry{{name: "one.jpg", body: "payload", modified: zipAuditDay}}

	t.Run("delete source removes the zip", func(t *testing.T) {
		zipPath, outbox, _ := run(t, good, true)
		if _, err := os.Stat(zipPath); !os.IsNotExist(err) {
			t.Errorf("fully-imported ZIP should be deleted, stat err = %v", err)
		}
		if got, want := outboxFiles(t, outbox), []string{"2024-03-05/one.jpg"}; !slices.Equal(got, want) {
			t.Errorf("outbox files = %v, want %v", got, want)
		}
	})

	t.Run("keep source keeps the zip", func(t *testing.T) {
		zipPath, _, _ := run(t, good, false)
		if _, err := os.Stat(zipPath); err != nil {
			t.Errorf("ZIP should be kept without Delete source, stat err = %v", err)
		}
	})

	t.Run("non-media entry keeps the zip", func(t *testing.T) {
		zipPath, _, _ := run(t, append(slices.Clone(good), zipEntry{name: "notes.txt", body: "notes", modified: zipAuditDay}), true)
		if _, err := os.Stat(zipPath); err != nil {
			t.Errorf("ZIP with a non-media entry should be kept, stat err = %v", err)
		}
	})
}

// TestProcessBatchPairsOnlyWithinDirectory is the IMP-03 guard: same-named
// files in different directories are unrelated photos and file under their own
// dates; siblings in one directory (RAW+JPEG) still share the oldest date.
func TestProcessBatchPairsOnlyWithinDirectory(t *testing.T) {
	mtimeProber(t)

	t.Run("different directories", func(t *testing.T) {
		inbox, outbox := t.TempDir(), t.TempDir()
		a := filepath.Join(inbox, "camA", "IMG_0001.jpg")
		b := filepath.Join(inbox, "camB", "IMG_0001.jpg")
		writeAt(t, a, "aaa", time.Date(2019, 1, 2, 12, 0, 0, 0, time.Local))
		writeAt(t, b, "bbb", time.Date(2024, 6, 7, 12, 0, 0, 0, time.Local))

		v := &ImportView{}
		v.processBatch(context.Background(), outbox, []string{a, b})

		want := []string{"2019-01-02/IMG_0001.jpg", "2024-06-07/IMG_0001.jpg"}
		if got := outboxFiles(t, outbox); !slices.Equal(got, want) {
			t.Errorf("outbox files = %v, want %v", got, want)
		}
	})

	// Negative control: same directory, different extension -> one pair.
	t.Run("same directory pairs", func(t *testing.T) {
		inbox, outbox := t.TempDir(), t.TempDir()
		raw := filepath.Join(inbox, "IMG_0001.CR2")
		jpg := filepath.Join(inbox, "IMG_0001.JPG")
		writeAt(t, raw, "raw", time.Date(2019, 1, 2, 12, 0, 0, 0, time.Local))
		writeAt(t, jpg, "jpg", time.Date(2024, 6, 7, 12, 0, 0, 0, time.Local))

		v := &ImportView{}
		v.processBatch(context.Background(), outbox, []string{raw, jpg})

		want := []string{"2019-01-02/IMG_0001.CR2", "2019-01-02/IMG_0001.JPG"}
		if got := outboxFiles(t, outbox); !slices.Equal(got, want) {
			t.Errorf("outbox files = %v, want %v", got, want)
		}
	})
}

// TestRunImportZipKeepsEntryTimes is the IMP-05 guard: an extracted entry keeps
// the time stored in the archive, so a metadata-less file is filed under the
// date it was zipped rather than the extraction time.
func TestRunImportZipKeepsEntryTimes(t *testing.T) {
	mtimeProber(t)

	zipPath := filepath.Join(t.TempDir(), "photos.zip")
	makeZip(t, zipPath, []zipEntry{{
		name:     "one.jpg",
		body:     "payload",
		modified: time.Date(2020, 5, 6, 12, 0, 0, 0, time.Local),
	}})

	inbox, outbox := t.TempDir(), t.TempDir()
	v := &ImportView{}
	v.runImport(context.Background(), Config{InboxDir: inbox, OutboxDir: outbox}, nil, []string{zipPath}, false)

	if got, want := outboxFiles(t, outbox), []string{"2020-05-06/one.jpg"}; !slices.Equal(got, want) {
		t.Errorf("outbox files = %v, want %v", got, want)
	}
}

// TestZipEntryTime pins zipEntryTime's rules: a DOS timestamp is a naive local
// wall clock, a zero or 1979/80 field means unknown, and a timestamp carrying a
// real zone is returned unchanged.
func TestZipEntryTime(t *testing.T) {
	entryWith := func(modified time.Time) *zip.File {
		return &zip.File{FileHeader: zip.FileHeader{Modified: modified}}
	}

	got := zipEntryTime(entryWith(time.Date(2020, 5, 6, 12, 0, 0, 0, time.UTC)))
	if got.Location() != time.Local {
		t.Errorf("DOS timestamp location = %v, want time.Local", got.Location())
	}
	if wall := got.Format("2006-01-02 15:04:05"); wall != "2020-05-06 12:00:00" {
		t.Errorf("DOS timestamp wall clock = %q, want %q", wall, "2020-05-06 12:00:00")
	}

	if !zipEntryTime(entryWith(time.Time{})).IsZero() {
		t.Error("zero Modified should map to the zero time")
	}
	if !zipEntryTime(entryWith(time.Date(1979, 11, 30, 0, 0, 0, 0, time.UTC))).IsZero() {
		t.Error("a zeroed DOS field (1979) should map to the zero time")
	}

	tz := time.FixedZone("BRT", -3*60*60)
	zoned := time.Date(2021, 1, 2, 3, 4, 5, 0, tz)
	if got := zipEntryTime(entryWith(zoned)); !got.Equal(zoned) {
		t.Errorf("zoned timestamp = %v, want the instant %v", got, zoned)
	}
}

// TestProcessBatchSkipsSuffixedTwin is the IMP-06 guard: a source identical to
// an already-filed copy under a _N collision suffix is skipped (and the source
// removed) instead of being filed again as yet another suffix.
func TestProcessBatchSkipsSuffixedTwin(t *testing.T) {
	stubImportDates(t, func(string) (time.Time, time.Time, bool) {
		return zipAuditDay, time.Time{}, false
	}, func(string, time.Time) error { return nil })

	t.Run("identical twin is skipped", func(t *testing.T) {
		outbox := t.TempDir()
		dateDir := filepath.Join(outbox, "2024-03-05")
		writeAt(t, filepath.Join(dateDir, "IMG_0001.jpg"), "other camera", zipAuditDay)
		writeAt(t, filepath.Join(dateDir, "IMG_0001_1.jpg"), "same bytes", zipAuditDay)
		src := filepath.Join(t.TempDir(), "IMG_0001.jpg")
		writeAt(t, src, "same bytes", zipAuditDay)

		v := &ImportView{}
		v.processBatch(context.Background(), outbox, []string{src})

		if s, m := v.statSkipped.Load(), v.statMoved.Load(); s != 1 || m != 0 {
			t.Errorf("skipped=%d moved=%d, want skipped=1 moved=0", s, m)
		}
		if _, err := os.Stat(src); !os.IsNotExist(err) {
			t.Errorf("skipped duplicate source should be removed, stat err = %v", err)
		}
		if _, err := os.Stat(filepath.Join(dateDir, "IMG_0001_2.jpg")); !os.IsNotExist(err) {
			t.Errorf("no IMG_0001_2.jpg should be created, stat err = %v", err)
		}
	})

	// Negative control: different bytes get the next free suffix.
	t.Run("different bytes are filed", func(t *testing.T) {
		outbox := t.TempDir()
		dateDir := filepath.Join(outbox, "2024-03-05")
		writeAt(t, filepath.Join(dateDir, "IMG_0001.jpg"), "other camera", zipAuditDay)
		writeAt(t, filepath.Join(dateDir, "IMG_0001_1.jpg"), "same bytes", zipAuditDay)
		src := filepath.Join(t.TempDir(), "IMG_0001.jpg")
		writeAt(t, src, "different bytes", zipAuditDay)

		v := &ImportView{}
		v.processBatch(context.Background(), outbox, []string{src})

		if m := v.statMoved.Load(); m != 1 {
			t.Errorf("statMoved = %d, want 1 (errors=%d)", m, v.statErrors.Load())
		}
		if got, err := os.ReadFile(filepath.Join(dateDir, "IMG_0001_2.jpg")); err != nil || string(got) != "different bytes" {
			t.Errorf("IMG_0001_2.jpg = %q, %v; want the imported bytes", got, err)
		}
	})
}

// TestRunImportKeepSourceSkipsWithoutCopy is the OPT-01/OPT-02 guard: with
// Delete source off, an already-filed duplicate is skipped without being copied
// at all, so nothing is left staged in the Inbox, and the source stays put.
func TestRunImportKeepSourceSkipsWithoutCopy(t *testing.T) {
	mtimeProber(t)

	card := t.TempDir()
	a := filepath.Join(card, "a.jpg")
	b := filepath.Join(card, "b.jpg")
	writeAt(t, a, "aaa", zipAuditDay)
	writeAt(t, b, "bbb", zipAuditDay)

	inbox, outbox := t.TempDir(), t.TempDir()
	writeAt(t, filepath.Join(outbox, "2024-03-05", "a.jpg"), "aaa", zipAuditDay)

	v := &ImportView{}
	v.runImport(context.Background(), Config{InboxDir: inbox, OutboxDir: outbox}, []string{card}, nil, false)

	if s, m := v.statSkipped.Load(), v.statMoved.Load(); s != 1 || m != 1 {
		t.Errorf("skipped=%d moved=%d, want skipped=1 moved=1", s, m)
	}
	want := []string{"2024-03-05/a.jpg", "2024-03-05/b.jpg"}
	if got := outboxFiles(t, outbox); !slices.Equal(got, want) {
		t.Errorf("outbox files = %v, want %v", got, want)
	}
	for _, p := range []string{a, b} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("source %s should still exist: %v", p, err)
		}
	}
	ents, err := os.ReadDir(inbox)
	if err != nil {
		t.Fatalf("read inbox: %v", err)
	}
	if len(ents) != 0 {
		t.Errorf("inbox holds %d staged entries, want 0 (nothing copied)", len(ents))
	}
}

// TestImportSubdirStagesRewritesThroughInbox guards the staging rule: a file
// whose metadata date must be rewritten is copied through the Inbox, the
// rewrite lands on the Inbox copy, and the source is left byte-for-byte alone.
func TestImportSubdirStagesRewritesThroughInbox(t *testing.T) {
	var mu sync.Mutex
	var setPaths []string
	stubImportDates(t, func(p string) (time.Time, time.Time, bool) {
		if filepath.Base(p) == "c.jpg" {
			return zipAuditDay, zipAuditDay.Add(72 * time.Hour), true
		}
		fi, err := os.Stat(p)
		if err != nil {
			return time.Now(), time.Time{}, false
		}
		return fi.ModTime(), time.Time{}, false
	}, func(p string, _ time.Time) error {
		mu.Lock()
		setPaths = append(setPaths, p)
		mu.Unlock()
		return nil
	})

	card := t.TempDir()
	cardFile := filepath.Join(card, "c.jpg")
	writeAt(t, cardFile, "ccc", zipAuditDay)

	inbox, outbox := t.TempDir(), t.TempDir()
	v := &ImportView{}
	v.runImport(context.Background(), Config{InboxDir: inbox, OutboxDir: outbox}, []string{card}, nil, false)

	mu.Lock()
	gotPaths := append([]string(nil), setPaths...)
	mu.Unlock()
	if len(gotPaths) != 1 {
		t.Fatalf("metadata setter called %d times, want 1: %v", len(gotPaths), gotPaths)
	}
	if !strings.HasPrefix(gotPaths[0], inbox) {
		t.Errorf("rewrite applied to %q, want a path under the Inbox %q", gotPaths[0], inbox)
	}
	if gotPaths[0] == cardFile {
		t.Error("rewrite touched the source file, want only the Inbox copy")
	}
	if got, err := os.ReadFile(cardFile); err != nil || string(got) != "ccc" {
		t.Errorf("card source = %q, %v; want it unchanged", got, err)
	}
	if got, want := outboxFiles(t, outbox), []string{"2024-03-05/c.jpg"}; !slices.Equal(got, want) {
		t.Errorf("outbox files = %v, want %v", got, want)
	}
}

// TestFileEntriesKeepsSourceOnCompareError is the IMP-09 guard: a read error
// while comparing (here, an unreadable filed copy) must not be taken as
// "different" — the source is kept and the error counted.
func TestFileEntriesKeepsSourceOnCompareError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission-denied comparison does not apply to root")
	}
	stubImportDates(t, func(string) (time.Time, time.Time, bool) {
		return zipAuditDay, time.Time{}, false
	}, func(string, time.Time) error { return nil })

	outbox := t.TempDir()
	dateDir := filepath.Join(outbox, "2024-03-05")
	if err := os.MkdirAll(dateDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	filed := filepath.Join(dateDir, "IMG.jpg")
	if err := os.WriteFile(filed, []byte("xxxx"), 0o000); err != nil {
		t.Fatalf("write unreadable filed copy: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(filed, 0o644) })

	src := filepath.Join(t.TempDir(), "IMG.jpg")
	writeAt(t, src, "yyyy", zipAuditDay)

	v := &ImportView{}
	v.processBatch(context.Background(), outbox, []string{src})

	if e := v.statErrors.Load(); e != 1 {
		t.Fatalf("statErrors = %d, want 1", e)
	}
	if m := v.statMoved.Load(); m != 0 {
		t.Errorf("statMoved = %d, want 0", m)
	}
	if _, err := os.Stat(src); err != nil {
		t.Errorf("source should be kept after a compare error: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dateDir, "IMG_1.jpg")); !os.IsNotExist(err) {
		t.Errorf("no IMG_1.jpg should be filed, stat err = %v", err)
	}
}

// TestProcessBatchPairSharesSuffix is the IMP-10 guard: RAW+JPEG siblings get
// one shared collision suffix, so their base names keep matching after filing.
func TestProcessBatchPairSharesSuffix(t *testing.T) {
	stubImportDates(t, func(string) (time.Time, time.Time, bool) {
		return zipAuditDay, time.Time{}, false
	}, func(string, time.Time) error { return nil })

	t.Run("taken name advances both siblings", func(t *testing.T) {
		outbox := t.TempDir()
		dateDir := filepath.Join(outbox, "2024-03-05")
		writeAt(t, filepath.Join(dateDir, "IMG_0001.JPG"), "other", zipAuditDay)

		inbox := t.TempDir()
		raw := filepath.Join(inbox, "IMG_0001.CR2")
		jpg := filepath.Join(inbox, "IMG_0001.JPG")
		writeAt(t, raw, "raw", zipAuditDay)
		writeAt(t, jpg, "jpg", zipAuditDay)

		v := &ImportView{}
		v.processBatch(context.Background(), outbox, []string{raw, jpg})

		if got, err := os.ReadFile(filepath.Join(dateDir, "IMG_0001.JPG")); err != nil || string(got) != "other" {
			t.Errorf("existing IMG_0001.JPG = %q, %v; want it untouched", got, err)
		}
		want := []string{
			"2024-03-05/IMG_0001.JPG",
			"2024-03-05/IMG_0001_1.CR2",
			"2024-03-05/IMG_0001_1.JPG",
		}
		if got := outboxFiles(t, outbox); !slices.Equal(got, want) {
			t.Errorf("outbox files = %v, want %v", got, want)
		}
	})

	// Negative control: an empty date folder files both under their own names.
	t.Run("empty outbox keeps names", func(t *testing.T) {
		outbox := t.TempDir()
		inbox := t.TempDir()
		raw := filepath.Join(inbox, "IMG_0001.CR2")
		jpg := filepath.Join(inbox, "IMG_0001.JPG")
		writeAt(t, raw, "raw", zipAuditDay)
		writeAt(t, jpg, "jpg", zipAuditDay)

		v := &ImportView{}
		v.processBatch(context.Background(), outbox, []string{raw, jpg})

		want := []string{"2024-03-05/IMG_0001.CR2", "2024-03-05/IMG_0001.JPG"}
		if got := outboxFiles(t, outbox); !slices.Equal(got, want) {
			t.Errorf("outbox files = %v, want %v", got, want)
		}
	})
}

// TestZipBackslashNames is the IMP-12 guard: Windows-style entry names split on
// "\" for the junk filter and keep their folders, so a `DCIM\100\IMG.jpg`
// entry lands as <zip>/DCIM/100/IMG.jpg instead of failing or escaping.
func TestZipBackslashNames(t *testing.T) {
	junk := map[string]bool{
		`__MACOSX\IMG.jpg`:   true,
		`DCIM\100\._IMG.jpg`: true,
		`DCIM\100\IMG.jpg`:   false,
	}
	for name, want := range junk {
		if got := zipJunkName(name); got != want {
			t.Errorf("zipJunkName(%q) = %v, want %v", name, got, want)
		}
	}

	zipPath := filepath.Join(t.TempDir(), "win.zip")
	makeZip(t, zipPath, []zipEntry{{name: `DCIM\100\IMG.jpg`, body: "payload", modified: zipAuditDay}})
	inbox := t.TempDir()
	v := &ImportView{}
	res := v.extractZip(context.Background(), zipPath, inbox, "")
	extracted, stageDir, complete := res.files, res.stageDir, res.complete
	if !complete {
		t.Error("complete = false for a backslash-named media entry, want true")
	}
	if len(extracted) != 1 {
		t.Fatalf("extracted %d files, want 1: %v", len(extracted), extracted)
	}
	if extracted[0].name != "IMG.jpg" || filepath.Base(extracted[0].path) != "IMG.jpg" {
		t.Errorf("extracted %+v, want base name IMG.jpg", extracted[0])
	}
	if want := filepath.Join(inbox, "win"); stageDir != want {
		t.Errorf("stageDir = %q, want %q", stageDir, want)
	}
	if want := filepath.Join(inbox, "win", "DCIM", "100", "IMG.jpg"); extracted[0].path != want {
		t.Errorf("extracted to %q, want %q (entry dirs kept, IMP-15)", extracted[0].path, want)
	}
}

// TestImportSourcesProblem is the IMP-08 guard: a source that is, contains or
// sits inside the Inbox or Outbox is rejected; an unrelated sibling is fine.
func TestImportSourcesProblem(t *testing.T) {
	root := t.TempDir()
	inbox := filepath.Join(root, "inbox")
	outbox := filepath.Join(root, "outbox")
	sibling := filepath.Join(root, "sibling")
	for _, d := range []string{inbox, outbox, sibling} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	cases := []struct {
		name string
		dirs []string
		want bool
	}{
		{"source is outbox", []string{outbox}, true},
		{"source inside outbox", []string{filepath.Join(outbox, "2019")}, true},
		{"source contains inbox", []string{root}, true},
		{"source is inbox", []string{inbox}, true},
		// Negative control.
		{"unrelated sibling", []string{sibling}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := importSourcesProblem(tc.dirs, inbox, outbox)
			if (got != "") != tc.want {
				t.Errorf("importSourcesProblem(%v) = %q, wantProblem %v", tc.dirs, got, tc.want)
			}
		})
	}
}

// TestSDCardQueuedDuringRunStaysMounted is the IMP-07 guard: a card clicked
// while an import is running is mounted and queued for the next Start, and the
// run's cleanup only unmounts the mounts it started with.
func TestSDCardQueuedDuringRunStaysMounted(t *testing.T) {
	origMount, origUnmount := mountDeviceFn, unmountDeviceFn
	var unmounted []string
	mountDeviceFn = func(context.Context, string) (string, error) { return "/mnt/new", nil }
	unmountDeviceFn = func(_ context.Context, devPath string) error {
		unmounted = append(unmounted, devPath)
		return nil
	}
	t.Cleanup(func() {
		mountDeviceFn, unmountDeviceFn = origMount, origUnmount
	})

	v := NewImportView(func() {})
	v.mu.Lock()
	v.running = true
	v.Open = true
	v.mu.Unlock()

	v.handleSDDeviceClick(removableDevice{Path: "/dev/sdz1"})

	v.mu.Lock()
	mounts := append([]sdMount(nil), v.sdMounts...)
	dirs := append([]string(nil), v.importDirs...)
	v.mu.Unlock()

	if len(mounts) != 1 || mounts[0].DevicePath != "/dev/sdz1" {
		t.Errorf("sdMounts = %v, want one /dev/sdz1", mounts)
	}
	if !slices.Contains(dirs, "/mnt/new") {
		t.Errorf("importDirs = %v, want it to contain /mnt/new", dirs)
	}
	if len(unmounted) != 0 {
		t.Errorf("queued card was unmounted during the run: %v", unmounted)
	}

	// The run's cleanup owns only the mounts it started with (none here).
	mine, rest := splitMounts(mounts, nil)
	if len(mine) != 0 {
		t.Errorf("splitMounts(mounts, nil) mine = %v, want empty", mine)
	}
	if len(rest) != 1 || rest[0].DevicePath != "/dev/sdz1" {
		t.Errorf("splitMounts(mounts, nil) rest = %v, want the queued mount", rest)
	}

	// Negative control: everything owned means nothing is left behind.
	mineAll, restAll := splitMounts(mounts, mounts)
	if !slices.Equal(mineAll, mounts) || len(restAll) != 0 {
		t.Errorf("splitMounts(mounts, mounts) = %v, %v; want all in mine", mineAll, restAll)
	}
}
