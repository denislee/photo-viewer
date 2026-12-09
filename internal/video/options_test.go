package video

import (
	"os"
	"testing"
	"time"
)

// TestPlayerOptionsDemuxerCache covers ML-02: libmpv keeps its demuxer cache
// allocated after stop, so the options must not force the cache on and must
// keep its byte caps small (32 MiB forward, 8 MiB back) on both render paths.
func TestPlayerOptionsDemuxerCache(t *testing.T) {
	for _, gl := range []bool{false, true} {
		opts := map[string]string{}
		for _, kv := range playerOptions(gl) {
			opts[kv[0]] = kv[1]
		}
		if v, ok := opts["cache"]; ok && v == "yes" {
			t.Errorf("gl=%v: cache=yes forces mpv's demuxer cache on for local files", gl)
		}
		if got := opts["demuxer-max-bytes"]; got != "32MiB" {
			t.Errorf("gl=%v: demuxer-max-bytes = %q, want 32MiB", gl, got)
		}
		if got := opts["demuxer-max-back-bytes"]; got != "8MiB" {
			t.Errorf("gl=%v: demuxer-max-back-bytes = %q, want 8MiB", gl, got)
		}
		if opts["vo"] != "libmpv" || opts["loop-file"] != "inf" {
			t.Errorf("gl=%v: base options missing: %v", gl, opts)
		}
	}
}

// waitTrims waits until at least want heap trims have started and finished.
func waitTrims(t *testing.T, want int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for trims.Load() < want || trimming.Load() {
		if time.Now().After(deadline) {
			t.Fatalf("trims = %d (running %v), want >= %d", trims.Load(), trimming.Load(), want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestTrimHeapAsync checks the malloc_trim helper runs off the caller and
// collapses overlapping calls.
func TestTrimHeapAsync(t *testing.T) {
	waitTrims(t, trims.Load()) // a trim from an earlier test would absorb ours
	before := trims.Load()
	trimHeapAsync()
	waitTrims(t, before+1)
}

// TestCloseAndStopTrimHeap covers ML-02 #3: stopping a loaded clip and
// closing the player both hand libmpv's freed buffers back to the OS.
func TestCloseAndStopTrimHeap(t *testing.T) {
	path := os.Getenv("PV_CROP_VIDEO")
	if path == "" {
		t.Skip("set PV_CROP_VIDEO to a video file to run the Stop/Close trim test")
	}
	p, err := New(func() {})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := p.Load(path); err != nil {
		t.Fatalf("Load: %v", err)
	}
	waitTrims(t, trims.Load())
	before := trims.Load()
	p.Stop()
	waitTrims(t, before+1)
	before = trims.Load()
	p.Close()
	waitTrims(t, before+1)
}

// TestStopTrimsAfterTeardown covers ML-40: mpv tears a stopped file down on
// its core thread some 30 ms after Stop returns, so a trim started by Stop
// itself finds the decoder and demuxer buffers still allocated. The trim must
// wait until mpv is idle, when the heap it sees is what is left after the stop.
func TestStopTrimsAfterTeardown(t *testing.T) {
	path := os.Getenv("PV_CROP_VIDEO")
	if path == "" {
		t.Skip("set PV_CROP_VIDEO to a video file to run the Stop trim test")
	}
	if heapInUse() == 0 {
		t.Skip("no mallinfo2 on this libc")
	}
	p, err := New(func() {})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Close()
	if err := p.Load(path); err != nil {
		t.Fatalf("Load: %v", err)
	}
	// Play for a while so the demuxer and decoders hold their buffers.
	for deadline := time.Now().Add(1500 * time.Millisecond); time.Now().Before(deadline); {
		p.Render(640, 360)
		time.Sleep(10 * time.Millisecond)
	}
	waitTrims(t, trims.Load())
	playing := heapInUse()
	before := trims.Load()
	p.Stop()
	waitTrims(t, before+1)
	// Whatever the stop frees is freed by now, and every trim it causes ran.
	time.Sleep(500 * time.Millisecond)
	waitTrims(t, before+1)
	after := heapInUse()
	atTrim := trimHeapInUse.Load()
	freed := playing - after
	t.Logf("C heap in use: playing %d KiB, at the last trim %d KiB, settled %d KiB",
		playing>>10, atTrim>>10, after>>10)
	if freed < 1<<20 {
		t.Skipf("the stop freed only %d KiB; use a larger clip", freed>>10)
	}
	if atTrim-after > freed/4 {
		t.Fatalf("the last trim after Stop ran with %d KiB of the %d KiB the stop frees still allocated",
			(atTrim-after)>>10, freed>>10)
	}
}
