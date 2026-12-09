package face

import (
	"bufio"
	"context"
	"errors"
	"os/exec"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/dns/photo-viewer/internal/cache"
	"github.com/dns/photo-viewer/internal/scan"
)

// fakeDaemons substitutes spawnDaemonFn with `cat`, which echoes each
// request line back: Detect parses {"path": …} as a reply with no
// detections, so a job runs end to end without the real helper.
type fakeDaemons struct {
	mu   sync.Mutex
	pids []int
	// failNext makes that many coming spawns fail (counted in failed).
	failNext atomic.Int32
	failed   atomic.Int32
}

func (f *fakeDaemons) install(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("cat"); err != nil {
		t.Skip("cat not available")
	}
	orig := spawnDaemonFn
	spawnDaemonFn = func() (*daemon, error) {
		if f.failNext.Add(-1) >= 0 {
			f.failed.Add(1)
			return nil, errors.New("fake spawn failure")
		}
		f.failNext.Store(0)
		cmd := exec.Command("cat")
		in, err := cmd.StdinPipe()
		if err != nil {
			return nil, err
		}
		out, err := cmd.StdoutPipe()
		if err != nil {
			return nil, err
		}
		if err := cmd.Start(); err != nil {
			return nil, err
		}
		f.mu.Lock()
		f.pids = append(f.pids, cmd.Process.Pid)
		f.mu.Unlock()
		return &daemon{cmd: cmd, stdin: in, stdout: bufio.NewReader(out)}, nil
	}
	t.Cleanup(func() { spawnDaemonFn = orig })
}

func (f *fakeDaemons) spawned() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.pids)
}

// alive counts spawned daemons not reaped yet (a reaped pid answers ESRCH).
func (f *fakeDaemons) alive() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, pid := range f.pids {
		if syscall.Kill(pid, 0) == nil {
			n++
		}
	}
	return n
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestIdleWorkersCloseDaemonsAndReleaseCaches is ML-03's and ML-13's
// regression test: once no job arrives for daemonIdleTimeout every worker
// closes its helper daemon and the pipeline drops its cluster cache and
// freshness mirror; the next job respawns a daemon and is processed.
// Negative control: without the idle timer the daemons stay alive for the
// whole session and the caches stay loaded.
func TestIdleWorkersCloseDaemonsAndReleaseCaches(t *testing.T) {
	var fd fakeDaemons
	fd.install(t)
	old := daemonIdleTimeout
	daemonIdleTimeout = 100 * time.Millisecond
	t.Cleanup(func() { daemonIdleTimeout = old })

	idx := testIndex(t)
	idx.ReconcileBatch([]scan.Result{
		{Path: "/lib/a.jpg", Type: scan.TypePhoto, Size: 1, ModTime: time.Unix(1, 0)},
		{Path: "/lib/b.jpg", Type: scan.TypePhoto, Size: 1, ModTime: time.Unix(1, 0)},
	})
	p := NewPipeline(idx, nil)
	p.enabled.Store(true)
	p.Start(context.Background())
	defer p.Stop()

	job := func(path string) Job {
		return Job{Entry: cache.Entry{Type: scan.TypePhoto, Path: path}, ThumbPath: path, ThumbMod: 9}
	}
	p.Submit(job("/lib/a.jpg"))
	waitFor(t, "the first job", func() bool { return idx.LoadFaceFreshness()["/lib/a.jpg"] == 9 })
	if fd.spawned() == 0 {
		t.Fatal("no daemon spawned")
	}

	waitFor(t, "idle daemons to be closed", func() bool { return fd.alive() == 0 })
	waitFor(t, "the caches to be released", func() bool {
		p.freshnessMu.RLock()
		fresh := p.freshness
		p.freshnessMu.RUnlock()
		p.clusterMu.Lock()
		ok, cl, ex := p.clusterCacheOK, p.cachedClusters, p.exemplars
		p.clusterMu.Unlock()
		return fresh == nil && !ok && cl == nil && ex == nil
	})

	before := fd.spawned()
	p.Submit(job("/lib/b.jpg"))
	waitFor(t, "the job after idling", func() bool { return idx.LoadFaceFreshness()["/lib/b.jpg"] == 9 })
	if fd.spawned() <= before {
		t.Errorf("spawned = %d after the idle job, want a respawn (> %d)", fd.spawned(), before)
	}
	// /lib/a.jpg is still known fresh after the mirror was dropped.
	if !p.hasFreshCached("/lib/a.jpg", 9) {
		t.Error("freshness lost after the idle release")
	}
}

// TestReleaseIdleKeepsCachesWhileWorkPending: the idle release must not
// drop the caches while a job is queued or being detected.
func TestReleaseIdleKeepsCachesWhileWorkPending(t *testing.T) {
	p := NewPipeline(testIndex(t), nil)
	p.hasFreshCached("/x.jpg", 1) // loads the mirror
	p.markPending(photoJob())
	p.releaseIdle()
	p.freshnessMu.RLock()
	loaded := p.freshness != nil
	p.freshnessMu.RUnlock()
	if !loaded {
		t.Fatal("releaseIdle dropped the freshness mirror while a job was pending")
	}
	p.unmarkPending(photoJob())
	p.releaseIdle()
	p.freshnessMu.RLock()
	loaded = p.freshness != nil
	p.freshnessMu.RUnlock()
	if loaded {
		t.Error("releaseIdle kept the freshness mirror with nothing pending")
	}
}

// TestMarkFreshAfterInvalidateStillReloads is U-2's regression test: a job
// finishing after InvalidateClusters dropped the mirror must not leave a
// 1-entry map behind, or every other path looks stale on the next Submit.
// Negative control: the old markFresh created that map and /lib/a.jpg read
// as stale.
func TestMarkFreshAfterInvalidateStillReloads(t *testing.T) {
	idx := testIndex(t)
	idx.ReconcileBatch([]scan.Result{
		{Path: "/lib/a.jpg", Type: scan.TypePhoto, Size: 1, ModTime: time.Unix(1, 0)},
		{Path: "/lib/b.jpg", Type: scan.TypePhoto, Size: 1, ModTime: time.Unix(1, 0)},
	})
	if _, err := idx.WriteFacesForPath("/lib/a.jpg", 5, nil); err != nil {
		t.Fatal(err)
	}
	p := NewPipeline(idx, nil)
	if !p.hasFreshCached("/lib/a.jpg", 5) {
		t.Fatal("setup: /lib/a.jpg should be fresh")
	}
	p.InvalidateClusters()
	if _, err := idx.WriteFacesForPath("/lib/b.jpg", 7, nil); err != nil {
		t.Fatal(err)
	}
	p.markFresh("/lib/b.jpg", 7)
	if !p.hasFreshCached("/lib/a.jpg", 5) {
		t.Error("/lib/a.jpg looks stale after markFresh on a dropped mirror")
	}
	if !p.hasFreshCached("/lib/b.jpg", 7) {
		t.Error("/lib/b.jpg not fresh after its write")
	}
}

// TestFreshnessLoadErrorRetries is U-2's other half: a failed bulk load
// leaves the mirror unloaded so the next check retries, instead of an
// empty map that says nothing is fresh for the rest of the session.
func TestFreshnessLoadErrorRetries(t *testing.T) {
	idx := testIndex(t)
	p := NewPipeline(idx, nil)
	_ = idx.Close()
	if p.hasFreshCached("/lib/a.jpg", 1) {
		t.Fatal("closed index: nothing can be fresh")
	}
	p.freshnessMu.RLock()
	m := p.freshness
	p.freshnessMu.RUnlock()
	if m != nil {
		t.Errorf("mirror after a failed load = %#v, want nil (retry next time)", m)
	}
}

// TestPipelineDropsReapedClusters is ML-19's pipeline half: a re-detection
// that empties an unnamed cluster (which WriteFacesForPath now deletes)
// drops it from the cache too, so no later face is sent to a cluster id
// that is gone. Negative control: the cache kept the empty cluster.
func TestPipelineDropsReapedClusters(t *testing.T) {
	idx := testIndex(t)
	p := NewPipeline(idx, nil)
	job := func(path string, mod int64) Job {
		return Job{Entry: cache.Entry{Type: scan.TypePhoto, Path: path}, ThumbMod: mod}
	}
	p.assignAndPersist(job("/a.jpg", 1), []Detection{{Embedding: axisVec(0)}})
	p.assignAndPersist(job("/b.jpg", 1), []Detection{{Embedding: axisVec(5)}})
	// /a.jpg re-detected with no face: its cluster empties.
	p.assignAndPersist(job("/a.jpg", 2), nil)
	if got := len(idx.AllClusters()); got != 1 {
		t.Fatalf("stored clusters = %d, want 1 (the emptied one reaped)", got)
	}
	p.clusterMu.Lock()
	n := len(p.cachedClusters)
	p.clusterMu.Unlock()
	if n != 1 {
		t.Errorf("cached clusters = %d, want 1", n)
	}
	// A face like /a.jpg's old one gets a live cluster.
	p.assignAndPersist(job("/c.jpg", 1), []Detection{{Embedding: axisVec(0)}})
	known := map[int64]bool{}
	for _, c := range idx.AllClusters() {
		known[c.ID] = true
	}
	for _, f := range idx.FacesForPath("/c.jpg") {
		if !known[f.ClusterID.Int64] {
			t.Errorf("face %d points at missing cluster %d", f.ID, f.ClusterID.Int64)
		}
	}
}
