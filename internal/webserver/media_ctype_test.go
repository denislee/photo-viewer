package webserver

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/dns/photo-viewer/internal/cache"
	"github.com/dns/photo-viewer/internal/scan"
)

// TestMediaNeverSniffsContentType pins WS-5: an original whose extension has
// no known type (RAW, unusual containers) is served as
// application/octet-stream, never as whatever http.DetectContentType guesses
// from its bytes — a crafted x.dng beginning with <html><script> must not come
// back as text/html. The extensions are ones Go's builtin MIME table lacks, so
// the test does not depend on the host's mime.types.
func TestMediaNeverSniffsContentType(t *testing.T) {
	tmp := t.TempDir()
	libRoot := filepath.Join(tmp, "lib")
	if err := os.MkdirAll(libRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	idx, err := cache.Load(filepath.Join(tmp, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	store, err := cache.NewThumbStore(tmp)
	if err != nil {
		t.Fatal(err)
	}
	payload := []byte("<html><script>alert(1)</script></html>")
	var results []scan.Result
	var paths []string
	for _, name := range []string{"x.dng", "x.cr2", "x.nef", "x.arw", "x.rw2"} {
		p := filepath.Join(libRoot, name)
		if err := os.WriteFile(p, payload, 0o644); err != nil {
			t.Fatal(err)
		}
		results = append(results, scan.Result{Path: p, Type: scan.TypeRAW, Size: int64(len(payload)), ModTime: time.Now()})
		paths = append(paths, p)
	}
	idx.ReconcileBatch(results)
	// display nil: /display passes every original through, the other route
	// that hands an original to http.ServeFile.
	s := New(idx, store, nil, libRoot, filepath.Join(libRoot, ".photo-viewer-trash"))
	h := s.handler("")
	for _, p := range paths {
		for _, route := range []string{"/media/", "/display/"} {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1"+route+cache.ThumbIDFor(p), nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("%s%s: status %d", route, filepath.Base(p), rec.Code)
			}
			if ct := rec.Header().Get("Content-Type"); ct != "application/octet-stream" {
				t.Errorf("%s%s: Content-Type %q, want application/octet-stream", route, filepath.Base(p), ct)
			}
		}
	}
}
