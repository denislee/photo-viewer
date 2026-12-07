package workpool

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
)

func TestRunIndexedVisitsEveryIndexOnce(t *testing.T) {
	for _, workers := range []int{0, 1, 3, 64} {
		const n = 500
		hits := make([]int32, n)
		RunIndexed(context.Background(), n, workers, func(i int) { atomic.AddInt32(&hits[i], 1) })
		for i, h := range hits {
			if h != 1 {
				t.Fatalf("workers=%d: index %d ran %d times, want 1", workers, i, h)
			}
		}
	}
}

func TestRunIndexedStopsClaimingOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var ran, late atomic.Int64
	var cancelled atomic.Bool
	RunIndexed(ctx, 10000, 4, func(i int) {
		if cancelled.Load() {
			late.Add(1)
		}
		if ran.Add(1) == 10 {
			cancel()
			cancelled.Store(true)
		}
	})
	// A worker may have passed its ctx check just before cancel returned, so
	// at most one index per worker starts afterwards. (Counting from the 10th
	// call instead is timing-dependent: under -race the other workers finish
	// several calls while cancel runs.)
	if got := late.Load(); got > 4 {
		t.Errorf("%d calls started after cancel returned, want at most 4 (one per worker)", got)
	}
	if got := ran.Load(); got >= 10000 {
		t.Errorf("ran all %d calls despite the cancel", got)
	}
}

func TestRunStreamProcessesEveryItem(t *testing.T) {
	var mu sync.Mutex
	seen := map[int]bool{}
	RunStream(context.Background(), 4, func(yield func(int) bool) {
		for i := range 300 {
			if !yield(i) {
				return
			}
		}
	}, func(i int) {
		mu.Lock()
		seen[i] = true
		mu.Unlock()
	})
	if len(seen) != 300 {
		t.Errorf("processed %d distinct items, want 300", len(seen))
	}
}

func TestRunStreamCancelStopsProducer(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var produced, processed atomic.Int64
	RunStream(ctx, 2, func(yield func(int) bool) {
		for i := 0; ; i++ {
			if !yield(i) {
				return
			}
			produced.Add(1)
		}
	}, func(int) {
		if processed.Add(1) == 5 {
			cancel()
		}
	})
	if produced.Load() > 1000 {
		t.Errorf("producer kept going after cancel: %d items", produced.Load())
	}
}
