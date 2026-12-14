package webserver

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dns/photo-viewer/internal/cache"
	"github.com/dns/photo-viewer/internal/scan"
)

// TestAPIFavoriteConcurrentToggles pins WS-4: a toggle without "on" is one
// atomic flip, so N concurrent toggles leave the flag at N%2 and hand back
// exactly N/2 "favorite": true answers. The old read-then-write toggle let
// two presses both read 0 and both write 1.
func TestAPIFavoriteConcurrentToggles(t *testing.T) {
	_, ts, cleanup := fixture(t, 1)
	defer cleanup()
	// fixture names its one file 000000.jpg under <tmp>/lib; recover it from
	// the page API rather than guessing the temp path.
	resp, err := http.Get(ts.URL + "/api/page?from=all")
	if err != nil {
		t.Fatal(err)
	}
	var page struct {
		Items []cellJSON `json:"items"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&page); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if len(page.Items) != 1 {
		t.Fatalf("got %d items, want 1", len(page.Items))
	}
	id := page.Items[0].ID

	const n = 100
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		trues int
	)
	start := make(chan struct{})
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/favorite", strings.NewReader(`{"id":"`+id+`"}`))
			req.Header.Set("Content-Type", "application/json")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Error(err)
				return
			}
			defer resp.Body.Close()
			var got struct {
				Favorite bool `json:"favorite"`
			}
			if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
				t.Error(err)
				return
			}
			if got.Favorite {
				mu.Lock()
				trues++
				mu.Unlock()
			}
		}()
	}
	close(start)
	wg.Wait()
	if trues != n/2 {
		t.Errorf("%d of %d toggles answered favorite=true, want %d (lost update)", trues, n, n/2)
	}
	resp, err = http.Get(ts.URL + "/api/page?from=all")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(&page); err != nil {
		t.Fatal(err)
	}
	if page.Items[0].Favorite {
		t.Error("after an even number of toggles the photo is a favorite")
	}
}

func TestToggleFavoriteMissingRow(t *testing.T) {
	idx, err := cache.Load(filepath.Join(t.TempDir(), "i.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	if _, err := idx.ToggleFavorite("/nope.jpg"); err == nil {
		t.Error("ToggleFavorite on a missing row returned nil error")
	}
	p := "/lib/a.jpg"
	idx.ReconcileBatch([]scan.Result{{Path: p, Type: scan.TypePhoto, Size: 1, ModTime: time.Now()}})
	for i, want := range []bool{true, false, true} {
		got, err := idx.ToggleFavorite(p)
		if err != nil || got != want {
			t.Errorf("toggle %d = %v, %v; want %v", i, got, err, want)
		}
	}
}
