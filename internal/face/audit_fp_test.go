package face

import (
	"bufio"
	"context"
	"errors"
	"math"
	"os/exec"
	"testing"
	"time"

	"github.com/dns/photo-viewer/internal/cache"
	"github.com/dns/photo-viewer/internal/scan"
)

// crashyDaemons installs a stand-in helper that echoes every request (an
// empty detection) except a request whose path contains "crash": then it
// exits, a transport error, as when dlib segfaults on a corrupt thumbnail.
func crashyDaemons(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	orig := spawnDaemonFn
	spawnDaemonFn = func() (*daemon, error) {
		cmd := exec.Command("sh", "-c", `while IFS= read -r l; do case "$l" in *crash*) exit 1;; esac; printf '%s\n' "$l"; done`)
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
		return &daemon{cmd: cmd, stdin: in, stdout: bufio.NewReader(out)}, nil
	}
	t.Cleanup(func() { spawnDaemonFn = orig })
}

func indexPaths(t *testing.T, paths ...string) *cache.Index {
	t.Helper()
	idx := testIndex(t)
	rs := make([]scan.Result, len(paths))
	for k, p := range paths {
		rs[k] = scan.Result{Path: p, Type: scan.TypePhoto, Size: 1, ModTime: time.Unix(1, 0)}
	}
	idx.ReconcileBatch(rs)
	return idx
}

func jobFor(path string) Job {
	return Job{Entry: cache.Entry{Type: scan.TypePhoto, Path: path}, ThumbPath: path, ThumbMod: 9}
}

// TestWorkerSurvivesScatteredCrashes is FP-2: the respawn cap is on crashes
// in a row; crashes spread over a long session, each followed by successful
// detections, must not take the worker down.
func TestWorkerSurvivesScatteredCrashes(t *testing.T) {
	crashyDaemons(t)
	paths := []string{"/lib/crash0.jpg", "/lib/crash1.jpg", "/lib/crash2.jpg", "/lib/crash3.jpg", "/lib/crash4.jpg",
		"/lib/ok0.jpg", "/lib/ok1.jpg", "/lib/ok2.jpg", "/lib/ok3.jpg", "/lib/ok4.jpg", "/lib/last.jpg"}
	idx := indexPaths(t, paths...)
	p := NewPipeline(idx, nil)
	p.enabled.Store(true)
	ctx, cancel := context.WithCancel(context.Background())
	jobs, quit := make(chan Job), make(chan struct{})
	p.wg.Add(1)
	p.liveWorkers.Store(1)
	go p.worker(ctx, jobs, quit)
	t.Cleanup(func() { cancel(); p.wg.Wait() })

	send := func(j Job) {
		t.Helper()
		select {
		case jobs <- j:
		case <-time.After(5 * time.Second):
			t.Fatalf("the worker stopped taking jobs (liveWorkers = %d)", p.liveWorkers.Load())
		}
	}
	for k := range 5 {
		send(jobFor(paths[k]))
		ok := paths[5+k]
		send(jobFor(ok))
		waitFor(t, ok+" to be detected", func() bool { return idx.LoadFaceFreshness()[ok] == 9 })
	}
	send(jobFor("/lib/last.jpg"))
	waitFor(t, "the last job", func() bool { return idx.LoadFaceFreshness()["/lib/last.jpg"] == 9 })
	if n := p.liveWorkers.Load(); n != 1 {
		t.Errorf("liveWorkers = %d, want 1", n)
	}
}

// TestCrashingPathIsSkipped is FP-2's other half: a file that crashed the
// helper maxPathCrashes times is not submitted again this session.
func TestCrashingPathIsSkipped(t *testing.T) {
	crashyDaemons(t)
	idx := indexPaths(t, "/lib/crash.jpg")
	p := NewPipeline(idx, nil)
	p.enabled.Store(true)
	p.Start(context.Background())
	defer p.Stop()
	j := jobFor("/lib/crash.jpg")
	idle := func() bool {
		p.freshnessMu.RLock()
		defer p.freshnessMu.RUnlock()
		return len(p.pending) == 0
	}
	for range maxPathCrashes {
		if !submitWithin(p, j, time.Second) {
			t.Fatal("job refused before it crashed the helper")
		}
		time.Sleep(20 * time.Millisecond)
		waitFor(t, "the crash", idle)
	}
	if submitWithin(p, j, 200*time.Millisecond) {
		t.Error("a file that keeps crashing the helper was submitted again")
	}
	if n := p.liveWorkers.Load(); n <= 0 {
		t.Errorf("liveWorkers = %d", n)
	}
}

func emb(vals map[int]float32) []float32 {
	out := make([]float32, 128)
	for k, v := range vals {
		out[k] = v
	}
	return out
}

func detect(e []float32) []Detection {
	return []Detection{{BBox: [4]int{10, 10, 50, 50}, Embedding: e, Quality: 1, ImgW: 256, ImgH: 256}}
}

func clusterOfPath(t *testing.T, idx *cache.Index, path string) cache.Cluster {
	t.Helper()
	fs := idx.FacesForPath(path)
	if len(fs) != 1 || !fs[0].ClusterID.Valid {
		t.Fatalf("faces of %s = %+v, want one clustered face", path, fs)
	}
	for _, c := range idx.AllClusters() {
		if c.ID == fs[0].ClusterID.Int64 {
			return c
		}
	}
	t.Fatalf("cluster %d not found", fs[0].ClusterID.Int64)
	return cache.Cluster{}
}

// TestDeleteKeepsClusterCacheInSync is FP-3 and FP-4: a delete takes its
// faces out of the stored centroids; the pipeline's cached centroid must not
// put them back on the next write, and its freshness mirror must forget the
// path so a restore from the trash is re-detected.
func TestDeleteKeepsClusterCacheInSync(t *testing.T) {
	a, b, c := "/lib/a.jpg", "/lib/b.jpg", "/lib/c.jpg"
	idx := indexPaths(t, a, b, c)
	p := NewPipeline(idx, nil)
	e1 := emb(map[int]float32{0: 1})
	e2 := emb(map[int]float32{0: 1, 1: 0.1})
	e3 := emb(map[int]float32{0: 1, 2: 0.1})
	p.assignAndPersist(jobFor(a), detect(e1))
	p.assignAndPersist(jobFor(b), detect(e2))
	if !p.hasFreshCached(b, 9) {
		t.Fatal("b not fresh after its detection")
	}

	if err := p.RemoveEntries(idx, []string{b}); err != nil {
		t.Fatal(err)
	}
	if p.hasFreshCached(b, 9) {
		t.Error("the freshness mirror still holds the deleted path: a restore would not be re-detected (FP-4)")
	}
	p.assignAndPersist(jobFor(c), detect(e3))
	cl := clusterOfPath(t, idx, c)
	if got := clusterOfPath(t, idx, a); got.ID != cl.ID {
		t.Fatalf("c joined cluster %d, a is in %d", cl.ID, got.ID)
	}
	if math.Abs(float64(cl.Centroid[1])) > 1e-6 || math.Abs(float64(cl.Centroid[2])-0.05) > 1e-6 {
		t.Errorf("centroid = [%g %g %g …], want the mean of a and c [1 0 0.05] (the deleted face was counted back in)",
			cl.Centroid[0], cl.Centroid[1], cl.Centroid[2])
	}
}

// TestDetectionOfDeletedFileWritesNothing is FP-5: a job finishing after its
// file was deleted must not write orphan faces or clusters.
func TestDetectionOfDeletedFileWritesNothing(t *testing.T) {
	idx := indexPaths(t, "/lib/a.jpg")
	p := NewPipeline(idx, nil)
	p.assignAndPersist(jobFor("/lib/gone.jpg"), detect(emb(map[int]float32{0: 1})))
	if fs := idx.FacesForPath("/lib/gone.jpg"); len(fs) != 0 {
		t.Errorf("%d orphan faces written for an unindexed path", len(fs))
	}
	if cs := idx.AllClusters(); len(cs) != 0 {
		t.Errorf("%d clusters created for an unindexed path", len(cs))
	}
	if p.hasFreshCached("/lib/gone.jpg", 9) {
		t.Error("an unindexed path was marked fresh")
	}
}

// TestFailedClusterLoadSkipsJob is FP-6: a failed read of the clusters must
// not be cached as "no clusters", which makes every face a new group.
func TestFailedClusterLoadSkipsJob(t *testing.T) {
	a, b := "/lib/a.jpg", "/lib/b.jpg"
	idx := indexPaths(t, a, b)
	p := NewPipeline(idx, nil)
	p.assignAndPersist(jobFor(a), detect(emb(map[int]float32{0: 1})))
	p.InvalidateClusters()

	orig := loadClusters
	loadClusters = func(*cache.Index) ([]cache.Cluster, error) { return nil, errors.New("database is locked") }
	p.assignAndPersist(jobFor(b), detect(emb(map[int]float32{0: 1, 1: 0.05})))
	loadClusters = orig

	if n := len(idx.AllClusters()); n != 1 {
		t.Errorf("%d clusters after a failed cluster load, want 1 (a new singleton was made)", n)
	}
	if p.hasFreshCached(b, 9) {
		t.Error("the skipped job was marked fresh; it would never be retried")
	}
	// The next try loads the clusters and joins a's group.
	p.assignAndPersist(jobFor(b), detect(emb(map[int]float32{0: 1, 1: 0.05})))
	if clusterOfPath(t, idx, b).ID != clusterOfPath(t, idx, a).ID {
		t.Error("b did not join a's cluster once the load succeeded")
	}
}

// indexAndPersist indexes j's path, then runs assignAndPersist: the pipeline
// writes nothing for a path with no entries row (FP-5).
func indexAndPersist(p *Pipeline, j Job, dets []Detection) bool {
	p.idx.ReconcileBatch([]scan.Result{{Path: j.Entry.Path, Type: scan.TypePhoto, Size: 1, ModTime: time.Unix(1, 0)}})
	return p.assignAndPersist(j, dets)
}
