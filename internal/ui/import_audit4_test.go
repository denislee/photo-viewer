package ui

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dns/photo-viewer/internal/cache"
)

// TestZipHiddenMediaKeepsZip is the IM-1 guard: a phone-backup ZIP holding a
// photo in a hidden folder (Android's Pictures/.private/) must be kept with
// Delete source on — import never extracts hidden entries, so the archive is
// that photo's only copy. Negative control: OS metadata (__MACOSX/, ._*,
// .DS_Store, Thumbs.db) does not keep a fully imported ZIP.
func TestZipHiddenMediaKeepsZip(t *testing.T) {
	mtimeProber(t)
	run := func(t *testing.T, entries []zipEntry) (zipPath, outbox string, v *ImportView) {
		t.Helper()
		zipPath = filepath.Join(t.TempDir(), "backup.zip")
		makeZip(t, zipPath, entries)
		inbox, outbox := t.TempDir(), t.TempDir()
		v = &ImportView{}
		v.runImport(context.Background(), Config{InboxDir: inbox, OutboxDir: outbox}, nil, []string{zipPath}, true)
		return zipPath, outbox, v
	}
	a := zipEntry{name: "DCIM/a.jpg", body: "a-payload", modified: zipAuditDay}

	for _, hidden := range []string{"Pictures/.private/b.jpg", "DCIM/.trashed-1700000000-b.jpg", "DCIM/.hidden.txt"} {
		t.Run(hidden, func(t *testing.T) {
			zipPath, outbox, v := run(t, []zipEntry{a, {name: hidden, body: "b-payload", modified: zipAuditDay}})
			if _, err := os.Stat(zipPath); err != nil {
				t.Fatalf("ZIP with a hidden entry was deleted (its only copy): %v", err)
			}
			if got, want := outboxFiles(t, outbox), []string{"2024-03-05/a.jpg"}; !slices.Equal(got, want) {
				t.Errorf("outbox = %v, want %v", got, want)
			}
			if e := v.statErrors.Load(); e != 0 {
				t.Errorf("statErrors = %d, want 0", e)
			}
		})
	}

	t.Run("metadata only: zip deleted", func(t *testing.T) {
		zipPath, outbox, _ := run(t, []zipEntry{a,
			{name: "__MACOSX/DCIM/._a.jpg", body: "fork", modified: zipAuditDay},
			{name: "DCIM/._a.jpg", body: "fork", modified: zipAuditDay},
			{name: "DCIM/.DS_Store", body: "ds", modified: zipAuditDay},
			{name: "DCIM/Thumbs.db", body: "tdb", modified: zipAuditDay},
			{name: "DCIM/.thumbnails/123.jpg", body: "thumb", modified: zipAuditDay},
		})
		if _, err := os.Stat(zipPath); !os.IsNotExist(err) {
			t.Errorf("ZIP holding only OS metadata besides its media was kept: %v", err)
		}
		if got, want := outboxFiles(t, outbox), []string{"2024-03-05/a.jpg"}; !slices.Equal(got, want) {
			t.Errorf("outbox = %v, want %v", got, want)
		}
	})
}

// TestZipMetadataName pins which hidden entries count as disposable OS
// metadata (IM-1).
func TestZipMetadataName(t *testing.T) {
	for name, want := range map[string]bool{
		"__MACOSX/a.jpg":          true,
		"DCIM/._a.jpg":            true,
		`DCIM\._a.jpg`:            true,
		".DS_Store":               true,
		"d/thumbs.db":             true,
		"d/desktop.ini":           true,
		"DCIM/.thumbnails/1.jpg":  true,
		".thumbnails":             false, // a file, not the cache folder
		"Pictures/.private/b.jpg": false,
		".Trashes/501/x.jpg":      false,
		"DCIM/.trashed-1-b.jpg":   false,
		"a.jpg":                   false,
	} {
		if got := zipMetadataName(name); got != want {
			t.Errorf("zipMetadataName(%q) = %v, want %v", name, got, want)
		}
	}
}

// TestRemoveSourceZipsMissingStageRoot is the IM-2 guard: with the Outbox
// staging root never created (every entry was already in the library),
// Delete source still removes the fully imported ZIP and reports no error.
// Negative control: an fsync failure other than "does not exist" keeps it.
func TestRemoveSourceZipsMissingStageRoot(t *testing.T) {
	zipPath := filepath.Join(t.TempDir(), "p.zip")
	makeZip(t, zipPath, []zipEntry{{name: "a.jpg", body: "a", modified: zipAuditDay}})
	v := &ImportView{}
	v.removeSourceZips(filepath.Join(t.TempDir(), zipStageDirName), []zipJob{{zip: zipPath, complete: true}})
	if _, err := os.Stat(zipPath); !os.IsNotExist(err) {
		t.Errorf("ZIP kept although nothing was staged: %v", err)
	}
	if e := v.statErrors.Load(); e != 0 {
		t.Errorf("statErrors = %d, want 0", e)
	}

	t.Run("other fsync error keeps the zip", func(t *testing.T) {
		zipPath := filepath.Join(t.TempDir(), "p.zip")
		makeZip(t, zipPath, []zipEntry{{name: "a.jpg", body: "a", modified: zipAuditDay}})
		stubSyncDir(t, func(string) error { return errors.New("I/O error") })
		v := &ImportView{}
		v.removeSourceZips(t.TempDir(), []zipJob{{zip: zipPath, complete: true}})
		if _, err := os.Stat(zipPath); err != nil {
			t.Errorf("ZIP deleted despite a failed fsync: %v", err)
		}
		if e := v.statErrors.Load(); e != 1 {
			t.Errorf("statErrors = %d, want 1", e)
		}
	})
}

// TestZipAllDuplicatesCrossFilesystemDeleted is IM-2 end to end: Inbox on
// another filesystem, every ZIP entry already in the library → nothing is
// staged, and Delete source removes the ZIP without an error.
func TestZipAllDuplicatesCrossFilesystemDeleted(t *testing.T) {
	mtimeProber(t)
	inbox, err := os.MkdirTemp("/dev/shm", "pv-inbox-")
	if err != nil {
		t.Skip("no /dev/shm:", err)
	}
	t.Cleanup(func() { os.RemoveAll(inbox) })
	outbox := t.TempDir()
	cfg := Config{InboxDir: inbox, OutboxDir: outbox}
	if zipStageRoot(cfg) == inbox {
		t.Skip("/dev/shm shares the temp dir's filesystem")
	}
	library := filepath.Join(outbox, "2024-03-05", "IMG_1.jpg")
	writeAt(t, library, "payload", zipAuditDay)
	zipPath := filepath.Join(t.TempDir(), "lib.zip")
	makeZip(t, zipPath, []zipEntry{{name: "IMG_1.jpg", body: "payload", modified: zipAuditDay}})
	v := &ImportView{LibraryTwins: libraryOf(library)}
	v.runImport(context.Background(), cfg, nil, []string{zipPath}, true)
	if _, err := os.Stat(zipPath); !os.IsNotExist(err) {
		t.Errorf("all-duplicate ZIP kept: %v", err)
	}
	if e := v.statErrors.Load(); e != 0 {
		v.log.drain()
		t.Errorf("statErrors = %d, want 0; log: %v", e, v.log.lines())
	}
}

// TestRefileLooseToggleDuringScanRescans is the IM-4 guard: changing "Also
// file loose videos" while a scan runs cancels that scan and starts a new
// one with the new option, instead of being ignored.
func TestRefileLooseToggleDuringScanRescans(t *testing.T) {
	idx, err := cache.Load(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatalf("cache.Load: %v", err)
	}
	t.Cleanup(func() { idx.Close() })
	v := NewOrganizeView(func() {})
	v.SetLooseTarget(func() string { return "/outbox" })
	// A scan in flight, started with loose videos on.
	ctx, cancel := context.WithCancel(context.Background())
	v.mu.Lock()
	v.idx = idx
	v.scanning = true
	v.scanCancel = cancel
	v.looseWanted = true
	v.scanLoose = "/outbox"
	v.mu.Unlock()

	v.setLooseVideos(false)
	if ctx.Err() == nil {
		t.Fatal("the running scan (planned with loose videos) was not cancelled")
	}
	// The cancelled scan winds down: a new one starts without loose videos.
	v.finishScan(ctx, []*refileGroup{{Kind: refileLoose}}, 0, nil)
	deadline := time.Now().Add(5 * time.Second)
	for {
		v.mu.Lock()
		scanning, loose, plan, msg := v.scanning, v.scanLoose, v.plan, v.statusMsg
		v.mu.Unlock()
		if !scanning {
			if loose != "" {
				t.Errorf("re-scan loose root = %q, want \"\" (option turned off)", loose)
			}
			if len(plan) != 0 || msg == "Scan cancelled." {
				t.Errorf("plan = %v, status = %q: the stale scan's result was published", plan, msg)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("re-scan did not finish")
		}
		time.Sleep(2 * time.Millisecond)
	}

	// Negative control: Cancel while a re-scan is pending drops it.
	ctx2, cancel2 := context.WithCancel(context.Background())
	v.mu.Lock()
	v.scanning, v.scanCancel = true, cancel2
	v.mu.Unlock()
	v.setLooseVideos(true)
	v.mu.Lock()
	v.rescanPending = false // what the Cancel button does
	v.mu.Unlock()
	v.finishScan(ctx2, nil, 0, nil)
	v.mu.Lock()
	scanning, msg := v.scanning, v.statusMsg
	v.mu.Unlock()
	if scanning || msg != "Scan cancelled." {
		t.Errorf("after Cancel: scanning=%v status=%q, want a cancelled scan and no re-scan", scanning, msg)
	}
}

// TestCloseDuringStartProbeDoesNotStart is the IM-5 guard: closing the
// overlay while a Start click's probe is in flight releases the card mounts,
// so the import must not start when the probe returns.
func TestCloseDuringStartProbeDoesNotStart(t *testing.T) {
	resetConfigForTest(t)
	mtimeProber(t)
	inbox, outbox := t.TempDir(), t.TempDir()
	UpdateConfig(func(c *Config) { c.InboxDir, c.OutboxDir = inbox, outbox })
	release := make(chan struct{})
	origProbe := inboxProbe
	inboxProbe = func(string) bool { <-release; return false }
	t.Cleanup(func() { inboxProbe = origProbe })
	stubMounts(t, nil)

	card := t.TempDir()
	writeAt(t, filepath.Join(card, "a.jpg"), "a", zipAuditDay)
	v := NewImportView(func() {})
	v.mu.Lock()
	v.Open = true
	v.importDirs = []string{card}
	v.mu.Unlock()

	v.onStartClicked()
	v.Close()
	close(release)
	deadline := time.Now().Add(5 * time.Second)
	for {
		v.mu.Lock()
		starting, running, finished := v.starting, v.running, v.finished
		v.mu.Unlock()
		if !starting {
			if running || finished {
				t.Fatalf("import started after the overlay was closed (running=%v finished=%v)", running, finished)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("probe never returned")
		}
		time.Sleep(2 * time.Millisecond)
	}
	if got := outboxFiles(t, outbox); len(got) != 0 {
		t.Errorf("outbox = %v, want nothing filed", got)
	}

	// Negative control: the same click with the overlay left open starts.
	release2 := make(chan struct{})
	inboxProbe = func(string) bool { <-release2; return false }
	v.mu.Lock()
	v.Open = true
	v.importDirs = []string{card}
	v.mu.Unlock()
	v.onStartClicked()
	close(release2)
	deadline = time.Now().Add(5 * time.Second)
	for {
		v.mu.Lock()
		finished := v.finished
		v.mu.Unlock()
		if finished {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("import with the overlay open never finished")
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// TestReaddedCardNotUnmountedByRetry is the IM-6 guard: a card whose release
// failed waits on the retry timer; when the user adds it again (still
// mounted) it is a source once more, so the timer must not unmount it.
func TestReaddedCardNotUnmountedByRetry(t *testing.T) {
	clock := installFakeRetryClock(t)
	var calls atomic.Int32
	stubRootUnmount(t, func(string, []byte) error {
		calls.Add(1)
		return errors.New("target is busy")
	})
	card := t.TempDir()
	v := NewImportView(func() {})
	v.mu.Lock()
	v.Open = true
	v.mu.Unlock()
	v.unmountAll([]sdMount{{DevicePath: "/dev/sdz1", MountPath: card, auth: &rootAuth{pw: []byte("pw")}}})
	if calls.Load() != 1 {
		t.Fatalf("unmount calls = %d, want 1", calls.Load())
	}

	v.mountAndAdd(removableDevice{Path: "/dev/sdz1", Mountpoint: card}, nil)
	clock.fire(0)
	if n := calls.Load(); n != 1 {
		t.Errorf("retry timer unmounted the re-added card (%d unmount calls, want 1)", n)
	}
	v.mu.Lock()
	mounts := slices.Clone(v.sdMounts)
	dirs := slices.Clone(v.importDirs)
	v.mu.Unlock()
	if len(mounts) != 1 || mounts[0].tries != 0 || !slices.Contains(dirs, card) {
		t.Errorf("sdMounts = %+v, importDirs = %v: want the card kept as a source mount", mounts, dirs)
	}

	// Negative control: a failed mount that is not a source is retried.
	v2 := NewImportView(func() {})
	v2.mu.Lock()
	v2.Open = true
	v2.mu.Unlock()
	v2.unmountAll([]sdMount{{DevicePath: "/dev/sdy1", MountPath: t.TempDir(), auth: &rootAuth{pw: []byte("pw")}}})
	before := calls.Load()
	for clock.fire(0) {
		if calls.Load() > before {
			break
		}
	}
	if calls.Load() == before {
		t.Error("a failed mount that is no source was not retried")
	}
	v2.Shutdown(time.Second)
	v.Shutdown(time.Second)
}

// TestShowForDeviceDoesNotPersistDeleteChoice is the IM-7 guard: "Import &
// delete source" on the SD prompt applies to that run, not to the saved
// default the next import starts from.
func TestShowForDeviceDoesNotPersistDeleteChoice(t *testing.T) {
	resetConfigForTest(t)
	stubMounts(t, func(context.Context, string) (string, error) { return "", errors.New("no device") })
	v := NewImportView(func() {})
	v.ShowForDevice(removableDevice{Path: "/dev/sdz1"}, true)
	v.mu.Lock()
	del := v.deleteSource
	v.mu.Unlock()
	if !del {
		t.Error("deleteSource = false, want the prompt's choice for this run")
	}
	if GetConfig().ImportDeleteSource {
		t.Error("the SD prompt's Delete source choice was saved as the default")
	}
	v.Show()
	v.mu.Lock()
	del = v.deleteSource
	v.mu.Unlock()
	if del {
		t.Error("the next Show starts with Delete source on, want the saved default (off)")
	}
	v.Shutdown(time.Second)
}

// TestPickSourcesKeepsPipeInFolderName is the IM-8 guard: a folder named
// "Trip|2024" picked in zenity is one source, not two.
func TestPickSourcesKeepsPipeInFolderName(t *testing.T) {
	dir := t.TempDir()
	stub := filepath.Join(dir, "zenity")
	// Emulates zenity: joins two picks with the --separator value ("|" by
	// default).
	script := `#!/bin/sh
sep='|'
for a in "$@"; do
  case "$a" in --separator=*) sep="${a#--separator=}";; esac
done
printf '%s%s%s\n' '/media/Trip|2024' "$sep" '/media/Other'
`
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	origCmd := zenityCommand
	zenityCommand = stub
	zenityState.mu.Lock()
	origCtx, origCancel := zenityState.ctx, zenityState.cancel
	zenityState.ctx, zenityState.cancel = nil, nil
	zenityState.mu.Unlock()
	t.Cleanup(func() {
		zenityCommand = origCmd
		zenityState.mu.Lock()
		zenityState.ctx, zenityState.cancel = origCtx, origCancel
		zenityState.mu.Unlock()
	})

	v := NewImportView(func() {})
	v.pickSources(true)
	v.mu.Lock()
	got := slices.Clone(v.importDirs)
	v.mu.Unlock()
	if want := []string{"/media/Trip|2024", "/media/Other"}; !slices.Equal(got, want) {
		t.Errorf("importDirs = %q, want %q", got, want)
	}
}

// TestImportNoEmptyDateFolderForLibraryCopies is the IM-9 guard: a source
// file that is a copy of a library file filed under another date is skipped
// without leaving an empty date folder in the Outbox. Negative control: a new
// file still gets its folder.
func TestImportNoEmptyDateFolderForLibraryCopies(t *testing.T) {
	mtimeProber(t)
	outbox := t.TempDir()
	// The library copy was re-filed to 2024-03-04; the card still dates it
	// 2024-03-05.
	library := filepath.Join(outbox, "2024-03-04", "IMG_1.jpg")
	writeAt(t, library, "payload", zipAuditDay)
	card := t.TempDir()
	writeAt(t, filepath.Join(card, "IMG_1.jpg"), "payload", zipAuditDay)
	v := &ImportView{LibraryTwins: libraryOf(library)}
	v.runImport(context.Background(), Config{InboxDir: t.TempDir(), OutboxDir: outbox}, []string{card}, nil, false)
	if s := v.statSkipped.Load(); s != 1 {
		t.Fatalf("skipped = %d, want 1 (library copy)", s)
	}
	if _, err := os.Stat(filepath.Join(outbox, "2024-03-05")); !os.IsNotExist(err) {
		t.Errorf("empty date folder 2024-03-05 created for a library copy: %v", err)
	}

	writeAt(t, filepath.Join(card, "IMG_2.jpg"), "new", zipAuditDay)
	v2 := &ImportView{LibraryTwins: libraryOf(library)}
	v2.runImport(context.Background(), Config{InboxDir: t.TempDir(), OutboxDir: outbox}, []string{card}, nil, false)
	if got := outboxFiles(t, outbox); !slices.Contains(got, "2024-03-05/IMG_2.jpg") {
		t.Errorf("outbox = %v, want 2024-03-05/IMG_2.jpg filed", got)
	}
}
