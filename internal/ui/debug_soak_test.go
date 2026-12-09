package ui

import "testing"

func TestParseStatmRSS(t *testing.T) {
	if got := parseStatmRSS("12345 678 90 1 0 2 0\n", 4096); got != 678*4096 {
		t.Fatalf("rss = %d, want %d", got, 678*4096)
	}
	for _, bad := range []string{"", "1", "1 x"} {
		if got := parseStatmRSS(bad, 4096); got != 0 {
			t.Fatalf("parseStatmRSS(%q) = %d, want 0", bad, got)
		}
	}
}

// TestSoakEvaluate: growth is measured from the first cycle (which fills the
// bounded caches), not from the pre-viewer baseline.
func TestSoakEvaluate(t *testing.T) {
	mk := func(rss ...float64) *soakReport {
		r := &soakReport{TolRSSMiB: 10, TolHeapMiB: 5}
		for _, v := range rss {
			r.Samples = append(r.Samples, soakSample{RSSMiB: v, HeapInuseMiB: v / 10})
		}
		return r
	}
	ok := mk(200, 300, 305, 308) // +100 in cycle 1 is cache fill, then +8
	ok.evaluate()
	if !ok.Pass || ok.GrowthRSS != 8 {
		t.Fatalf("steady run: pass=%v growth=%v", ok.Pass, ok.GrowthRSS)
	}
	leak := mk(200, 300, 330, 360) // keeps growing after cycle 1
	leak.evaluate()
	if leak.Pass {
		t.Fatalf("growing run passed: growth=%v", leak.GrowthRSS)
	}
	short := mk(200, 300)
	short.evaluate()
	if short.Pass || short.Error == "" {
		t.Fatal("a run with one cycle must not pass")
	}
	failed := mk(200, 300, 300)
	failed.Error = "frames stalled"
	failed.evaluate()
	if failed.Pass {
		t.Fatal("a run with an error must not pass")
	}
}
