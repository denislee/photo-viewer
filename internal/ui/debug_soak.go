package ui

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"runtime/pprof"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gioui.org/io/system"

	"github.com/dns/photo-viewer/internal/cache"
	"github.com/dns/photo-viewer/internal/scan"
)

// The scripted GUI soak (ML-34 #3). PV_DEBUG_SOAK=<report.json> drives the
// real window through viewer paging, a video, Settings and People for a few
// cycles, samples RSS and the Go heap after each, writes the report (plus heap
// profiles next to it) and closes the window. `make soak` runs it on a
// synthetic library and checks the verdict. Unset, none of this runs: Run gets
// a nil *soakDriver and drain is a nil check.
const (
	soakEnv          = "PV_DEBUG_SOAK"
	soakCyclesEnv    = "PV_DEBUG_SOAK_CYCLES"   // default 3; cycle 1 warms caches
	soakPagesEnv     = "PV_DEBUG_SOAK_PAGES"    // viewer steps each way, default 40
	soakToleranceEnv = "PV_DEBUG_SOAK_TOL_MIB"  // allowed RSS growth after cycle 1, default 48
	soakHeapTolEnv   = "PV_DEBUG_SOAK_HEAP_MIB" // allowed Go heap growth after cycle 1, default 16
	soakStepDelay    = 120 * time.Millisecond   // between viewer steps
	soakActTimeout   = 10 * time.Second         // close fallback when no frame arrives
	soakSettle       = 2 * time.Second          // after GC, before a sample
)

// soakSample is one measurement point of the report.
type soakSample struct {
	Label        string  `json:"label"`
	RSSMiB       float64 `json:"rss_mib"`
	HeapInuseMiB float64 `json:"heap_inuse_mib"`
	HeapAllocMiB float64 `json:"heap_alloc_mib"`
	Goroutines   int     `json:"goroutines"`
	FDs          int     `json:"fds"`
	Children     int     `json:"children"`
	HeapProfile  string  `json:"heap_profile,omitempty"`
}

// soakReport is the JSON the soak writes. Pass compares the last sample with
// the one after the first cycle: cycle 1 legitimately fills the bounded caches
// (thumb/viewer/texture/player), later cycles must not keep growing.
type soakReport struct {
	Library     string       `json:"library"`
	Entries     int          `json:"entries"`
	Videos      int          `json:"videos"`
	Cycles      int          `json:"cycles"`
	Pages       int          `json:"pages"`
	DurationSec float64      `json:"duration_sec"`
	Frames      int64        `json:"frames"` // frames drawn during the script; 0 = window not visible
	Samples     []soakSample `json:"samples"`
	TolRSSMiB   float64      `json:"tolerance_rss_mib"`
	TolHeapMiB  float64      `json:"tolerance_heap_mib"`
	GrowthRSS   float64      `json:"growth_rss_mib"`  // last - after cycle 1
	GrowthHeap  float64      `json:"growth_heap_mib"` // last - after cycle 1
	Pass        bool         `json:"pass"`
	Error       string       `json:"error,omitempty"`
}

// evaluate fills the growth fields and the verdict.
func (r *soakReport) evaluate() {
	if r.Error != "" || len(r.Samples) < 3 {
		r.Pass = false
		if r.Error == "" {
			r.Error = "need a baseline and at least two cycles"
		}
		return
	}
	first, last := r.Samples[1], r.Samples[len(r.Samples)-1]
	r.GrowthRSS = last.RSSMiB - first.RSSMiB
	r.GrowthHeap = last.HeapInuseMiB - first.HeapInuseMiB
	r.Pass = r.GrowthRSS <= r.TolRSSMiB && r.GrowthHeap <= r.TolHeapMiB
}

// soakDriver runs the script on its own goroutine. Widget state is UI-goroutine
// only, so the frame loop holds mu for the whole frame (beginFrame/endFrame)
// and every scripted action runs under mu too: actions and frames never
// overlap, yet the script does not depend on frames arriving. A compositor
// sends no frame callbacks to a window that is not visible (another
// workspace); the report's frames field shows whether rendering was exercised.
type soakDriver struct {
	mu     sync.Mutex
	frames atomic.Int64
	close  atomic.Bool // set when the report is written; the frame loop closes the window
	ctrl   *Controller
	views  *appViews
	w      interface {
		Invalidate()
		Perform(system.Action)
	}
	out string
}

// startSoak returns nil unless PV_DEBUG_SOAK is set; otherwise it starts the
// script on its own goroutine.
func startSoak(ctrl *Controller, views *appViews, w interface {
	Invalidate()
	Perform(system.Action)
}) *soakDriver {
	out := os.Getenv(soakEnv)
	if out == "" {
		return nil
	}
	s := &soakDriver{ctrl: ctrl, views: views, w: w, out: out}
	go s.run()
	return s
}

// beginFrame / endFrame bracket a frame's input handling and layout in the
// event loop (nil-safe). endFrame must run before e.Frame: presenting blocks
// in eglSwapBuffers while the compositor is not showing the window. Once the
// report is written, beginFrame closes the window from the UI goroutine.
func (s *soakDriver) beginFrame() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.frames.Add(1)
	if s.close.Load() {
		s.w.Perform(system.ActionClose)
	}
}

func (s *soakDriver) endFrame() {
	if s != nil {
		s.mu.Unlock()
	}
}

// do runs f excluded from frame layout and asks for a redraw.
func (s *soakDriver) do(f func()) {
	s.mu.Lock()
	f()
	s.mu.Unlock()
	s.w.Invalidate()
}

// closeWindow closes the window through the frame loop, so the normal
// DestroyEvent cleanup runs. When no frame comes (the loop is stuck presenting
// to a hidden window), it stops the exiftool daemons and exits: the report is
// already on disk.
func (s *soakDriver) closeWindow() {
	s.close.Store(true)
	s.w.Invalidate()
	time.Sleep(soakActTimeout)
	log.Printf("soak: window did not close in %s (not visible?); exiting", soakActTimeout)
	scan.CloseExiftoolPool()
	os.Exit(0)
}

func soakEnvInt(name string, def int) int {
	if n, err := strconv.Atoi(os.Getenv(name)); err == nil && n > 0 {
		return n
	}
	return def
}

func (s *soakDriver) run() {
	start := time.Now()
	rep := &soakReport{
		Library:    s.ctrl.LibraryRoot(),
		Cycles:     soakEnvInt(soakCyclesEnv, 3),
		Pages:      soakEnvInt(soakPagesEnv, 40),
		TolRSSMiB:  float64(soakEnvInt(soakToleranceEnv, 48)),
		TolHeapMiB: float64(soakEnvInt(soakHeapTolEnv, 16)),
	}
	f0 := s.frames.Load()
	if err := s.script(rep); err != nil {
		rep.Error = err.Error()
	}
	rep.DurationSec = time.Since(start).Seconds()
	rep.Frames = s.frames.Load() - f0
	rep.evaluate()
	if b, err := json.MarshalIndent(rep, "", "  "); err == nil {
		if err := os.WriteFile(s.out, append(b, '\n'), 0o644); err != nil {
			log.Printf("soak: write report: %v", err)
		}
	}
	log.Printf("soak: frames=%d pass=%v rss growth %.1f MiB (tol %.0f), heap growth %.1f MiB (tol %.0f), report %s",
		rep.Frames, rep.Pass, rep.GrowthRSS, rep.TolRSSMiB, rep.GrowthHeap, rep.TolHeapMiB, s.out)
	s.closeWindow()
}

func (s *soakDriver) script(rep *soakReport) error {
	root := s.ctrl.LibraryRoot()
	entries, err := s.waitLibrary(root)
	if err != nil {
		return err
	}
	rep.Entries = len(entries)
	firstPhoto, video := -1, -1
	for i, e := range entries {
		switch {
		case e.Type == scan.TypeVideo:
			rep.Videos++
			if video < 0 {
				video = i
			}
		case firstPhoto < 0 && e.Type != scan.TypeUnknown:
			firstPhoto = i
		}
	}
	if firstPhoto < 0 {
		return fmt.Errorf("soak: no photos under %s", root)
	}
	rep.Samples = append(rep.Samples, s.sample("baseline"))

	v := s.views.viewer
	for c := 1; c <= rep.Cycles; c++ {
		_, _, entries, _ = s.ctrl.Snapshot()
		s.do(func() { v.Show(entries, firstPhoto) })
		for _, step := range []func(){v.Next, v.Prev} {
			for range rep.Pages {
				s.do(step)
				time.Sleep(soakStepDelay)
			}
		}
		if video >= 0 {
			s.do(func() { v.Show(entries, video) })
			time.Sleep(3 * time.Second) // let mpv decode and paint
		}
		s.do(v.Close)
		s.do(func() { s.views.settings.Show() })
		time.Sleep(time.Second)
		s.do(s.views.settings.Close)
		s.ctrl.SelectDir(PeopleView)
		time.Sleep(1500 * time.Millisecond)
		s.ctrl.SelectDir(root)
		if _, err := s.waitLibrary(root); err != nil {
			return err
		}
		rep.Samples = append(rep.Samples, s.sample(fmt.Sprintf("cycle%d", c)))
	}
	return nil
}

// waitLibrary waits until root is the grid's directory and its entry count
// has been stable for two seconds (the scan settled).
func (s *soakDriver) waitLibrary(root string) ([]cache.Entry, error) {
	deadline := time.Now().Add(60 * time.Second)
	last, stableSince := -1, time.Now()
	for time.Now().Before(deadline) {
		_, cur, entries, _ := s.ctrl.Snapshot()
		n := len(entries)
		if cur != root || n == 0 || n != last {
			last, stableSince = n, time.Now()
		} else if time.Since(stableSince) >= 2*time.Second {
			return entries, nil
		}
		time.Sleep(250 * time.Millisecond)
	}
	return nil, fmt.Errorf("soak: library %s did not settle in 60 s (last count %d)", root, last)
}

// sample forces a GC, hands freed pages back, waits a moment and measures.
// It also writes a heap profile next to the report.
func (s *soakDriver) sample(label string) soakSample {
	runtime.GC()
	debug.FreeOSMemory()
	time.Sleep(soakSettle)
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	smp := soakSample{
		Label:        label,
		RSSMiB:       float64(readRSS()) / (1 << 20),
		HeapInuseMiB: float64(ms.HeapInuse) / (1 << 20),
		HeapAllocMiB: float64(ms.HeapAlloc) / (1 << 20),
		Goroutines:   runtime.NumGoroutine(),
		FDs:          countDir("/proc/self/fd"),
		Children:     countChildren(os.Getpid()),
	}
	prof := strings.TrimSuffix(s.out, filepath.Ext(s.out)) + "-heap-" + label + ".pb.gz"
	if f, err := os.Create(prof); err == nil {
		if pprof.WriteHeapProfile(f) == nil {
			smp.HeapProfile = prof
		}
		f.Close()
	}
	log.Printf("soak: %s rss=%.1fMiB heap=%.1fMiB goroutines=%d fds=%d children=%d",
		label, smp.RSSMiB, smp.HeapInuseMiB, smp.Goroutines, smp.FDs, smp.Children)
	return smp
}

// readRSS returns the resident set size from /proc/self/statm (0 off Linux).
func readRSS() int64 {
	b, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return 0
	}
	return parseStatmRSS(string(b), int64(os.Getpagesize()))
}

// parseStatmRSS reads the second field (resident pages) of a statm line.
func parseStatmRSS(statm string, pageSize int64) int64 {
	f := strings.Fields(statm)
	if len(f) < 2 {
		return 0
	}
	n, err := strconv.ParseInt(f[1], 10, 64)
	if err != nil {
		return 0
	}
	return n * pageSize
}

func countDir(dir string) int {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	return len(ents)
}

// countChildren counts live direct children of pid via /proc/<pid>/task/*/children.
func countChildren(pid int) int {
	tasks, err := os.ReadDir(fmt.Sprintf("/proc/%d/task", pid))
	if err != nil {
		return 0
	}
	n := 0
	for _, t := range tasks {
		b, err := os.ReadFile(fmt.Sprintf("/proc/%d/task/%s/children", pid, t.Name()))
		if err == nil {
			n += len(strings.Fields(string(b)))
		}
	}
	return n
}
