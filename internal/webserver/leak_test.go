package webserver

import (
	"bufio"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/dns/photo-viewer/internal/scan"
)

// bigFile creates a sparse file of size bytes.
func bigFile(t *testing.T, size int64) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "big.bin")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(size); err != nil {
		t.Fatal(err)
	}
	f.Close()
	return p
}

// fileServer serves path with http.ServeContent (the /media path's shape) and
// reports on done when the handler returns.
func fileServer(path string, done chan<- error) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f, err := os.Open(path)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		defer f.Close()
		fi, _ := f.Stat()
		http.ServeContent(w, r, "big.bin", fi.ModTime(), f)
		done <- nil
	})
}

// stalledGet opens a connection, sends a GET and never reads the response.
func stalledGet(t *testing.T, url string) net.Conn {
	t.Helper()
	conn, err := net.Dial("tcp", url[len("http://"):])
	if err != nil {
		t.Fatal(err)
	}
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetReadBuffer(4096)
	}
	fmt.Fprintf(conn, "GET /big HTTP/1.1\r\nHost: x\r\n\r\n")
	return conn
}

// TestWriteStallDropsStalledClient is the ML-29 (1) regression: with the stall
// deadline, a /media-style response to a client that stopped reading ends
// within the stall timeout instead of holding its goroutine forever. The
// negative control serves the same response without the middleware.
func TestWriteStallDropsStalledClient(t *testing.T) {
	old := writeStallTimeout
	writeStallTimeout = 300 * time.Millisecond
	t.Cleanup(func() { writeStallTimeout = old })
	path := bigFile(t, 256<<20)

	t.Run("with stall deadline", func(t *testing.T) {
		done := make(chan error, 1)
		ts := httptest.NewServer(writeStallDeadline(fileServer(path, done)))
		defer ts.Close()
		conn := stalledGet(t, ts.URL)
		defer conn.Close()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("handler still writing to a stalled client after 5s")
		}
	})

	t.Run("negative control: no stall deadline", func(t *testing.T) {
		done := make(chan error, 1)
		ts := httptest.NewServer(fileServer(path, done))
		defer ts.Close()
		conn := stalledGet(t, ts.URL)
		select {
		case <-done:
			t.Fatal("handler returned without the middleware; the regression check proves nothing")
		case <-time.After(2 * time.Second):
		}
		conn.Close() // release the handler
		<-done
	})
}

// TestWriteStallKeepsSteadyStream: a client that reads slowly but steadily for
// far longer than the stall timeout gets the whole file, i.e. the deadline is
// re-armed while a single ServeContent/sendfile copy progresses.
func TestWriteStallKeepsSteadyStream(t *testing.T) {
	old := writeStallTimeout
	writeStallTimeout = 300 * time.Millisecond
	t.Cleanup(func() { writeStallTimeout = old })
	const size = 24 << 20
	path := bigFile(t, size)
	done := make(chan error, 1)
	ts := httptest.NewServer(writeStallDeadline(fileServer(path, done)))
	defer ts.Close()

	conn, err := net.Dial("tcp", ts.URL[len("http://"):])
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetReadBuffer(64 << 10)
	}
	fmt.Fprintf(conn, "GET /big HTTP/1.1\r\nHost: x\r\n\r\n")
	br := bufio.NewReaderSize(conn, 64<<10)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	start := time.Now()
	buf := make([]byte, 128<<10)
	var got int64
	for {
		n, err := resp.Body.Read(buf)
		got += int64(n)
		if err != nil {
			if !errors.Is(err, io.EOF) {
				t.Fatalf("stream cut after %d bytes (%s): %v", got, time.Since(start), err)
			}
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got != size {
		t.Fatalf("got %d bytes, want %d", got, size)
	}
	if el := time.Since(start); el < 2*writeStallTimeout {
		t.Logf("stream took only %s; the test did not outlast the stall timeout", el)
	}
}

// recordingRW is a ResponseWriter whose ReadFrom records the readers it gets.
type recordingRW struct {
	httptest.ResponseRecorder
	srcs []io.Reader
}

func (r *recordingRW) ReadFrom(src io.Reader) (int64, error) {
	r.srcs = append(r.srcs, src)
	return io.Copy(io.Discard, src)
}

// TestStallWriterReadFromKeepsSendfileShape: the chunked ReadFrom hands the
// underlying writer single-level *io.LimitedReader values over the *os.File,
// the only shape net's sendfile path accepts, and consumes the caller's limit.
func TestStallWriterReadFromKeepsSendfileShape(t *testing.T) {
	path := bigFile(t, 3*stallChunk+10)
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	rw := &recordingRW{}
	sw := &stallWriter{ResponseWriter: rw, rc: http.NewResponseController(rw)}
	lr := &io.LimitedReader{R: f, N: 3*stallChunk + 5}
	n, err := sw.ReadFrom(lr)
	if err != nil || n != 3*stallChunk+5 {
		t.Fatalf("ReadFrom = %d, %v", n, err)
	}
	if lr.N != 0 {
		t.Errorf("caller's limit left at %d, want 0", lr.N)
	}
	if len(rw.srcs) != 4 {
		t.Errorf("got %d chunks, want 4", len(rw.srcs))
	}
	for i, s := range rw.srcs {
		l, ok := s.(*io.LimitedReader)
		if !ok {
			t.Fatalf("chunk %d: %T, want *io.LimitedReader", i, s)
		}
		if _, ok := l.R.(*os.File); !ok {
			t.Errorf("chunk %d wraps %T, want *os.File (sendfile)", i, l.R)
		}
	}
}

// TestGzipWriterPooledWithoutResponse is the ML-29 (2) regression: the gzip
// writer returned to the pool no longer references the finished response.
func TestGzipWriterPooledWithoutResponse(t *testing.T) {
	rec := httptest.NewRecorder()
	gw := &gzipResponseWriter{ResponseWriter: rec}
	gw.Header().Set("Content-Type", "text/html")
	_, _ = gw.Write([]byte("<p>hi</p>"))
	gz := gw.gz
	if gz == nil {
		t.Fatal("response was not compressed")
	}
	_ = gw.Close()
	if dst := gzipDest(gz); dst != reflect.TypeOf(io.Discard) {
		t.Errorf("pooled gzip.Writer still writes to %v, want io.Discard", dst)
	}
}

// gzipDest returns the dynamic type of gz's unexported destination writer.
func gzipDest(gz *gzip.Writer) reflect.Type {
	v := reflect.ValueOf(gz).Elem().FieldByName("w")
	if v.IsNil() {
		return nil
	}
	return v.Elem().Type()
}

// videoServer is indexedVideoServer with a real ffmpeg clip as the source.
func videoServer(t *testing.T, seconds int) (*Server, string) {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	s, id, cleanup := indexedVideoServer(t, int64(seconds)*1000)
	t.Cleanup(cleanup)
	e, ok := s.lookupEntry(id)
	if !ok {
		t.Fatal("video entry not found")
	}
	vid := e.Path + ".mkv"
	makeTestVideo(t, vid, seconds)
	if err := os.Rename(vid, e.Path); err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(e.Path)
	s.index.ReconcileBatch([]scan.Result{{
		Path: e.Path, Type: scan.TypeVideo, Size: info.Size(), ModTime: info.ModTime(),
		DurationMs: int64(seconds) * 1000,
	}})
	return s, id
}

// TestHLSFollowerRetriesAfterCancelledLeader is the U-4 regression: a follower
// whose leader gave up because the leader's own client disconnected transcodes
// the segment itself instead of failing.
func TestHLSFollowerRetriesAfterCancelledLeader(t *testing.T) {
	s, id := videoServer(t, 8)
	e, _ := s.lookupEntry(id)
	dst := s.hlsSegPath(id, 0)

	// Saturate the transcode slots so the leader parks waiting for one.
	s.hlsInit()
	for range cap(s.hlsSem) {
		s.hlsSem <- struct{}{}
	}
	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	leaderErr := make(chan error, 1)
	go func() { leaderErr <- s.transcodeSegment(leaderCtx, e, 0, dst) }()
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
		time.Sleep(5 * time.Millisecond)
	}
	followerErr := make(chan error, 1)
	go func() { followerErr <- s.transcodeSegment(context.Background(), e, 0, dst) }()
	time.Sleep(100 * time.Millisecond) // let the follower park on the leader

	cancelLeader()
	if err := <-leaderErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("leader err = %v, want context.Canceled", err)
	}
	for range cap(s.hlsSem) {
		<-s.hlsSem
	}
	select {
	case err := <-followerErr:
		if err != nil {
			t.Fatalf("follower failed after its leader's client left: %v", err)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("follower never finished")
	}
	if _, err := os.Stat(dst); err != nil {
		t.Errorf("segment not written: %v", err)
	}
}

// TestHLSRenameFailureRemovesTemp is the ML-29 (3) regression: when the final
// rename fails, the transcoded seg<k>.ts.tmp is removed.
func TestHLSRenameFailureRemovesTemp(t *testing.T) {
	s, id := videoServer(t, 8)
	e, _ := s.lookupEntry(id)
	dst := s.hlsSegPath(id, 0)
	// A non-empty directory at dst makes the rename fail; age it so it does not
	// pass for a fresh segment.
	if err := os.MkdirAll(filepath.Join(dst, "block"), 0o755); err != nil {
		t.Fatal(err)
	}
	old := e.ModTime.Add(-time.Hour)
	if err := os.Chtimes(dst, old, old); err != nil {
		t.Fatal(err)
	}
	if err := s.transcodeSegment(context.Background(), e, 0, dst); err == nil {
		t.Fatal("expected the rename onto a directory to fail")
	}
	if _, err := os.Stat(dst + ".tmp"); !os.IsNotExist(err) {
		t.Errorf("temp segment left behind after a failed rename: %v", err)
	}
}
