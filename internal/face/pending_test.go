package face

import (
	"context"
	"testing"

	"github.com/dns/photo-viewer/internal/cache"
	"github.com/dns/photo-viewer/internal/scan"
)

// TestSubmitRefusesPendingDuplicate is the regression for a pass that ends
// while workers are still on its last jobs: an immediate second pass (Recheck)
// must not queue the same (path, thumb mtime) again and detect it twice. Once
// the job is processed (unmarked), the same job may be queued again, and a
// job for a newer thumbnail is never blocked by an older pending one.
func TestSubmitRefusesPendingDuplicate(t *testing.T) {
	p := &Pipeline{jobs: make(chan Job, 4), freshness: map[string]int64{}}
	p.enabled.Store(true)
	p.liveWorkers.Store(1)
	ctx := context.Background()
	j := Job{Entry: cache.Entry{Path: "/lib/a.jpg", Type: scan.TypePhoto}, ThumbMod: 100}

	if !p.SubmitBlocking(ctx, j) {
		t.Fatal("first submit refused")
	}
	if p.SubmitBlocking(ctx, j) {
		t.Fatal("an identical job was queued while the first is still pending")
	}
	newer := j
	newer.ThumbMod = 200
	if !p.SubmitBlocking(ctx, newer) {
		t.Fatal("a job for a newer thumbnail was refused")
	}

	p.unmarkPending(<-p.jobs) // what process does when it finishes
	p.unmarkPending(<-p.jobs)
	if !p.SubmitBlocking(ctx, j) {
		t.Fatal("the job could not be queued again after it was processed")
	}
}
