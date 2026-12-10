package ui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dns/photo-viewer/internal/cache"
	"github.com/dns/photo-viewer/internal/format"
	"github.com/dns/photo-viewer/internal/fsutil"
)

// libraryOf builds an ImportView.LibraryTwins stub from explicit paths: for a
// size query it returns every path whose on-disk size matches.
func libraryOf(paths ...string) func(string, int64) []cache.SizedPath {
	return libraryOfRows(nil, paths...)
}

// libraryOfRows is libraryOf with explicit sizes for rows that need not exist
// on disk: a path listed in sizes is returned at that size even when os.Stat
// fails, modelling a stale index row.
func libraryOfRows(sizes map[string]int64, paths ...string) func(string, int64) []cache.SizedPath {
	return func(_ string, size int64) []cache.SizedPath {
		var out []cache.SizedPath
		for _, p := range paths {
			sz, ok := sizes[p]
			if !ok {
				if fi, err := os.Stat(p); err == nil {
					sz, ok = fi.Size(), true
				}
			}
			if ok && sz == size {
				out = append(out, cache.SizedPath{Path: p})
			}
		}
		return out
	}
}

// stubFreeSpace fakes the free/total bytes of every filesystem for one test.
func stubFreeSpace(t *testing.T, avail, total uint64) {
	t.Helper()
	orig := freeSpaceFn
	freeSpaceFn = func(string) (uint64, uint64, error) { return avail, total, nil }
	t.Cleanup(func() { freeSpaceFn = orig })
}

// writeBytesAt writes content to path (creating parents) and stamps its mtime.
func writeBytesAt(t *testing.T, path string, content []byte, when time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	if err := os.Chtimes(path, when, when); err != nil {
		t.Fatalf("chtimes %s: %v", path, err)
	}
}

// countSameContent wraps sameContentFn with a call counter for one test.
func countSameContent(t *testing.T) *atomic.Int64 {
	t.Helper()
	var calls atomic.Int64
	orig := sameContentFn
	sameContentFn = func(a, b string) (bool, error) {
		calls.Add(1)
		return orig(a, b)
	}
	t.Cleanup(func() { sameContentFn = orig })
	return &calls
}

// TestImportSkipsTwinElsewhereInLibrary is the IMP-21 guard: a card file
// identical to one already filed anywhere in the library is skipped, whether
// the source is kept or deleted. Negative controls: a same-size different file,
// a stale library row whose file is gone, and a source that is itself the
// library file.
func TestImportSkipsTwinElsewhereInLibrary(t *testing.T) {
	mtimeProber(t)
	d4 := time.Date(2024, 3, 4, 12, 0, 0, 0, time.Local)
	d5 := time.Date(2024, 3, 5, 12, 0, 0, 0, time.Local)

	for _, tc := range []struct {
		name      string
		deleteSrc bool
	}{
		{"keep source", false},
		{"delete source", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outbox := t.TempDir()
			lib := filepath.Join(outbox, "2024-03-05", "v.jpg")
			writeAt(t, lib, "same-bytes", d5)

			card := t.TempDir()
			src := filepath.Join(card, "DCIM", "v.jpg")
			writeAt(t, src, "same-bytes", d4)

			v := &ImportView{LibraryTwins: libraryOf(lib)}
			v.runImport(context.Background(), Config{InboxDir: t.TempDir(), OutboxDir: outbox}, []string{card}, nil, tc.deleteSrc)

			if got, want := outboxFiles(t, outbox), []string{"2024-03-05/v.jpg"}; !slices.Equal(got, want) {
				t.Errorf("outbox = %v, want %v", got, want)
			}
			if m, s := v.statMoved.Load(), v.statSkipped.Load(); m != 0 || s != 1 {
				t.Errorf("moved=%d skipped=%d, want 0 and 1", m, s)
			}
			_, err := os.Stat(src)
			if tc.deleteSrc {
				if !os.IsNotExist(err) {
					t.Errorf("source still present with delete source: %v", err)
				}
			} else if err != nil {
				t.Errorf("source removed with keep source: %v", err)
			}
		})
	}

	// Negative control (a): same size, different bytes → filed.
	t.Run("different bytes are filed", func(t *testing.T) {
		outbox := t.TempDir()
		lib := filepath.Join(outbox, "2024-03-05", "v.jpg")
		writeAt(t, lib, "same-bytes", d5)

		card := t.TempDir()
		src := filepath.Join(card, "DCIM", "v.jpg")
		writeAt(t, src, "same-bytez", d4)

		v := &ImportView{LibraryTwins: libraryOf(lib)}
		v.runImport(context.Background(), Config{InboxDir: t.TempDir(), OutboxDir: outbox}, []string{card}, nil, false)

		if got := outboxFiles(t, outbox); !slices.Contains(got, "2024-03-04/v.jpg") {
			t.Errorf("outbox = %v, want 2024-03-04/v.jpg filed", got)
		}
		if m := v.statMoved.Load(); m != 1 {
			t.Errorf("moved = %d, want 1", m)
		}
	})

	// Negative control (b): the only library row is stale (its file is gone),
	// so the source is filed rather than skipped.
	t.Run("stale library row files the source", func(t *testing.T) {
		outbox := t.TempDir()
		stale := filepath.Join(outbox, "2024-03-01", "v.jpg") // never created
		size := int64(len("same-bytes"))

		card := t.TempDir()
		src := filepath.Join(card, "DCIM", "v.jpg")
		writeAt(t, src, "same-bytes", d4)

		v := &ImportView{LibraryTwins: libraryOfRows(map[string]int64{stale: size}, stale)}
		v.runImport(context.Background(), Config{InboxDir: t.TempDir(), OutboxDir: outbox}, []string{card}, nil, false)

		if got := outboxFiles(t, outbox); !slices.Contains(got, "2024-03-04/v.jpg") {
			t.Errorf("outbox = %v, want the source filed", got)
		}
		if m := v.statMoved.Load(); m != 1 {
			t.Errorf("moved = %d, want 1", m)
		}
	})

	// (c) The source is itself an indexed library file (an import folder
	// inside the library) with an identical copy elsewhere in the library: it
	// is skipped and never removed, even with Delete source (safety rule 1).
	t.Run("indexed source with a library twin", func(t *testing.T) {
		lib := t.TempDir()
		old := filepath.Join(lib, "Old", "v.jpg")
		other := filepath.Join(lib, "Other", "v.jpg")
		writeAt(t, old, "same-bytes", d4)
		writeAt(t, other, "same-bytes", d4)
		outbox := filepath.Join(lib, "Imported")
		if err := os.MkdirAll(outbox, 0o755); err != nil {
			t.Fatal(err)
		}

		v := &ImportView{LibraryTwins: libraryOf(old, other)}
		v.runImport(context.Background(), Config{InboxDir: t.TempDir(), OutboxDir: outbox}, []string{filepath.Join(lib, "Old")}, nil, true)

		if _, err := os.Stat(old); err != nil {
			t.Errorf("library file removed: %v", err)
		}
		if m, s := v.statMoved.Load(), v.statSkipped.Load(); m != 0 || s != 1 {
			t.Errorf("moved=%d skipped=%d, want 0 and 1", m, s)
		}
		if files := outboxFiles(t, outbox); len(files) != 0 {
			t.Errorf("outbox = %v, want nothing filed", files)
		}
	})

	// (d) Negative control for (c): an indexed source whose only row is its
	// own is not its own twin, so it is filed like any other source.
	t.Run("indexed source without a twin", func(t *testing.T) {
		lib := t.TempDir()
		old := filepath.Join(lib, "Old", "v.jpg")
		writeAt(t, old, "same-bytes", d4)
		outbox := filepath.Join(lib, "Imported")
		if err := os.MkdirAll(outbox, 0o755); err != nil {
			t.Fatal(err)
		}

		v := &ImportView{LibraryTwins: libraryOf(old)}
		v.runImport(context.Background(), Config{InboxDir: t.TempDir(), OutboxDir: outbox}, []string{filepath.Join(lib, "Old")}, nil, true)

		if got := outboxFiles(t, outbox); !slices.Equal(got, []string{"2024-03-04/v.jpg"}) {
			t.Errorf("outbox = %v, want [2024-03-04/v.jpg]", got)
		}
		if m := v.statMoved.Load(); m != 1 {
			t.Errorf("moved = %d, want 1", m)
		}
	})
}

// TestQuickTwinRuleSkipsFullRead is the OPT-11 guard: with the source kept and
// the same name, size, mtime and quick hash, a twin is recognised without a
// full byte read. Each negative control forces the full read (delete source,
// mtime drift, verify-duplicates), and a mid-file difference must file a copy.
func TestQuickTwinRuleSkipsFullRead(t *testing.T) {
	mtimeProber(t)
	d5 := time.Date(2024, 3, 5, 12, 0, 0, 0, time.Local)
	content := bytes.Repeat([]byte("0123456789abcdef"), 200000/16)

	fixture := func(t *testing.T) (card, outbox, src string) {
		t.Helper()
		outbox = t.TempDir()
		writeBytesAt(t, filepath.Join(outbox, "2024-03-05", "big.jpg"), content, d5)
		card = t.TempDir()
		src = filepath.Join(card, "DCIM", "big.jpg")
		writeBytesAt(t, src, content, d5)
		return card, outbox, src
	}
	run := func(t *testing.T, card, outbox string, deleteSrc bool, cfg Config) *ImportView {
		t.Helper()
		cfg.InboxDir, cfg.OutboxDir = t.TempDir(), outbox
		v := &ImportView{}
		v.runImport(context.Background(), cfg, []string{card}, nil, deleteSrc)
		return v
	}

	t.Run("keep source takes the quick path", func(t *testing.T) {
		card, outbox, src := fixture(t)
		calls := countSameContent(t)
		v := run(t, card, outbox, false, Config{})
		if m, s := v.statMoved.Load(), v.statSkipped.Load(); m != 0 || s != 1 {
			t.Errorf("moved=%d skipped=%d, want 0 and 1", m, s)
		}
		if got := calls.Load(); got != 0 {
			t.Errorf("sameContentFn called %d times, want 0 (quick hash alone)", got)
		}
		if _, err := os.Stat(src); err != nil {
			t.Errorf("source removed with keep source: %v", err)
		}
	})

	// Negative control: delete source never trusts the quick hash.
	t.Run("delete source reads fully", func(t *testing.T) {
		card, outbox, _ := fixture(t)
		calls := countSameContent(t)
		v := run(t, card, outbox, true, Config{})
		if s := v.statSkipped.Load(); s != 1 {
			t.Errorf("skipped = %d, want 1", s)
		}
		if got := calls.Load(); got < 1 {
			t.Errorf("sameContentFn called %d times, want at least 1", got)
		}
	})

	// Negative control: an mtime 10 s off (still the same day) defeats the
	// quick rule.
	t.Run("mtime drift reads fully", func(t *testing.T) {
		card, outbox, src := fixture(t)
		if err := os.Chtimes(src, d5.Add(10*time.Second), d5.Add(10*time.Second)); err != nil {
			t.Fatal(err)
		}
		calls := countSameContent(t)
		v := run(t, card, outbox, false, Config{})
		if s := v.statSkipped.Load(); s != 1 {
			t.Errorf("skipped = %d, want 1", s)
		}
		if got := calls.Load(); got < 1 {
			t.Errorf("sameContentFn called %d times, want at least 1", got)
		}
	})

	// Negative control: verify-duplicates always compares bytes.
	t.Run("verify duplicates reads fully", func(t *testing.T) {
		card, outbox, _ := fixture(t)
		calls := countSameContent(t)
		v := run(t, card, outbox, false, Config{ImportVerifyDuplicates: true})
		if s := v.statSkipped.Load(); s != 1 {
			t.Errorf("skipped = %d, want 1", s)
		}
		if got := calls.Load(); got < 1 {
			t.Errorf("sameContentFn called %d times, want at least 1", got)
		}
	})

	// Negative control: a byte in the middle differs, so the copy is filed.
	t.Run("middle byte difference files a copy", func(t *testing.T) {
		card, outbox, src := fixture(t)
		altered := append([]byte(nil), content...)
		altered[100000] ^= 0xff
		writeBytesAt(t, src, altered, d5)

		v := run(t, card, outbox, true, Config{})
		if m := v.statMoved.Load(); m != 1 {
			t.Errorf("moved = %d, want 1", m)
		}
		want := []string{"2024-03-05/big.jpg", "2024-03-05/big_1.jpg"}
		if got := outboxFiles(t, outbox); !slices.Equal(got, want) {
			t.Errorf("outbox = %v, want %v", got, want)
		}
	})
}

// TestZipRefusedWhenDiskFull is the IMP-23 guard for ZIPs: when the staging
// filesystem cannot hold the archive's media, nothing is extracted, the ZIP is
// kept and the error is counted. The negative control has room and files.
func TestZipRefusedWhenDiskFull(t *testing.T) {
	mtimeProber(t)

	t.Run("no room", func(t *testing.T) {
		stubFreeSpace(t, 1<<20, 1<<40)
		zipPath := filepath.Join(t.TempDir(), "a.zip")
		makeZip(t, zipPath, []zipEntry{{name: "IMG_1.jpg", body: "x", modified: zipAuditDay}})
		inbox, outbox := t.TempDir(), t.TempDir()

		v := &ImportView{}
		v.runImport(context.Background(), Config{InboxDir: inbox, OutboxDir: outbox}, nil, []string{zipPath}, true)

		if e := v.statErrors.Load(); e != 1 {
			t.Errorf("errors = %d, want 1", e)
		}
		if _, err := os.Stat(zipPath); err != nil {
			t.Errorf("ZIP removed on a full disk: %v", err)
		}
		if files := outboxFiles(t, outbox); len(files) != 0 {
			t.Errorf("outbox = %v, want nothing filed", files)
		}
		if files := outboxFiles(t, inbox); len(files) != 0 {
			t.Errorf("inbox = %v, want nothing extracted", files)
		}
	})

	// Negative control: enough room files the entry.
	t.Run("room to extract", func(t *testing.T) {
		stubFreeSpace(t, 1<<50, 1<<50)
		zipPath := filepath.Join(t.TempDir(), "a.zip")
		makeZip(t, zipPath, []zipEntry{{name: "IMG_1.jpg", body: "x", modified: zipAuditDay}})
		inbox, outbox := t.TempDir(), t.TempDir()

		v := &ImportView{}
		v.runImport(context.Background(), Config{InboxDir: inbox, OutboxDir: outbox}, nil, []string{zipPath}, true)

		if got, want := outboxFiles(t, outbox), []string{"2024-03-05/IMG_1.jpg"}; !slices.Equal(got, want) {
			t.Errorf("outbox = %v, want %v", got, want)
		}
	})
}

// TestFolderCopyRefusedWhenDiskFull is the IMP-23 guard for kept sources: a
// copy that cannot fit is refused before anything is written, the source stays
// and the error is counted.
func TestFolderCopyRefusedWhenDiskFull(t *testing.T) {
	mtimeProber(t)
	stubFreeSpace(t, 1<<20, 1<<40)
	d5 := time.Date(2024, 3, 5, 12, 0, 0, 0, time.Local)

	card := t.TempDir()
	src := filepath.Join(card, "a.jpg")
	writeAt(t, src, "a", d5)
	outbox := t.TempDir()

	v := &ImportView{}
	v.runImport(context.Background(), Config{InboxDir: t.TempDir(), OutboxDir: outbox}, []string{card}, nil, false)

	if e := v.statErrors.Load(); e != 1 {
		t.Errorf("errors = %d, want 1", e)
	}
	if files := outboxFiles(t, outbox); len(files) != 0 {
		t.Errorf("outbox = %v, want nothing filed", files)
	}
	if _, err := os.Stat(src); err != nil {
		t.Errorf("source removed: %v", err)
	}
}

// importLog returns the lines the import has appended but not yet drained.
func importLog(v *ImportView) string {
	v.log.mu.Lock()
	defer v.log.mu.Unlock()
	return strings.Join(v.log.pending, "\n")
}

// TestPreflightSpaceRefuses is the IMP-23 up-front guard: before anything is
// written, a run whose source cannot fit on the Outbox's filesystem is refused
// whole — one error, nothing filed, the source kept and still listed so Start
// retries once there is room. Negative control: with room the same run files
// its file and refuses nothing.
func TestPreflightSpaceRefuses(t *testing.T) {
	mtimeProber(t)
	d5 := time.Date(2024, 3, 5, 12, 0, 0, 0, time.Local)

	t.Run("no room", func(t *testing.T) {
		stubFreeSpace(t, 1<<20, 1<<40)
		card := t.TempDir()
		src := filepath.Join(card, "a.jpg")
		writeAt(t, src, "a", d5)
		outbox := t.TempDir()

		v := &ImportView{}
		retry := v.runImport(context.Background(), Config{InboxDir: t.TempDir(), OutboxDir: outbox}, []string{card}, nil, false)

		if log := importLog(v); !strings.Contains(log, "Not enough space") {
			t.Errorf("log = %q, want a Not-enough-space refusal", log)
		}
		if e := v.statErrors.Load(); e != 1 {
			t.Errorf("errors = %d, want 1", e)
		}
		if files := outboxFiles(t, outbox); len(files) != 0 {
			t.Errorf("outbox = %v, want nothing filed", files)
		}
		if _, err := os.Stat(src); err != nil {
			t.Errorf("source removed on a refused import: %v", err)
		}
		if want := []string{card}; !slices.Equal(retry, want) {
			t.Errorf("retry = %v, want %v (kept for the next Start)", retry, want)
		}
	})

	// Negative control: enough room files the file and refuses nothing.
	t.Run("room", func(t *testing.T) {
		stubFreeSpace(t, 1<<50, 1<<50)
		card := t.TempDir()
		src := filepath.Join(card, "a.jpg")
		writeAt(t, src, "a", d5)
		outbox := t.TempDir()

		v := &ImportView{}
		v.runImport(context.Background(), Config{InboxDir: t.TempDir(), OutboxDir: outbox}, []string{card}, nil, false)

		if log := importLog(v); strings.Contains(log, "Not enough space") {
			t.Errorf("log = %q, want no refusal with room", log)
		}
		if got := outboxFiles(t, outbox); len(got) != 1 {
			t.Errorf("outbox = %v, want 1 file", got)
		}
	})
}

// TestSpaceLine is the dialog's Outbox free-space line (IMP-23): free, total,
// usable and the reserve the guard keeps, with the negative controls of an
// unreadable filesystem (no line) and free space below the reserve (nothing
// usable, never an underflow).
func TestSpaceLine(t *testing.T) {
	stubFreeSpace(t, 10<<30, 100<<30)
	line := spaceLine("x")
	for _, want := range []string{
		format.Bytes(10 << 30),
		format.Bytes(100 << 30),
		format.Bytes(8 << 30), // 10 GiB minus the 2 GiB reserve (total/50)
		format.Bytes(2 << 30),
	} {
		if !strings.Contains(line, want) {
			t.Errorf("spaceLine = %q, want it to contain %q", line, want)
		}
	}

	t.Run("unreadable", func(t *testing.T) {
		orig := freeSpaceFn
		freeSpaceFn = func(string) (uint64, uint64, error) { return 0, 0, errors.New("x") }
		t.Cleanup(func() { freeSpaceFn = orig })
		if got := spaceLine("x"); got != "" {
			t.Errorf("spaceLine = %q, want \"\" when the free space cannot be read", got)
		}
	})

	t.Run("below reserve", func(t *testing.T) {
		stubFreeSpace(t, 1<<20, 1<<40)
		if got, want := spaceLine("x"), format.Bytes(0)+" usable"; !strings.Contains(got, want) {
			t.Errorf("spaceLine = %q, want it to contain %q", got, want)
		}
	})
}

// TestInboxFiledPerFolder is the OPT-12 guard: the Inbox is filed one folder
// at a time, so a cancel stops between folders and never leaves half a folder
// filed. Negative control: a RAW+JPEG pair in one folder moves together.
func TestInboxFiledPerFolder(t *testing.T) {
	mtimeProber(t)
	d5 := time.Date(2024, 3, 5, 12, 0, 0, 0, time.Local)

	inbox := t.TempDir()
	for i := range 5 {
		for j := range 10 {
			writeAt(t, filepath.Join(inbox, fmt.Sprintf("f%d", i), fmt.Sprintf("n%d.jpg", j)),
				fmt.Sprintf("f%d-%d", i, j), d5)
		}
	}

	var calls atomic.Int64
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stubImportDates(t, func(p string) (time.Time, time.Time, bool) {
		if calls.Add(1) == 45 {
			cancel()
		}
		fi, err := os.Stat(p)
		if err != nil {
			return time.Now(), time.Time{}, false
		}
		return fi.ModTime(), time.Time{}, false
	}, func(string, time.Time) error { return nil })

	outbox := t.TempDir()
	v := &ImportView{}
	v.runImport(ctx, Config{InboxDir: inbox, OutboxDir: outbox}, nil, nil, false)

	files := outboxFiles(t, outbox)
	if len(files) < 30 || len(files)%10 != 0 {
		t.Errorf("filed %d files, want a whole number of folders (multiple of 10) and at least 30", len(files))
	}
}

// TestInboxPairStaysTogether is the negative control for TestInboxFiledPerFolder
// (and a foldDates guard): a RAW+JPEG pair shares its oldest date, so the JPEG
// follows the RAW into the earlier day's folder.
func TestInboxPairStaysTogether(t *testing.T) {
	mtimeProber(t)
	d4 := time.Date(2024, 3, 4, 12, 0, 0, 0, time.Local)
	d5 := time.Date(2024, 3, 5, 12, 0, 0, 0, time.Local)

	inbox := t.TempDir()
	writeAt(t, filepath.Join(inbox, "d", "IMG_1.CR2"), "raw", d4)
	writeAt(t, filepath.Join(inbox, "d", "IMG_1.jpg"), "jpg", d5)
	outbox := t.TempDir()

	v := &ImportView{}
	v.runImport(context.Background(), Config{InboxDir: inbox, OutboxDir: outbox}, nil, nil, false)

	want := []string{"2024-03-04/IMG_1.CR2", "2024-03-04/IMG_1.jpg"}
	if got := outboxFiles(t, outbox); !slices.Equal(got, want) {
		t.Errorf("outbox = %v, want %v", got, want)
	}
}

// TestTakeoutZipRemembered is the IMP-24 guard: a Takeout ZIP with non-media
// sidecars is remembered after a keep-source import, so the next keep run skips
// it without extracting. Negative controls: delete-source runs never delete a
// ZIP holding non-media entries and still skip its already-filed media.
func TestTakeoutZipRemembered(t *testing.T) {
	mtimeProber(t)
	withZipMemory(t)

	zipPath := filepath.Join(t.TempDir(), "takeout.zip")
	makeZip(t, zipPath, []zipEntry{
		{name: "Takeout/IMG_1.jpg", body: "p", modified: zipAuditDay},
		{name: "Takeout/IMG_1.jpg.json", body: "{}", modified: zipAuditDay},
	})
	inbox, outbox := t.TempDir(), t.TempDir()
	cfg := Config{InboxDir: inbox, OutboxDir: outbox}

	v := &ImportView{}
	v.runImport(context.Background(), cfg, nil, []string{zipPath}, false)
	if m := v.statMoved.Load(); m != 1 {
		t.Fatalf("first run moved %d, want 1", m)
	}

	v2 := &ImportView{}
	v2.runImport(context.Background(), cfg, nil, []string{zipPath}, false)
	if m, s := v2.statMoved.Load(), v2.statSkipped.Load(); m != 0 || s != 1 {
		t.Errorf("second run moved=%d skipped=%d, want 0 and 1 (the remembered ZIP)", m, s)
	}
	v2.log.drain()
	if slices.ContainsFunc(v2.log.lines(), func(l string) bool { return strings.Contains(l, "Extracting") }) {
		t.Error("the remembered ZIP was extracted again")
	}

	// Negative controls: delete-source runs cannot delete a ZIP that still
	// holds non-media entries, and each skips its already-filed media.
	for run := 1; run <= 2; run++ {
		vd := &ImportView{}
		vd.runImport(context.Background(), cfg, nil, []string{zipPath}, true)
		if s := vd.statSkipped.Load(); s != 1 {
			t.Errorf("delete-source run %d skipped %d, want 1 (the filed entry)", run, s)
		}
		if _, err := os.Stat(zipPath); err != nil {
			t.Errorf("delete-source run %d removed the Takeout ZIP: %v", run, err)
		}
	}
}

// TestZipMemoryPerOutbox is the IMP-25 guard: the imported-ZIP memory is keyed
// by Outbox, so the same ZIP is imported once per library. Negative control: a
// second import into the same Outbox is skipped.
func TestZipMemoryPerOutbox(t *testing.T) {
	mtimeProber(t)
	withZipMemory(t)

	zipPath := filepath.Join(t.TempDir(), "takeout.zip")
	makeZip(t, zipPath, []zipEntry{{name: "a/IMG_1.jpg", body: "p", modified: zipAuditDay}})
	inbox := t.TempDir()
	outboxA, outboxB := t.TempDir(), t.TempDir()

	v := &ImportView{}
	v.runImport(context.Background(), Config{InboxDir: inbox, OutboxDir: outboxA}, nil, []string{zipPath}, false)
	if m := v.statMoved.Load(); m != 1 {
		t.Fatalf("first Outbox moved %d, want 1", m)
	}

	v2 := &ImportView{}
	v2.runImport(context.Background(), Config{InboxDir: inbox, OutboxDir: outboxB}, nil, []string{zipPath}, false)
	if m := v2.statMoved.Load(); m != 1 {
		t.Errorf("second Outbox moved %d, want 1 (separate memory)", m)
	}
	if got, want := outboxFiles(t, outboxB), []string{"2024-03-05/IMG_1.jpg"}; !slices.Equal(got, want) {
		t.Errorf("outbox B = %v, want %v", got, want)
	}

	// Negative control: the same Outbox is skipped.
	before := outboxFiles(t, outboxA)
	v3 := &ImportView{}
	v3.runImport(context.Background(), Config{InboxDir: inbox, OutboxDir: outboxA}, nil, []string{zipPath}, false)
	if m, s := v3.statMoved.Load(), v3.statSkipped.Load(); m != 0 || s != 1 {
		t.Errorf("repeat into Outbox A moved=%d skipped=%d, want 0 and 1", m, s)
	}
	if after := outboxFiles(t, outboxA); !slices.Equal(after, before) {
		t.Errorf("Outbox A = %v, want unchanged %v", after, before)
	}
}

// TestZipEntryComparedBeforeExtract is the OPT-13 guard: an entry identical to
// a library file is compared straight from the archive and never written, so
// the fully-accounted ZIP is deleted and the Inbox stays empty. Negative
// control: same size, different bytes → extracted and filed as a copy.
func TestZipEntryComparedBeforeExtract(t *testing.T) {
	mtimeProber(t)
	d5 := time.Date(2024, 3, 5, 12, 0, 0, 0, time.Local)

	fixture := func(t *testing.T, zipBody string) (zipPath, inbox, outbox string, v *ImportView) {
		t.Helper()
		outbox = t.TempDir()
		library := filepath.Join(outbox, "2024-03-05", "IMG_1.jpg")
		writeAt(t, library, "payload", d5)
		zipPath = filepath.Join(t.TempDir(), "lib.zip")
		makeZip(t, zipPath, []zipEntry{{name: "IMG_1.jpg", body: zipBody, modified: zipAuditDay}})
		inbox = t.TempDir()
		v = &ImportView{LibraryTwins: libraryOf(library)}
		return zipPath, inbox, outbox, v
	}

	t.Run("identical entry is never extracted", func(t *testing.T) {
		zipPath, inbox, outbox, v := fixture(t, "payload")
		v.runImport(context.Background(), Config{InboxDir: inbox, OutboxDir: outbox}, nil, []string{zipPath}, true)

		if m, s := v.statMoved.Load(), v.statSkipped.Load(); m != 0 || s != 1 {
			t.Errorf("moved=%d skipped=%d, want 0 and 1", m, s)
		}
		if _, err := os.Stat(zipPath); !os.IsNotExist(err) {
			t.Errorf("ZIP not deleted although every entry was accounted for: %v", err)
		}
		if files := outboxFiles(t, inbox); len(files) != 0 {
			t.Errorf("inbox holds %v, want nothing written", files)
		}
		// The entry was matched in the archive, not after extraction.
		v.log.drain()
		if !slices.ContainsFunc(v.log.lines(), func(l string) bool { return strings.Contains(l, "Extracted 0 media files") }) {
			t.Errorf("the identical entry was extracted; log: %v", v.log.lines())
		}
	})

	// Negative control: a same-size entry with different bytes is extracted
	// and filed under a collision suffix.
	t.Run("different bytes are extracted and filed", func(t *testing.T) {
		zipPath, inbox, outbox, v := fixture(t, "payloaX")
		v.runImport(context.Background(), Config{InboxDir: inbox, OutboxDir: outbox}, nil, []string{zipPath}, true)

		if m := v.statMoved.Load(); m != 1 {
			t.Errorf("moved = %d, want 1", m)
		}
		if got := outboxFiles(t, outbox); !slices.Contains(got, "2024-03-05/IMG_1_1.jpg") {
			t.Errorf("outbox = %v, want 2024-03-05/IMG_1_1.jpg", got)
		}
	})
}

// TestOnFiledDuringImport is the OPT-14 guard: a running import flushes what it
// filed between folders, and the dates map carries the capture date the import
// read. Negative control: a file whose mtime is older than its metadata date is
// filed but deliberately left out of the dates map.
func TestOnFiledDuringImport(t *testing.T) {
	origFlush := indexFlushEvery
	indexFlushEvery = 0
	t.Cleanup(func() { indexFlushEvery = origFlush })
	mtimeProber(t)
	d4 := time.Date(2024, 3, 4, 12, 0, 0, 0, time.Local)
	d5 := time.Date(2024, 3, 5, 12, 0, 0, 0, time.Local)

	type call struct {
		dirs  []string
		dates map[string]time.Time
		final bool
	}

	card := t.TempDir()
	srcA := filepath.Join(card, "s1", "a.jpg")
	writeAt(t, srcA, "a", d4)
	writeAt(t, filepath.Join(card, "s2", "b.jpg"), "b", d5)

	var mu sync.Mutex
	var calls []call
	outbox := t.TempDir()
	v := &ImportView{}
	v.OnFiled = func(_ string, dirs []string, dates map[string]time.Time, final bool) {
		mu.Lock()
		calls = append(calls, call{slices.Clone(dirs), maps.Clone(dates), final})
		mu.Unlock()
	}
	v.runImport(context.Background(), Config{InboxDir: t.TempDir(), OutboxDir: outbox}, []string{card}, nil, false)

	mu.Lock()
	got := append([]call(nil), calls...)
	mu.Unlock()

	nonFinal := 0
	union := map[string]time.Time{}
	for _, c := range got {
		if c.final {
			continue
		}
		nonFinal++
		for p, t := range c.dates {
			union[p] = t
		}
	}
	if nonFinal < 2 {
		t.Fatalf("OnFiled ran %d non-final times, want at least 2 (one per folder)", nonFinal)
	}
	dest := filepath.Join(outbox, "2024-03-04", "a.jpg")
	at, ok := union[dest]
	if !ok {
		t.Fatalf("dates union lacks %s: %v", dest, union)
	}
	fi, err := os.Stat(srcA)
	if err != nil {
		t.Fatalf("stat source: %v", err)
	}
	if !at.Equal(fi.ModTime()) {
		t.Errorf("date for %s = %v, want the source mtime %v", dest, at, fi.ModTime())
	}

	// Negative control: an mtimeOlder file is filed but its date is not cached.
	t.Run("mtimeOlder file is not dated", func(t *testing.T) {
		stubImportDates(t, func(p string) (time.Time, time.Time, bool) {
			if filepath.Base(p) == "f.jpg" {
				return d4, d5, true
			}
			fi, err := os.Stat(p)
			if err != nil {
				return time.Now(), time.Time{}, false
			}
			return fi.ModTime(), time.Time{}, false
		}, func(string, time.Time) error { return nil })

		card := t.TempDir()
		writeAt(t, filepath.Join(card, "fix", "f.jpg"), "f", d5)
		outbox := t.TempDir()
		var mu2 sync.Mutex
		var mapsSeen []map[string]time.Time
		v := &ImportView{}
		v.OnFiled = func(_ string, _ []string, dates map[string]time.Time, _ bool) {
			mu2.Lock()
			mapsSeen = append(mapsSeen, maps.Clone(dates))
			mu2.Unlock()
		}
		v.runImport(context.Background(), Config{InboxDir: t.TempDir(), OutboxDir: outbox}, []string{card}, nil, false)

		dest := filepath.Join(outbox, "2024-03-04", "f.jpg")
		if _, err := os.Stat(dest); err != nil {
			t.Fatalf("mtimeOlder file was not filed: %v", err)
		}
		mu2.Lock()
		defer mu2.Unlock()
		if len(mapsSeen) == 0 {
			t.Fatal("OnFiled never ran")
		}
		for _, m := range mapsSeen {
			if _, ok := m[dest]; ok {
				t.Errorf("dates map must omit %s (its date needs a rewrite)", dest)
			}
		}
	})
}

// TestCopyVerifiedBeforeSourceDeleted is the SAFE-01 guard: a cross-device copy
// is re-read before its source is unlinked. Negative controls: a good copy
// moves, and skip-copy-verify bypasses the check entirely.
func TestCopyVerifiedBeforeSourceDeleted(t *testing.T) {
	mtimeProber(t)
	d5 := time.Date(2024, 3, 5, 12, 0, 0, 0, time.Local)

	// newSrc returns a source directory on another filesystem, or skips.
	newSrc := func(t *testing.T, outbox string) string {
		t.Helper()
		dir, err := os.MkdirTemp("/dev/shm", "pv-safe-")
		if err != nil {
			t.Skip("no /dev/shm:", err)
		}
		t.Cleanup(func() { os.RemoveAll(dir) })
		if fsutil.SameDevice(dir, outbox) {
			t.Skip("/dev/shm shares the temp dir's filesystem")
		}
		return dir
	}

	t.Run("failed verification keeps the source", func(t *testing.T) {
		outbox := t.TempDir()
		src := newSrc(t, outbox)
		file := filepath.Join(src, "a.jpg")
		writeAt(t, file, "abc", d5)

		orig := verifyCopyFn
		verifyCopyFn = func(string, []byte) error { return fsutil.ErrCopyMismatch }
		t.Cleanup(func() { verifyCopyFn = orig })

		v := &ImportView{}
		v.runImport(context.Background(), Config{InboxDir: t.TempDir(), OutboxDir: outbox}, []string{src}, nil, true)

		if e := v.statErrors.Load(); e != 1 {
			t.Errorf("errors = %d, want 1", e)
		}
		if _, err := os.Stat(file); err != nil {
			t.Errorf("source removed after a failed copy verification: %v", err)
		}
		if files := outboxFiles(t, outbox); len(files) != 0 {
			t.Errorf("outbox = %v, want the bad copy removed", files)
		}
	})

	// Negative control: the real verifier lets a good copy through.
	t.Run("verified copy moves the source", func(t *testing.T) {
		outbox := t.TempDir()
		src := newSrc(t, outbox)
		file := filepath.Join(src, "a.jpg")
		writeAt(t, file, "abc", d5)

		v := &ImportView{}
		v.runImport(context.Background(), Config{InboxDir: t.TempDir(), OutboxDir: outbox}, []string{src}, nil, true)

		if m := v.statMoved.Load(); m != 1 {
			t.Errorf("moved = %d, want 1", m)
		}
		if _, err := os.Stat(file); !os.IsNotExist(err) {
			t.Errorf("source still present after a verified move: %v", err)
		}
		if got := outboxFiles(t, outbox); !slices.Contains(got, "2024-03-05/a.jpg") {
			t.Errorf("outbox = %v, want 2024-03-05/a.jpg", got)
		}
	})

	// Negative control: ImportSkipCopyVerify skips the re-read.
	t.Run("skip copy verify", func(t *testing.T) {
		outbox := t.TempDir()
		src := newSrc(t, outbox)
		file := filepath.Join(src, "a.jpg")
		writeAt(t, file, "abc", d5)

		var calls atomic.Int64
		orig := verifyCopyFn
		verifyCopyFn = func(string, []byte) error {
			calls.Add(1)
			return nil
		}
		t.Cleanup(func() { verifyCopyFn = orig })

		v := &ImportView{}
		v.runImport(context.Background(), Config{InboxDir: t.TempDir(), OutboxDir: outbox, ImportSkipCopyVerify: true}, []string{src}, nil, true)

		if got := calls.Load(); got != 0 {
			t.Errorf("verifyCopyFn called %d times, want 0 with ImportSkipCopyVerify", got)
		}
		if m := v.statMoved.Load(); m != 1 {
			t.Errorf("moved = %d, want 1", m)
		}
		if _, err := os.Stat(file); !os.IsNotExist(err) {
			t.Errorf("source still present after the move: %v", err)
		}
	})
}
