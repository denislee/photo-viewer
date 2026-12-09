package webserver

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"log"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/dns/photo-viewer/internal/cache"
	"github.com/dns/photo-viewer/internal/scan"
	"github.com/dns/photo-viewer/internal/tools"
)

// HLS on-the-fly transcoding.
//
// iOS/Safari plays HLS (an .m3u8 playlist of short .ts segments) natively in
// a <video> tag, which is the one streaming format Safari understands without
// a JS shim. The GUI plays mkv/avi/webm/HEVC via mpv, but Safari can't decode
// those — so for the web viewer we transcode such files to H.264/AAC and
// hand iOS an HLS stream instead.
//
// The playlist is synthesised up front from the file's duration: fixed-length
// segments, each an independent ffmpeg transcode keyed by start offset. That
// makes playback start almost immediately (only the first segment has to be
// produced) and makes seeking cheap (the player just requests the segment it
// lands in). Segments are cached on disk so a re-watch or seek-back is free.
const (
	hlsSegDur  = 6.0 // seconds per segment; also the playlist TARGETDURATION
	hlsSegMime = "video/mp2t"
	hlsM3UMime = "application/vnd.apple.mpegurl"

	// hlsPlaylistCacheControl keeps the synthesized playlist privately
	// cacheable for a minute but revalidatable against its mtime ETag, so a
	// source edit is picked up on the next reload without a full refetch each
	// time.
	hlsPlaylistCacheControl = "private, max-age=60"

	// hlsSegCacheControl keeps a finished segment cacheable for an hour; it is
	// keyed to one version of the source (see serveHLSSegment), so no
	// revalidation header is needed.
	hlsSegCacheControl = "private, max-age=3600"

	// hlsSegTimeout caps one on-the-fly segment transcode and hlsProbeTimeout
	// caps the playlist duration probe. Both guard against a wedged child
	// outliving its usefulness: ffmpeg holds one of only NumCPU/2 hlsSem
	// slots, so a handful of hung children would starve HLS entirely until
	// restart, and a hung ffprobe would hang the playlist request. The
	// segment transcode deadline is further derived from r.Context() (see
	// below) so a client disconnect — e.g. a seek-happy Safari session that
	// has already moved on — cancels the transcode instead of leaving minutes
	// of dead work queued ahead of the segment actually wanted. The duration
	// probe is not request-cancellable (see hlsDuration): its result is shared
	// by every request waiting on the key.
	hlsSegTimeout   = 2 * time.Minute
	hlsProbeTimeout = 15 * time.Second

	// HLS cache lifecycle. Every watched non-Safari video is transcoded into
	// segments cached under <cache>/hls/ and, left alone, that tree grows
	// without bound on the media drive. hlsCacheMaxBytes caps the total; the
	// sweep evicts oldest-first back under the cap and also clears
	// crash-orphaned .tmp files older than hlsTmpMaxAge. hlsSweepInterval
	// throttles how often an active session re-sweeps (the sweep is tied to
	// segment-serving activity, so an idle server spawns no timers).
	hlsCacheMaxBytes = 4 << 30 // 4 GiB
	hlsTmpMaxAge     = time.Hour
	hlsSweepInterval = 5 * time.Minute

	// hlsMaxSegments hard-caps the segment index (~16.7 h of 6 s segments).
	// It bounds seg<k>.ts before any duration lookup, so a flood of distinct
	// huge k values can't each claim a singleflight key and an hlsSem slot.
	hlsMaxSegments = 10000

	// hlsScaleFilter is the ffmpeg -vf for transcodeSegment: it caps the width
	// at 1280 so the per-segment transcode keeps up on the fly.
	hlsScaleFilter = "scale='min(1280,iw)':-2"
)

// hlsDurationTTL and hlsDurationCacheCap bound the duration memo. The memo is a
// fallback for entries the index can't hold a duration for (trash) or whose
// probe failed, so a playthrough doesn't fork ffprobe on every playlist/segment
// request (W4-06). A file edit changes the key, and failures expire with the TTL.
const (
	hlsDurationTTL      = 5 * time.Minute
	hlsDurationCacheCap = 256
)

// hlsSegCount is the number of segments the playlist lists for a video of
// dur seconds; serveHLSSegment rejects any index at or past it.
func hlsSegCount(dur float64) int {
	return int(math.Ceil(dur / hlsSegDur))
}

// handleHLS routes /hls/<id>/index.m3u8 (playlist) and /hls/<id>/seg<k>.ts
// (segments). Both resolve <id> to a video entry via the shared lookup so
// trash items work the same as indexed ones.
func (s *Server) handleHLS(w http.ResponseWriter, r *http.Request) {
	e, ok := s.entryParam(w, r)
	if !ok {
		return
	}
	if e.Type != scan.TypeVideo {
		http.NotFound(w, r)
		return
	}
	file := r.PathValue("file")

	switch {
	case file == "index.m3u8":
		s.serveHLSPlaylist(w, r, e)
	case strings.HasPrefix(file, "seg") && strings.HasSuffix(file, ".ts"):
		k, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(file, "seg"), ".ts"))
		if err != nil || k < 0 {
			http.NotFound(w, r)
			return
		}
		s.serveHLSSegment(w, r, e, k)
	default:
		http.NotFound(w, r)
	}
}

// serveHLSPlaylist emits a VOD playlist of fixed-length segments. The source
// duration comes from the index row the caller already fetched (via
// hlsDuration), so the common path costs no ffprobe fork — only videos indexed
// without a duration fall back to probing.
func (s *Server) serveHLSPlaylist(w http.ResponseWriter, r *http.Request, e cache.Entry) {
	// The body is a pure function of the source version, so a revalidation
	// skips both the duration lookup and the rebuild below.
	etag := mtimeETag(e)
	if notModified(w, r, etag, hlsPlaylistCacheControl) {
		return
	}
	dur := s.hlsDuration(r.Context(), e)
	if dur <= 0 {
		http.Error(w, "cannot probe video duration", http.StatusInternalServerError)
		return
	}
	n := hlsSegCount(dur)

	var b strings.Builder
	b.WriteString("#EXTM3U\n")
	b.WriteString("#EXT-X-VERSION:3\n")
	b.WriteString("#EXT-X-PLAYLIST-TYPE:VOD\n")
	fmt.Fprintf(&b, "#EXT-X-TARGETDURATION:%d\n", int(math.Ceil(hlsSegDur)))
	b.WriteString("#EXT-X-MEDIA-SEQUENCE:0\n")
	for i := range n {
		segLen := hlsSegDur
		if rem := dur - float64(i)*hlsSegDur; rem < segLen {
			segLen = rem
		}
		fmt.Fprintf(&b, "#EXTINF:%.3f,\nseg%d.ts\n", segLen, i)
	}
	b.WriteString("#EXT-X-ENDLIST\n")

	versionHeaders(w, hlsM3UMime, hlsPlaylistCacheControl, etag)
	_, _ = io.WriteString(w, b.String())
}

// serveHLSSegment serves segment k, transcoding (and caching) it on first
// request. Concurrent requests for the same segment share one transcode.
func (s *Server) serveHLSSegment(w http.ResponseWriter, r *http.Request, e cache.Entry, k int) {
	// Reject segment indices past the end of the video. The playlist only ever
	// references seg0…seg(n-1); an out-of-range k (a stale player, a manual
	// probe, a client flooding distinct indices) would otherwise spawn an
	// ffmpeg seek past EOF, hold an hlsSem slot and cache a junk segment.
	// hlsMaxSegments bounds k for free; a duration-less entry then pays one
	// ffprobe (persisted for indexed entries, so normally only until the
	// playlist or first segment has been served) to get the real bound. If
	// even the probe can't tell, only the hard cap applies.
	if k >= hlsMaxSegments {
		http.NotFound(w, r)
		return
	}
	if dur := s.hlsDuration(r.Context(), e); dur > 0 && k >= hlsSegCount(dur) {
		http.NotFound(w, r)
		return
	}

	dst := s.hlsSegPath(e.ThumbID, k)

	// Fresh cache hit: serve it. A segment is stale if the source changed
	// since it was written (same rule the thumb store uses).
	if info, err := os.Stat(dst); err == nil {
		if !info.ModTime().Before(e.ModTime) {
			serveVersioned(w, r, dst, hlsSegMime, hlsSegCacheControl, "")
			return
		}
		if rerr := os.Remove(dst); rerr != nil {
			log.Printf("webserver: HLS: remove stale segment %s: %v", dst, rerr)
		}
	} else if !os.IsNotExist(err) {
		log.Printf("webserver: HLS: stat segment %s: %v", dst, err)
	}

	if err := s.transcodeSegment(r.Context(), e, k, dst); err != nil {
		http.Error(w, "segment transcode failed", http.StatusInternalServerError)
		return
	}
	serveVersioned(w, r, dst, hlsSegMime, hlsSegCacheControl, "")
}

// transcodeSegment produces one mpegts segment via ffmpeg, deduping
// concurrent identical requests through a per-path singleflight and bounding
// total parallel transcodes with a semaphore. Writes to a temp file and
// atomically renames, so a killed transcode never leaves a half-written
// segment in the cache.
func (s *Server) transcodeSegment(ctx context.Context, e cache.Entry, k int, dst string) error {
	// Fail before claiming a singleflight key, an hlsSem slot or a segment
	// directory: without ffmpeg this call can only ever fail.
	if !tools.Ffmpeg() {
		return fmt.Errorf("ffmpeg not installed")
	}
	s.hlsInit()

	// Singleflight on the destination path. The leader publishes how it
	// ended (B-13). A follower whose leader gave up only because *its* client
	// disconnected loops and takes the lead itself (U-4), since that says
	// nothing about this client; after a real ffmpeg failure the follower
	// returns the leader's error instead, so N waiting clients don't run N
	// transcodes of a broken source in a row. Each pass either finds the
	// segment, fails with the leader, waits out another leader, or becomes the
	// leader, so the loop ends.
	var fl, waited *hlsFlight
	for {
		s.hlsFlightMu.Lock()
		leader, ok := s.hlsInflight[dst]
		if !ok {
			fl = &hlsFlight{done: make(chan struct{})}
			s.hlsInflight[dst] = fl
			s.hlsFlightMu.Unlock()
			break
		}
		s.hlsFlightMu.Unlock()
		if leader == waited {
			// A leader deletes its entry before closing the channel, so a
			// closed channel still registered means a broken leader; fail
			// rather than spin on it.
			return fmt.Errorf("hls segment generation failed for %s", e.Path)
		}
		waited = leader
		// Wait for the leader, but not on a dead transcode: if *this* client
		// has disconnected (Safari seeked away), bail immediately rather than
		// block on a leader that may itself be a minutes-long transcode.
		select {
		case <-leader.done:
		case <-ctx.Done():
			return ctx.Err()
		}
		if info, err := os.Stat(dst); err == nil && !info.ModTime().Before(e.ModTime) {
			return nil
		}
		if !leader.abandoned {
			if leader.err != nil {
				return fmt.Errorf("hls segment generation failed for %s: %w", e.Path, leader.err)
			}
			return fmt.Errorf("hls segment generation failed for %s", e.Path)
		}
	}
	var err error
	defer func() {
		// Published before done closes, so followers read them race-free.
		// abandoned: the leader stopped because its own request ended, not
		// because the transcode failed. err is kept short (its first line):
		// a *tools.Error can carry 64 KB of stderr.
		fl.abandoned = ctx.Err() != nil
		if err != nil && !fl.abandoned {
			msg, _, _ := strings.Cut(err.Error(), "\n")
			fl.err = fmt.Errorf("%s", truncate(msg, hlsFlightErrMax))
		}
		s.hlsFlightMu.Lock()
		delete(s.hlsInflight, dst)
		close(fl.done)
		s.hlsFlightMu.Unlock()
	}()

	// Another goroutine may have finished it while we waited for the lock.
	if info, err := os.Stat(dst); err == nil && !info.ModTime().Before(e.ModTime) {
		return nil
	}

	// Wait for a transcode slot, but abandon the wait if the client has already
	// disconnected. An unconditional send would keep a dead request queued for
	// one of only NumCPU/2 slots (each held by up to a hlsSegTimeout-long
	// transcode) while it still holds singleflight leadership for dst — stalling
	// live followers of the same segment behind work no one is waiting for. Only
	// the success case takes a slot, so the release defer is set up after it and
	// never fires on the cancel path (we don't return a slot we never took). The
	// leadership defer installed above still runs on this early return, so the
	// inflight entry is deleted and followers are released to retry.
	select {
	case s.hlsSem <- struct{}{}:
	case <-ctx.Done():
		err = ctx.Err()
		return err
	}
	defer func() { <-s.hlsSem }()

	if err = os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}

	start := float64(k) * hlsSegDur
	tmp := dst + ".tmp"
	// -ss before -i is a fast keyframe seek; -output_ts_offset re-anchors the
	// segment's timestamps to its real position so the player stitches
	// segments together without gaps. -force_key_frames expr:eq(n,0) forces
	// only the segment's first frame to an IDR, making it independently
	// decodable (gte(t,0) made every frame a keyframe, 3.2× the bytes; W5-03).
	args := []string{
		"-nostdin", "-loglevel", "error", "-y",
		"-ss", strconv.FormatFloat(start, 'f', 3, 64),
		"-t", strconv.FormatFloat(hlsSegDur, 'f', 3, 64),
		"-i", e.Path,
		"-vf", hlsScaleFilter,
		"-c:v", "libx264", "-preset", "veryfast", "-profile:v", "high",
		"-level", "4.0", "-pix_fmt", "yuv420p",
		"-c:a", "aac", "-ac", "2", "-b:a", "128k",
		"-force_key_frames", "expr:eq(n,0)",
		"-output_ts_offset", strconv.FormatFloat(start, 'f', 3, 64),
		"-muxdelay", "0", "-muxpreload", "0",
		"-f", "mpegts", tmp,
	}
	// Deadline derived from the client's request ctx: a client disconnect
	// cancels ffmpeg (no more dead transcodes for a browser that's gone), and
	// hlsSegTimeout caps a single transcode so a stuck ffmpeg can't hold its
	// hlsSem slot indefinitely. tools.Run keeps only the head and tail of
	// stderr (32 KB each) and sets a WaitDelay (ML-59): a corrupt source can
	// make ffmpeg print megabytes per segment. The log line carries that
	// bounded text, so a failure still surfaces the real ffmpeg diagnostic
	// instead of an opaque generic 500.
	tctx, cancel := context.WithTimeout(ctx, hlsSegTimeout)
	defer cancel()
	if _, err = tools.Run(tctx, nil, "ffmpeg", args...); err != nil {
		os.Remove(tmp)
		if te, ok := err.(*tools.Error); ok && te.Stderr != "" {
			log.Printf("hls: transcode %s seg%d failed: %v:\n%s", e.Path, k, te.Err, te.Stderr)
		} else {
			log.Printf("hls: transcode %s seg%d failed: %v", e.Path, k, err)
		}
		return err
	}
	if err = os.Rename(tmp, dst); err != nil {
		os.Remove(tmp) // sweepHLSDir would reap it only after an hour (ML-29)
		return err
	}
	// Each new segment grows the cache; nudge the throttled sweeper so a long
	// viewing session keeps the tree under hlsCacheMaxBytes.
	s.maybeSweepHLS()
	return nil
}

// hlsFlight is one in-progress segment transcode, shared by every concurrent
// request for that segment. abandoned and err are set before done closes.
type hlsFlight struct {
	done      chan struct{}
	abandoned bool  // the leader's own request ended (client gone)
	err       error // the leader's failure, first line only; nil if abandoned
}

// hlsFlightErrMax bounds the leader error a flight publishes to followers.
const hlsFlightErrMax = 256

// truncate cuts s to at most n bytes without splitting a UTF-8 sequence.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "")
}

// hlsCacheVersion namespaces the segment tree so a change to the transcode
// arguments that alters the segment bytes cannot serve a stale cache. Bumped
// when the transcode arguments change the segment bytes (v2: W5-03 keyframe
// fix); segments from older versions live outside this subdir and are removed
// at startup by removeLegacyHLS.
const hlsCacheVersion = "v2"

// hlsSegPath maps (id, k) to <cache>/hls/v2/<aa>/<id>/seg<k>.ts, sharded by the
// first two hex chars of the id the same way the thumb store shards.
func (s *Server) hlsSegPath(id string, k int) string {
	return filepath.Join(s.store.CacheDir(), cache.HLSDir, hlsCacheVersion, id[:2], id, fmt.Sprintf("seg%d.ts", k))
}

// removeLegacyHLS reclaims pre-versioning segment trees: every entry directly
// under root whose name is not the current hlsCacheVersion is a tree written by
// an older transcode configuration and can never be served again. Best effort —
// errors are ignored, since a stale tree only costs disk space.
func removeLegacyHLS(root string) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.Name() == hlsCacheVersion {
			continue
		}
		os.RemoveAll(filepath.Join(root, e.Name()))
	}
}

// hlsInit lazily sets up the segment semaphore and singleflight map, and kicks
// a one-shot startup sweep to reclaim any .tmp files a previous run's killed
// transcodes orphaned and to enforce the size cap from segments cached earlier.
func (s *Server) hlsInit() {
	s.hlsOnce.Do(func() {
		n := max(runtime.NumCPU()/2, 1)
		s.hlsSem = make(chan struct{}, n)
		s.hlsInflight = make(map[string]*hlsFlight)
		s.hlsSweepAt.Store(time.Now().UnixNano())
		go func() {
			removeLegacyHLS(filepath.Join(s.store.CacheDir(), cache.HLSDir))
			s.sweepHLS()
		}()
	})
}

// probeDurationFn is the ffprobe indirection hlsDuration uses. It's a package
// var only so tests can substitute a deterministic stub without an ffprobe
// binary and count how often the probe actually forks; production never
// reassigns it.
var probeDurationFn = probeDuration

// hlsDuration returns the source video's duration in seconds. It prefers the
// DurationMs the scanner already recorded on the index row (no fork) and only
// falls back to a probe for entries indexed without one (e.g. via a walk that
// skipped the duration probe), memoised per file version in hlsDurations.
// Returns 0 when the duration can't be found.
//
// On a successful fallback probe of an *indexed* entry it persists the result
// via Index.SetDurationMs, so subsequent playlist and segment requests for the
// same file read the duration off the row instead of re-forking ffprobe.
// Trash entries have no index row, so the duration memo is what keeps them to
// one probe per playthrough; a failed probe is memoised too, until the TTL
// expires. The persistence is a pure side effect: the return value is identical
// to what a probe-only implementation would yield.
func (s *Server) hlsDuration(ctx context.Context, e cache.Entry) float64 {
	if e.DurationMs > 0 {
		return float64(e.DurationMs) / 1000.0
	}
	key := fileVersion{name: e.Path, mtime: e.ModTime.UnixNano(), size: e.Size}
	return s.hlsDurations.get(key, 0, func() float64 {
		// The probe is shared by every request waiting on this key, so one
		// requester's disconnect must not cancel it (or memoize a cancellation
		// as a failure); hlsProbeTimeout still bounds it.
		dur, err := probeDurationFn(context.WithoutCancel(ctx), e.Path)
		if err != nil {
			return 0
		}
		// Persist only a real, positive duration for an indexed (non-trash)
		// entry. A non-positive probe result is left unpersisted
		// (SetDurationMs would ignore it anyway) so the "unknown" sentinel is
		// never cemented.
		if dur > 0 && !s.isTrashPath(e.Path) {
			if perr := s.index.SetDurationMs(e.Path, int64(math.Round(dur*1000))); perr != nil {
				log.Printf("webserver: HLS: persist probed duration for %s: %v", e.Path, perr)
			}
		}
		return dur
	})
}

// isTrashPath reports whether path lives inside the server's trash directory.
// Trash entries are read straight from that directory and have no index row, so
// their probed durations must not be persisted — there's nothing to UPDATE.
func (s *Server) isTrashPath(path string) bool {
	if s.trashDir == "" {
		return false
	}
	return path == s.trashDir || strings.HasPrefix(path, s.trashDir+string(filepath.Separator))
}

// maybeSweepHLS launches an asynchronous HLS cache sweep at most once per
// hlsSweepInterval. It's called after each cached segment so the tree stays
// bounded during an active viewing session; gating on the last sweep time
// keeps the walk cost off the hot path and means an idle server sweeps only
// the once at init (no background timer to leak on Stop).
func (s *Server) maybeSweepHLS() {
	now := time.Now().UnixNano()
	last := s.hlsSweepAt.Load()
	// hlsInit always stamps hlsSweepAt before any caller can reach here, so the
	// zero value never survives to gate the first real sweep.
	if time.Duration(now-last) < hlsSweepInterval {
		return
	}
	// Exactly one caller wins the window, so a burst of concurrent segment
	// completions starts at most one sweep, and without holding a lock on the
	// segment hot path.
	if !s.hlsSweepAt.CompareAndSwap(last, now) {
		return
	}
	go s.sweepHLS()
}

// sweepHLS reclaims the HLS segment cache under <cache>/hls. See sweepHLSDir
// for the mechanics; this just binds the live cache root, the configured cap,
// and the current time.
func (s *Server) sweepHLS() {
	sweepHLSDir(filepath.Join(s.store.CacheDir(), cache.HLSDir), hlsCacheMaxBytes, hlsTmpMaxAge, time.Now())
}

// sweepHLSDir walks root, deleting crash-orphaned .tmp files older than
// tmpMaxAge and, when the remaining segments exceed maxBytes, evicting whole
// segments oldest-first until back under the cap. Best-effort throughout:
// races with concurrent transcodes just skip the affected file on the next
// sweep. Split from sweepHLS (and given explicit cap/age/now parameters) so
// it's testable without a multi-GB fixture.
func sweepHLSDir(root string, maxBytes int64, tmpMaxAge time.Duration, now time.Time) {
	type segFile struct {
		path string
		size int64
		mod  time.Time
	}
	var segs []segFile
	var total int64

	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // unreadable / vanished dir: skip, don't abort the walk
		}
		if d.IsDir() {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil {
			return nil
		}
		if strings.HasSuffix(path, ".tmp") {
			if now.Sub(info.ModTime()) > tmpMaxAge {
				os.Remove(path)
			}
			return nil
		}
		segs = append(segs, segFile{path: path, size: info.Size(), mod: info.ModTime()})
		total += info.Size()
		return nil
	})

	if total <= maxBytes {
		return
	}
	// Oldest-first: a still-playing session's fresh segments outlive the stale
	// ones from earlier videos. Empty <id>/<shard> directories are intentionally
	// left in place — pruning them would race a concurrent transcode that has
	// just MkdirAll'd its segment dir but not yet written the file, and an empty
	// dir costs one inode (the whole tree is dropped on Rebuild regardless).
	slices.SortFunc(segs, func(a, b segFile) int { return a.mod.Compare(b.mod) })
	for _, f := range segs {
		if total <= maxBytes {
			break
		}
		if err := os.Remove(f.path); err == nil {
			total -= f.size
		}
	}
}

// probeDuration returns the container duration in seconds via ffprobe. The
// probe is bounded by hlsProbeTimeout; it is not cancelled when the requesting
// client disconnects, because hlsDuration detaches it with
// context.WithoutCancel so one shared probe isn't memoised as a failure. A
// wedged ffprobe therefore can't hang the playlist request past the timeout;
// on failure the caller returns a 500, exactly as before.
func probeDuration(ctx context.Context, path string) (float64, error) {
	if !tools.FFprobe() {
		return 0, fmt.Errorf("ffprobe not installed")
	}
	pctx, cancel := context.WithTimeout(ctx, hlsProbeTimeout)
	defer cancel()
	out, err := exec.CommandContext(pctx, "ffprobe",
		"-v", "error",
		"-show_entries", "format=duration",
		"-of", "default=nw=1:nk=1",
		path,
	).Output()
	if err != nil {
		return 0, err
	}
	return strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
}
