package cache

import (
	"bytes"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestQueuedGenerationTimeoutStartsAtSlot pins U-1: the generation timeout
// starts once the work holds its semaphore slot. A generation queued behind a
// busy pool for longer than thumbGenTimeout must still succeed, and must not
// be memoized as failed.
func TestQueuedGenerationTimeoutStartsAtSlot(t *testing.T) {
	old := thumbGenTimeout
	thumbGenTimeout = 300 * time.Millisecond
	t.Cleanup(func() { thumbGenTimeout = old })

	store, err := NewThumbStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewNRGBA(image.Rect(0, 0, 400, 300))); err != nil {
		t.Fatal(err)
	}
	e := failMemoEntry(t, filepath.Join(t.TempDir(), "a.png"), buf.Bytes())

	// Hold every CPU slot so the generation queues.
	n := store.cpuSem.Cap()
	for range n {
		store.cpuSem.acquire(PrioInteractive)
	}
	done := make(chan error, 1)
	go func() {
		_, err := store.Path(e)
		done <- err
	}()
	time.Sleep(3 * thumbGenTimeout)
	for range n {
		store.cpuSem.release()
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Path after queueing %v behind a busy pool: %v", 3*thumbGenTimeout, err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Path did not finish")
	}
	store.flightMu.Lock()
	_, memo := store.failed[e.ThumbID]
	store.flightMu.Unlock()
	if memo {
		t.Error("a queued generation was memoized as failed")
	}
}

// TestRootStoreSweepsFaceCropTemps pins ML-31: a crash-stranded face crop temp
// under <cacheDir>/faces is reclaimed by the startup sweep, like the
// rendition tiers' temps; a fresh one (in flight) and a final crop survive.
func TestRootStoreSweepsFaceCropTemps(t *testing.T) {
	cacheDir := t.TempDir()
	shard := filepath.Join(cacheDir, FacesDir, "ab")
	if err := os.MkdirAll(shard, 0o755); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(shard, "abcd.jpg-123.tmp")
	fresh := filepath.Join(shard, "abce.jpg-456.tmp")
	crop := filepath.Join(shard, "abcd.jpg")
	for _, p := range []string{stale, fresh, crop} {
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-2 * staleTmpMaxAge)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}
	if _, err := NewThumbStore(cacheDir); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for fileExists(stale) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if fileExists(stale) {
		t.Error("stale face crop temp survived the startup sweep")
	}
	if !fileExists(fresh) || !fileExists(crop) {
		t.Error("the sweep removed a fresh temp or a final crop")
	}
}
