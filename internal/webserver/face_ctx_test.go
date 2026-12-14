package webserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"

	"github.com/dns/photo-viewer/internal/face"
)

// TestFaceRequestStopsOnDisconnect pins WS-3: /face builds a missing
// thumbnail under the request's context (at background priority, like /thumb),
// so a request whose client already left generates nothing and writes nothing,
// while a live request still gets its crop.
func TestFaceRequestStopsOnDisconnect(t *testing.T) {
	s, _, st, cleanup := peopleFixture(t)
	defer cleanup()
	h := s.handler("")
	e, ok := s.lookupEntry(st.thumbID)
	if !ok {
		t.Fatal("entry not found")
	}
	f, ok := s.index.FaceLite(st.faceID)
	if !ok {
		t.Fatal("face not found")
	}
	crop := face.ThumbPath(s.faceCacheDir, face.CropFor(f).Key)
	url := "http://127.0.0.1/face/" + strconv.FormatInt(st.faceID, 10)

	gone, cancel := context.WithCancel(context.Background())
	cancel()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", url, nil).WithContext(gone))
	if s.store.Has(e) {
		t.Error("/face generated a thumbnail for a client that had left")
	}
	if _, err := os.Stat(crop); err == nil {
		t.Error("/face cut a crop for a client that had left")
	}
	if rec.Body.Len() != 0 {
		t.Errorf("/face wrote %d bytes for a client that had left", rec.Body.Len())
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", url, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("live /face request: status %d", rec.Code)
	}
	if !s.store.Has(e) {
		t.Error("live /face request did not build the thumbnail")
	}
}
