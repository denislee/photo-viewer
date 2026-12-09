package face

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/dns/photo-viewer/internal/cache"
	"github.com/dns/photo-viewer/internal/scan"
)

// failSpawns makes every daemon spawn fail and shortens the retry backoff.
func failSpawns(t *testing.T) {
	t.Helper()
	orig, origBackoff := spawnDaemonFn, spawnRetryBackoff
	spawnDaemonFn = func() (*daemon, error) { return nil, errors.New("fake spawn failure") }
	spawnRetryBackoff = 10 * time.Millisecond
	t.Cleanup(func() { spawnDaemonFn, spawnRetryBackoff = orig, origBackoff })
}

// shortIdle shortens daemonIdleTimeout and spawnRetryBackoff for one test.
func shortIdle(t *testing.T, idle time.Duration) {
	t.Helper()
	oldIdle, oldBackoff := daemonIdleTimeout, spawnRetryBackoff
	daemonIdleTimeout, spawnRetryBackoff = idle, 20*time.Millisecond
	t.Cleanup(func() { daemonIdleTimeout, spawnRetryBackoff = oldIdle, oldBackoff })
}

// jobLibrary indexes n photos /lib/p<i>.jpg and returns a Job builder.
func jobLibrary(t *testing.T, n int) (*cache.Index, func(i int) Job) {
	t.Helper()
	idx := testIndex(t)
	rs := make([]scan.Result, n)
	for i := range rs {
		rs[i] = scan.Result{Path: fmt.Sprintf("/lib/p%d.jpg", i), Type: scan.TypePhoto, Size: 1, ModTime: time.Unix(1, 0)}
	}
	idx.ReconcileBatch(rs)
	return idx, func(i int) Job {
		path := fmt.Sprintf("/lib/p%d.jpg", i)
		return Job{Entry: cache.Entry{Type: scan.TypePhoto, Path: path}, ThumbPath: path, ThumbMod: 9}
	}
}

func submitWithin(p *Pipeline, j Job, d time.Duration) bool {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	return p.SubmitBlocking(ctx, j)
}

// TestWorkersSurviveFailedIdleRespawn is B-1's regression test: after an
// idle close, one failed respawn per worker (the venv being rebuilt, EMFILE)
// must not take the workers down; once the helper spawns again the next job
// is processed. Negative control: the old worker returned on the first
// failed respawn, so liveWorkers reached 0 and every Submit was refused.
func TestWorkersSurviveFailedIdleRespawn(t *testing.T) {
	var fd fakeDaemons
	fd.install(t)
	shortIdle(t, 100*time.Millisecond)
	idx, job := jobLibrary(t, 8)

	p := NewPipeline(idx, nil)
	p.enabled.Store(true)
	p.Start(context.Background())
	defer p.Stop()
	workers := int(p.liveWorkers.Load())

	if !submitWithin(p, job(0), time.Second) {
		t.Fatal("first job refused")
	}
	waitFor(t, "the first job", func() bool { return idx.LoadFaceFreshness()["/lib/p0.jpg"] == 9 })
	waitFor(t, "idle daemons to be closed", func() bool { return fd.alive() == 0 })

	// Every worker's respawn fails once.
	fd.failNext.Store(int32(workers))
	for i := 1; fd.failed.Load() < int32(workers); i++ {
		if i > 50 {
			t.Fatalf("only %d of %d spawns failed", fd.failed.Load(), workers)
		}
		submitWithin(p, job(i%7+1), 200*time.Millisecond)
		time.Sleep(5 * time.Millisecond)
	}

	if live := p.liveWorkers.Load(); live <= 0 {
		t.Fatalf("liveWorkers = %d after one failed respawn per worker, want > 0", live)
	}
	last := job(7)
	waitFor(t, "the job after the spawn was restored", func() bool {
		submitWithin(p, last, 200*time.Millisecond)
		return idx.LoadFaceFreshness()["/lib/p7.jpg"] == 9
	})
}

// TestStartRebuildsDeadPool is B-1's other half: once every worker gave up
// (the helper kept failing to spawn), Start — which Settings › Recheck now
// calls — builds a new pool, and a job submitted afterwards is processed.
// Negative control: the old Start was a no-op while p.cancel was set, so
// the job was refused.
func TestStartRebuildsDeadPool(t *testing.T) {
	var fd fakeDaemons
	fd.install(t)
	shortIdle(t, time.Minute)
	idx, job := jobLibrary(t, 2)

	p := NewPipeline(idx, nil)
	p.enabled.Store(true)
	fd.failNext.Store(1 << 20) // the helper is broken
	p.Start(context.Background())
	defer p.Stop()

	deadline := time.Now().Add(5 * time.Second)
	for p.liveWorkers.Load() > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("workers still alive (%d) with a helper that never spawns", p.liveWorkers.Load())
		}
		submitWithin(p, job(0), 50*time.Millisecond)
	}

	fd.failNext.Store(0) // repaired
	p.Start(context.Background())
	if !submitWithin(p, job(1), 2*time.Second) {
		t.Fatal("job refused after Start on a dead pool")
	}
	waitFor(t, "the job after the rebuild", func() bool { return idx.LoadFaceFreshness()["/lib/p1.jpg"] == 9 })
}

// TestDaemonsSpawnLazily is ML-42's regression test: Start spawns no
// helper daemon (each one is 300–500 MB of dlib), and one job spawns one.
// Negative control: the old Start spawned one per worker at once.
func TestDaemonsSpawnLazily(t *testing.T) {
	var fd fakeDaemons
	fd.install(t)
	shortIdle(t, time.Minute)
	idx, job := jobLibrary(t, 1)

	p := NewPipeline(idx, nil)
	p.enabled.Store(true)
	p.Start(context.Background())
	defer p.Stop()

	time.Sleep(200 * time.Millisecond)
	if n := fd.spawned(); n != 0 {
		t.Fatalf("spawned %d daemons with nothing submitted, want 0", n)
	}
	if !submitWithin(p, job(0), time.Second) {
		t.Fatal("job refused")
	}
	waitFor(t, "the job", func() bool { return idx.LoadFaceFreshness()["/lib/p0.jpg"] == 9 })
	if n := fd.spawned(); n != 1 {
		t.Errorf("spawned %d daemons for one job, want 1", n)
	}
}

// TestFreshRejectMirrorReleasedWhenIdle is ML-50's regression test: after
// every worker's idle timer has fired, a pass whose submits are all
// rejected as fresh reloads the freshness mirror without any job reaching
// a worker; the pipeline-level idle timer must release it again.
// Negative control: the old code kept the reloaded mirror for good.
func TestFreshRejectMirrorReleasedWhenIdle(t *testing.T) {
	var fd fakeDaemons
	fd.install(t)
	const idle = 100 * time.Millisecond
	shortIdle(t, idle)
	idx, job := jobLibrary(t, 1)
	if _, err := idx.WriteFacesForPath("/lib/p0.jpg", 9, nil); err != nil {
		t.Fatal(err)
	}

	p := NewPipeline(idx, nil)
	p.enabled.Store(true)
	p.Start(context.Background())
	defer p.Stop()

	mirror := func() bool {
		p.freshnessMu.RLock()
		defer p.freshnessMu.RUnlock()
		return p.freshness != nil
	}
	// Let every worker's idle timer fire (they are not re-armed: no job).
	time.Sleep(3 * idle)
	waitFor(t, "the mirror to be released", func() bool { return !mirror() })

	if p.SubmitBlocking(context.Background(), job(0)) {
		t.Fatal("a fresh job was accepted")
	}
	if !mirror() {
		t.Fatal("setup: the rejected submit did not load the mirror")
	}
	deadline := time.Now().Add(10 * idle)
	for mirror() {
		if time.Now().After(deadline) {
			t.Fatalf("freshness mirror still loaded %v after the last check", 10*idle)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestFreshnessLoadFailureBacksOff is B-12's regression test: with the DB
// failing, the full-table LoadFaceFreshness is not re-run on every Submit,
// but it is retried once the backoff has passed. Each attempt logs
// "LoadFaceFreshness". Negative control: the old code re-ran it per check.
func TestFreshnessLoadFailureBacksOff(t *testing.T) {
	idx := testIndex(t)
	p := NewPipeline(idx, nil)
	_ = idx.Close()

	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	attempts := func() int { return strings.Count(buf.String(), "LoadFaceFreshness") }

	for range 20 {
		p.hasFreshCached("/lib/a.jpg", 1)
	}
	if n := attempts(); n != 1 {
		t.Fatalf("LoadFaceFreshness attempts = %d over 20 checks, want 1", n)
	}
	p.freshnessMu.Lock()
	p.freshLoadFailed = time.Now().Add(-freshnessRetryBackoff)
	p.freshnessMu.Unlock()
	p.hasFreshCached("/lib/a.jpg", 1)
	if n := attempts(); n != 2 {
		t.Errorf("LoadFaceFreshness attempts = %d after the backoff, want 2", n)
	}
}

// TestDaemonCloseKillsHelperIgnoringEOF is ML-58's regression test: a
// helper that does not exit on stdin EOF is killed and reaped by Close
// within a few seconds instead of parking the worker (and Stop) in Wait.
// Negative control: the old Close waited for the child to exit by itself.
func TestDaemonCloseKillsHelperIgnoringEOF(t *testing.T) {
	cmd := exec.Command("sh", "-c", `trap "" PIPE; exec sleep 30`)
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Skipf("sh not available: %v", err)
	}
	pid := cmd.Process.Pid
	d := &daemon{cmd: cmd, stdin: in, stdout: bufio.NewReader(out)}

	done := make(chan struct{})
	go func() { d.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		_ = cmd.Process.Kill()
		<-done
		t.Fatal("Close did not return within 5 s for a helper ignoring EOF")
	}
	if err := syscall.Kill(pid, 0); err == nil {
		t.Errorf("helper pid %d still exists after Close", pid)
	}
}
