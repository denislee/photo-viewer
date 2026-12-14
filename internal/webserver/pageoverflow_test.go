package webserver

import (
	"io"
	"math"
	"net/http"
	"strconv"
	"testing"
)

// TestHugePageDoesNotPanic pins WS-2: a p= large enough to overflow
// (page-1)*pageSize used to wrap the trash offset negative and panic the
// handler with "slice bounds out of range".
func TestHugePageDoesNotPanic(t *testing.T) {
	ts, cleanup := trashFixture(t, 3)
	defer cleanup()
	for _, p := range []string{"46116860184273881", strconv.Itoa(math.MaxInt), "9223372036854775807"} {
		for _, path := range []string{"/trash?p=" + p, "/api/page?from=trash&p=" + p} {
			resp, err := http.Get(ts.URL + path)
			if err != nil {
				t.Fatalf("GET %s: %v (handler panicked?)", path, err)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Errorf("GET %s = %d, want 200", path, resp.StatusCode)
			}
		}
	}
}

func TestPageSliceHugePage(t *testing.T) {
	all := []int{1, 2, 3}
	for _, page := range []int{math.MaxInt, math.MaxInt / pageSize, 46116860184273881, 2} {
		got, next := pageSlice(all, page)
		if len(got) != 0 || next {
			t.Errorf("pageSlice(page=%d) = %v,%v, want empty,false", page, got, next)
		}
	}
	if got, next := pageSlice(all, 1); len(got) != 3 || next {
		t.Errorf("pageSlice(page=1) = %v,%v", got, next)
	}
	if n := pageNumber(strconv.Itoa(math.MaxInt)); n != maxPage {
		t.Errorf("pageNumber(MaxInt) = %d, want %d", n, maxPage)
	}
}
