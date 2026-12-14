package ui

import (
	"context"
	"errors"
	"log"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gioui.org/layout"
	"gioui.org/op"

	"github.com/dns/photo-viewer/internal/cache"
	"github.com/dns/photo-viewer/internal/face"
)

// People virtual views. PeopleView is the overview (avatar grid, drawn by
// PeopleView in people.go instead of the photo grid); PersonViewPrefix+id and
// GroupViewPrefix+clusterID are normal photo grids of one person / one
// unnamed group, so the viewer, favorites, delete, export and selection work
// there unchanged.
const (
	PeopleView       = "\x00people"
	PersonViewPrefix = "\x00person:"
	GroupViewPrefix  = "\x00group:"
)

// isPeopleDir reports whether dir is one of the people sentinels.
func isPeopleDir(dir string) bool {
	return dir == PeopleView || strings.HasPrefix(dir, PersonViewPrefix) || strings.HasPrefix(dir, GroupViewPrefix)
}

// PersonDir / GroupDir build the sentinel for one person / group.
func PersonDir(id int64) string { return PersonViewPrefix + strconv.FormatInt(id, 10) }
func GroupDir(id int64) string  { return GroupViewPrefix + strconv.FormatInt(id, 10) }

// parseSentinelID returns the id suffix of a person/group sentinel.
func parseSentinelID(dir, prefix string) (int64, bool) {
	if !strings.HasPrefix(dir, prefix) {
		return 0, false
	}
	id, err := strconv.ParseInt(strings.TrimPrefix(dir, prefix), 10, 64)
	return id, err == nil && id > 0
}

// Strictness presets (Euclidean; the clusterer compares squares).
const (
	StrictnessStrict = "strict" // 0.50
	StrictnessNormal = "normal" // 0.60, dlib's default
	StrictnessLoose  = "loose"  // 0.65
)

// strictnessSq maps a preset to the squared threshold.
func strictnessSq(s string) float64 {
	switch s {
	case StrictnessStrict:
		return 0.50 * 0.50
	case StrictnessLoose:
		return 0.65 * 0.65
	}
	return face.MaxClusterSqDistance
}

// maxUndo caps the in-memory undo stack.
const maxUndo = 50

// maxUndoBytes caps the summed size (cache.Undo.Bytes) of the undo stack
// (ML-11): one merge or big group confirm snapshots every tag row it may
// touch, embedding blobs included, so 50 entries alone did not bound it.
// The newest entry is always kept, whatever its size.
const maxUndoBytes = 32 << 20

// toastFor is how long a people-op toast stays up.
const toastFor = 6 * time.Second

// newFacePipeline builds the pipeline (runs the 1–15 s helper probe). A var
// so tests can substitute a stub.
var newFacePipeline = func(idx *cache.Index, onChange face.OnClusterChange) *face.Pipeline {
	return face.NewPipeline(idx, onChange)
}

// faceState is the Controller's face-recognition state. mu guards every
// field below it; ops serialises people edits (each is a short DB
// transaction, run off the UI goroutine).
type faceState struct {
	ops sync.Mutex

	mu      sync.Mutex
	pipe    *face.Pipeline
	status  face.Status
	probed  bool
	probing bool
	// checking is true while a Settings → Recheck probe (1–15 s) is in
	// flight, so the row can say so and extra clicks don't stack probes.
	checking  bool
	checkedAt time.Time // when the last Recheck finished
	// lastPass summarises the last finished detection pass for Settings.
	lastPass string
	ctx      context.Context // parent of the workers; cancelled by StopFaces
	stop     context.CancelFunc
	pass     context.CancelFunc // in-flight detection pass
	passGen  int
	undo     []*cache.Undo
	// regroup dedupes RegroupFaces (U-5): at most one regroup runs and one
	// more is pending, whatever the number of requests.
	regroupRunning bool
	regroupPending bool
	regroupCancel  context.CancelFunc
	regroupDone    chan struct{} // closed when the running regroup loop exits
	passPending    bool          // a DetectFaces request during a pass: re-run once after it (B-3)
	toast          string
	toastEnd       time.Time
	toastUndo      bool // the toast reports an edit Ctrl+Z can undo (UR-3)
	debounce       *time.Timer

	// ver bumps on every change to people/groups so views reload lazily;
	// userVer only on user-visible edits (ops, undo, regroup, end of a
	// pass), not on the pipeline's cluster churn (UI-01).
	ver     atomic.Uint64
	userVer atomic.Uint64

	snap       peopleSnapCache // cheap tier (People); guarded by mu
	full       peopleSnapCache // full tier (PeopleFull); guarded by mu
	avatarOnce sync.Once
	avatars    *avatarCache
}

// FacesEnabled reports the settings toggle (on by default).
func FacesEnabled() bool { return !GetConfig().FacesDisabled }

// FaceStatus returns the last helper probe and whether one ran yet.
func (c *Controller) FaceStatus() (face.Status, bool) {
	c.faces.mu.Lock()
	defer c.faces.mu.Unlock()
	return c.faces.status, c.faces.probed
}

// PeopleVersion changes whenever people, groups or faces change.
func (c *Controller) PeopleVersion() uint64 { return c.faces.ver.Load() }

// bumpPeople marks a user-visible people change: snapshots reload at once.
func (c *Controller) bumpPeople() {
	c.faces.userVer.Add(1)
	c.bumpPipeline()
}

// bumpPipeline marks the detection pipeline's cluster churn: version-keyed
// views reload, but the People snapshots at most every peopleReloadEvery.
func (c *Controller) bumpPipeline() {
	c.faces.ver.Add(1)
	if c.invalidate != nil {
		c.invalidate()
	}
}

// onClusterChange is the pipeline's callback; debounced so a detection pass
// creating hundreds of clusters repaints a few times a second at most.
func (c *Controller) onClusterChange() {
	c.faces.mu.Lock()
	defer c.faces.mu.Unlock()
	if c.faces.debounce != nil {
		return
	}
	c.faces.debounce = time.AfterFunc(500*time.Millisecond, func() {
		c.faces.mu.Lock()
		c.faces.debounce = nil
		c.faces.mu.Unlock()
		c.bumpPipeline()
	})
}

// StartFaces probes the helper off the UI goroutine, starts the pipeline
// when it works and the toggle is on, then runs a detection pass. Safe to
// call repeatedly: an existing pipeline is reused.
func (c *Controller) StartFaces() {
	c.faces.mu.Lock()
	if c.faces.probing || !FacesEnabled() {
		c.faces.mu.Unlock()
		return
	}
	if c.faces.pipe != nil && c.faces.stop != nil {
		c.faces.mu.Unlock()
		c.DetectFaces()
		return
	}
	c.faces.probing = true
	c.faces.mu.Unlock()

	go func() {
		p := c.facePipe()
		if p == nil {
			p = newFacePipeline(c.index, c.onClusterChange)
		}
		st := face.Status{Working: p.Enabled()}
		if s, ok := face.CachedStatus(); ok {
			st = s
		}
		p.SetMaxSqDistance(strictnessSq(GetConfig().FaceStrictness))
		c.faces.mu.Lock()
		c.faces.pipe = p
		c.faces.status = st
		c.faces.probed = true
		c.faces.probing = false
		started := p.Enabled() && FacesEnabled()
		var ctx context.Context
		if started {
			c.faces.ctx, c.faces.stop = context.WithCancel(context.Background())
			ctx = c.faces.ctx
		}
		c.faces.mu.Unlock()
		if !started {
			c.bumpPeople()
			return
		}
		p.Start(ctx)
		c.bumpPeople()
		c.DetectFaces()
	}()
}

// RecheckFaces re-probes the helper (Settings → Recheck), reports the result
// as a toast and starts the pipeline if it just became available; when it is
// already running, StartFaces runs a fresh detection pass so photos added
// since the last one are picked up. A click while a probe is in flight is
// ignored.
func (c *Controller) RecheckFaces() {
	c.faces.mu.Lock()
	if c.faces.checking {
		c.faces.mu.Unlock()
		return
	}
	c.faces.checking = true
	p := c.faces.pipe
	c.faces.mu.Unlock()
	c.bumpPeople()
	go func() {
		var st face.Status
		if p != nil {
			st = p.Recheck()
		} else {
			st = face.RefreshStatus()
		}
		c.faces.mu.Lock()
		c.faces.status, c.faces.probed = st, true
		c.faces.checking = false
		c.faces.checkedAt = time.Now()
		c.faces.mu.Unlock()
		c.setToast(recheckToast(st))
		c.bumpPeople()
		if st.Working && FacesEnabled() {
			// A running pipeline whose workers all gave up (the helper
			// failed to spawn while being repaired) is rebuilt here; Start
			// is a no-op while any worker is alive (B-1).
			c.faces.mu.Lock()
			ctx := c.faces.ctx
			c.faces.mu.Unlock()
			if p != nil && ctx != nil {
				p.Start(ctx)
			}
			c.StartFaces()
		}
	}()
}

// recheckToast is the one-line result of a Recheck.
func recheckToast(st face.Status) string {
	switch {
	case st.Working:
		return "Face helper OK"
	case st.BinaryPath == "":
		return "Face helper not installed"
	default:
		return "Face helper broken: " + st.Error
	}
}

// FaceChecking reports whether a Recheck probe is in flight and when the
// last one finished (zero before the first).
func (c *Controller) FaceChecking() (bool, time.Time) {
	c.faces.mu.Lock()
	defer c.faces.mu.Unlock()
	return c.faces.checking, c.faces.checkedAt
}

// LastFacePass summarises the last finished detection pass ("" before one).
func (c *Controller) LastFacePass() string {
	c.faces.mu.Lock()
	defer c.faces.mu.Unlock()
	return c.faces.lastPass
}

// FaceTask returns the running face task (detection pass or regroup), if
// any, so Settings can show its progress and pause or stop it.
func (c *Controller) FaceTask() (ProcessSnapshot, bool) {
	for _, s := range c.processes.Snapshot() {
		if s.Kind == ProcFaces {
			return s, true
		}
	}
	return ProcessSnapshot{}, false
}

// passSummary is the Settings line for a finished detection pass: how many
// photos it went through and how many were new to the detector (the rest
// were already fresh).
func passSummary(at time.Time, checked, total, sent int, stopped bool) string {
	s := at.Format("15:04") + ": "
	if stopped {
		s += "stopped after " + strconv.Itoa(checked) + " of " + strconv.Itoa(total) + " photos"
	} else {
		s += strconv.Itoa(total) + " photos checked"
	}
	return "Last scan " + s + ", " + strconv.Itoa(sent) + " sent for detection"
}

// StopFaces cancels the detection pass and stops the workers (window close,
// toggle off). In-flight detections are abandoned, not drained.
func (c *Controller) StopFaces() {
	c.faces.mu.Lock()
	if c.faces.pass != nil {
		c.faces.pass()
		c.faces.pass = nil
	}
	stop, p := c.faces.stop, c.faces.pipe
	c.faces.stop, c.faces.ctx = nil, nil
	c.faces.mu.Unlock()
	if stop != nil {
		stop()
	}
	if p != nil {
		p.Stop()
	}
}

// facePipe returns the pipeline (nil before the first probe finished).
func (c *Controller) facePipe() *face.Pipeline {
	c.faces.mu.Lock()
	defer c.faces.mu.Unlock()
	return c.faces.pipe
}

// cancelFacePass stops an in-flight detection pass.
func (c *Controller) cancelFacePass() {
	c.faces.mu.Lock()
	if c.faces.pass != nil {
		c.faces.pass()
		c.faces.pass = nil
	}
	c.faces.mu.Unlock()
}

// faceSink is what a detection pass feeds: the pipeline, or a test stub.
type faceSink interface {
	Enabled() bool
	SubmitBlocking(ctx context.Context, j face.Job) bool
}

// facePassSink returns the running pipeline a pass feeds, or nil when there
// is none. The caller holds c.faces.mu. A seam for tests.
var facePassSink = func(c *Controller) faceSink {
	if c.faces.pipe == nil || c.faces.stop == nil {
		return nil
	}
	return c.faces.pipe
}

// faceSubmitEntry hands one candidate to the pass's sink: it reports whether
// the photo was sent for detection, and stop when the pipeline was disabled
// under the pass. A seam for tests.
var faceSubmitEntry = func(c *Controller, ctx context.Context, p faceSink, e cache.Entry) (sent, stop bool) {
	// Background priority: on-screen grid cells generate ahead of the
	// pass (TC-08). PathInfo hands back the stat it already did (TC-12).
	thumb, info, err := c.store.PathInfo(e, cache.PrioBackground)
	if err != nil || thumb == "" {
		return false, false
	}
	// Blocking submit: this goroutine is the pass, so back-pressure paces it
	// to the workers instead of dropping jobs. false also means "already
	// fresh": only a disabled pipeline ends the pass.
	if p.SubmitBlocking(ctx, face.Job{Entry: e, ThumbPath: thumb, ThumbMod: info.ModTime().Unix()}) {
		return true, false
	}
	return false, ctx.Err() == nil && !p.Enabled()
}

// DetectFaces starts a background pass that feeds every face candidate not
// known fresh to the pipeline (generating missing thumbnails), shown as a
// cancellable "Detecting faces" process-bar task. Fresh files are filtered
// out in SQL (FR-05) or by the pipeline's freshness mirror, so a re-run is
// cheap. A request while a pass runs (a completed SelectDir scan, a restore,
// an import) does not cancel it: it is remembered and the pass runs once more
// when it completes, so browsing during a long first pass neither resets its
// progress nor re-runs the stale query each time (B-3).
func (c *Controller) DetectFaces() {
	c.faces.mu.Lock()
	if c.faces.pass != nil {
		c.faces.passPending = true
		c.faces.mu.Unlock()
		return
	}
	ctx, cancel, gen := c.beginPassLocked(context.Background())
	c.faces.mu.Unlock()
	go c.runFacePasses(context.Background(), ctx, cancel, gen)
}

// detectFaces is the blocking pass, which supersedes (cancels) a running
// one; returns false when it was cancelled or the pipeline is not running.
func (c *Controller) detectFaces(parent context.Context) bool {
	c.faces.mu.Lock()
	ctx, cancel, gen := c.beginPassLocked(parent)
	c.faces.mu.Unlock()
	return c.runFacePasses(parent, ctx, cancel, gen)
}

// beginPassLocked cancels the running pass, if any, and registers a new one.
// The caller holds c.faces.mu.
func (c *Controller) beginPassLocked(parent context.Context) (context.Context, context.CancelFunc, int) {
	if c.faces.pass != nil {
		c.faces.pass()
	}
	ctx, cancel := context.WithCancel(parent)
	c.faces.pass = cancel
	c.faces.passGen++
	return ctx, cancel, c.faces.passGen
}

// runFacePasses runs the registered pass, then once more for each batch of
// requests that arrived while it ran (B-3).
func (c *Controller) runFacePasses(parent, ctx context.Context, cancel context.CancelFunc, gen int) bool {
	for {
		ok, again := c.facePass(ctx, cancel, gen)
		if !again {
			return ok
		}
		c.faces.mu.Lock()
		ctx, cancel, gen = c.beginPassLocked(parent)
		c.faces.mu.Unlock()
	}
}

// facePassPage is how many candidates a pass reads at a time (ML-47).
const facePassPage = 1000

// facePass is one detection pass. ok is false when it was cancelled or the
// pipeline is not running; again asks the caller to run one more pass for a
// request that arrived meanwhile.
func (c *Controller) facePass(ctx context.Context, cancel context.CancelFunc, gen int) (ok, again bool) {
	c.faces.mu.Lock()
	p := facePassSink(c)
	c.faces.mu.Unlock()
	completed := false
	defer func() {
		cancel()
		c.faces.mu.Lock()
		if c.faces.passGen == gen {
			if completed && c.faces.passPending {
				// Keep c.faces.pass set until the re-run registers, so a
				// request in between still only marks it pending.
				again = true
			} else {
				c.faces.pass = nil
			}
			c.faces.passPending = false
		}
		c.faces.mu.Unlock()
		c.bumpPeople()
	}()
	if p == nil || !p.Enabled() {
		return false, false
	}

	// With stamped renditions the freshness test runs in SQL: a photo whose
	// face scan recorded its source's mtime is skipped without a stat or a
	// thumbnail generation (FR-05). Legacy stores take every candidate
	// through the thumbnail check, as before. Candidates are read a keyset
	// page at a time (ML-47): a first pass over 100k photos would otherwise
	// hold ~20 MB of entries for hours. Photos indexed behind the cursor
	// while the pass runs are picked up by the next one (a completed scan
	// requests it).
	stale := c.store.Stamped()
	fresh := 0 // skipped in SQL, reported as checked
	if stale {
		fresh = c.index.CountFaceFresh(face.CandidateTypes)
	}
	total := c.index.CountFaceCandidates(face.CandidateTypes, stale)
	proc := c.processes.Begin(ctx, ProcFaces, "Detecting faces", cancel, true)
	defer proc.End()
	proc.SetTotal(int64(total))
	checked, sent := 0, 0
	defer func() {
		sum := passSummary(time.Now(), fresh+checked, fresh+max(total, checked), sent, !completed)
		c.faces.mu.Lock()
		c.faces.lastPass = sum
		c.faces.mu.Unlock()
	}()
	after := ""
	for {
		page := c.index.FaceCandidatesPage(face.CandidateTypes, stale, after, facePassPage)
		if len(page) == 0 {
			break
		}
		after = page[len(page)-1].Path
		for _, e := range page {
			proc.Wait()
			if ctx.Err() != nil {
				return false, false
			}
			if checked >= total { // rows indexed since the count
				total = checked + 1
				proc.SetTotal(int64(total))
			}
			proc.SetStatus("Faces: " + strconv.Itoa(checked) + " / " + strconv.Itoa(total) + " photos")
			sentOne, stop := faceSubmitEntry(c, ctx, p, e)
			if sentOne {
				sent++
			} else if stop {
				return false, false
			}
			checked++
			proc.SetDone(int64(checked))
		}
	}
	completed = ctx.Err() == nil
	return completed, false
}

// afterRebuildFaces runs once a Rebuild's rescan committed. Clear kept the
// face layer (FR-02): give the rescanned rows their face-scan freshness back
// and drop the faces of files that did not come back, detect only new or
// changed photos, Regroup, then sweep tags whose file is gone and not in the
// trash.
func (c *Controller) afterRebuildFaces(ctx context.Context) {
	if n, err := c.index.RestoreFaceScan(true); err != nil {
		log.Printf("rebuild: restore face scan: %v", err)
	} else if n > 0 {
		log.Printf("rebuild: kept the faces of %d photos", n)
	}
	if p := c.facePipe(); p != nil {
		p.InvalidateClusters() // reload freshness and clusters after the restore
		if c.detectFaces(ctx) {
			c.RegroupFaces()
		}
	}
	if ctx.Err() != nil {
		return
	}
	n, err := c.index.SweepOrphanTags(cache.TrashOriginalPaths(c.trashDir))
	if err != nil {
		log.Printf("rebuild: sweep face tags: %v", err)
	} else if n > 0 {
		log.Printf("rebuild: swept %d face tags of vanished files", n)
	}
}

// RegroupFaces re-clusters every stored face (People → Regroup, strictness
// change, after Rebuild) as a cancellable process-bar task.
//
// Requests are deduped (U-5): while a regroup runs, a new request cancels
// it (its result is superseded: the strictness or the faces changed) and
// marks one more as pending, so five clicks on the strictness option run at
// most one regroup plus one more with the last setting, instead of five
// full regroups in a row.
func (c *Controller) RegroupFaces() {
	c.faces.mu.Lock()
	if c.faces.regroupRunning {
		c.faces.regroupPending = true
		if c.faces.regroupCancel != nil {
			c.faces.regroupCancel()
		}
		c.faces.mu.Unlock()
		return
	}
	c.faces.regroupRunning = true
	done := make(chan struct{})
	c.faces.regroupDone = done
	c.faces.mu.Unlock()
	go func() {
		defer close(done)
		for {
			c.regroupOnce()
			c.faces.mu.Lock()
			if !c.faces.regroupPending {
				c.faces.regroupRunning = false
				c.faces.regroupDone = nil
				c.faces.mu.Unlock()
				return
			}
			c.faces.regroupPending = false
			c.faces.mu.Unlock()
		}
	}()
}

// stopRegroup cancels a running regroup, drops a pending one and waits for
// the loop to exit, so a Rebuild's Clear cannot race its ReplaceClusters
// (B-4).
func (c *Controller) stopRegroup() {
	c.faces.mu.Lock()
	c.faces.regroupPending = false
	if c.faces.regroupCancel != nil {
		c.faces.regroupCancel()
	}
	done := c.faces.regroupDone
	c.faces.mu.Unlock()
	if done != nil {
		<-done
	}
}

// regroupRun runs one regroup; a seam so tests can count and block runs.
var regroupRun = func(c *Controller, ctx context.Context, opt face.RegroupOptions) error {
	if p := c.facePipe(); p != nil {
		return p.Regroup(ctx, opt)
	}
	return face.Regroup(ctx, c.index, opt)
}

// regroupOnce is one RegroupFaces run, a process-bar task that a newer
// request (or the user) can cancel.
func (c *Controller) regroupOnce() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c.faces.mu.Lock()
	c.faces.regroupCancel = cancel
	c.faces.mu.Unlock()
	defer func() {
		c.faces.mu.Lock()
		c.faces.regroupCancel = nil
		c.faces.mu.Unlock()
	}()
	proc := c.processes.Begin(ctx, ProcFaces, "Regrouping faces", cancel, false)
	defer proc.End()
	opt := face.RegroupOptions{
		MaxSq: strictnessSq(GetConfig().FaceStrictness),
		Progress: func(done, total int) {
			proc.SetTotal(int64(total))
			proc.SetDone(int64(done))
		},
	}
	c.faces.ops.Lock()
	err := regroupRun(c, ctx, opt)
	c.faces.ops.Unlock()
	if err != nil && !errors.Is(err, context.Canceled) {
		c.surfaceError("Regroup faces", err)
	}
	c.afterPeopleChange()
}

// SetFaceStrictness persists the preset and regroups with it.
func (c *Controller) SetFaceStrictness(s string) {
	UpdateConfig(func(cfg *Config) { cfg.FaceStrictness = s })
	if p := c.facePipe(); p != nil {
		p.SetMaxSqDistance(strictnessSq(s))
	}
	c.RegroupFaces()
}

// SetFacesEnabled flips the settings toggle.
func (c *Controller) SetFacesEnabled(on bool) {
	UpdateConfig(func(cfg *Config) { cfg.FacesDisabled = !on })
	if on {
		c.StartFaces()
	} else {
		c.StopFaces()
	}
	c.bumpPeople()
}

// ForgetFaces wipes the machine face layer and, when alsoPeople, every
// person and tag as well (Settings → Forget all face data).
func (c *Controller) ForgetFaces(alsoPeople bool) {
	c.cancelFacePass()
	go func() {
		c.faces.ops.Lock()
		err := c.mutate(func(idx *cache.Index) error { return idx.ForgetFaces(alsoPeople) })
		c.faces.ops.Unlock()
		if p := c.facePipe(); p != nil {
			p.InvalidateClusters()
		}
		c.clearUndo()
		if err != nil {
			c.surfaceError("Forget face data", err)
		}
		c.afterPeopleChange()
	}()
}

// RedetectFaces sends every photo back through the face helper (Settings ›
// Danger zone, e.g. after a helper upgrade). Since a Rebuild keeps the face
// layer (FR-02) this is the explicit way to recompute it. Faces and tags
// stay until each photo's re-detection replaces them, then Regroup runs.
func (c *Controller) RedetectFaces() {
	c.cancelFacePass()
	go func() {
		c.faces.ops.Lock()
		err := c.mutate(func(idx *cache.Index) error { return idx.ResetFaceScan() })
		c.faces.ops.Unlock()
		if err != nil {
			c.surfaceError("Re-detect faces", err)
			return
		}
		// Re-detection rewrites every face row, so the face ids and cluster
		// moves the undo snapshots name go stale (ML-11).
		c.clearUndo()
		p := c.facePipe()
		if p == nil {
			return
		}
		p.InvalidateClusters() // drop the freshness mirror
		if c.detectFaces(context.Background()) {
			c.RegroupFaces()
		}
	}()
}

// mutate runs fn through the pipeline's serialisation point when there is
// one, directly otherwise.
func (c *Controller) mutate(fn func(*cache.Index) error) error {
	if p := c.facePipe(); p != nil {
		return p.Mutate(fn)
	}
	return fn(c.index)
}

// faceMaxSq is the active strictness threshold.
func (c *Controller) faceMaxSq() float64 { return strictnessSq(GetConfig().FaceStrictness) }

// PeopleOp runs one people/tag edit off the UI goroutine through the
// serialisation point, pushes its undo, shows a toast and refreshes the
// views. fn returns the undo record (nil for none) and the toast text.
// done, when set, runs afterwards with the error (still off the UI
// goroutine; it must only set fields and invalidate).
func (c *Controller) PeopleOp(fn func(idx *cache.Index) (*cache.Undo, string, error), done func(error)) {
	go func() {
		c.faces.ops.Lock()
		var undo *cache.Undo
		var msg string
		err := c.mutate(func(idx *cache.Index) error {
			var err error
			undo, msg, err = fn(idx)
			return err
		})
		c.faces.ops.Unlock()
		undoable := false
		if err == nil && undo != nil {
			c.faces.mu.Lock()
			c.faces.undo = pushUndo(c.faces.undo, undo)
			tooLarge := c.faces.undo[len(c.faces.undo)-1].TooLarge
			c.faces.mu.Unlock()
			if tooLarge && msg != "" {
				msg += " (too large to undo)"
			}
			undoable = !tooLarge
		}
		if err == nil && msg != "" {
			c.showToast(msg, undoable)
		}
		var exists *cache.ErrNameExists
		if err != nil && !errors.As(err, &exists) {
			c.surfaceError("People", err)
		}
		c.afterPeopleChange()
		if done != nil {
			done(err)
		}
	}()
}

// UndoPeople reverts the last people edit (Ctrl+Z in the People views).
func (c *Controller) UndoPeople() {
	c.faces.mu.Lock()
	n := len(c.faces.undo)
	if n == 0 {
		c.faces.mu.Unlock()
		c.setToast("Nothing to undo")
		return
	}
	u := c.faces.undo[n-1]
	c.faces.undo[n-1] = nil // don't pin the popped snapshot (ML-11)
	c.faces.undo = c.faces.undo[:n-1]
	c.faces.mu.Unlock()
	if u.TooLarge {
		c.setToast("Can't undo " + u.Label + ": it was too large to keep")
		return
	}
	go func() {
		c.faces.ops.Lock()
		err := c.mutate(func(idx *cache.Index) error { return idx.ApplyUndo(u) })
		c.faces.ops.Unlock()
		if err != nil {
			c.surfaceError("Undo", err)
		} else {
			c.setToast("Undone: " + u.Label)
		}
		c.afterPeopleChange()
	}()
}

// pushUndo appends u and trims the oldest entries until the stack holds at
// most maxUndo entries and maxUndoBytes. A trim copies the survivors into a
// fresh slice and clears the old backing array: re-slicing from the front
// left the dropped snapshots reachable from it, so about 112 were pinned
// instead of 50 (ML-11). A snapshot over maxUndoBytes on its own is not kept
// at all: a row-less "too large to undo" marker takes its place, alone, since
// the older snapshots can't be applied over the op it stands for (ML-53; it
// used to pin e.g. ~45 MB after a 60k-tag merge until the next op).
func pushUndo(stack []*cache.Undo, u *cache.Undo) []*cache.Undo {
	if u.Bytes() > maxUndoBytes {
		out := make([]*cache.Undo, 1, maxUndo)
		out[0] = &cache.Undo{Label: u.Label, TooLarge: true}
		clear(stack)
		return out
	}
	stack = append(stack, u)
	keep, total := 0, 0
	for k := len(stack) - 1; k >= 0 && keep < maxUndo; k-- {
		b := stack[k].Bytes()
		if keep > 0 && total+b > maxUndoBytes {
			break
		}
		total += b
		keep++
	}
	if keep == len(stack) {
		return stack
	}
	out := make([]*cache.Undo, keep, maxUndo)
	copy(out, stack[len(stack)-keep:])
	clear(stack)
	return out
}

// clearUndo empties the people undo stack.
func (c *Controller) clearUndo() {
	c.faces.mu.Lock()
	clear(c.faces.undo)
	c.faces.undo = nil
	c.faces.mu.Unlock()
}

// CanUndoPeople reports whether the undo stack is non-empty.
func (c *Controller) CanUndoPeople() bool {
	c.faces.mu.Lock()
	defer c.faces.mu.Unlock()
	return len(c.faces.undo) > 0
}

func (c *Controller) setToast(msg string) { c.showToast(msg, false) }

// showToast shows msg for toastFor; undoable adds the "Ctrl+Z undo" hint
// (ToastLine), for a people edit that pushed an undo record.
func (c *Controller) showToast(msg string, undoable bool) {
	c.faces.mu.Lock()
	c.faces.toast, c.faces.toastEnd, c.faces.toastUndo = msg, time.Now().Add(toastFor), undoable
	c.faces.mu.Unlock()
	if c.invalidate != nil {
		c.invalidate()
		time.AfterFunc(toastFor+50*time.Millisecond, c.invalidate)
	}
}

// Toast returns the current people toast, if one is showing.
func (c *Controller) Toast() (string, bool) {
	c.faces.mu.Lock()
	defer c.faces.mu.Unlock()
	if c.faces.toast == "" || time.Now().After(c.faces.toastEnd) {
		return "", false
	}
	return c.faces.toast, true
}

// toastUndoHint is appended to the toast of an undoable people edit.
const toastUndoHint = "   ·   Ctrl+Z undo"

// ToastLine is the text drawn for the current toast: the message, plus the
// undo hint only when Ctrl+Z would undo what it reports (UR-3).
func (c *Controller) ToastLine() (string, bool) {
	c.faces.mu.Lock()
	defer c.faces.mu.Unlock()
	if c.faces.toast == "" || time.Now().After(c.faces.toastEnd) {
		return "", false
	}
	if c.faces.toastUndo {
		return c.faces.toast + toastUndoHint, true
	}
	return c.faces.toast, true
}

// afterPeopleChange bumps the people version and re-queries the grid when a
// person/group grid is showing (its membership may have changed) plus the
// sidebar People count.
//
// A plain folder grid does not depend on faces (the viewer's boxes reload
// through PeopleVersion), so there only the sidebar's People count is
// patched in place (UI-04). Runs off the UI goroutine.
func (c *Controller) afterPeopleChange() {
	c.bumpPeople()
	dir := c.activeDir()
	if isPeopleDir(dir) {
		c.scheduleRefreshRecount(dir)
		return
	}
	n := c.index.CountPeople()
	c.mu.Lock()
	c.swapCountsLocked(func(next map[string]int) { next[PeopleView] = n })
	c.mu.Unlock()
	if c.invalidate != nil {
		c.invalidate()
	}
}

// Retag is the Review-faces / viewer tag action: record verdict for faces
// and re-place them (see face.Pipeline.Retag). msg is the toast.
func (c *Controller) Retag(faceIDs []int64, verdict cache.Verdict, personID int64, msg string) {
	if len(faceIDs) == 0 {
		return
	}
	c.PeopleOp(func(idx *cache.Index) (*cache.Undo, string, error) {
		u, err := face.Retag(idx, c.faceMaxSq(), faceIDs, verdict, personID)
		return u, msg, err
	}, nil)
}

// faceCountLabel is "1 face" / "N faces".
func faceCountLabel(n int) string {
	if n == 1 {
		return "1 face"
	}
	return strconv.Itoa(n) + " faces"
}

// facesRunning reports whether the pipeline's workers are started.
func (c *Controller) facesRunning() bool {
	c.faces.mu.Lock()
	defer c.faces.mu.Unlock()
	return c.faces.pipe != nil && c.faces.stop != nil
}

// PeopleSnapshot is everything the People overview draws, loaded off the UI
// goroutine whenever PeopleVersion changes.
//
// It comes in two tiers (UI-02): People() loads the people lists and the
// group count, which is all the pickers, headers, viewer and Settings need;
// PeopleFull() adds the groups and the suggestions, which only the overview
// draws.
type PeopleSnapshot struct {
	Ver     uint64
	UserVer uint64
	Full    bool           // Groups, SmallGroups and Suggestions are loaded
	People  []cache.Person // visible, by photo count
	Hidden  []cache.Person
	// All is People then Hidden, built once per load for name lookups.
	All         []cache.Person
	GroupCount  int           // unnamed groups with at least one face
	Groups      []cache.Group // unnamed, >= minGroupFaces faces
	SmallGroups []cache.Group // unnamed, fewer faces (folded by default)
	Suggestions []PersonSuggestion
}

// PersonSuggestion is "N photos might be <Person>". It keeps counts, not
// the suggested faces: the overview only draws the numbers, and the Review
// overlay loads the faces itself (ML-10).
type PersonSuggestion struct {
	Person    cache.Person
	FaceCount int // suggested faces
	Photos    int // distinct files behind them
}

// minGroupFaces is the size under which unnamed groups are folded behind
// "Show small groups".
const minGroupFaces = 3

// peopleSnapCache caches one tier's last loaded snapshot; guarded by
// faces.mu.
type peopleSnapCache struct {
	snap    PeopleSnapshot
	loaded  bool
	loading bool
	at      time.Time // when snap finished loading
	wake    bool      // a throttled-reload invalidate is scheduled
	// gen is bumped by releasePeopleFull; a load started under an older gen
	// is dropped instead of refilling the released cache (ML-48).
	gen uint64
}

// peopleReloadEvery is how often the snapshots reload while only the
// detection pipeline's cluster churn changed them (UI-01): a pass bumps the
// version every 500 ms, and a full load costs seconds on a big library.
var peopleReloadEvery = 3 * time.Second

// Seams over the snapshot's index reads; tests count the calls (UI-02).
var (
	peopleListPeople  = (*cache.Index).ListPeople
	peopleListGroups  = (*cache.Index).ListGroups
	peopleCountGroups = (*cache.Index).CountGroups
	peopleSuggestions = (*cache.Index).SuggestionCounts
)

// People returns the latest cheap-tier snapshot (people and the group
// count) and whether one was loaded yet. A stale snapshot triggers a
// background reload; the caller redraws on the invalidate it fires.
func (c *Controller) People() (PeopleSnapshot, bool) {
	return c.peopleTier(&c.faces.snap, false)
}

// PeopleFull is People plus the groups and suggestions: the overview's
// snapshot.
func (c *Controller) PeopleFull() (PeopleSnapshot, bool) {
	return c.peopleTier(&c.faces.full, true)
}

// peopleTier serves one tier, stale-while-revalidate: a user edit reloads at
// once; pipeline churn alone reloads at most every peopleReloadEvery, with
// one invalidate scheduled for when the wait is over.
func (c *Controller) peopleTier(sc *peopleSnapCache, full bool) (PeopleSnapshot, bool) {
	ver, user := c.faces.ver.Load(), c.faces.userVer.Load()
	c.faces.mu.Lock()
	defer c.faces.mu.Unlock()
	snap, loaded := sc.snap, sc.loaded
	if sc.loading || (loaded && snap.Ver == ver) {
		return snap, loaded
	}
	if loaded && snap.UserVer == user {
		if wait := peopleReloadEvery - time.Since(sc.at); wait > 0 {
			if !sc.wake && c.invalidate != nil {
				sc.wake = true
				time.AfterFunc(wait, func() {
					c.faces.mu.Lock()
					sc.wake = false
					c.faces.mu.Unlock()
					c.invalidate()
				})
			}
			return snap, loaded
		}
	}
	sc.loading = true
	go c.loadPeople(sc, ver, user, full, sc.gen)
	return snap, loaded
}

// releasePeopleFull drops the overview's full-tier snapshot (groups, small
// groups, suggestions) once the window has left People (ML-48); the next
// PeopleFull reloads it. A load in flight is discarded when it lands.
func (c *Controller) releasePeopleFull() {
	c.faces.mu.Lock()
	sc := &c.faces.full
	*sc = peopleSnapCache{loading: sc.loading, wake: sc.wake, gen: sc.gen + 1}
	c.faces.mu.Unlock()
}

func (c *Controller) loadPeople(sc *peopleSnapCache, ver, user uint64, full bool, gen uint64) {
	s := PeopleSnapshot{Ver: ver, UserVer: user, Full: full}
	people, err := peopleListPeople(c.index)
	if err != nil {
		log.Printf("people: list: %v", err)
	}
	byID := make(map[int64]cache.Person, len(people))
	for _, p := range people {
		byID[p.ID] = p
		if p.Hidden {
			s.Hidden = append(s.Hidden, p)
		} else {
			s.People = append(s.People, p)
		}
	}
	s.All = make([]cache.Person, 0, len(people))
	s.All = append(append(s.All, s.People...), s.Hidden...)
	if !full {
		s.GroupCount = peopleCountGroups(c.index, 1)
	} else {
		groups, err := peopleListGroups(c.index, 1)
		if err != nil {
			log.Printf("people: groups: %v", err)
		}
		s.GroupCount = len(groups)
		for _, g := range groups {
			if g.Faces >= minGroupFaces {
				s.Groups = append(s.Groups, g)
			} else {
				s.SmallGroups = append(s.SmallGroups, g)
			}
		}
		if sug, err := peopleSuggestions(c.index); err == nil {
			for pid, n := range sug {
				if p, ok := byID[pid]; ok && !p.Hidden && n.Faces > 0 {
					s.Suggestions = append(s.Suggestions, PersonSuggestion{Person: p, FaceCount: n.Faces, Photos: n.Photos})
				}
			}
			slices.SortFunc(s.Suggestions, func(a, b PersonSuggestion) int {
				if d := b.FaceCount - a.FaceCount; d != 0 {
					return d
				}
				return int(a.Person.ID - b.Person.ID)
			})
		}
	}
	c.faces.mu.Lock()
	if sc.gen != gen { // released meanwhile: don't refill it
		sc.loading = false
		c.faces.mu.Unlock()
		if c.invalidate != nil {
			c.invalidate() // a People view opened since then reloads
		}
		return
	}
	*sc = peopleSnapCache{snap: s, loaded: true, at: time.Now(), wake: sc.wake, gen: gen}
	c.faces.mu.Unlock()
	if c.invalidate != nil {
		c.invalidate()
	}
}

// Avatars returns the shared face-avatar cache.
func (c *Controller) Avatars() *avatarCache {
	c.faces.avatarOnce.Do(func() {
		c.faces.avatars = newAvatarCache(c.index, c.store, c.cacheDir, func() {
			if c.invalidate != nil {
				c.invalidate()
			}
		})
	})
	return c.faces.avatars
}

// FaceDetecting reports whether a detection pass is running.
func (c *Controller) FaceDetecting() bool {
	c.faces.mu.Lock()
	defer c.faces.mu.Unlock()
	return c.faces.pass != nil
}

// PersonSentinelName returns the toolbar title of a people sentinel. It
// runs every frame on the UI goroutine, so the name comes from the People
// snapshot, never from SQLite (UI-05).
func (c *Controller) PersonSentinelName(dir string) string {
	if dir == PeopleView {
		return "People"
	}
	if id, ok := parseSentinelID(dir, PersonViewPrefix); ok {
		snap, _ := c.People()
		for _, p := range snap.All {
			if p.ID == id {
				return p.Name
			}
		}
		return "Person"
	}
	if _, ok := parseSentinelID(dir, GroupViewPrefix); ok {
		return "Unnamed group"
	}
	return dir
}

// SetCover makes faceID the avatar of personID.
func (c *Controller) SetCover(personID, faceID int64) {
	c.PeopleOp(func(idx *cache.Index) (*cache.Undo, string, error) {
		u, err := idx.SetCover(personID, faceID)
		return u, "Cover updated", err
	}, nil)
}

// ConfirmAsName confirms faces as the person called name, creating the
// person when the name is new ("Move to… → + New person").
func (c *Controller) ConfirmAsName(faceIDs []int64, name string) {
	c.PeopleOp(func(idx *cache.Index) (*cache.Undo, string, error) {
		pid, ok := idx.PersonByName(name)
		var created *cache.Undo
		if !ok {
			id, err := idx.CreatePerson(name)
			if err != nil {
				return nil, "", err
			}
			pid = id
			created = cache.NewUndo("")
			created.AddCreated(pid)
		}
		u, err := face.Retag(idx, c.faceMaxSq(), faceIDs, cache.VerdictConfirmed, pid)
		if u != nil && created != nil {
			u.Merge(created)
		}
		n, _ := idx.PersonName(pid)
		return u, "Moved " + faceCountLabel(len(faceIDs)) + " to " + n, err
	}, nil)
}

// SplitFaces takes faces out of an unnamed group into singleton groups
// ("not this group" — there is no person to reject).
// All of them move in one transaction, so a failure leaves none moved
// (UI-10).
func (c *Controller) SplitFaces(faceIDs []int64) {
	c.PeopleOp(func(idx *cache.Index) (*cache.Undo, string, error) {
		from, err := idx.SplitFaces(faceIDs)
		if err != nil {
			return nil, "", err
		}
		u := cache.NewUndo("Remove from group")
		for k, id := range faceIDs {
			if from[k] >= 0 {
				u.AddMove(id, from[k])
			}
		}
		return u, "Removed " + faceCountLabel(len(faceIDs)) + " from the group", nil
	}, nil)
}

// RenamePerson renames; a name held by someone else calls onExists (from
// the op goroutine) so the UI can offer a merge.
func (c *Controller) RenamePerson(id int64, name string, onExists func(otherID int64, otherName string)) {
	c.PeopleOp(func(idx *cache.Index) (*cache.Undo, string, error) {
		u, err := idx.RenamePerson(id, name)
		return u, "Renamed to " + name, err
	}, func(err error) {
		var ex *cache.ErrNameExists
		if errors.As(err, &ex) && onExists != nil {
			onExists(ex.ID, ex.Name)
		}
	})
}

// MergePeople folds src into dst; the person view follows to dst.
func (c *Controller) MergePeople(src, dst int64) {
	c.PeopleOp(func(idx *cache.Index) (*cache.Undo, string, error) {
		n, _ := idx.PersonName(dst)
		u, err := idx.MergePeople(src, dst)
		return u, "Merged into " + n, err
	}, func(err error) {
		if err == nil && c.activeDir() == PersonDir(src) {
			c.SelectDir(PersonDir(dst))
		}
	})
}

// HidePerson toggles "don't show in People".
func (c *Controller) HidePerson(id int64, hidden bool) {
	msg := "Hidden from People"
	if !hidden {
		msg = "Shown in People"
	}
	c.PeopleOp(func(idx *cache.Index) (*cache.Undo, string, error) {
		u, err := idx.HidePerson(id, hidden)
		return u, msg, err
	}, nil)
}

// NameGroup names an unnamed group (an existing name merges into that
// person) and switches the grid to the person.
func (c *Controller) NameGroup(clusterID int64, name string) {
	var pid int64
	c.PeopleOp(func(idx *cache.Index) (*cache.Undo, string, error) {
		id, u, err := idx.NamePersonFromCluster(clusterID, name)
		pid = id
		return u, "Named " + name, err
	}, func(err error) {
		if err == nil && pid > 0 && c.activeDir() == GroupDir(clusterID) {
			c.SelectDir(PersonDir(pid))
		}
	})
}

// IgnoreGroup marks every face of an unnamed group as ignored ("not a
// person I care about").
func (c *Controller) IgnoreGroup(clusterID int64) {
	c.PeopleOp(func(idx *cache.Index) (*cache.Undo, string, error) {
		fs, err := idx.FacesOfCluster(clusterID, cache.OrderPath)
		if err != nil {
			return nil, "", err
		}
		ids := make([]int64, len(fs))
		for k, f := range fs {
			ids[k] = f.ID
		}
		u, err := face.Retag(idx, c.faceMaxSq(), ids, cache.VerdictIgnored, 0)
		return u, "Ignored " + faceCountLabel(len(ids)), err
	}, func(err error) {
		if err == nil && c.activeDir() == GroupDir(clusterID) {
			c.SelectDir(PeopleView)
		}
	})
}

// PeopleLoading reports whether the overview's (PeopleFull) snapshot is
// loading.
func (c *Controller) PeopleLoading() bool {
	c.faces.mu.Lock()
	defer c.faces.mu.Unlock()
	return c.faces.full.loading
}

// pollWhileLoading asks Gio for another frame shortly while an async load
// is in flight. The loaders also call Invalidate when they finish, but a
// load that completes inside the very frame that started it (a small
// library answers in microseconds) has its Invalidate absorbed by that
// frame, leaving the view on "Loading…" until something else redraws.
func pollWhileLoading(gtx layout.Context, loading bool) {
	if loading {
		gtx.Execute(op.InvalidateCmd{At: gtx.Now.Add(30 * time.Millisecond)})
	}
}
