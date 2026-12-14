package scan

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dns/photo-viewer/internal/tools"
)

// exiftoolDaemon is a long-running exiftool process used by metadata readers
// instead of fork+exec-per-file. exiftool's `-stay_open True -@ -` protocol
// keeps the process alive between calls, which makes bulk metadata reads
// roughly two orders of magnitude faster than the alternative.
//
// The Python daemon pattern in internal/face/detector.go is the model.
type exiftoolDaemon struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *bufio.Reader

	// lastUsed is when the daemon was last checked in; guarded by the owning
	// pool's mu.
	lastUsed time.Time

	closeOnce sync.Once
	closeErr  error
}

// exiftool daemons are pooled rather than kept as a single shared instance so
// that concurrent metadata readers (the import date pass runs up to
// min(NumCPU,4) workers; pv-organize's video-date loop; an interactive viewer
// info read) don't serialize behind one daemon's request round-trip. A request
// takes one of the pool's slot tokens, reuses an idle daemon or spawns one, runs
// on it, and checks it back in, retiring just that daemon on any error so only
// the failing instance is torn down.
//
// Every daemon is owned by the pool until it is closed (ML-01): an idle daemon
// is closed after exiftoolIdleTimeout without a request (ML-16), and
// CloseExiftoolPool closes all of them, idle or busy, at process exit. ExifTool
// 13.55 does not exit when its stdin reaches EOF (it polls the closed pipe
// every 10 ms forever; 13.65 does exit), so with such a version a daemon nobody
// closes outlives the process; the Pdeathsig set at spawn is the backstop for
// exits that skip the close.
//
// exifFailedAt records the unix-nano time of the most recent daemon spawn
// failure, or 0 when the last spawn succeeded (or none has been attempted). A
// recent failure routes callers to the one-shot exec, but only for
// exifSpawnBackoff; once that window elapses a fresh spawn is retried. This is a
// timed backoff rather than a permanent latch (S-05) so a transient fork
// failure (memory pressure, FD exhaustion) doesn't degrade the whole process to
// fork-per-file for its lifetime — mirroring face.Recheck's re-probe-after-
// failure spirit.
var (
	exifPoolMu   sync.Mutex
	exifPool     *exiftoolPool
	exifFailedAt atomic.Int64
)

// exiftoolPool is one generation of the daemon pool. CloseExiftoolPool retires
// a generation as a whole; the next request builds a fresh one.
type exiftoolPool struct {
	// sem holds one token per checked-out slot, so at most cap(sem) requests
	// (and daemons) run at once.
	sem chan struct{}

	mu     sync.Mutex
	closed bool
	// idle holds live daemons that are not checked out, least recently used
	// first.
	idle []*exiftoolDaemon
	// live is every daemon this pool spawned and has not retired, idle or
	// checked out, so a close reaches the busy ones too.
	live map[*exiftoolDaemon]struct{}
	// reaper fires when the oldest idle daemon reaches exiftoolIdleTimeout;
	// nil while no daemon is idle.
	reaper *time.Timer
}

// exiftoolIdleTimeout is how long a daemon may sit idle in the pool before it
// is closed (ML-16); the next request respawns one. It is a var, not a const,
// only so tests can shrink it.
var exiftoolIdleTimeout = time.Minute

// exiftoolCloseTimeout bounds how long a close waits for a daemon to exit after
// "-stay_open False" before killing it.
var exiftoolCloseTimeout = 2 * time.Second

// exifSpawnBackoff is how long a failed daemon spawn suppresses further spawn
// attempts, routing callers to the one-shot exec instead. After the window a
// fresh spawn is retried. It is a var, not a const, only so tests can shrink or
// age past it — production code never reassigns it.
var exifSpawnBackoff = time.Minute

// exifSpawnBackedOff reports whether a daemon spawn failed recently enough that
// callers should skip the pool and go straight to the one-shot exec. Once the
// backoff window has elapsed the pool path re-opens and the spawn is retried.
func exifSpawnBackedOff() bool {
	at := exifFailedAt.Load()
	if at == 0 {
		return false
	}
	return time.Since(time.Unix(0, at)) < exifSpawnBackoff
}

// spawnExiftool builds a daemon. It is a var only so tests can fault-inject a
// transient spawn failure; production always uses spawnExiftoolDaemon.
var spawnExiftool = spawnExiftoolDaemon

// ExiftoolPoolSize mirrors the face pipeline's worker sizing: at least 2 (so an
// interactive read isn't stuck behind a single in-flight bulk request) and at
// most 4, which is where the import date pass caps its own worker count. It is
// how many pooled exiftool daemons serve metadata reads, i.e. how many
// concurrent callers run without queueing. Bulk callers outside the package
// (pv-organize's date pass) size their workers with it.
func ExiftoolPoolSize() int {
	return min(max(runtime.NumCPU(), 2), 4)
}

// currentExifPool returns the live pool generation, building it on first use
// and again after CloseExiftoolPool.
func currentExifPool() *exiftoolPool {
	exifPoolMu.Lock()
	defer exifPoolMu.Unlock()
	if exifPool == nil {
		exifPool = &exiftoolPool{
			sem:  make(chan struct{}, ExiftoolPoolSize()),
			live: make(map[*exiftoolDaemon]struct{}),
		}
	}
	return exifPool
}

// checkout takes a slot token, blocking while every slot is busy, and returns
// the most recently used idle daemon, or nil when the caller should spawn one.
// ok is false when the pool was closed meanwhile; the caller then retries on
// the current generation.
func (p *exiftoolPool) checkout() (d *exiftoolDaemon, ok bool) {
	p.sem <- struct{}{}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		<-p.sem
		return nil, false
	}
	if n := len(p.idle); n > 0 {
		d = p.idle[n-1]
		p.idle[n-1] = nil
		p.idle = p.idle[:n-1]
	}
	return d, true
}

// track registers a freshly spawned daemon. It returns false when the pool
// was closed meanwhile; the caller must close the daemon itself.
func (p *exiftoolPool) track(d *exiftoolDaemon) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return false
	}
	p.live[d] = struct{}{}
	return true
}

// checkin returns a slot. A non-nil d goes back on the idle list (or is closed,
// when the pool was closed while it was out); nil just frees the slot.
func (p *exiftoolPool) checkin(d *exiftoolDaemon) {
	p.mu.Lock()
	closeIt := false
	if d != nil {
		if p.closed {
			closeIt = true
		} else {
			d.lastUsed = time.Now()
			p.idle = append(p.idle, d)
			if p.reaper == nil {
				p.reaper = time.AfterFunc(exiftoolIdleTimeout, p.reapIdle)
			}
		}
	}
	p.mu.Unlock()
	<-p.sem
	if closeIt {
		_ = d.close() // already closed by CloseExiftoolPool; waits for it
	}
}

// retire forgets a daemon that failed and closes it, then frees its slot.
func (p *exiftoolPool) retire(d *exiftoolDaemon) {
	p.mu.Lock()
	delete(p.live, d)
	p.mu.Unlock()
	_ = d.close()
	<-p.sem
}

// reapIdle closes the daemons idle for at least exiftoolIdleTimeout and re-arms
// for the next one to expire (ML-16).
func (p *exiftoolPool) reapIdle() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	now := time.Now()
	var expired []*exiftoolDaemon
	kept := p.idle[:0]
	for _, d := range p.idle {
		if now.Sub(d.lastUsed) >= exiftoolIdleTimeout {
			expired = append(expired, d)
			delete(p.live, d)
		} else {
			kept = append(kept, d)
		}
	}
	clear(p.idle[len(kept):])
	p.idle = kept
	if len(kept) > 0 {
		// idle is ordered least recently used first.
		p.reaper.Reset(exiftoolIdleTimeout - now.Sub(kept[0].lastUsed))
	} else {
		p.reaper = nil
	}
	p.mu.Unlock()
	closeDaemons(expired)
}

// closeAll marks the pool closed and closes every daemon it owns, busy ones
// included (their in-flight request fails and falls back to the one-shot exec).
func (p *exiftoolPool) closeAll() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	if p.reaper != nil {
		p.reaper.Stop()
		p.reaper = nil
	}
	ds := make([]*exiftoolDaemon, 0, len(p.live))
	for d := range p.live {
		ds = append(ds, d)
	}
	p.live = nil
	p.idle = nil
	p.mu.Unlock()
	closeDaemons(ds)
}

// closeDaemons closes ds in parallel, so a shutdown waits for the slowest
// daemon rather than the sum of them.
func closeDaemons(ds []*exiftoolDaemon) {
	var wg sync.WaitGroup
	for _, d := range ds {
		wg.Go(func() { _ = d.close() })
	}
	wg.Wait()
}

// CloseExiftoolPool closes every pooled exiftool daemon and waits for each to
// exit (at most exiftoolCloseTimeout before it is killed). Call it before the
// process exits: some ExifTool versions (13.55) ignore EOF on their stdin, so
// an unclosed daemon is orphaned and spins forever (ML-01). The pool stays usable: the next request
// spawns a fresh daemon.
func CloseExiftoolPool() {
	exifPoolMu.Lock()
	p := exifPool
	exifPool = nil
	exifPoolMu.Unlock()
	if p != nil {
		p.closeAll()
	}
}

// exiftoolReqTimeout bounds a single -stay_open round-trip. Each daemon is a
// pooled, long-lived process; before this bound existed a request that never
// produced "{ready}" (a hung child, a pathological file the tool stalls on)
// would hold its pool slot forever, and a run of them could drain the pool and
// stall every metadata feature until the app was restarted. It is a var, not a
// const, only so tests can shrink it — production code never reassigns it.
var exiftoolReqTimeout = 15 * time.Second

// errExiftoolTimeout marks a request that blew exiftoolReqTimeout. It flows
// through RunExiftool's "any error retires the daemon" path, so a timed-out
// request tears the daemon down (killing the wedged child) and the next caller
// transparently respawns it; unlike a protocol error it is returned to the
// caller rather than re-run one-shot (SM-7).
var errExiftoolTimeout = errors.New("exiftool: request timed out")

// haveExiftool reports whether exiftool is on PATH, cached in internal/tools.
// RunExiftool gates the daemon pool on it so a never-installed tool
// short-circuits straight to the one-shot path instead of retrying a doomed
// spawn every backoff window (S-05), and SetMediaDate — which execs exiftool
// directly, not through the pooled daemon — reuses it rather than re-walking
// $PATH per file in the "fix dates" loop.
var haveExiftool = tools.Exiftool

// RunExiftool runs an exiftool request through this package's shared
// -stay_open daemon and returns its stdout, so callers outside the package
// (e.g. internal/thumb's RAW preview probe) don't pay a fresh fork per read.
// The first call spawns the daemon; subsequent calls reuse it. On any I/O
// error the daemon is torn down and exiftool falls back to a per-call
// exec.Command; a timeout tears it down too but returns errExiftoolTimeout.
//
// stdout must stay textual: the daemon protocol is newline-framed, so a "-b"
// binary value printed to stdout can desync the stream. Binary extraction can
// still ride the daemon by having exiftool write the value to a file instead —
// `-b -<Tag> -W! <outfile> <src>` leaves stdout with nothing but the "N output
// files created" line — and RunExiftool falls back to a one-shot exec with the
// same args (which writes the same file) when the daemon is unavailable.
func RunExiftool(args ...string) ([]byte, error) {
	// The -stay_open argfile stream is newline-delimited and treats a leading
	// '#' as a comment, so any argument carrying a newline/carriage-return or
	// starting with '#' would corrupt the request framing and desync the daemon
	// for every later caller. Route those (pathological filenames) straight to
	// the one-shot exec, which passes argv directly and has no such hazard.
	if argsUnsafeForDaemon(args) {
		return runExiftoolOneShot(args...)
	}
	// A truly-absent exiftool never reaches the daemon pool: haveExiftool (a
	// cached PATH probe from S-06) short-circuits to the one-shot path, which
	// reports "not installed" cleanly. That keeps us from retrying a doomed
	// spawn every backoff window when the tool was simply never installed; the
	// backoff below is only for a transient failure with the tool present.
	if !haveExiftool() {
		return runExiftoolOneShot(args...)
	}
	// A recent spawn failure sends callers down the one-shot path, but only for
	// the backoff window — once it elapses the daemon spawn is retried, so a
	// transient failure doesn't degrade to fork-per-file for the process life.
	if exifSpawnBackedOff() {
		return runExiftoolOneShot(args...)
	}

	for {
		p := currentExifPool()
		d, ok := p.checkout() // blocks only when all daemons are busy
		if !ok {
			continue // closed while we waited; take the next generation
		}
		if d == nil {
			spawned, err := spawnExiftool()
			if err != nil {
				exifFailedAt.Store(time.Now().UnixNano())
				p.checkin(nil) // return the empty slot
				return runExiftoolOneShot(args...)
			}
			// A successful spawn clears any prior backoff.
			exifFailedAt.Store(0)
			if !p.track(spawned) {
				_ = spawned.close()
				p.checkin(nil)
				return runExiftoolOneShot(args...)
			}
			d = spawned
		}
		out, err := d.run(args)
		if err != nil {
			// The protocol is line-oriented; one bad request can desync a
			// daemon's stream, so retire just this instance; the next caller
			// spawns a fresh one. Other pool daemons are unaffected.
			p.retire(d)
			// A timeout means exiftool itself stalled on this request: a
			// one-shot re-run of it would stall again, for up to
			// exiftoolOneShotTimeout more (SM-7). Only a protocol failure
			// (EOF, desync, a dead daemon) is worth retrying one-shot.
			if errors.Is(err, errExiftoolTimeout) {
				return nil, err
			}
			return runExiftoolOneShot(args...)
		}
		p.checkin(d) // check the live daemon back in
		return out, nil
	}
}

func spawnExiftoolDaemon() (*exiftoolDaemon, error) {
	if !haveExiftool() {
		return nil, exec.ErrNotFound
	}
	cmd := exec.Command("exiftool", "-stay_open", "True", "-@", "-")
	cmd.SysProcAttr = daemonSysProcAttr()
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		stdin.Close()
		return nil, err
	}
	// stderr is intentionally discarded — exiftool emits ExifTool warnings
	// (missing tags, unknown makernotes) for nearly every photo, which
	// would otherwise spam the viewer's logs.
	cmd.Stderr = nil
	if err := startOnSpawnerThread(cmd); err != nil {
		stdin.Close()
		return nil, err
	}
	return &exiftoolDaemon{
		cmd:    cmd,
		stdin:  stdin,
		stdout: bufio.NewReaderSize(stdout, 64*1024),
	}, nil
}

// Pdeathsig fires when the *thread* that forked the child exits, not the
// process. Go threads only exit when a goroutine locked to one returns without
// unlocking (the video render loop and Gio's Wayland dispatch lock threads), so
// a daemon forked from an ordinary goroutine could be killed whenever the M it
// happened to run on is later locked and retired. Every daemon is therefore
// forked from one goroutine that locks its thread and never returns: that
// thread lives exactly as long as the process.
type spawnRequest struct {
	cmd  *exec.Cmd
	done chan error
}

var (
	spawnerOnce sync.Once
	spawnerReqs chan spawnRequest
)

func startOnSpawnerThread(cmd *exec.Cmd) error {
	spawnerOnce.Do(func() {
		spawnerReqs = make(chan spawnRequest)
		go exiftoolSpawner(spawnerReqs)
	})
	done := make(chan error, 1)
	spawnerReqs <- spawnRequest{cmd: cmd, done: done}
	return <-done
}

// exiftoolSpawner forks every exiftool daemon from its locked thread. It never
// returns (and never unlocks), so that thread never exits.
func exiftoolSpawner(reqs <-chan spawnRequest) {
	runtime.LockOSThread()
	for r := range reqs {
		r.done <- r.cmd.Start()
	}
}

func (d *exiftoolDaemon) run(args []string) ([]byte, error) {
	var req strings.Builder
	for _, a := range args {
		req.WriteString(a)
		req.WriteByte('\n')
	}
	req.WriteString("-execute\n")
	if _, err := d.stdin.Write([]byte(req.String())); err != nil {
		return nil, err
	}

	// Read the response off a goroutine and race it against exiftoolReqTimeout.
	// The blocking ReadBytes is what used to pin a pool slot indefinitely;
	// running it off-thread lets us give up on a wedged request. On timeout we
	// kill the child, which unblocks the in-flight ReadBytes (its pipe closes) so the
	// goroutine can't leak, and return errExiftoolTimeout for the caller to
	// retire the daemon on.
	type readResult struct {
		out []byte
		err error
	}
	done := make(chan readResult, 1)
	go func() {
		var out []byte
		for {
			line, err := d.stdout.ReadBytes('\n')
			if err != nil {
				done <- readResult{nil, err}
				return
			}
			// exiftool prints "{ready}\n" between requests in -stay_open mode.
			if strings.HasPrefix(string(line), "{ready}") {
				done <- readResult{out, nil}
				return
			}
			out = append(out, line...)
		}
	}()

	timer := time.NewTimer(exiftoolReqTimeout)
	defer timer.Stop()
	select {
	case res := <-done:
		return res.out, res.err
	case <-timer.C:
		if d.cmd.Process != nil {
			_ = d.cmd.Process.Kill()
		}
		return nil, errExiftoolTimeout
	}
}

// argsUnsafeForDaemon reports whether any argument would corrupt the daemon's
// newline-delimited -stay_open argfile stream: an embedded newline/carriage
// return reads as a premature end-of-argument (or a stray -execute), and a
// leading '#' is silently swallowed as an argfile comment. Such arguments —
// in practice only exotic filenames — must take the one-shot exec path, which
// passes them as a real argv vector.
func argsUnsafeForDaemon(args []string) bool {
	for _, a := range args {
		if strings.ContainsAny(a, "\n\r") || strings.HasPrefix(a, "#") {
			return true
		}
	}
	return false
}

// close asks the daemon to exit ("-stay_open False"), closes its stdin and
// waits for it, killing it after exiftoolCloseTimeout. Closing stdin alone is
// not enough: ExifTool 13.55 keeps polling a closed stdin instead of exiting. Safe to
// call more than once and concurrently; every call returns the first result.
func (d *exiftoolDaemon) close() error {
	if d == nil {
		return nil
	}
	d.closeOnce.Do(func() {
		done := make(chan error, 1)
		go func() {
			// The write can block only if the child stopped reading a full
			// pipe; the kill below unblocks it.
			_, _ = d.stdin.Write([]byte("-stay_open\nFalse\n"))
			_ = d.stdin.Close()
			done <- d.cmd.Wait()
		}()
		t := time.NewTimer(exiftoolCloseTimeout)
		defer t.Stop()
		select {
		case d.closeErr = <-done:
		case <-t.C:
			if d.cmd.Process != nil {
				_ = d.cmd.Process.Kill()
			}
			d.closeErr = <-done
		}
	})
	return d.closeErr
}

// exiftoolOneShotTimeout bounds the one-shot fallback, which would otherwise
// block its caller forever on a wedged exiftool (U-3). Generous, because a
// one-shot may extract a large embedded preview. A var only so tests can shrink
// it.
var exiftoolOneShotTimeout = 2 * time.Minute

// runExiftoolOneShot is the per-call fallback used when the daemon either
// failed to start or returned a desync error. Keeps the existing behaviour
// of GetMediaInfo / GetMediaDate intact in environments where the long-
// running exiftool can't run.
func runExiftoolOneShot(args ...string) ([]byte, error) {
	if !haveExiftool() {
		return nil, errors.New("exiftool not installed")
	}
	ctx, cancel := context.WithTimeout(context.Background(), exiftoolOneShotTimeout)
	defer cancel()
	return tools.Run(ctx, nil, "exiftool", args...)
}
