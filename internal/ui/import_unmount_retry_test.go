package ui

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"
)

// fakeRetryClock replaces the unmount retry's clock (importNow) and timer
// (unmountRetryAfterFn). Scheduled callbacks only run when the test fires
// them.
type fakeRetryClock struct {
	mu      sync.Mutex
	now     time.Time
	pending []*fakeRetryTimer
	delays  []time.Duration
}

type fakeRetryTimer struct {
	c       *fakeRetryClock
	d       time.Duration
	f       func()
	stopped bool
}

func (t *fakeRetryTimer) Stop() bool {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	was := !t.stopped
	t.stopped = true
	return was
}

func installFakeRetryClock(t *testing.T) *fakeRetryClock {
	t.Helper()
	c := &fakeRetryClock{now: time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)}
	origNow, origAfter := importNow, unmountRetryAfterFn
	importNow = func() time.Time {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.now
	}
	unmountRetryAfterFn = func(d time.Duration, f func()) stopper {
		c.mu.Lock()
		defer c.mu.Unlock()
		tm := &fakeRetryTimer{c: c, d: d, f: f}
		c.pending = append(c.pending, tm)
		c.delays = append(c.delays, d)
		return tm
	}
	t.Cleanup(func() { importNow, unmountRetryAfterFn = origNow, origAfter })
	return c
}

// fire advances the clock by the next live timer's delay plus extra and runs
// its callback synchronously. It reports false when nothing is scheduled.
func (c *fakeRetryClock) fire(extra time.Duration) bool {
	c.mu.Lock()
	var tm *fakeRetryTimer
	for len(c.pending) > 0 && tm == nil {
		tm, c.pending = c.pending[0], c.pending[1:]
		if tm.stopped {
			tm = nil
		}
	}
	if tm == nil {
		c.mu.Unlock()
		return false
	}
	c.now = c.now.Add(tm.d + extra)
	c.mu.Unlock()
	tm.f()
	return true
}

func (c *fakeRetryClock) live() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, tm := range c.pending {
		if !tm.stopped {
			n++
		}
	}
	return n
}

func allZero(b []byte) bool { return !slices.ContainsFunc(b, func(x byte) bool { return x != 0 }) }

// TestUnmountRetryReleasesWithoutShowOrClose is the ML-56 guard: a sudo
// mount whose release fails is retried by the view's own backoff timer
// (15 s, then 2 min), with no Show or Close, and its password is wiped once
// the release succeeds.
func TestUnmountRetryReleasesWithoutShowOrClose(t *testing.T) {
	clock := installFakeRetryClock(t)
	calls := 0
	stubRootUnmount(t, func(string, []byte) error {
		calls++
		if calls <= 2 {
			return errors.New("target is busy")
		}
		return nil
	})
	v := NewImportView(func() {})
	pw := []byte("s3cret")
	auth := &rootAuth{pw: pw}
	v.unmountAll([]sdMount{{DevicePath: "/dev/sdz1", MountPath: "/run/media/u/X", auth: auth}})

	for i := 0; i < 2; i++ {
		if !clock.fire(0) {
			t.Fatalf("no retry scheduled after %d failed unmount(s)", calls)
		}
	}
	v.mu.Lock()
	left := len(v.sdMounts)
	v.mu.Unlock()
	if calls != 3 || left != 0 {
		t.Fatalf("unmount calls=%d sdMounts=%d, want 3 calls and the mount released", calls, left)
	}
	if auth.pw != nil || !allZero(pw) {
		t.Error("password kept after the retried release succeeded")
	}
	if !slices.Equal(clock.delays, []time.Duration{15 * time.Second, 2 * time.Minute}) {
		t.Errorf("retry delays = %v, want [15s 2m0s]", clock.delays)
	}
	if n := clock.live(); n != 0 {
		t.Errorf("%d retry timer(s) still armed", n)
	}
}

// TestUnmountRetryGivesUpAndWipes is the ML-56 guard for a card that stays
// busy: after maxUnmountTries attempts (15 s, 2 min, 10 min apart), or once
// unmountPasswordDeadline has passed since the first failure, the mount is
// abandoned and its password wiped, again without Show or Close.
func TestUnmountRetryGivesUpAndWipes(t *testing.T) {
	t.Run("max_tries", func(t *testing.T) {
		clock := installFakeRetryClock(t)
		calls := 0
		stubRootUnmount(t, func(string, []byte) error { calls++; return errors.New("target is busy") })
		v := NewImportView(func() {})
		pw := []byte("s3cret")
		auth := &rootAuth{pw: pw}
		v.unmountAll([]sdMount{{DevicePath: "/dev/sdz1", MountPath: "/run/media/u/X", auth: auth}})
		for clock.fire(0) {
			if calls > 10 {
				t.Fatal("retries never stop")
			}
		}
		if calls != maxUnmountTries {
			t.Errorf("unmount attempts = %d, want %d", calls, maxUnmountTries)
		}
		if auth.pw != nil || !allZero(pw) {
			t.Error("password not wiped after the last failed retry")
		}
		v.mu.Lock()
		left := len(v.sdMounts)
		v.mu.Unlock()
		if left != 0 {
			t.Errorf("abandoned mount still queued (%d)", left)
		}
		if !slices.Equal(clock.delays, []time.Duration{15 * time.Second, 2 * time.Minute, 10 * time.Minute}) {
			t.Errorf("retry delays = %v, want [15s 2m0s 10m0s]", clock.delays)
		}
	})
	t.Run("deadline", func(t *testing.T) {
		clock := installFakeRetryClock(t)
		calls := 0
		stubRootUnmount(t, func(string, []byte) error { calls++; return errors.New("target is busy") })
		v := NewImportView(func() {})
		pw := []byte("s3cret")
		auth := &rootAuth{pw: pw}
		v.unmountAll([]sdMount{{DevicePath: "/dev/sdz1", MountPath: "/run/media/u/X", auth: auth}})
		// The first retry runs late (a suspended laptop): past the deadline,
		// its failure abandons the mount although tries < maxUnmountTries.
		if !clock.fire(unmountPasswordDeadline) {
			t.Fatal("no retry scheduled")
		}
		if calls != 2 {
			t.Fatalf("unmount attempts = %d, want 2", calls)
		}
		if auth.pw != nil || !allZero(pw) {
			t.Error("password kept past the deadline")
		}
		if n := clock.live(); n != 0 {
			t.Errorf("%d retry timer(s) still armed after abandoning", n)
		}
	})
}

// TestShutdownWaitsForCloseRelease is the B-5 guard: a mount Close handed to
// its background release is seen by Shutdown. Shutdown waits for that
// release and, when it failed, retries it, instead of exiting while the
// release is in flight and leaving the mount (and its password) behind.
func TestShutdownWaitsForCloseRelease(t *testing.T) {
	installFakeRetryClock(t)
	var mu sync.Mutex
	calls := 0
	stubRootUnmount(t, func(string, []byte) error {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n == 1 {
			time.Sleep(200 * time.Millisecond) // a slow, failing first attempt
			return errors.New("target is busy")
		}
		return nil
	})
	v := NewImportView(func() {})
	pw := []byte("s3cret")
	auth := &rootAuth{pw: pw}
	v.mu.Lock()
	v.Open = true
	v.sdMounts = []sdMount{{DevicePath: "/dev/sdz1", MountPath: "/run/media/u/X", auth: auth}}
	v.mu.Unlock()

	v.Close() // starts the background release
	v.Shutdown(5 * time.Second)

	mu.Lock()
	n := calls
	mu.Unlock()
	v.mu.Lock()
	left := len(v.sdMounts)
	v.mu.Unlock()
	if n != 2 || left != 0 {
		t.Fatalf("at Shutdown return: unmount calls=%d sdMounts=%d, want the failed release retried (2 calls, none left)", n, left)
	}
	if auth.pw != nil || !allZero(pw) {
		t.Error("password kept after Shutdown")
	}
}

// TestShutdownReleasesMountInFlight is the B-5 guard for mountAndAdd: a card
// still being mounted when Shutdown runs is released before Shutdown returns,
// not after the app has gone.
func TestShutdownReleasesMountInFlight(t *testing.T) {
	installFakeRetryClock(t)
	mounting := make(chan struct{})
	unmounted := stubMounts(t, func(context.Context, string) (string, error) {
		close(mounting)
		time.Sleep(200 * time.Millisecond)
		return "/run/media/u/CARD", nil
	})
	v := NewImportView(func() {})
	v.mu.Lock()
	v.Open = true
	v.mu.Unlock()
	go v.mountAndAdd(removableDevice{Path: "/dev/sdz1"}, nil)
	<-mounting

	v.Shutdown(5 * time.Second)

	if got := unmounted(); !slices.Equal(got, []string{"/dev/sdz1"}) {
		t.Fatalf("unmounted at Shutdown return = %v, want [/dev/sdz1]", got)
	}
}

// TestZenityPickerOncePerKindAndKilledAtExit is the B-6 guard: a second
// click on the same picker while it is open does not start a second zenity,
// and ShutdownZenity kills an open dialog instead of leaving it orphaned.
func TestZenityPickerOncePerKindAndKilledAtExit(t *testing.T) {
	dir := t.TempDir()
	starts := filepath.Join(dir, "starts")
	stub := filepath.Join(dir, "zenity")
	script := "#!/bin/sh\necho x >> " + starts + "\nexec sleep 30\n"
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	origCmd := zenityCommand
	zenityCommand = stub
	zenityState.mu.Lock()
	origState := zenityState.ctx
	origCancel := zenityState.cancel
	zenityState.ctx, zenityState.cancel = nil, nil
	zenityState.mu.Unlock()
	t.Cleanup(func() {
		zenityCommand = origCmd
		zenityState.mu.Lock()
		zenityState.ctx, zenityState.cancel = origState, origCancel
		zenityState.mu.Unlock()
	})

	args := []string{"--file-selection", "--directory", "--title=Choose export destination"}
	type res struct {
		out string
		err error
	}
	first := make(chan res, 1)
	go func() {
		out, err := runZenity(args...)
		first <- res{out, err}
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if b, _ := os.ReadFile(starts); len(b) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("stub zenity never started")
		}
		time.Sleep(5 * time.Millisecond)
	}

	second := make(chan res, 1)
	go func() {
		out, err := runZenity(args...)
		second <- res{out, err}
	}()
	select {
	case r := <-second:
		if r.out != "" || r.err != nil {
			t.Errorf("second picker = (%q, %v), want a silent no-op", r.out, r.err)
		}
	case <-time.After(2 * time.Second):
		t.Error("second click on an open picker started another dialog")
	}

	ShutdownZenity()
	select {
	case <-first:
	case <-time.After(5 * time.Second):
		t.Fatal("open picker survived ShutdownZenity")
	}
	if b, _ := os.ReadFile(starts); len(b) != 2 { // "x\n" once
		t.Errorf("zenity started %d time(s), want 1", len(b)/2)
	}
}
