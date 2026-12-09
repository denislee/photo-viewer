package ui

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dns/photo-viewer/internal/cache"
)

// TestCloseClearsPendingPassword is the ML-24 guard: closing the overlay with a
// password typed but not submitted drops both the waiting device and the
// editor's text, so the plaintext does not stay referenced for the session.
func TestCloseClearsPendingPassword(t *testing.T) {
	v := NewImportView(func() {})
	v.mu.Lock()
	v.Open = true
	v.sdAuthDev = &removableDevice{Path: "/dev/sdz1"}
	v.mu.Unlock()
	v.sdPassEditor.SetText("s3cret")

	v.Close()

	v.mu.Lock()
	authDev := v.sdAuthDev
	v.mu.Unlock()
	if authDev != nil {
		t.Errorf("sdAuthDev = %+v after Close, want nil", authDev)
	}
	if n := v.sdPassEditor.Len(); n != 0 {
		t.Errorf("password editor holds %d runes after Close, want 0", n)
	}
}

// stubRootUnmount replaces the sudo unmount with fn and records each call.
func stubRootUnmount(t *testing.T, fn func(mount string, pw []byte) error) {
	t.Helper()
	orig := unmountAsRootFn
	unmountAsRootFn = func(_ context.Context, mount string, pw []byte) error { return fn(mount, pw) }
	t.Cleanup(func() { unmountAsRootFn = orig })
}

// TestFailedUnmountKeepsAuthAndRequeues is the ML-25 guard for unmountAll: a
// sudo mount whose release fails keeps its password and goes back on sdMounts,
// so a later Close retries it with the same credential. After
// maxUnmountTries failures it is given up and its password wiped.
func TestFailedUnmountKeepsAuthAndRequeues(t *testing.T) {
	installFakeRetryClock(t) // no real retry timer outliving the stub
	fail := true
	var calls []string
	stubRootUnmount(t, func(mount string, pw []byte) error {
		calls = append(calls, mount+":"+string(pw))
		if fail {
			return errors.New("target is busy")
		}
		return nil
	})
	v := NewImportView(func() {})
	pw := []byte("s3cret")
	m := sdMount{DevicePath: "/dev/sdz1", MountPath: "/run/media/u/X", auth: &rootAuth{pw: pw}}

	v.unmountAll([]sdMount{m})
	v.mu.Lock()
	queued := slices.Clone(v.sdMounts)
	v.mu.Unlock()
	if len(queued) != 1 || queued[0].auth == nil || string(queued[0].auth.pw) != "s3cret" {
		t.Fatalf("after a failed unmount: sdMounts=%+v, want the mount re-queued with its password", queued)
	}

	// The next Close retries it with the kept password, and it succeeds.
	fail = false
	v.Close()
	deadline := time.Now().Add(5 * time.Second)
	for len(v.log.lines()) == 0 || !slices.Contains(v.log.lines(), "Unmounted /dev/sdz1.") {
		if time.Now().After(deadline) {
			t.Fatalf("retry never unmounted; log=%v", v.log.lines())
		}
		time.Sleep(2 * time.Millisecond)
		v.log.drain()
	}
	if !slices.Equal(calls, []string{"/run/media/u/X:s3cret", "/run/media/u/X:s3cret"}) {
		t.Errorf("unmount calls = %q, want two with the same password", calls)
	}
	if queued[0].auth.pw != nil {
		t.Error("password not wiped after the successful retry")
	}

	// A mount that keeps failing is given up after maxUnmountTries.
	fail = true
	pw2 := []byte("s3cret")
	m2 := sdMount{DevicePath: "/dev/sdz2", MountPath: "/run/media/u/Y", auth: &rootAuth{pw: pw2}}
	v.mu.Lock()
	v.sdMounts = nil
	v.mu.Unlock()
	mounts := []sdMount{m2}
	for range maxUnmountTries {
		v.unmountAll(mounts)
		v.mu.Lock()
		mounts, v.sdMounts = v.sdMounts, nil
		v.mu.Unlock()
	}
	if len(mounts) != 0 {
		t.Errorf("after %d failures still queued: %+v", maxUnmountTries, mounts)
	}
	if m2.auth.pw != nil || slices.ContainsFunc(pw2, func(b byte) bool { return b != 0 }) {
		t.Error("abandoned mount's password not wiped")
	}
}

// TestShutdownCancelsImportAndUnmounts is the ML-25 guard for DestroyEvent:
// Shutdown cancels a running import, waits for its cleanup and releases every
// mount the view holds, including one queued while the import ran.
func TestShutdownCancelsImportAndUnmounts(t *testing.T) {
	unmounted := stubMounts(t, nil)
	card := t.TempDir()
	writeAt(t, filepath.Join(card, "a.jpg"), "a", zipAuditDay)
	v := NewImportView(func() {})
	started := make(chan struct{})
	cancelled := make(chan struct{})
	var once atomic.Bool
	stubImportDates(t, func(p string) (time.Time, time.Time, bool) {
		if once.CompareAndSwap(false, true) {
			close(started)
		}
		// Hold the run until Shutdown cancels it.
		select {
		case <-cancelled:
		case <-time.After(5 * time.Second):
		}
		return zipAuditDay, time.Time{}, false
	}, func(string, time.Time) error { return nil })
	v.mu.Lock()
	v.Open = true
	v.importDirs = []string{card}
	v.sdMounts = []sdMount{{DevicePath: "/dev/sdz1", MountPath: card}}
	v.mu.Unlock()

	v.startImport(Config{InboxDir: t.TempDir(), OutboxDir: t.TempDir()})
	// Observe the cancel Shutdown is expected to call.
	v.mu.Lock()
	orig := v.cancelImport
	v.cancelImport = func() {
		if once.CompareAndSwap(true, false) {
			close(cancelled)
		}
		orig()
	}
	v.mu.Unlock()
	<-started
	// A second card mounted while the import runs: not the run's to release.
	v.mu.Lock()
	v.sdMounts = append(v.sdMounts, sdMount{DevicePath: "/dev/sdz2", MountPath: "/mnt/other"})
	v.mu.Unlock()

	v.Shutdown(5 * time.Second)

	v.mu.Lock()
	running, left := v.running, len(v.sdMounts)
	v.mu.Unlock()
	if running {
		t.Error("import still running after Shutdown")
	}
	got := unmounted()
	slices.Sort(got)
	if !slices.Equal(got, []string{"/dev/sdz1", "/dev/sdz2"}) || left != 0 {
		t.Errorf("unmounted=%v sdMounts left=%d; want both cards released", got, left)
	}
}

// TestExtractZipLooksUpLibraryOncePerEntry is the U-6 guard: extractZip asks
// the index for an entry's same-size library files once, not once for the
// space check and again for the extract.
func TestExtractZipLooksUpLibraryOncePerEntry(t *testing.T) {
	zipPath := filepath.Join(t.TempDir(), "a.zip")
	makeZip(t, zipPath, []zipEntry{
		{name: "IMG_1.jpg", body: "one", modified: zipAuditDay},
		{name: "IMG_2.jpg", body: "two!", modified: zipAuditDay},
		{name: "notes.txt", body: "x", modified: zipAuditDay},
	})
	var calls atomic.Int64
	v := NewImportView(func() {})
	v.LibraryTwins = func(string, int64) []cache.SizedPath {
		calls.Add(1)
		return nil
	}
	res := v.extractZip(context.Background(), zipPath, t.TempDir(), t.TempDir())
	if len(res.files) != 2 {
		t.Fatalf("extracted %d files, want 2", len(res.files))
	}
	if n := calls.Load(); n != 2 {
		t.Errorf("LibraryTwins called %d times for 2 media entries, want 2", n)
	}
}
