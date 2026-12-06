package webserver

import (
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestThumbVersionedCaching covers TC-10: a /thumb URL carrying the entry's
// current version (?v=<mtime>) is cacheable for a year as immutable; an
// unversioned URL, or one carrying a stale version, keeps the revalidating
// day-long policy; and neither is ever "public", since the photos are private.
func TestThumbVersionedCaching(t *testing.T) {
	_, ts, cleanup := fixture(t, 3)
	defer cleanup()

	resp, err := http.Get(ts.URL + "/api/page?from=all&p=1")
	if err != nil {
		t.Fatal(err)
	}
	var payload struct {
		Items []struct {
			ID string `json:"id"`
			V  int64  `json:"v"`
		} `json:"items"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if len(payload.Items) == 0 {
		t.Fatal("no items")
	}
	it := payload.Items[0]
	// Entry 0's fixture mtime is 2024-01-01 00:00:00 UTC.
	if want := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC).Unix(); it.V != want {
		t.Fatalf("/api/page v = %d, want the source mtime %d", it.V, want)
	}

	headers := func(url string) http.Header {
		t.Helper()
		// A conditional GET with the matching ETag answers 304 without
		// generating the (synthetic, undecodable) source's thumbnail, and
		// carries the same Cache-Control as a 200.
		req, _ := http.NewRequest("GET", url, nil)
		req.Header.Set("If-None-Match", `"`+it.ID+"-"+strconv.FormatInt(it.V, 10)+`"`)
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, r.Body)
		r.Body.Close()
		if r.StatusCode != http.StatusNotModified {
			t.Fatalf("GET %s = %d, want 304", url, r.StatusCode)
		}
		return r.Header
	}

	versioned := headers(ts.URL + "/thumb/" + it.ID + "?v=" + strconv.FormatInt(it.V, 10))
	if cc := versioned.Get("Cache-Control"); cc != immutableCacheControl {
		t.Errorf("versioned Cache-Control = %q, want %q", cc, immutableCacheControl)
	}
	for _, url := range []string{
		ts.URL + "/thumb/" + it.ID,
		ts.URL + "/thumb/" + it.ID + "?v=" + strconv.FormatInt(it.V-1, 10),
	} {
		cc := headers(url).Get("Cache-Control")
		if cc != thumbCacheControl || strings.Contains(cc, "immutable") {
			t.Errorf("%s Cache-Control = %q, want %q", url, cc, thumbCacheControl)
		}
	}
	for _, cc := range []string{thumbCacheControl, immutableCacheControl, displayCacheControl} {
		if strings.Contains(cc, "public") {
			t.Errorf("Cache-Control %q lets shared caches store private photos", cc)
		}
	}
}

// TestGalleryLinksVersionedThumbs checks both places that build grid cells —
// the server-rendered first page and grid.js for later pages — link the
// versioned URL. Negative control: dropping "?v=" from either makes this
// fail, and the browser falls back to daily revalidation.
func TestGalleryLinksVersionedThumbs(t *testing.T) {
	_, ts, cleanup := fixture(t, 3)
	defer cleanup()
	resp, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), `?v=`+strconv.FormatInt(time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC).Unix(), 10)) {
		t.Error("server-rendered cells do not link versioned /thumb URLs")
	}
	if !strings.Contains(gridJS, `'/thumb/' + item.id + '?v=' + item.v`) {
		t.Error("grid.js does not build versioned /thumb URLs")
	}
}
