package webserver

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/jpeg"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dns/photo-viewer/internal/cache"
	"github.com/dns/photo-viewer/internal/scan"
	"github.com/dns/photo-viewer/internal/tools"
)

// TestRenditionRequestStopsOnDisconnect pins B-14: /thumb and /display run
// under the request's context, so a request whose client already left
// generates nothing, while a live request still gets its rendition.
func TestRenditionRequestStopsOnDisconnect(t *testing.T) {
	tmp := t.TempDir()
	libRoot := filepath.Join(tmp, "lib")
	if err := os.MkdirAll(libRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	idx, err := cache.Load(filepath.Join(tmp, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { idx.Close() })
	store, err := cache.NewThumbStore(tmp)
	if err != nil {
		t.Fatal(err)
	}
	display, err := cache.NewDisplayStore(tmp)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 640, 480)), nil); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(libRoot, "a.jpg")
	if err := os.WriteFile(src, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	mt := time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(src, mt, mt); err != nil {
		t.Fatal(err)
	}
	// Indexed as larger than displayPassThroughMaxBytes so /display renders.
	idx.ReconcileBatch([]scan.Result{{Path: src, Type: scan.TypePhoto, Size: 4 << 20, ModTime: mt}})
	s := New(idx, store, display, libRoot, filepath.Join(libRoot, ".photo-viewer-trash"))
	h := s.handler("")
	id := cache.ThumbIDFor(src)
	e, ok := s.lookupEntry(id)
	if !ok {
		t.Fatal("entry not found")
	}

	gone, cancel := context.WithCancel(context.Background())
	cancel()
	for _, route := range []string{"/thumb/", "/display/"} {
		req := httptest.NewRequest("GET", "http://127.0.0.1"+route+id, nil).WithContext(gone)
		h.ServeHTTP(httptest.NewRecorder(), req)
	}
	if store.Has(e) {
		t.Error("/thumb generated a thumbnail for a client that had left")
	}
	if display.Has(e) {
		t.Error("/display generated a rendition for a client that had left")
	}

	for _, route := range []string{"/thumb/", "/display/"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", "http://127.0.0.1"+route+id, nil))
		if rec.Code != http.StatusOK {
			t.Errorf("live %s request: status %d", route, rec.Code)
		}
	}
}

// shimFfmpeg puts an executable "ffmpeg" running script first on PATH.
func shimFfmpeg(t *testing.T, script string) {
	t.Helper()
	if !tools.Ffmpeg() {
		t.Skip("ffmpeg probe is false; transcodeSegment would refuse to run")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ffmpeg"), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// TestHLSFollowersShareRealFailure pins B-13: when the leader's ffmpeg really
// fails, the followers waiting on it return its error instead of taking the
// lead one after another, so a broken source is transcoded once, not N times.
func TestHLSFollowersShareRealFailure(t *testing.T) {
	count := filepath.Join(t.TempDir(), "runs")
	t.Setenv("PV_SHIM_COUNT", count)
	shimFfmpeg(t, `echo run >> "$PV_SHIM_COUNT"
sleep 0.5
echo "corrupt input" >&2
exit 1
`)
	s, id, cleanup := indexedVideoServer(t, 14000)
	defer cleanup()
	e, _ := s.lookupEntry(id)
	dst := s.hlsSegPath(id, 0)
	s.hlsInit()

	errs := make(chan error, 3)
	go func() { errs <- s.transcodeSegment(context.Background(), e, 0, dst) }()
	for deadline := time.Now().Add(5 * time.Second); ; {
		s.hlsFlightMu.Lock()
		_, led := s.hlsInflight[dst]
		s.hlsFlightMu.Unlock()
		if led {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("leader never registered")
		}
		time.Sleep(2 * time.Millisecond)
	}
	for range 2 {
		go func() { errs <- s.transcodeSegment(context.Background(), e, 0, dst) }()
	}
	for range 3 {
		select {
		case err := <-errs:
			if err == nil {
				t.Error("transcodeSegment succeeded against a failing ffmpeg")
			}
		case <-time.After(30 * time.Second):
			t.Fatal("transcodeSegment never returned")
		}
	}
	data, _ := os.ReadFile(count)
	if runs := strings.Count(string(data), "run"); runs != 1 {
		t.Errorf("ffmpeg ran %d times for one failing segment, want 1", runs)
	}
}

// lockedBuffer is a bytes.Buffer safe for the log package's concurrent writes.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) Len() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Len()
}

// TestHLSTranscodeStderrBounded pins ML-59: an ffmpeg that floods stderr with
// 10 MB and fails leaves at most ~64 KB in the returned error and in the log.
func TestHLSTranscodeStderrBounded(t *testing.T) {
	shimFfmpeg(t, `head -c 10000000 /dev/zero | tr '\0' e >&2
exit 1
`)
	s, id, cleanup := indexedVideoServer(t, 14000)
	defer cleanup()
	e, _ := s.lookupEntry(id)
	dst := s.hlsSegPath(id, 0)

	var logged lockedBuffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	err := s.transcodeSegment(context.Background(), e, 0, dst)
	if err == nil {
		t.Fatal("transcodeSegment succeeded against a failing ffmpeg")
	}
	const limit = 64<<10 + 1024
	if n := logged.Len(); n > limit {
		t.Errorf("logged %d bytes of ffmpeg stderr, want <= %d", n, limit)
	}
	var te *tools.Error
	if errors.As(err, &te) && len(te.Stderr) > limit {
		t.Errorf("returned error keeps %d bytes of stderr, want <= %d", len(te.Stderr), limit)
	}
	if n := len(err.Error()); n > limit {
		t.Errorf("error text is %d bytes, want <= %d", n, limit)
	}
}
