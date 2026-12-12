package ui

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// fixProber stubs the date probe so every file needs its metadata date
// rewritten (dated zipAuditDay), recording the paths the setter touched.
func fixProber(t *testing.T) func() []string {
	t.Helper()
	var mu sync.Mutex
	var set []string
	stubImportDates(t, func(string) (time.Time, time.Time, bool) {
		return zipAuditDay, zipAuditDay.Add(72 * time.Hour), true
	}, func(p string, _ time.Time) error {
		mu.Lock()
		set = append(set, p)
		mu.Unlock()
		return nil
	})
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(set)
	}
}

// TestFileEntriesDedupesWithinBatch is the IMP-13 guard: two identical files
// in one batch are filed once and the second counted as skipped.
func TestFileEntriesDedupesWithinBatch(t *testing.T) {
	mtimeProber(t)

	t.Run("takeout zip: year folder and album", func(t *testing.T) {
		src := t.TempDir()
		makeZip(t, filepath.Join(src, "takeout.zip"), []zipEntry{
			{name: "Photos from 2024/IMG_1.jpg", body: "same", modified: zipAuditDay},
			{name: "Trip album/IMG_1.jpg", body: "same", modified: zipAuditDay},
		})
		outbox := t.TempDir()
		v := &ImportView{}
		v.runImport(context.Background(), Config{InboxDir: t.TempDir(), OutboxDir: outbox}, []string{src}, nil, false)
		if got, want := outboxFiles(t, outbox), []string{"2024-03-05/IMG_1.jpg"}; !slices.Equal(got, want) {
			t.Errorf("outbox = %v, want %v", got, want)
		}
		if m, s := v.statMoved.Load(), v.statSkipped.Load(); m != 1 || s != 1 {
			t.Errorf("moved=%d skipped=%d, want 1 and 1", m, s)
		}
	})

	t.Run("inbox subfolders", func(t *testing.T) {
		inbox, outbox := t.TempDir(), t.TempDir()
		writeAt(t, filepath.Join(inbox, "a", "x.jpg"), "same", zipAuditDay)
		writeAt(t, filepath.Join(inbox, "b", "x.jpg"), "same", zipAuditDay)
		v := &ImportView{}
		v.runImport(context.Background(), Config{InboxDir: inbox, OutboxDir: outbox}, nil, nil, false)
		if got, want := outboxFiles(t, outbox), []string{"2024-03-05/x.jpg"}; !slices.Equal(got, want) {
			t.Errorf("outbox = %v, want %v", got, want)
		}
		if s := v.statSkipped.Load(); s != 1 {
			t.Errorf("skipped = %d, want 1", s)
		}
		// The removed duplicate is gone from the Inbox (it was moved, not copied).
		if files := outboxFiles(t, inbox); len(files) != 0 {
			t.Errorf("Inbox still holds %v", files)
		}
	})

	// Negative control: same name, different bytes → both filed.
	t.Run("different bytes are both filed", func(t *testing.T) {
		inbox, outbox := t.TempDir(), t.TempDir()
		writeAt(t, filepath.Join(inbox, "a", "x.jpg"), "one", zipAuditDay)
		writeAt(t, filepath.Join(inbox, "b", "x.jpg"), "two", zipAuditDay)
		v := &ImportView{}
		v.runImport(context.Background(), Config{InboxDir: inbox, OutboxDir: outbox}, nil, nil, false)
		want := []string{"2024-03-05/x.jpg", "2024-03-05/x_1.jpg"}
		if got := outboxFiles(t, outbox); !slices.Equal(got, want) {
			t.Errorf("outbox = %v, want %v", got, want)
		}
	})
}

// TestImportSubdirFilesUnderOriginalName is the IMP-14 guard: a staged Inbox
// copy that got a collision suffix is still filed under its source name, so a
// RAW+JPEG pair stays together; the leftover (different bytes) is no twin.
func TestImportSubdirFilesUnderOriginalName(t *testing.T) {
	fixProber(t)
	card := t.TempDir()
	jpg := filepath.Join(card, "IMG_1.jpg")
	raw := filepath.Join(card, "IMG_1.CR2")
	writeAt(t, jpg, "card-jpeg", zipAuditDay)
	writeAt(t, raw, "card-raw", zipAuditDay)
	inbox, outbox := t.TempDir(), t.TempDir()
	writeAt(t, filepath.Join(inbox, "IMG_1.jpg"), "leftover", zipAuditDay)

	v := &ImportView{}
	v.importSubdir(context.Background(), Config{InboxDir: inbox, OutboxDir: outbox}, card, []string{jpg, raw}, false)

	want := []string{"2024-03-05/IMG_1.CR2", "2024-03-05/IMG_1.jpg"}
	if got := outboxFiles(t, outbox); !slices.Equal(got, want) {
		t.Errorf("outbox = %v, want %v (pair kept together)", got, want)
	}
	if m, s := v.statMoved.Load(), v.statSkipped.Load(); m != 2 || s != 0 {
		t.Errorf("moved=%d skipped=%d, want 2 and 0", m, s)
	}
	if got, err := os.ReadFile(filepath.Join(outbox, "2024-03-05", "IMG_1.jpg")); err != nil || string(got) != "card-jpeg" {
		t.Errorf("filed IMG_1.jpg = %q, %v; want the card's JPEG", got, err)
	}
}

// TestFileEntriesSuffixedSourceMatchesFiled covers IMP-14's lookup in the
// other direction: a source named x_1.jpg is compared with a filed x.jpg.
func TestFileEntriesSuffixedSourceMatchesFiled(t *testing.T) {
	mtimeProber(t)
	for _, tc := range []struct {
		name, body string
		want       []string
		skipped    int64
	}{
		{"identical is skipped", "filed", []string{"2024-03-05/x.jpg"}, 1},
		// Negative control.
		{"different is filed", "other", []string{"2024-03-05/x.jpg", "2024-03-05/x_1.jpg"}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outbox := t.TempDir()
			writeAt(t, filepath.Join(outbox, "2024-03-05", "x.jpg"), "filed", zipAuditDay)
			src := filepath.Join(t.TempDir(), "x_1.jpg")
			writeAt(t, src, tc.body, zipAuditDay)
			v := &ImportView{}
			v.processBatch(context.Background(), outbox, []string{src})
			if got := outboxFiles(t, outbox); !slices.Equal(got, tc.want) {
				t.Errorf("outbox = %v, want %v", got, tc.want)
			}
			if s := v.statSkipped.Load(); s != tc.skipped {
				t.Errorf("skipped = %d, want %d", s, tc.skipped)
			}
		})
	}
}

// TestRunImportZipKeepsEntryFolders is the IMP-15 guard: entries keep their
// archive folders, so same-named files of two cameras don't pair up, while a
// real pair inside one folder still shares the oldest date.
func TestRunImportZipKeepsEntryFolders(t *testing.T) {
	mtimeProber(t)
	dayA := time.Date(2023, 1, 10, 12, 0, 0, 0, time.Local)
	dayB := time.Date(2024, 6, 20, 12, 0, 0, 0, time.Local)
	zips := t.TempDir()
	zipPath := filepath.Join(zips, "cams.zip")
	makeZip(t, zipPath, []zipEntry{
		{name: "camA/IMG_1.jpg", body: "camA-jpeg", modified: dayA},
		{name: "camB/IMG_1.jpg", body: "camB-jpeg", modified: dayB},
		{name: "camB/IMG_1.CR2", body: "camB-raw", modified: dayB},
		// Negative control: a real pair, one day apart, shares the older date.
		{name: "camC/IMG_2.jpg", body: "camC-jpeg", modified: dayB},
		{name: "camC/IMG_2.CR2", body: "camC-raw", modified: dayB.Add(24 * time.Hour)},
	})
	inbox, outbox := t.TempDir(), t.TempDir()
	v := &ImportView{}
	v.runImport(context.Background(), Config{InboxDir: inbox, OutboxDir: outbox}, nil, []string{zipPath}, false)

	want := []string{
		"2023-01-10/IMG_1.jpg",
		"2024-06-20/IMG_1.CR2",
		"2024-06-20/IMG_1.jpg",
		"2024-06-20/IMG_2.CR2",
		"2024-06-20/IMG_2.jpg",
	}
	if got := outboxFiles(t, outbox); !slices.Equal(got, want) {
		t.Errorf("outbox = %v, want %v", got, want)
	}
	if got, _ := os.ReadFile(filepath.Join(outbox, "2024-06-20", "IMG_1.CR2")); string(got) != "camB-raw" {
		t.Errorf("2024-06-20/IMG_1.CR2 = %q, want camB-raw", got)
	}
	// The emptied staging folders are removed.
	if ents, _ := os.ReadDir(inbox); len(ents) != 0 {
		t.Errorf("Inbox holds %d entries after filing, want 0", len(ents))
	}
}

// TestRunImportReportsWalkErrors is the IMP-16 guard: a missing source or an
// unreadable subfolder is an error, never "errors 0", and the source is
// returned for a retry.
func TestRunImportReportsWalkErrors(t *testing.T) {
	mtimeProber(t)

	t.Run("missing source", func(t *testing.T) {
		v := &ImportView{}
		src := filepath.Join(t.TempDir(), "nonexistent", "card")
		retry := v.runImport(context.Background(), Config{InboxDir: t.TempDir(), OutboxDir: t.TempDir()}, []string{src}, nil, true)
		if e := v.statErrors.Load(); e < 1 {
			t.Errorf("errors = %d, want ≥ 1", e)
		}
		if !strings.Contains(v.statusMsg, "with errors") {
			t.Errorf("status = %q, want a 'with errors' summary", v.statusMsg)
		}
		if !slices.Equal(retry, []string{src}) {
			t.Errorf("retry = %v, want [%s]", retry, src)
		}
	})

	t.Run("unreadable subfolder", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("permission-denied walk does not apply to root")
		}
		card := t.TempDir()
		writeAt(t, filepath.Join(card, "DCIM", "100", "a.jpg"), "a", zipAuditDay)
		locked := filepath.Join(card, "DCIM", "101")
		writeAt(t, filepath.Join(locked, "b.jpg"), "b", zipAuditDay)
		if err := os.Chmod(locked, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
		outbox := t.TempDir()
		v := &ImportView{}
		v.runImport(context.Background(), Config{InboxDir: t.TempDir(), OutboxDir: outbox}, []string{card}, nil, true)
		if m, e := v.statMoved.Load(), v.statErrors.Load(); m != 1 || e < 1 {
			t.Errorf("moved=%d errors=%d, want 1 and ≥ 1", m, e)
		}
	})

	// Negative control: a clean card reports no errors.
	t.Run("clean card", func(t *testing.T) {
		card := t.TempDir()
		writeAt(t, filepath.Join(card, "DCIM", "100", "a.jpg"), "a", zipAuditDay)
		v := &ImportView{}
		retry := v.runImport(context.Background(), Config{InboxDir: t.TempDir(), OutboxDir: t.TempDir()}, []string{card}, nil, true)
		if e := v.statErrors.Load(); e != 0 || len(retry) != 0 {
			t.Errorf("errors=%d retry=%v, want 0 and none", e, retry)
		}
		if !strings.HasPrefix(v.statusMsg, "Done.") {
			t.Errorf("status = %q, want Done.", v.statusMsg)
		}
	})
}

// stubMounts replaces the udisksctl calls and records unmounts.
func stubMounts(t *testing.T, mount func(context.Context, string) (string, error)) func() []string {
	t.Helper()
	origMount, origUnmount := mountDeviceFn, unmountDeviceFn
	var mu sync.Mutex
	var unmounted []string
	mountDeviceFn = mount
	unmountDeviceFn = func(_ context.Context, dev string) error {
		mu.Lock()
		unmounted = append(unmounted, dev)
		mu.Unlock()
		return nil
	}
	t.Cleanup(func() { mountDeviceFn, unmountDeviceFn = origMount, origUnmount })
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(unmounted)
	}
}

// waitNotRunning waits for a started import to finish its cleanup.
func waitNotRunning(t *testing.T, v *ImportView) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		v.mu.Lock()
		running := v.running
		v.mu.Unlock()
		if !running {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("import did not finish")
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// TestCancelKeepsSourcesAndMounts is the IMP-17 guard: a cancelled run keeps
// its sources listed and its card mounted, so Start resumes it; a completed
// run (negative control) clears and unmounts.
func TestCancelKeepsSourcesAndMounts(t *testing.T) {
	for _, cancelRun := range []bool{true, false} {
		name := "completed"
		if cancelRun {
			name = "cancelled"
		}
		t.Run(name, func(t *testing.T) {
			unmounted := stubMounts(t, nil)
			card := t.TempDir()
			writeAt(t, filepath.Join(card, "a.jpg"), "a", zipAuditDay)
			v := NewImportView(func() {})
			stubImportDates(t, func(p string) (time.Time, time.Time, bool) {
				if cancelRun {
					v.mu.Lock()
					c := v.cancelImport
					v.mu.Unlock()
					c()
				}
				return zipAuditDay, time.Time{}, false
			}, func(string, time.Time) error { return nil })
			v.mu.Lock()
			v.Open = true
			v.importDirs = []string{card}
			v.sdMounts = []sdMount{{DevicePath: "/dev/sdz1", MountPath: card}}
			v.mu.Unlock()

			v.startImport(Config{InboxDir: t.TempDir(), OutboxDir: t.TempDir()})
			waitNotRunning(t, v)
			if !cancelRun {
				// The run clears running before it releases its mounts, so
				// wait for the unmount itself: checking (and the stub's
				// cleanup) used to race the release still in flight.
				deadline := time.Now().Add(5 * time.Second)
				for len(unmounted()) == 0 && time.Now().Before(deadline) {
					time.Sleep(2 * time.Millisecond)
				}
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				v.waitMountOps(ctx)
			}

			v.mu.Lock()
			dirs, mounts := slices.Clone(v.importDirs), slices.Clone(v.sdMounts)
			v.mu.Unlock()
			if cancelRun {
				if !slices.Equal(dirs, []string{card}) || len(mounts) != 1 || len(unmounted()) != 0 {
					t.Errorf("after cancel: dirs=%v mounts=%v unmounted=%v; want the source, its mount, no unmount", dirs, mounts, unmounted())
				}
			} else {
				if len(dirs) != 0 || len(mounts) != 0 || !slices.Equal(unmounted(), []string{"/dev/sdz1"}) {
					t.Errorf("after completion: dirs=%v mounts=%v unmounted=%v; want all cleared and one unmount", dirs, mounts, unmounted())
				}
			}
		})
	}
}

// TestCloseDuringMountReleasesIt is the IMP-18 guard: a mount that completes
// after the overlay closed is unmounted at once, not forgotten.
func TestCloseDuringMountReleasesIt(t *testing.T) {
	release := make(chan struct{})
	unmounted := stubMounts(t, func(context.Context, string) (string, error) {
		<-release
		return "/mnt/card", nil
	})
	v := NewImportView(func() {})
	v.mu.Lock()
	v.Open = true
	v.mu.Unlock()
	done := make(chan struct{})
	go func() { v.handleSDDeviceClick(removableDevice{Path: "/dev/sdz1"}); close(done) }()
	v.Close()
	close(release)
	<-done
	if got := unmounted(); !slices.Equal(got, []string{"/dev/sdz1"}) {
		t.Errorf("unmounted = %v, want [/dev/sdz1]", got)
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if len(v.sdMounts) != 0 || len(v.importDirs) != 0 {
		t.Errorf("sdMounts=%v importDirs=%v, want both empty", v.sdMounts, v.importDirs)
	}
}

// TestSameDeviceShortcutNeverRewritesSource is the IMP-19 guard: with Delete
// source on one filesystem, a file whose date must be rewritten is staged
// through the Inbox, so the rewrite never lands on the source in place.
// Negative control: a file needing no rewrite is renamed (same inode).
func TestSameDeviceShortcutNeverRewritesSource(t *testing.T) {
	var mu sync.Mutex
	var set []string
	stubImportDates(t, func(p string) (time.Time, time.Time, bool) {
		if filepath.Base(p) == "fix.jpg" {
			return zipAuditDay, zipAuditDay.Add(72 * time.Hour), true
		}
		return zipAuditDay, time.Time{}, false
	}, func(p string, _ time.Time) error {
		mu.Lock()
		set = append(set, p)
		mu.Unlock()
		return nil
	})
	root := t.TempDir()
	card, inbox, outbox := filepath.Join(root, "card"), filepath.Join(root, "inbox"), filepath.Join(root, "outbox")
	for _, d := range []string{card, inbox, outbox} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	fix, plain := filepath.Join(card, "fix.jpg"), filepath.Join(card, "plain.jpg")
	writeAt(t, fix, "fix", zipAuditDay)
	writeAt(t, plain, "plain", zipAuditDay)
	var before syscall.Stat_t
	if err := syscall.Stat(plain, &before); err != nil {
		t.Fatal(err)
	}

	v := &ImportView{}
	v.runImport(context.Background(), Config{InboxDir: inbox, OutboxDir: outbox}, []string{card}, nil, true)

	mu.Lock()
	got := slices.Clone(set)
	mu.Unlock()
	if len(got) != 1 || !strings.HasPrefix(got[0], inbox) {
		t.Errorf("rewrites = %v, want one, on an Inbox copy", got)
	}
	if want := []string{"2024-03-05/fix.jpg", "2024-03-05/plain.jpg"}; !slices.Equal(outboxFiles(t, outbox), want) {
		t.Errorf("outbox = %v, want %v", outboxFiles(t, outbox), want)
	}
	var after syscall.Stat_t
	if err := syscall.Stat(filepath.Join(outbox, "2024-03-05", "plain.jpg"), &after); err != nil {
		t.Fatal(err)
	}
	if after.Ino != before.Ino {
		t.Error("plain.jpg was copied, want a rename on the same filesystem")
	}
}

// TestImportSubdirProgressCompletesOnCopyFailure is the IMP-20 guard: a staged
// copy that fails still gets both of its ticks.
func TestImportSubdirProgressCompletesOnCopyFailure(t *testing.T) {
	fixProber(t)
	card := t.TempDir()
	f := filepath.Join(card, "a.jpg")
	writeAt(t, f, "a", zipAuditDay)
	v := &ImportView{}
	missingInbox := filepath.Join(t.TempDir(), "gone")
	v.importSubdir(context.Background(), Config{InboxDir: missingInbox, OutboxDir: t.TempDir()}, card, []string{f}, false)
	if e := v.statErrors.Load(); e != 1 {
		t.Errorf("errors = %d, want 1", e)
	}
	if done, max := v.progress.load(); done != max {
		t.Errorf("progress = %d/%d, want it complete", done, max)
	}
}

// TestOnFiledGetsFiledDirs is the OPT-07 guard on the import side: the
// re-index callback gets exactly the date folders the run filed into.
func TestOnFiledGetsFiledDirs(t *testing.T) {
	mtimeProber(t)
	card := t.TempDir()
	writeAt(t, filepath.Join(card, "a.jpg"), "a", zipAuditDay)
	writeAt(t, filepath.Join(card, "b.jpg"), "b", zipAuditDay.Add(48*time.Hour))
	outbox := t.TempDir()
	got := make(chan []string, 1)
	v := NewImportView(func() {})
	v.OnFiled = func(_ string, dirs []string, _ map[string]time.Time, final bool) {
		if final {
			got <- dirs
		}
	}
	v.startImport(Config{InboxDir: t.TempDir(), OutboxDir: outbox})
	// No sources were set: nothing filed, OnFiled not called.
	waitNotRunning(t, v)
	select {
	case d := <-got:
		t.Fatalf("OnFiled called for an empty run with %v", d)
	default:
	}
	v.mu.Lock()
	v.importDirs = []string{card}
	v.mu.Unlock()
	v.startImport(Config{InboxDir: t.TempDir(), OutboxDir: outbox})
	waitNotRunning(t, v)
	want := []string{filepath.Join(outbox, "2024-03-05"), filepath.Join(outbox, "2024-03-07")}
	select {
	case d := <-got:
		if !slices.Equal(d, want) {
			t.Errorf("OnFiled dirs = %v, want %v", d, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("OnFiled not called")
	}
}

// TestZipStagedOnOutboxFilesystem is the OPT-08 guard: with the Inbox on
// another filesystem, ZIP entries are extracted under the Outbox's hidden
// staging dir and filed by rename; a leftover there is filed by the next run.
func TestZipStagedOnOutboxFilesystem(t *testing.T) {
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
	// Negative control: same filesystem stages in the Inbox.
	if got := zipStageRoot(Config{InboxDir: t.TempDir(), OutboxDir: outbox}); filepath.Dir(got) == outbox {
		t.Errorf("same-filesystem stage root = %q, want the Inbox", got)
	}

	z := filepath.Join(t.TempDir(), "p.zip")
	makeZip(t, z, []zipEntry{{name: "d/a.jpg", body: "a", modified: zipAuditDay}})
	var syncs []string
	stubSyncDir(t, func(d string) error { syncs = append(syncs, d); return nil })
	v := &ImportView{}
	v.runImport(context.Background(), cfg, nil, []string{z}, false)
	if want := []string{"2024-03-05/a.jpg"}; !slices.Equal(outboxFiles(t, outbox), want) {
		t.Errorf("outbox = %v, want %v", outboxFiles(t, outbox), want)
	}
	if _, err := os.Stat(filepath.Join(outbox, zipStageDirName)); !os.IsNotExist(err) {
		t.Errorf("staging dir left behind: %v", err)
	}
	if len(syncs) != 0 {
		t.Errorf("filing from the staging dir fsynced %v, want a plain rename", syncs)
	}

	// A crash leftover in the staging dir is filed by the next run.
	writeAt(t, filepath.Join(outbox, zipStageDirName, "old", "b.jpg"), "b", zipAuditDay)
	v2 := &ImportView{}
	v2.runImport(context.Background(), cfg, nil, nil, false)
	if want := []string{"2024-03-05/a.jpg", "2024-03-05/b.jpg"}; !slices.Equal(outboxFiles(t, outbox), want) {
		t.Errorf("outbox = %v, want %v", outboxFiles(t, outbox), want)
	}
}
