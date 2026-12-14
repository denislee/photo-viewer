package face

import (
	"context"
	"errors"
	"image"
	"log"
	"os"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dns/photo-viewer/internal/cache"
	"github.com/dns/photo-viewer/internal/scan"
)

// Tunables for the worker pool. See Start (maxWorkers), process (detectTimeout)
// and worker (maxDaemonRespawns) for how each is used.
const (
	// maxWorkers caps the number of concurrent daemons. Each pv-face-detect
	// --server child loads dlib + numpy (~300–500 MB RSS), so on a 16-core box
	// one-per-CPU would burn 5–8 GB and thrash OpenMP threads. Each worker
	// drives one long-running daemon, so 4 in flight already keeps the
	// disk/CPU busy without the memory blow-up.
	maxWorkers = 4
	// detectTimeout bounds a single Detect call. A HOG detect on a thumbnail is
	// tens of milliseconds; 60s is a generous ceiling that still guarantees a
	// wedged helper unblocks shutdown on its own even before the parent ctx is
	// cancelled — this is what breaks the old Stop deadlock.
	detectTimeout = 60 * time.Second
	// maxDaemonRespawns caps how many times a worker will restart a crashing
	// helper before giving up, so a permanently-broken install (e.g. a dlib
	// segfault on every thumb) degrades loudly instead of spin-restarting.
	// It also caps consecutive failed spawns (with spawnRetryBackoff between
	// them) before a worker gives up.
	maxDaemonRespawns = 3
	// maxPathCrashes is how many times one (path, thumbnail) may crash the
	// helper before the session stops submitting it (FP-2), so a single bad
	// file can neither burn a worker's respawn budget nor be retried on
	// every pass.
	maxPathCrashes = 2
)

// daemonIdleTimeout is how long a worker keeps its pv-face-detect daemon
// (dlib + models, ~300–500 MB RSS) with no job before closing it (ML-03).
// The next job respawns it, which costs ~1–3 s: fine for background work,
// and it hands back up to 2 GB while the app sits idle after a pass. The
// same idle moment drops the pipeline's in-memory caches (ML-13). A var so
// tests can shorten it.
var daemonIdleTimeout = 60 * time.Second

// spawnDaemonFn starts a helper daemon; a var so tests can count spawns
// and substitute a stand-in process.
var spawnDaemonFn = spawnDaemon

// spawnRetryBackoff is how long a worker whose daemon failed to spawn stops
// taking jobs before it tries again on the next one (B-1): the venv being
// rebuilt by `make face-deps`, a Python upgrade or EMFILE is usually
// transient. After maxDaemonRespawns consecutive failures the worker gives
// up; Start rebuilds a pool whose workers all gave up. A var so tests can
// shorten it.
var spawnRetryBackoff = 30 * time.Second

// freshnessRetryBackoff is how long a failed bulk load of the freshness
// mirror is not retried (B-12): on a persistent DB error every Submit would
// otherwise re-run the full-table query under the freshness write lock.
const freshnessRetryBackoff = 10 * time.Second

// loadClusters reads the cluster cache; a seam so tests can fail it (FP-6).
var loadClusters = (*cache.Index).AllClustersErr

// Job is one unit of face work.
type Job struct {
	Entry     cache.Entry
	ThumbPath string
	ThumbMod  int64 // mtime of the thumbnail used for invalidation
}

// OnClusterChange is called after a face creates a new cluster. The GUI
// passes a debounced refresh of its People views.
type OnClusterChange func()

// Pipeline owns a worker pool that detects faces and writes them into the
// index. The pool is started once via Start and fed via Submit; Stop cancels
// in-flight work and waits for workers to finish.
type Pipeline struct {
	idx      *cache.Index
	jobs     chan Job
	quit     chan struct{}
	wg       sync.WaitGroup
	mu       sync.Mutex
	cancel   context.CancelFunc
	onChange OnClusterChange
	// enabled is read lock-free by acceptJob on every Submit while Recheck can
	// flip it from another goroutine, so it's atomic rather than mu-guarded.
	enabled atomic.Bool
	// liveWorkers counts workers currently able to consume jobs. Start seeds it
	// with the worker count; each worker decrements it on exit (daemon spawn
	// failure, repeated crashes, or Stop). acceptJob refuses new work once it
	// hits zero so SubmitBlocking can't park forever on a channel that nothing
	// will ever read — the failure mode when every worker's spawnDaemon failed.
	liveWorkers atomic.Int32

	// clusterMu guards the in-memory cluster cache and serialises the
	// assignment step across workers. Detection runs in parallel; only the
	// short cluster-search/update is serialised so two workers can't both
	// invent a new cluster for the same face.
	clusterMu      sync.Mutex
	cachedClusters []cache.Cluster
	clusterCacheOK bool
	// exemplars (confirmed faces) are loaded with the cluster cache and
	// dropped with it, so a Mutate that confirms a face is seen next assign.
	exemplars []cache.Exemplar
	// assigner wraps exemplars + maxSq; rebuilt with the cluster cache so
	// its per-person exemplar grouping is built once, not per job.
	assigner *Assigner
	// maxSq is the strictness threshold (squared); guarded by clusterMu.
	maxSq float64

	// freshnessMu guards freshness, an in-memory mirror of the latest
	// thumb_mtime stored per-path in entries.face_thumb_mtime (F5-01).
	// acceptJob consults it instead of running a COUNT(*) per Submit.
	// Populated lazily on first need; updated by process() after it
	// successfully writes faces.
	freshnessMu sync.RWMutex
	freshness   map[string]int64
	// pending holds the (path → thumb mtime) of jobs accepted into the queue
	// and not yet processed, guarded by freshnessMu. acceptJob refuses an
	// identical job while it is pending: a pass that ends while workers are
	// still on its last jobs, followed at once by another pass (Recheck, a
	// scan), would otherwise queue them a second time and detect twice.
	// Reset by Start, since jobs left in an old queue are never processed.
	pending map[string]int64
	// freshLoadFailed is when the last bulk load of the mirror failed
	// (zero if none), guarded by freshnessMu (B-12).
	freshLoadFailed time.Time

	// The pipeline-level idle release (ML-50): freshUse is the UnixNano of
	// the last freshness check, and idleArmed is set while a timer is
	// pending that releases the caches once no check happened for the idle
	// timeout. Worker idle timers only run when a job reached that worker,
	// so a pass whose submits are all rejected as fresh needs this one.
	freshUse  atomic.Int64
	idleArmed atomic.Bool

	// crashes counts, per path, the helper crashes its job caused, and
	// poisoned holds the (path → thumb mtime) that reached maxPathCrashes:
	// acceptJob refuses them for the rest of the session (FP-2). Both
	// guarded by freshnessMu; a changed thumbnail is tried again.
	crashes  map[string]int
	poisoned map[string]int64
}

// NewPipeline returns a pipeline. If pv-face-detect is missing, the pipeline
// is disabled — Submit becomes a no-op and Start returns immediately. This
// matches the graceful-degrade behaviour of the thumbnail backends.
func NewPipeline(idx *cache.Index, onChange OnClusterChange) *Pipeline {
	p := &Pipeline{
		idx:      idx,
		onChange: onChange,
	}
	p.enabled.Store(Available())
	return p
}

// Enabled reports whether the helper binary was found on construction.
func (p *Pipeline) Enabled() bool {
	return p.enabled.Load()
}

// Recheck re-probes the helper and updates Enabled. Returns the fresh
// status. Caller is responsible for calling Start afterwards if the state
// flipped from off → on; this function never starts or stops workers on
// its own, to avoid surprising the caller.
func (p *Pipeline) Recheck() Status {
	// refreshProbe (not cachedProbe) so a newly-installed or newly-broken helper
	// is actually re-probed and the memoised result is refreshed for the next
	// Available()/NewPipeline hot-path caller.
	s := refreshProbe()
	p.enabled.Store(s.Working)
	return s
}

// Start spins up workers. Calling Start while workers are running is a
// no-op; when every worker has given up (the helper kept failing to spawn
// or kept crashing), Start retires that dead pool and builds a new one
// (B-1), so a Recheck after the helper is repaired brings detection back.
func (p *Pipeline) Start(parent context.Context) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.enabled.Load() {
		return
	}
	if p.cancel != nil {
		if p.liveWorkers.Load() > 0 {
			return
		}
		// Every worker has returned from its loop (liveWorkers is
		// decremented on the way out), so nothing reads the old channels;
		// Stop's wg.Wait still covers their last deferred steps.
		p.cancel()
		p.cancel = nil
	}
	ctx, cancel := context.WithCancel(parent)
	p.cancel = cancel
	// Detection is CPU-bound (HOG + dlib feature extraction) and each worker
	// drives one long-running daemon, so one-per-CPU is the natural ceiling;
	// maxWorkers then caps the daemon count so we don't spawn a dlib child per
	// core on big machines. Floor of 2 so even a single-core box overlaps I/O
	// and compute.
	n := min(max(runtime.NumCPU(), 2), maxWorkers)
	jobs := make(chan Job, n*4)
	quit := make(chan struct{})
	p.freshnessMu.Lock()
	p.pending = nil
	p.freshnessMu.Unlock()
	p.jobs = jobs
	p.quit = quit
	p.liveWorkers.Store(int32(n))
	// Pass the channels in rather than reading the fields: Stop nils the fields
	// to stop accepting new work, but a worker must keep draining the exact
	// channel it started on.
	for range n {
		p.wg.Add(1)
		go p.worker(ctx, jobs, quit)
	}
}

// Stop asks the workers to drain what's already queued and exit, then waits for
// them. Use this for graceful drain at end of run (e.g. the GUI shutting down).
// Safe to call multiple times.
//
// Shutdown is signalled by closing the private quit channel, NOT the jobs
// channel. Closing jobs would race any in-flight Submit/SubmitBlocking that has
// already passed acceptJob but not yet sent, panicking the whole process; the
// jobs channel is therefore never closed. Workers observe quit, best-effort
// drain the buffer, and return; the parent ctx is cancelled only afterwards so
// the drain itself isn't interrupted.
func (p *Pipeline) Stop() {
	p.mu.Lock()
	quit := p.quit
	p.quit = nil
	p.jobs = nil // reject new submissions (acceptJob sees nil)
	cancel := p.cancel
	p.cancel = nil
	p.mu.Unlock()
	if quit == nil {
		return // never started, or already stopped
	}
	close(quit)
	p.wg.Wait()
	// Release the parent ctx after workers have drained so callers can re-Start
	// and any leftover subprocess is reaped.
	if cancel != nil {
		cancel()
	}
}

// Submit enqueues an entry for face detection. Non-photo types and entries
// that already have fresh face rows are skipped cheaply. Never blocks: if the
// queue is full the job is dropped (better than holding up the scan flush).
func (p *Pipeline) Submit(j Job) {
	jobs, ok := p.acceptJob(j)
	if !ok {
		return
	}
	select {
	case jobs <- j:
	default:
		// queue full; drop. The next directory open will re-submit.
		p.unmarkPending(j)
	}
}

// SubmitBlocking is the variant the GUI detection pass uses: it blocks
// until the job is accepted by a worker. Returns false if the pipeline is
// stopped or the entry isn't a face candidate, so callers can stop early.
func (p *Pipeline) SubmitBlocking(ctx context.Context, j Job) bool {
	jobs, ok := p.acceptJob(j)
	if !ok {
		return false
	}
	// Re-poll liveWorkers while parked. acceptJob's check can go stale in a
	// narrow window: every worker can exit (all daemons crash past the respawn
	// cap) after we're already blocked on a full buffer, and the caller's ctx
	// may never cancel. The ticker guarantees we notice a drained pool and bail
	// instead of blocking forever. In the common case the send wins immediately
	// and the ticker never fires.
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			p.unmarkPending(j)
			return false
		case jobs <- j:
			return true
		case <-ticker.C:
			if p.liveWorkers.Load() <= 0 {
				p.unmarkPending(j)
				return false
			}
		}
	}
}

// markPending records j as queued unless an identical job already is; it
// reports whether j may be queued. Marked before the send, so a worker that
// finishes j at once can't have its unmark overtaken by the mark.
func (p *Pipeline) markPending(j Job) bool {
	p.freshnessMu.Lock()
	defer p.freshnessMu.Unlock()
	if mt, ok := p.pending[j.Entry.Path]; ok && mt == j.ThumbMod {
		return false
	}
	if p.pending == nil {
		p.pending = map[string]int64{}
	}
	p.pending[j.Entry.Path] = j.ThumbMod
	return true
}

// unmarkPending drops j's pending mark (processed, dropped, or abandoned).
func (p *Pipeline) unmarkPending(j Job) {
	p.freshnessMu.Lock()
	if mt, ok := p.pending[j.Entry.Path]; ok && mt == j.ThumbMod {
		delete(p.pending, j.Entry.Path)
	}
	p.freshnessMu.Unlock()
}

// CandidateTypes are the media types eligible for face detection.
var CandidateTypes = []scan.MediaType{scan.TypePhoto, scan.TypeRAW, scan.TypeHEIC}

// Candidate reports whether a media type is eligible for face detection:
// photos, RAW and HEIC. Videos are rejected. Headless callers use it to
// skip work (e.g. stat-ing a thumbnail) for entries the pipeline would refuse.
func Candidate(t scan.MediaType) bool {
	return slices.Contains(CandidateTypes, t)
}

// acceptJob runs the cheap pre-checks and returns the live jobs channel.
func (p *Pipeline) acceptJob(j Job) (chan Job, bool) {
	if !p.enabled.Load() {
		return nil, false
	}
	if !Candidate(j.Entry.Type) {
		return nil, false
	}
	if p.hasFreshCached(j.Entry.Path, j.ThumbMod) || p.isPoisoned(j) {
		return nil, false
	}
	p.mu.Lock()
	jobs := p.jobs
	p.mu.Unlock()
	if jobs == nil {
		return nil, false
	}
	// No live workers means nothing will ever drain the channel; refuse so a
	// blocking SubmitBlocking returns instead of parking forever (the failure
	// mode when every worker's spawnDaemon failed).
	if p.liveWorkers.Load() <= 0 {
		return nil, false
	}
	// Already queued or being detected: the same work is in flight.
	if !p.markPending(j) {
		return nil, false
	}
	return jobs, true
}

// hasFreshCached answers the freshness question from the in-memory mirror.
// On first call it lazily bulk-loads from the index — that single query
// replaces what would otherwise be one COUNT(*) per Submit on every scan.
func (p *Pipeline) hasFreshCached(path string, thumbMod int64) bool {
	p.freshnessMu.RLock()
	m := p.freshness
	p.freshnessMu.RUnlock()
	if m == nil {
		p.freshnessMu.Lock()
		// A failed load is not retried for freshnessRetryBackoff (B-12);
		// until then nothing reads as fresh, as with a failed load.
		if p.freshness == nil && time.Since(p.freshLoadFailed) >= freshnessRetryBackoff {
			p.freshness = p.idx.LoadFaceFreshness()
			if p.freshness == nil {
				p.freshLoadFailed = time.Now()
			}
		}
		p.freshnessMu.Unlock()
	}
	p.armIdleRelease()
	p.freshnessMu.RLock()
	defer p.freshnessMu.RUnlock()
	return p.freshness[path] == thumbMod
}

// armIdleRelease records a use of the freshness mirror and makes sure a
// pipeline-level timer will release the caches once they have gone unused
// for the idle timeout (ML-50). Cheap enough for every Submit: an atomic
// store, and a timer only when none is pending.
func (p *Pipeline) armIdleRelease() {
	p.freshUse.Store(time.Now().UnixNano())
	if p.idleArmed.Load() || !p.idleArmed.CompareAndSwap(false, true) {
		return
	}
	// Read the timeout here, not in the callback, which may outlive a test
	// that shortened it.
	timeout := daemonIdleTimeout
	time.AfterFunc(timeout, func() { p.idleReleaseCheck(timeout) })
}

// idleReleaseCheck runs from the idle timer: it waits out the rest of the
// timeout when the mirror was used since, else releases the caches. While
// work is pending releaseIdle declines; the timer is then re-armed as long
// as the mirror is still loaded (a worker's own idle timer also covers it).
func (p *Pipeline) idleReleaseCheck(timeout time.Duration) {
	if wait := timeout - time.Since(time.Unix(0, p.freshUse.Load())); wait > 0 {
		time.AfterFunc(wait, func() { p.idleReleaseCheck(timeout) })
		return
	}
	p.idleArmed.Store(false)
	if p.releaseIdle() {
		return
	}
	p.freshnessMu.RLock()
	loaded := p.freshness != nil
	p.freshnessMu.RUnlock()
	if loaded && p.idleArmed.CompareAndSwap(false, true) {
		time.AfterFunc(timeout, func() { p.idleReleaseCheck(timeout) })
	}
}

// markFresh records that path now has faces written against thumbMod, so the
// next Submit/process for the same (path, thumbMod) skips re-detection.
//
// When the mirror is not loaded (nil: never loaded, or dropped by
// InvalidateClusters or an idle release) it stays nil. The write is already
// in the index, so the next check's bulk load sees it; creating a 1-entry
// map here used to make that load never happen, and every other path then
// looked stale (U-2).
func (p *Pipeline) markFresh(path string, thumbMod int64) {
	p.freshnessMu.Lock()
	if p.freshness != nil {
		p.freshness[path] = thumbMod
	}
	p.freshnessMu.Unlock()
}

// isPoisoned reports whether j's (path, thumbnail) crashed the helper
// maxPathCrashes times this session.
func (p *Pipeline) isPoisoned(j Job) bool {
	p.freshnessMu.RLock()
	defer p.freshnessMu.RUnlock()
	m, ok := p.poisoned[j.Entry.Path]
	return ok && m == j.ThumbMod
}

// noteCrash records that j's job crashed the helper; at maxPathCrashes the
// (path, thumbnail) is skipped for the rest of the session.
func (p *Pipeline) noteCrash(j Job) {
	p.freshnessMu.Lock()
	defer p.freshnessMu.Unlock()
	if p.crashes == nil {
		p.crashes = map[string]int{}
	}
	p.crashes[j.Entry.Path]++
	if p.crashes[j.Entry.Path] >= maxPathCrashes {
		delete(p.crashes, j.Entry.Path)
		if p.poisoned == nil {
			p.poisoned = map[string]int64{}
		}
		p.poisoned[j.Entry.Path] = j.ThumbMod
		log.Printf("face: %s crashed the helper %d times; skipping it this session", j.Entry.Path, maxPathCrashes)
	}
}

func (p *Pipeline) worker(ctx context.Context, jobs <-chan Job, quit <-chan struct{}) {
	defer p.wg.Done()
	defer p.liveWorkers.Add(-1)

	// The daemon is spawned lazily by the first job (ML-42): Available()
	// already ran --check, and an eager spawn cost 300–500 MB per worker for
	// a minute on every start, even with nothing to detect. d is nil while
	// the worker is idle; the deferred close skips a nil d so we never
	// double-close (double Wait errors).
	var d *daemon
	defer func() {
		if d != nil {
			d.Close()
		}
	}()

	// idle fires after daemonIdleTimeout without a job: the daemon is closed
	// and the pipeline's caches released (ML-03, ML-13). It is re-armed by
	// the next job, so an idle worker doesn't wake up again.
	idle := time.NewTimer(daemonIdleTimeout)
	defer idle.Stop()

	// retry is non-nil while the worker backs off after a failed spawn; it
	// takes no job until it fires, so the queue goes to the other workers.
	var retry <-chan time.Time
	retryTimer := time.NewTimer(spawnRetryBackoff)
	retryTimer.Stop()
	defer retryTimer.Stop()

	respawns, spawnFails := 0, 0
	for {
		in := jobs
		if retry != nil {
			in = nil
		}
		select {
		case <-ctx.Done():
			return
		case <-quit:
			// Graceful stop: process whatever is already buffered, then exit.
			p.drain(ctx, &d, jobs)
			return
		case <-retry:
			retry = nil
		case <-idle.C:
			if d != nil {
				d.Close()
				d = nil
			}
			p.releaseIdle()
		case j, ok := <-in:
			if !ok {
				return // defensive: jobs is never closed
			}
			idle.Reset(daemonIdleTimeout)
			if d == nil {
				nd, err := spawnDaemonFn()
				if err != nil {
					// Keep the worker (B-1): drop this job (the next pass
					// re-submits it) and try again after a backoff. Only a
					// helper that keeps failing takes the worker down.
					p.unmarkPending(j)
					spawnFails++
					if spawnFails >= maxDaemonRespawns {
						log.Printf("face: spawn helper failed %d times; stopping this worker: %v", spawnFails, err)
						return
					}
					log.Printf("face: spawn helper (retrying in %s): %v", spawnRetryBackoff, err)
					retryTimer.Reset(spawnRetryBackoff)
					retry = retryTimer.C
					continue
				}
				spawnFails = 0
				d = nd
			}
			if ok, detected := p.process(ctx, d, j); ok {
				// A detection that went through proves the helper healthy:
				// the cap is on crashes in a row, not over the worker's
				// lifetime, or a long session would lose every worker to
				// rare crashes (FP-2).
				if detected {
					respawns = 0
				}
				continue
			}
			// Transport error: the helper died mid-request (a dlib segfault on
			// a corrupt thumb is the classic trigger). Reap it; the next job
			// spawns a fresh one, so this worker doesn't become a black-hole
			// consumer that silently eats every subsequent job. Cap respawns
			// so a permanently-broken helper degrades loudly instead of
			// spinning.
			d.Close()
			d = nil
			if ctx.Err() != nil {
				return
			}
			p.noteCrash(j)
			respawns++
			if respawns > maxDaemonRespawns {
				log.Printf("face: helper crashed %d times; stopping this worker", respawns)
				return
			}
		}
	}
}

// releaseIdle drops the pipeline's in-memory caches once nothing is queued
// or being detected (ML-13): the cluster cache (every centroid, empty ones
// included) with the exemplars and the assigner, and the freshness mirror,
// whose keys of deleted and moved paths were never pruned. Each reloads
// lazily from the index on the next job, as after InvalidateClusters.
// Called by an idle worker and by the pipeline idle timer (ML-50); a no-op
// while work is pending, which it reports by returning false.
func (p *Pipeline) releaseIdle() bool {
	p.mu.Lock()
	jobs := p.jobs
	p.mu.Unlock()
	if len(jobs) > 0 {
		return false
	}
	p.freshnessMu.Lock()
	if len(p.pending) > 0 {
		p.freshnessMu.Unlock()
		return false
	}
	p.freshness = nil
	p.freshnessMu.Unlock()
	p.clusterMu.Lock()
	p.cachedClusters = nil
	p.exemplars = nil
	p.assigner = nil
	p.clusterCacheOK = false
	p.clusterMu.Unlock()
	return true
}

// drain best-effort processes jobs already sitting in the buffer at Stop time
// so a graceful Stop doesn't discard queued work. It never waits for new
// submissions (the default case returns the instant the buffer is empty) and
// bails if the helper dies mid-drain — completeness here is best-effort since
// the next scan re-detects anything skipped.
// A worker whose daemon was closed for idling spawns one only when a
// buffered job is actually there; *d is updated so the caller closes it.
func (p *Pipeline) drain(ctx context.Context, d **daemon, jobs <-chan Job) {
	for {
		select {
		case j, ok := <-jobs:
			if !ok {
				return
			}
			if *d == nil {
				nd, err := spawnDaemonFn()
				if err != nil {
					p.unmarkPending(j)
					return
				}
				*d = nd
			}
			if ok, _ := p.process(ctx, *d, j); !ok {
				return
			}
		default:
			return
		}
	}
}

// process handles one job: detect faces on the thumbnail, then cluster and
// persist them. It returns false only when the daemon died mid-request (a
// transport error), signalling the worker to respawn it; a per-image skip, a
// successful write, or an already-fresh path all return true (daemon healthy).
// detected reports that the helper answered a detection request.
func (p *Pipeline) process(ctx context.Context, d *daemon, j Job) (daemonOK, detected bool) {
	defer p.unmarkPending(j)
	// Re-check inside the worker — another worker may have handled this
	// path in the interim (e.g. a re-submit from a refresh).
	if p.hasFreshCached(j.Entry.Path, j.ThumbMod) {
		return true, false
	}
	// Bound each detection so a wedged helper can't block Stop indefinitely.
	// On timeout Detect kills the child, so the daemon is dead and we fall
	// through to the transport-error path (respawn).
	detectCtx, cancel := context.WithTimeout(ctx, detectTimeout)
	dets, err := d.Detect(detectCtx, j.ThumbPath)
	cancel()
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("face: detect %s: %v", j.Entry.Path, err)
		}
		// A per-image error means the daemon is healthy and just couldn't
		// handle this one file — skip it and keep the daemon. Anything else
		// (pipe write/read, timeout-kill, malformed line) means the child is
		// dead or the stream is out of sync, so the daemon must be respawned.
		var pie *perImageError
		ok := errors.As(err, &pie)
		return ok, ok
	}

	// The assignment step + DB write happen under clusterMu, released via defer
	// inside the helper so a panic there (WriteFacesForPath, or a fix-up index
	// bug) can't escape holding the lock and wedge every other worker at Lock().
	// onChange must stay OUTSIDE the lock, so the helper only reports whether a
	// new cluster was created and the caller fires the callback unlocked.
	changed := p.assignAndPersist(j, dets)
	if changed && p.onChange != nil {
		p.onChange()
	}
	return true, true
}

// assignAndPersist greedily assigns the detected faces to clusters, persists
// them with WriteFacesForPath, and fixes up the in-memory cache with the new
// cluster IDs — all under clusterMu, which is released via defer so any panic
// in the DB write or the fix-up loop still frees the lock (otherwise every
// other worker would block forever at clusterMu.Lock and face processing would
// silently stop). It returns whether a new cluster was created, so the caller
// can fire onChange outside the lock.
func (p *Pipeline) assignAndPersist(j Job, dets []Detection) (changed bool) {
	p.clusterMu.Lock()
	defer p.clusterMu.Unlock()

	if !p.clusterCacheOK {
		// A failed read is not "no clusters" (FP-6): every face would found
		// a new singleton group until the next reload. Skip the job without
		// marking it fresh; the next pass resubmits it.
		clusters, err := loadClusters(p.idx)
		if err != nil {
			log.Printf("face: load clusters for %s: %v", j.Entry.Path, err)
			return false
		}
		exemplars, err := p.idx.Exemplars()
		if err != nil {
			log.Printf("face: load confirmed faces for %s: %v", j.Entry.Path, err)
			return false
		}
		p.cachedClusters, p.exemplars = clusters, exemplars
		p.assigner = nil
		p.clusterCacheOK = true
	}
	if p.assigner == nil {
		p.assigner = &Assigner{MaxSq: p.maxSq, Exemplars: p.exemplars}
	}
	assigner := p.assigner

	// A re-detection replaces the path's previous faces, and WriteFacesForPath
	// takes those out of their clusters' stored centroids. Mirror that here so
	// the centroids the ops carry start from the same corrected base and the
	// old faces aren't counted twice (I-04 6c).
	for _, old := range p.idx.FacesForPath(j.Entry.Path) {
		for k := range p.cachedClusters {
			c := &p.cachedClusters[k]
			if c.ID != old.ClusterID.Int64 {
				continue
			}
			c.Centroid = cache.CentroidWithout(c.Centroid, old.Embedding, c.Count)
			c.Count = max(c.Count-1, 0)
			break
		}
	}

	// p.cachedClusters is updated in place below (centroid and count of a
	// matched cluster, or a newly appended one), so a later face in the same
	// image is compared against the just-updated state.
	ops := make([]cache.FaceOp, 0, len(dets))
	// cacheSlots[i] is the index into p.cachedClusters of the cluster chosen
	// for ops[i]. Used to fix up new-cluster IDs after the DB commit.
	cacheSlots := make([]int, 0, len(dets))

	// What the user's durable tags already say about these detections
	// (confirmed / ignored / rejected), so assignment honours them now rather
	// than only after the write re-attaches the tags.
	boxes := make([][4]float64, len(dets))
	embs := make([][]float32, len(dets))
	for k, d := range dets {
		boxes[k] = normBox(d, j.ThumbPath)
		embs[k] = d.Embedding
	}
	hints, err := p.idx.PreMatchTags(j.Entry.Path, boxes, embs)
	if err != nil {
		log.Printf("face: tags for %s: %v", j.Entry.Path, err)
	}

	for k, d := range dets {
		if len(d.Embedding) == 0 {
			continue
		}
		f := cache.Face{
			Path:       j.Entry.Path,
			ThumbMtime: j.ThumbMod,
			BBox:       d.BBox,
			Embedding:  d.Embedding,
			NBox:       boxes[k],
			Quality:    d.Quality,
		}
		dec := assigner.Decide(d.Embedding, d.Quality, hints[k], p.cachedClusters)
		if idx := dec.Cluster; idx >= 0 {
			c := p.cachedClusters[idx]
			newCentroid := UpdatedCentroid(c.Centroid, d.Embedding, c.Count)
			ops = append(ops, cache.FaceOp{
				Face:              f,
				ExistingClusterID: c.ID,
				UpdatedCentroid:   newCentroid,
			})
			p.cachedClusters[idx].Centroid = newCentroid
			p.cachedClusters[idx].Count = c.Count + 1
			cacheSlots = append(cacheSlots, idx)
		} else if dec.New {
			emb := append([]float32(nil), d.Embedding...)
			ops = append(ops, cache.FaceOp{
				Face:               f,
				NewClusterCentroid: emb,
				NewClusterPersonID: dec.Person,
			})
			c := cache.Cluster{Centroid: emb, Count: 1}
			if dec.Person > 0 {
				c.PersonID.Int64, c.PersonID.Valid = dec.Person, true
			}
			p.cachedClusters = append(p.cachedClusters, c)
			cacheSlots = append(cacheSlots, len(p.cachedClusters)-1)
		} else {
			// Stored, not clustered (ignored or low quality).
			ops = append(ops, cache.FaceOp{Face: f})
			cacheSlots = append(cacheSlots, -1)
		}
	}

	// The indexed variant writes nothing for a file deleted while it was
	// being detected (FP-5); the cache below is dropped like on any failure,
	// since its centroids already count the faces.
	results, err := p.idx.WriteFacesForIndexedPath(j.Entry.Path, j.ThumbMod, ops)
	if err != nil {
		if !errors.Is(err, cache.ErrNotIndexed) {
			log.Printf("face: write %s: %v", j.Entry.Path, err)
		}
		// Cache may be inconsistent with DB now; drop it so the next
		// assignment reloads from authoritative state. This is a DB error,
		// not a helper transport error, so the daemon stays healthy.
		p.cachedClusters = nil
		p.clusterCacheOK = false
		return false
	}
	p.markFresh(j.Entry.Path, j.ThumbMod)

	for i, op := range ops {
		if op.ExistingClusterID == 0 && cacheSlots[i] >= 0 {
			p.cachedClusters[cacheSlots[i]].ID = results[i].ClusterID
			changed = true
		}
	}
	// WriteFacesForPath deleted the unnamed clusters the old faces left
	// empty (ML-19); mirror it so the cache doesn't keep them (and offer
	// their stale ids to the next face).
	p.cachedClusters = slices.DeleteFunc(p.cachedClusters, func(c cache.Cluster) bool {
		return c.Count == 0 && !c.PersonID.Valid
	})
	return changed
}

// SetMaxSqDistance sets the strictness threshold (squared Euclidean) used by
// later assignments; <= 0 restores MaxClusterSqDistance.
func (p *Pipeline) SetMaxSqDistance(v float64) {
	p.clusterMu.Lock()
	p.maxSq = v
	p.assigner = nil
	p.clusterMu.Unlock()
}

// InvalidateClusters drops the in-memory cluster cache. UI paths that mutate
// clusters out-of-band (merge, wipe) must call this so the next assign reloads
// from the index. Rename leaves centroid+count unchanged and does not need it.
func (p *Pipeline) InvalidateClusters() {
	p.clusterMu.Lock()
	p.cachedClusters = nil
	p.clusterCacheOK = false
	p.clusterMu.Unlock()
	// Cluster wipes and merges go hand in hand with the face rows being
	// rewritten, so the freshness mirror is no longer authoritative.
	p.freshnessMu.Lock()
	p.freshness = nil
	p.freshnessMu.Unlock()
}

// normBox normalises a detection's bbox by the size of the image it was
// found on: the helper's reported size, else the JPEG header of the
// rendition (one cheap DecodeConfig), else unknown.
func normBox(d Detection, renditionPath string) [4]float64 {
	w, h := d.ImgW, d.ImgH
	if (w <= 0 || h <= 0) && renditionPath != "" {
		if f, err := os.Open(renditionPath); err == nil {
			if cfg, _, err := image.DecodeConfig(f); err == nil {
				w, h = cfg.Width, cfg.Height
			}
			f.Close()
		}
	}
	return cache.NormBox(d.BBox, w, h)
}
