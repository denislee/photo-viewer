package thumb

import "testing"

// TestTapsCacheBoundedByBytes pins TH-8: contributor tables for huge sources
// (~32 bytes per source sample) must not accumulate past the byte budget, and
// cached tables are still reused.
func TestTapsCacheBoundedByBytes(t *testing.T) {
	tapsMu.Lock()
	saved, savedBytes := tapsCache, tapsCacheBytes
	tapsCache, tapsCacheBytes = map[tapsKey]*taps{}, 0
	tapsMu.Unlock()
	t.Cleanup(func() {
		tapsMu.Lock()
		tapsCache, tapsCacheBytes = saved, savedBytes
		tapsMu.Unlock()
	})

	if a, b := cachedTaps(256, 4000), cachedTaps(256, 4000); a != b {
		t.Error("small table not reused from the cache")
	}
	for sw := 12000; sw < 12040; sw++ { // display/export of large scans
		cachedTaps(2048, sw)
		cachedTaps(256, sw)
	}
	tapsMu.Lock()
	total := 0
	for _, tb := range tapsCache {
		total += tb.bytes()
	}
	tapsMu.Unlock()
	if total > tapsCacheBudget {
		t.Errorf("tapsCache holds %d bytes, budget %d", total, tapsCacheBudget)
	}
}
